package storage

import (
	"context"
	"database/sql"
	"fmt"
	"slices"

	"github.com/google/uuid"

	"llm_gateway/internal/models"
)

// APIKeyRepository handles API key database operations with caching
type APIKeyRepository struct {
	db    *DB
	cache *LRUCache
}

// NewAPIKeyRepository creates a new API key repository
func NewAPIKeyRepository(db *DB) *APIKeyRepository {
	return &APIKeyRepository{
		db:    db,
		cache: db.GetAPIKeyCache(),
	}
}

// GetByHash retrieves an API key by its hash (with caching)
func (r *APIKeyRepository) GetByHash(ctx context.Context, keyHash string) (*models.APIKey, error) {
	// Check cache first
	if cached, found := r.cache.Get(keyHash); found {
		return cached.(*models.APIKey), nil
	}

	// Query database
	var key models.APIKey
	query := `
		SELECT id, name, key_hash, allowed_models, rate_limit_per_minute, 
		       monthly_budget_nano_usd, enabled, expires_at, created_at, updated_at,
		       responses_budget, responses_reserved_nano_usd
		FROM api_keys
		WHERE key_hash = $1 AND enabled = true
	`

	err := r.db.conn.GetContext(ctx, &key, query, keyHash)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, ErrAPIKeyNotFound
		}
		return nil, fmt.Errorf("failed to get API key: %w", err)
	}

	if err := key.NormalizeCurrency(); err != nil {
		return nil, fmt.Errorf("invalid API key budget: %w", err)
	}
	// Load metadata
	if err := r.loadTags(ctx, &key); err != nil {
		return nil, fmt.Errorf("failed to load tags: %w", err)
	}

	// Cache the result
	r.cache.Set(keyHash, &key)

	return &key, nil
}

// GetByID retrieves an API key by ID
func (r *APIKeyRepository) GetByID(ctx context.Context, id uuid.UUID) (*models.APIKey, error) {
	var key models.APIKey
	query := `
		SELECT id, name, key_hash, allowed_models, rate_limit_per_minute,
		       monthly_budget_nano_usd, enabled, expires_at, created_at, updated_at,
		       responses_budget, responses_reserved_nano_usd
		FROM api_keys
		WHERE id = $1
	`

	err := r.db.conn.GetContext(ctx, &key, query, id)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, ErrAPIKeyNotFound
		}
		return nil, fmt.Errorf("failed to get API key: %w", err)
	}

	if err := key.NormalizeCurrency(); err != nil {
		return nil, fmt.Errorf("invalid API key budget: %w", err)
	}
	// Load metadata
	if err := r.loadTags(ctx, &key); err != nil {
		return nil, fmt.Errorf("failed to load tags: %w", err)
	}

	return &key, nil
}

// loadTags loads tags for an API key
func (r *APIKeyRepository) loadTags(ctx context.Context, key *models.APIKey) error {
	query := `
		SELECT key, value
		FROM api_key_tags
		WHERE api_key_id = $1
	`

	rows, err := r.db.conn.QueryxContext(ctx, query, key.ID)
	if err != nil {
		return err
	}
	defer rows.Close()

	key.Tags = make(map[string]string)

	for rows.Next() {
		var k, value string
		if err := rows.Scan(&k, &value); err != nil {
			return err
		}
		key.Tags[k] = value
	}

	return rows.Err()
}

