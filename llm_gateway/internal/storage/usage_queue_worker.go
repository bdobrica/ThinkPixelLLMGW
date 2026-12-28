package storage

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"llm_gateway/internal/models"
	"llm_gateway/internal/queue"
	"llm_gateway/internal/utils"
)

// UsageQueueWorker processes usage records asynchronously
type UsageQueueWorker struct {
	queue       queue.Queue
	dlq         queue.DeadLetterQueue
	db          *DB
	config      *queue.Config
	stopChan    chan struct{}
	stoppedChan chan struct{}
	stopOnce    sync.Once
	running     atomic.Bool
}

// NewUsageQueueWorker creates a new usage queue worker
func NewUsageQueueWorker(q queue.Queue, dlq queue.DeadLetterQueue, db *DB, config *queue.Config) *UsageQueueWorker {
	if config == nil {
		config = queue.DefaultConfig("usage")
	}

	return &UsageQueueWorker{
		queue:       q,
		dlq:         dlq,
		db:          db,
		config:      config,
		stopChan:    make(chan struct{}),
		stoppedChan: make(chan struct{}),
	}
}

// Start starts the worker goroutine
func (w *UsageQueueWorker) Start(ctx context.Context) {
	w.running.Store(true)
	go w.run(ctx)
}

// Ready reports whether the worker is running and able to accept queued work.
func (w *UsageQueueWorker) Ready() bool { return w.running.Load() }

// Stop gracefully stops the worker
func (w *UsageQueueWorker) Stop() error {
	return w.StopContext(context.Background())
}

