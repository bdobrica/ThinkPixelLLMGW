package storage

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"llm_gateway/internal/models"
)

// MonthlyUsageDelta holds incremental request and token counters to apply to
// a monthly_usage_summary row.
type MonthlyUsageDelta struct {
	Requests        int
	InputTokens     int
	OutputTokens    int
	CachedTokens    int
	ReasoningTokens int
}

// MonthlyUsageSummaryRepository handles persisted monthly usage summary operations.
type MonthlyUsageSummaryRepository struct {
	db *DB
}

// NewMonthlyUsageSummaryRepository creates a new monthly usage summary repository.
func NewMonthlyUsageSummaryRepository(db *DB) *MonthlyUsageSummaryRepository {
	return &MonthlyUsageSummaryRepository{db: db}
}

// GetByAPIKeyAndMonth retrieves the summary row for a specific API key and month.
func (r *MonthlyUsageSummaryRepository) GetByAPIKeyAndMonth(ctx context.Context, apiKeyID uuid.UUID, year, month int) (*models.MonthlyUsageSummary, error) {
	query := `
		SELECT id, api_key_id, year, month, total_requests, total_input_tokens,
		       total_output_tokens, total_cached_tokens, total_reasoning_tokens,
		       total_cost_nano_usd, created_at, updated_at
		FROM monthly_usage_summary
		WHERE api_key_id = $1 AND year = $2 AND month = $3
	`

	var summary models.MonthlyUsageSummary
	err := r.db.conn.GetContext(ctx, &summary, query, apiKeyID, year, month)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, ErrMonthlyUsageSummaryNotFound
		}
		return nil, fmt.Errorf("failed to get monthly usage summary: %w", err)
	}

	if err := summary.NormalizeCurrency(); err != nil {
		return nil, fmt.Errorf("invalid monthly cost: %w", err)
	}
	return &summary, nil
}

// UpsertCost creates or updates the persisted monthly total cost without disturbing token counters.
func (r *MonthlyUsageSummaryRepository) UpsertCost(ctx context.Context, apiKeyID uuid.UUID, year, month int, totalCostUSD float64) error {
	totalCostNanoUSD, err := models.NanoUSDFromFloat64(totalCostUSD)
	if err != nil {
		return fmt.Errorf("invalid monthly cost: %w", err)
	}
	return r.UpsertCostNanoUSD(ctx, apiKeyID, year, month, totalCostNanoUSD)
}

// UpsertCostNanoUSD creates or updates the persisted monthly total cost using exact integer nano-USD.
func (r *MonthlyUsageSummaryRepository) UpsertCostNanoUSD(ctx context.Context, apiKeyID uuid.UUID, year, month int, totalCostNanoUSD models.NanoUSD) error {
	query := `
		INSERT INTO monthly_usage_summary (
			id, api_key_id, year, month, total_requests, total_input_tokens,
			total_output_tokens, total_cached_tokens, total_reasoning_tokens, total_cost_nano_usd
		) VALUES ($1, $2, $3, $4, 0, 0, 0, 0, 0, $5)
		ON CONFLICT (api_key_id, year, month)
		DO UPDATE SET
			total_cost_nano_usd = EXCLUDED.total_cost_nano_usd,
			updated_at = NOW()
	`

	_, err := r.db.conn.ExecContext(ctx, query, uuid.New(), apiKeyID, year, month, totalCostNanoUSD)
	if err != nil {
		return fmt.Errorf("failed to upsert monthly usage summary: %w", err)
	}

	return nil
}

// IncrementUsageWithTx atomically increments request and token counters for an
// API key and month inside an existing transaction without disturbing total_cost_nano_usd.
func (r *MonthlyUsageSummaryRepository) IncrementUsageWithTx(ctx context.Context, tx *sqlx.Tx, apiKeyID uuid.UUID, year, month int, delta MonthlyUsageDelta) error {
	query := `
		INSERT INTO monthly_usage_summary (
			id, api_key_id, year, month, total_requests, total_input_tokens,
			total_output_tokens, total_cached_tokens, total_reasoning_tokens, total_cost_nano_usd
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 0)
		ON CONFLICT (api_key_id, year, month)
		DO UPDATE SET
			total_requests = monthly_usage_summary.total_requests + EXCLUDED.total_requests,
			total_input_tokens = monthly_usage_summary.total_input_tokens + EXCLUDED.total_input_tokens,
			total_output_tokens = monthly_usage_summary.total_output_tokens + EXCLUDED.total_output_tokens,
			total_cached_tokens = monthly_usage_summary.total_cached_tokens + EXCLUDED.total_cached_tokens,
			total_reasoning_tokens = monthly_usage_summary.total_reasoning_tokens + EXCLUDED.total_reasoning_tokens,
			updated_at = NOW()
	`

	_, err := tx.ExecContext(
		ctx, query,
		uuid.New(), apiKeyID, year, month,
		delta.Requests, delta.InputTokens, delta.OutputTokens, delta.CachedTokens, delta.ReasoningTokens,
	)
	if err != nil {
		return fmt.Errorf("failed to increment monthly usage summary: %w", err)
	}

	return nil
}

// DeleteByAPIKeyAndMonth removes the persisted summary row for a specific API key and month.
func (r *MonthlyUsageSummaryRepository) DeleteByAPIKeyAndMonth(ctx context.Context, apiKeyID uuid.UUID, year, month int) error {
	query := `
		DELETE FROM monthly_usage_summary
		WHERE api_key_id = $1 AND year = $2 AND month = $3
	`

	_, err := r.db.conn.ExecContext(ctx, query, apiKeyID, year, month)
	if err != nil {
		return fmt.Errorf("failed to delete monthly usage summary: %w", err)
	}

	return nil
}