// Create creates a new API key
func (r *APIKeyRepository) Create(ctx context.Context, key *models.APIKey) error {
	query := `
		INSERT INTO api_keys (id, name, key_hash, allowed_models, rate_limit_per_minute,
		                      monthly_budget_nano_usd, enabled, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		RETURNING created_at, updated_at
	`

	if key.ID == uuid.Nil {
		key.ID = uuid.New()
	}
	if err := key.NormalizeCurrency(); err != nil {
		return fmt.Errorf("invalid API key budget: %w", err)
	}

	args := []any{key.ID, key.Name, key.KeyHash, key.AllowedModels, key.RateLimitPerMinute,
		key.MonthlyBudgetNanoUSD, key.Enabled, key.ExpiresAt}
	if key.ResponsesBudget != nil {
		query = `
			INSERT INTO api_keys (id, name, key_hash, allowed_models, rate_limit_per_minute,
			                      monthly_budget_nano_usd, enabled, expires_at, responses_budget)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9::jsonb)
			RETURNING created_at, updated_at
		`
		args = append(args, string(key.ResponsesBudget))
	}
	err := r.db.conn.QueryRowxContext(ctx, query, args...).Scan(&key.CreatedAt, &key.UpdatedAt)

	if err != nil {
		return fmt.Errorf("failed to create API key: %w", err)
	}

	// Invalidate cache
	r.cache.Delete(key.KeyHash)

	return nil
}

// Update updates an existing API key
func (r *APIKeyRepository) Update(ctx context.Context, key *models.APIKey) error {
	var previousHash string
	if err := r.db.conn.GetContext(ctx, &previousHash, "SELECT key_hash FROM api_keys WHERE id = $1", key.ID); err != nil {
		if err == sql.ErrNoRows {
			return ErrAPIKeyNotFound
		}
		return fmt.Errorf("failed to get existing API key hash: %w", err)
	}

	if err := key.NormalizeCurrency(); err != nil {
		return fmt.Errorf("invalid API key budget: %w", err)
	}

	query := `
		UPDATE api_keys
		SET name = $2, key_hash = $3, allowed_models = $4, rate_limit_per_minute = $5,
		    monthly_budget_nano_usd = $6, enabled = $7, expires_at = $8
		WHERE id = $1
		RETURNING updated_at
	`

	err := r.db.conn.QueryRowxContext(
		ctx, query,
		key.ID, key.Name, key.KeyHash, key.AllowedModels, key.RateLimitPerMinute,
		key.MonthlyBudgetNanoUSD, key.Enabled, key.ExpiresAt,
	).Scan(&key.UpdatedAt)

	if err != nil {
		if err == sql.ErrNoRows {
			return ErrAPIKeyNotFound
		}
		return fmt.Errorf("failed to update API key: %w", err)
	}

	// Invalidate both cache keys when a key is regenerated.
	r.cache.Delete(previousHash)
	r.cache.Delete(key.KeyHash)

	return nil
}

// Delete deletes an API key
func (r *APIKeyRepository) Delete(ctx context.Context, id uuid.UUID) error {
	// Get key hash before deletion to invalidate cache
	var keyHash string
	err := r.db.conn.GetContext(ctx, &keyHash, "SELECT key_hash FROM api_keys WHERE id = $1", id)
	if err != nil && err != sql.ErrNoRows {
		return fmt.Errorf("failed to get key hash: %w", err)
	}

	query := "DELETE FROM api_keys WHERE id = $1"
	result, err := r.db.conn.ExecContext(ctx, query, id)
	if err != nil {
		return fmt.Errorf("failed to delete API key: %w", err)
	}

	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to get rows affected: %w", err)
	}

	if rows == 0 {
		return ErrAPIKeyNotFound
	}

	// Invalidate cache
	if keyHash != "" {
		r.cache.Delete(keyHash)
	}

	return nil
}

// List returns all API keys (paginated)
func (r *APIKeyRepository) List(ctx context.Context, limit, offset int) ([]*models.APIKey, error) {
	query := `
		SELECT id, name, key_hash, allowed_models, rate_limit_per_minute,
		       monthly_budget_nano_usd, enabled, expires_at, created_at, updated_at,
		       responses_budget, responses_reserved_nano_usd
		FROM api_keys
		ORDER BY created_at DESC
		LIMIT $1 OFFSET $2
	`

	var keys []*models.APIKey
	err := r.db.conn.SelectContext(ctx, &keys, query, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("failed to list API keys: %w", err)
	}

	// Load metadata for each key
	for _, key := range keys {
		if err := key.NormalizeCurrency(); err != nil {
			return nil, fmt.Errorf("invalid API key budget: %w", err)
		}
		if err := r.loadTags(ctx, key); err != nil {
			return nil, fmt.Errorf("failed to load tags: %w", err)
		}
	}

	return keys, nil
}