// StopContext gracefully stops the worker without waiting beyond ctx's deadline.
func (w *UsageQueueWorker) StopContext(ctx context.Context) error {
	w.stopOnce.Do(func() { close(w.stopChan) })
	select {
	case <-w.stoppedChan:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Enqueue adds a usage record to the queue
func (w *UsageQueueWorker) Enqueue(ctx context.Context, record *models.UsageRecord) error {
	return w.queue.Enqueue(ctx, record)
}

// run is the main worker loop
func (w *UsageQueueWorker) run(ctx context.Context) {
	defer close(w.stoppedChan)
	defer w.running.Store(false)

	logger := utils.NewLogger("usage-worker")

	for {
		select {
		case <-w.stopChan:
			logger.Info("Usage worker stopping")
			return
		case <-ctx.Done():
			logger.Info("Usage worker context cancelled")
			return
		default:
			w.processBatch(ctx, logger)
		}
	}
}

// processBatch processes a batch of usage records
func (w *UsageQueueWorker) processBatch(ctx context.Context, logger *utils.Logger) {
	// Dequeue items with timeout
	items, err := w.queue.DequeueWithTimeout(ctx, w.config.BatchSize, w.config.BatchTimeout)
	if err != nil {
		logger.Error("Failed to dequeue usage records", "error", err)
		time.Sleep(1 * time.Second) // Back off on error
		return
	}

	if len(items) == 0 {
		return
	}

	logger.Debug("Processing usage batch", "count", len(items))

	// Convert to usage records
	records := make([]*models.UsageRecord, 0, len(items))
	for _, item := range items {
		var record models.UsageRecord
		if err := w.unmarshalItem(item, &record); err != nil {
			logger.Error("Failed to unmarshal usage record", "error", err)
			continue
		}
		records = append(records, &record)
	}

	if len(records) == 0 {
		return
	}

	// Try to insert batch
	if err := w.insertBatch(ctx, records, logger); err != nil {
		logger.Error("Failed to insert batch, falling back to individual inserts", "error", err)
		// Fall back to individual inserts with retries
		for _, record := range records {
			if err := w.processItem(ctx, record, logger); err != nil {
				logger.Error("Failed to process usage record", "error", err)
			}
		}
	}
}

// insertBatch inserts multiple usage records and increments their monthly
// summary counters in a single atomic transaction.
func (w *UsageQueueWorker) insertBatch(ctx context.Context, records []*models.UsageRecord, logger *utils.Logger) error {
	repo := NewUsageRepository(w.db)
	summaryRepo := NewMonthlyUsageSummaryRepository(w.db)

	// Start transaction
	tx, err := w.db.conn.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer tx.Rollback()

	type summaryBucketKey struct {
		apiKeyID uuid.UUID
		year     int
		month    int
	}
	deltas := make(map[summaryBucketKey]MonthlyUsageDelta, len(records))

	// Insert each record in the transaction
	for _, record := range records {
		if err := repo.CreateWithTx(ctx, tx, record); err != nil {
			return fmt.Errorf("failed to insert record: %w", err)
		}

		ts := record.CreatedAt.UTC()
		if ts.IsZero() {
			ts = time.Now().UTC()
		}
		key := summaryBucketKey{
			apiKeyID: record.APIKeyID,
			year:     ts.Year(),
			month:    int(ts.Month()),
		}
		delta := deltas[key]
		delta.Requests++
		delta.InputTokens += record.InputTokens
		delta.OutputTokens += record.OutputTokens
		delta.CachedTokens += record.CachedTokens
		delta.ReasoningTokens += record.ReasoningTokens
		deltas[key] = delta
	}

	// Apply monthly summary updates in deterministic order to avoid deadlocks.
	bucketKeys := make([]summaryBucketKey, 0, len(deltas))
	for key := range deltas {
		bucketKeys = append(bucketKeys, key)
	}
	slices.SortFunc(bucketKeys, func(a, b summaryBucketKey) int {
		if c := cmp.Compare(a.apiKeyID.String(), b.apiKeyID.String()); c != 0 {
			return c
		}
		if c := cmp.Compare(a.year, b.year); c != 0 {
			return c
		}
		return cmp.Compare(a.month, b.month)
	})

	for _, key := range bucketKeys {
		if err := summaryRepo.IncrementUsageWithTx(ctx, tx, key.apiKeyID, key.year, key.month, deltas[key]); err != nil {
			return fmt.Errorf("failed to update monthly summary: %w", err)
		}
	}

	// Commit transaction
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit transaction: %w", err)
	}

	logger.Debug("Inserted batch successfully", "count", len(records))
	return nil
}

// processItem processes a single usage record with retries
func (w *UsageQueueWorker) processItem(ctx context.Context, record *models.UsageRecord, logger *utils.Logger) error {
	// Try to process with retries
	var lastErr error
	for attempt := 0; attempt <= w.config.MaxRetries; attempt++ {
		if attempt > 0 {
			// Exponential backoff
			backoff := w.config.RetryBackoff * time.Duration(1<<uint(attempt-1))
			logger.Debug("Retrying usage record", "attempt", attempt, "backoff", backoff)
			time.Sleep(backoff)
		}

		// Insert the record and update monthly counters atomically
		if err := w.insertBatch(ctx, []*models.UsageRecord{record}, logger); err != nil {
			lastErr = err
			logger.Error("Failed to insert usage record", "attempt", attempt, "error", err)
			continue
		}

		// Success
		logger.Debug("Usage record inserted", "request_id", record.RequestID)
		return nil
	}

	// Max retries exceeded - add to dead letter queue
	if w.dlq != nil {
		if err := w.dlq.Add(ctx, record, lastErr); err != nil {
			logger.Error("Failed to add to dead letter queue", "error", err)
		} else {
			logger.Warn("Usage record moved to DLQ", "request_id", record.RequestID, "error", lastErr)
		}
	}

	return fmt.Errorf("max retries exceeded: %w", lastErr)
}

// unmarshalItem unmarshals a queue item into a UsageRecord
func (w *UsageQueueWorker) unmarshalItem(item interface{}, record *models.UsageRecord) error {
	switch v := item.(type) {
	case *models.UsageRecord:
		*record = *v
		return nil
	case models.UsageRecord:
		*record = v
		return nil
	case []byte:
		return json.Unmarshal(v, record)
	case json.RawMessage:
		return json.Unmarshal(v, record)
	default:
		// Try to marshal and unmarshal
		data, err := json.Marshal(item)
		if err != nil {
			return fmt.Errorf("failed to marshal item: %w", err)
		}
		return json.Unmarshal(data, record)
	}
}

// GetQueueLength returns the current queue length
func (w *UsageQueueWorker) GetQueueLength(ctx context.Context) (int, error) {
	return w.queue.Length(ctx)
}

// GetDeadLetterItems returns items from the dead letter queue
func (w *UsageQueueWorker) GetDeadLetterItems(ctx context.Context, maxItems int) ([]queue.DeadLetterItem, error) {
	if w.dlq == nil {
		return nil, fmt.Errorf("dead letter queue not configured")
	}
	return w.dlq.List(ctx, maxItems)
}

// RetryDeadLetterItem retries a failed item from the dead letter queue
func (w *UsageQueueWorker) RetryDeadLetterItem(ctx context.Context, id string) error {
	if w.dlq == nil {
		return fmt.Errorf("dead letter queue not configured")
	}

	// Get all items and find the one to retry
	items, err := w.dlq.List(ctx, 0)
	if err != nil {
		return fmt.Errorf("failed to list dead letter items: %w", err)
	}

	for _, dlItem := range items {
		if dlItem.ID == id {
			// Re-enqueue the item
			if err := w.queue.Enqueue(ctx, dlItem.Item); err != nil {
				return fmt.Errorf("failed to re-enqueue item: %w", err)
			}

			// Remove from DLQ
			if err := w.dlq.Remove(ctx, id); err != nil {
				return fmt.Errorf("failed to remove from DLQ: %w", err)
			}

			return nil
		}
	}

	return fmt.Errorf("item not found in dead letter queue")
}
