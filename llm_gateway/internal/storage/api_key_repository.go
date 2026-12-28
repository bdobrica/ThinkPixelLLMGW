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
		       monthly_budget_nano_usd, enabled, expires_at, created_at, updated_at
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
		       monthly_budget_nano_usd, enabled, expires_at, created_at, updated_at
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

	err := r.db.conn.QueryRowxContext(
		ctx, query,
		key.ID, key.Name, key.KeyHash, key.AllowedModels, key.RateLimitPerMinute,
		key.MonthlyBudgetNanoUSD, key.Enabled, key.ExpiresAt,
	).Scan(&key.CreatedAt, &key.UpdatedAt)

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
		       monthly_budget_nano_usd, enabled, expires_at, created_at, updated_at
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