// Count returns the total number of API keys in storage.
func (r *APIKeyRepository) Count(ctx context.Context) (int, error) {
	var total int
	if err := r.db.conn.GetContext(ctx, &total, "SELECT COUNT(*) FROM api_keys"); err != nil {
		return 0, fmt.Errorf("failed to count API keys: %w", err)
	}
	return total, nil
}

// SetTag sets a tag for an API key
func (r *APIKeyRepository) SetTag(ctx context.Context, apiKeyID uuid.UUID, key, value string) error {
	query := `
		INSERT INTO api_key_tags (api_key_id, key, value)
		VALUES ($1, $2, $3)
		ON CONFLICT (api_key_id, key)
		DO UPDATE SET value = EXCLUDED.value
	`

	_, err := r.db.conn.ExecContext(ctx, query, apiKeyID, key, value)
	if err != nil {
		return fmt.Errorf("failed to set tag: %w", err)
	}

	// Invalidate cache (get key hash first)
	var keyHash string
	if err := r.db.conn.GetContext(ctx, &keyHash, "SELECT key_hash FROM api_keys WHERE id = $1", apiKeyID); err == nil {
		r.cache.Delete(keyHash)
	}

	return nil
}

// DeleteTag deletes a tag for an API key
func (r *APIKeyRepository) DeleteTag(ctx context.Context, apiKeyID uuid.UUID, key string) error {
	query := "DELETE FROM api_key_tags WHERE api_key_id = $1 AND key = $2"

	_, err := r.db.conn.ExecContext(ctx, query, apiKeyID, key)
	if err != nil {
		return fmt.Errorf("failed to delete tag: %w", err)
	}

	// Invalidate cache
	var keyHash string
	if err := r.db.conn.GetContext(ctx, &keyHash, "SELECT key_hash FROM api_keys WHERE id = $1", apiKeyID); err == nil {
		r.cache.Delete(keyHash)
	}

	return nil
}

// ReplaceTags atomically replaces all tags for an API key.
func (r *APIKeyRepository) ReplaceTags(ctx context.Context, apiKeyID uuid.UUID, tags map[string]string) error {
	tx, err := r.db.conn.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin tag replacement transaction: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, "DELETE FROM api_key_tags WHERE api_key_id = $1", apiKeyID); err != nil {
		return fmt.Errorf("failed to clear existing tags: %w", err)
	}

	if len(tags) > 0 {
		keys := make([]string, 0, len(tags))
		for key := range tags {
			keys = append(keys, key)
		}
		slices.Sort(keys)

		insertQuery := `
			INSERT INTO api_key_tags (api_key_id, key, value)
			VALUES ($1, $2, $3)
		`
		for _, key := range keys {
			if _, err := tx.ExecContext(ctx, insertQuery, apiKeyID, key, tags[key]); err != nil {
				return fmt.Errorf("failed to set tag %q: %w", key, err)
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit tag replacement: %w", err)
	}

	var keyHash string
	if err := r.db.conn.GetContext(ctx, &keyHash, "SELECT key_hash FROM api_keys WHERE id = $1", apiKeyID); err == nil {
		r.cache.Delete(keyHash)
	}

	return nil
}

// InvalidateCache removes an API key from the cache
func (r *APIKeyRepository) InvalidateCache(keyHash string) {
	r.cache.Delete(keyHash)
}

// ReserveResponsesCost atomically debits the execution key before provider
// dispatch. Expiry and revocation are checked against the database, not the cache.
func (r *APIKeyRepository) ReserveResponsesCost(ctx context.Context, id, requestID uuid.UUID, cost models.NanoUSD) (bool, error) {
	return r.reserveResponsesCost(ctx, id, requestID, cost, false)
}

func (r *APIKeyRepository) ReserveResponsesFallbackCost(ctx context.Context, id, requestID uuid.UUID, cost models.NanoUSD) (bool, error) {
	return r.reserveResponsesCost(ctx, id, requestID, cost, true)
}

func (r *APIKeyRepository) reserveResponsesCost(ctx context.Context, id, requestID uuid.UUID, cost models.NanoUSD, fallback bool) (bool, error) {
	if id == uuid.Nil || requestID == uuid.Nil || cost < 0 {
		return false, fmt.Errorf("invalid Responses reservation")
	}
	result, err := r.db.conn.ExecContext(ctx, `
		WITH debit AS (
			UPDATE api_keys
			SET responses_reserved_nano_usd = responses_reserved_nano_usd + $2
			WHERE id = $1 AND enabled AND expires_at > clock_timestamp()
			  AND responses_budget IS NOT NULL
			  AND (NOT $4 OR responses_budget->>'schema_version' = '1.2.0')
			  AND (responses_budget->>'limit_nano_usd')::bigint - responses_reserved_nano_usd >= $2
			RETURNING id
		)
		INSERT INTO responses_budget_reservations (api_key_id, request_id, reserved_nano_usd, used_fallback)
		SELECT id, $3, $2, $4 FROM debit`, id, cost, requestID, fallback)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count == 1, err
}

// MeasureResponsesCost records a complete provider observation without
// releasing the conservative debit. A missing measurement remains unknown.
func (r *APIKeyRepository) MeasureResponsesCost(ctx context.Context, id, requestID uuid.UUID, cost models.NanoUSD) error {
	_, err := r.db.conn.ExecContext(ctx, `
		UPDATE responses_budget_reservations SET measured_nano_usd = $3
		WHERE api_key_id = $1 AND request_id = $2 AND measured_nano_usd IS NULL
		  AND $3 BETWEEN 0 AND reserved_nano_usd`, id, requestID, cost)
	return err
}

type ResponsesBudgetUsage struct {
	TotalRequests      int64          `db:"total_requests" json:"total_requests"`
	UnmeasuredRequests int64          `db:"unmeasured_requests" json:"unmeasured_requests"`
	MeasuredNanoUSD    models.NanoUSD `db:"measured_nano_usd" json:"measured_nano_usd"`
	MeasuredFallbacks  int64          `db:"measured_fallbacks" json:"-"`
}

func (r *APIKeyRepository) ResponsesBudgetUsage(ctx context.Context, id uuid.UUID) (ResponsesBudgetUsage, error) {
	var usage ResponsesBudgetUsage
	err := r.db.conn.GetContext(ctx, &usage, `
		SELECT count(*) AS total_requests,
		       count(*) FILTER (WHERE measured_nano_usd IS NULL) AS unmeasured_requests,
		       count(*) FILTER (WHERE used_fallback AND measured_nano_usd IS NOT NULL) AS measured_fallbacks,
		       COALESCE(sum(measured_nano_usd), 0)::bigint AS measured_nano_usd
		FROM responses_budget_reservations WHERE api_key_id = $1`, id)
	return usage, err
}

// DisableResponsesBudget preserves budget receipts and atomically cuts off
// future reservations. Concurrent request admission rechecks enabled state.
func (r *APIKeyRepository) DisableResponsesBudget(ctx context.Context, key *models.APIKey) error {
	err := r.db.conn.QueryRowxContext(ctx, `
		UPDATE api_keys SET enabled=false, updated_at=clock_timestamp()
		WHERE id = $1 AND responses_budget IS NOT NULL
		RETURNING updated_at, responses_reserved_nano_usd`, key.ID).Scan(&key.UpdatedAt, &key.ResponsesReserved)
	if err != nil {
		return err
	}
	key.Enabled = false
	r.cache.Delete(key.KeyHash)
	return nil
}
