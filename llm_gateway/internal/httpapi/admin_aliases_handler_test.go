package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"llm_gateway/internal/providers"
	"llm_gateway/internal/storage"
)

type spyRegistry struct {
	reloadCount      int
	reloadContextErr error
}

func (s *spyRegistry) ResolveModel(ctx context.Context, modelNameOrAlias string) (providers.Provider, string, error) {
	return nil, "", nil
}

func (s *spyRegistry) ResolveModelWithDetails(ctx context.Context, modelNameOrAlias string) (providers.Provider, string, interface{}, error) {
	return nil, "", nil, nil
}

func (s *spyRegistry) GetProvider(ctx context.Context, providerID string) (providers.Provider, error) {
	return nil, nil
}

func (s *spyRegistry) ListProviders(ctx context.Context) ([]providers.Provider, error) {
	return nil, nil
}

func (s *spyRegistry) Reload(ctx context.Context) error {
	s.reloadCount++
	s.reloadContextErr = ctx.Err()
	return nil
}

func (s *spyRegistry) Close() error { return nil }

func TestAdminAliasesHandler_CreateMatchesLegacyProviderTypeAndReloadsSynchronously(t *testing.T) {
	sqlDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer sqlDB.Close()

	db := storage.NewDBWithSQLX(sqlx.NewDb(sqlDB, "sqlmock"))
	registry := &spyRegistry{}
	handler := NewAdminAliasesHandler(db, registry)

	modelID := uuid.New()
	providerID := uuid.New()
	now := time.Now().UTC()

	// Target model uses legacy type string "openai" (like seeded models).
	mock.ExpectQuery("FROM models\\s+WHERE id = \\$1").
		WithArgs(modelID).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "model_name", "provider_id", "source", "version", "currency", "created_at", "updated_at",
		}).AddRow(modelID, "gpt-4o", "openai", "openai", "2024-11-20", "USD", now, now))
	mock.ExpectQuery("FROM pricing_components\\s+WHERE model_id = \\$1").
		WithArgs(modelID).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "model_id", "code", "direction", "modality", "unit", "tier", "scope", "price", "price_nano_usd", "metadata_schema_version", "metadata",
		}))

	mock.ExpectQuery("FROM providers\\s+WHERE id = \\$1").
		WithArgs(providerID).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "name", "display_name", "provider_type", "encrypted_credentials", "config", "enabled", "created_at", "updated_at",
		}).AddRow(providerID, "openai", "OpenAI", "openai", nil, nil, true, now, now))

	mock.ExpectQuery("INSERT INTO model_aliases").
		WithArgs(sqlmock.AnyArg(), "fast-gpt", modelID, providerID, sqlmock.AnyArg(), true).
		WillReturnRows(sqlmock.NewRows([]string{"created_at", "updated_at"}).AddRow(now, now))

	payload, _ := json.Marshal(CreateAliasRequest{
		AliasName:     "fast-gpt",
		TargetModelID: modelID.String(),
		ProviderID:    providerID.String(),
	})
	req := httptest.NewRequest(http.MethodPost, "/admin/aliases", bytes.NewReader(payload))
	rec := httptest.NewRecorder()
	handler.Create(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 Created, got %d: %s", rec.Code, rec.Body.String())
	}
	if registry.reloadCount != 1 {
		t.Fatalf("expected 1 synchronous registry reload on Create, got %d", registry.reloadCount)
	}
	if registry.reloadContextErr != nil {
		t.Fatalf("expected non-canceled context during reload, got %v", registry.reloadContextErr)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

func TestAdminAliasesHandler_UpdateReplacesTagsAndReloadsSynchronously(t *testing.T) {
	sqlDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer sqlDB.Close()

	db := storage.NewDBWithSQLX(sqlx.NewDb(sqlDB, "sqlmock"))
	registry := &spyRegistry{}
	handler := NewAdminAliasesHandler(db, registry)

	aliasID := uuid.New()
	modelID := uuid.New()
	providerID := uuid.New()
	now := time.Now().UTC()

	mock.ExpectQuery("FROM model_aliases\\s+WHERE id = \\$1").
		WithArgs(aliasID).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "alias", "target_model_id", "provider_id", "custom_config", "enabled", "created_at", "updated_at",
		}).AddRow(aliasID, "fast-gpt", modelID, providerID, nil, true, now, now))
	mock.ExpectQuery("FROM model_alias_tags\\s+WHERE model_alias_id = \\$1").
		WithArgs(aliasID).
		WillReturnRows(sqlmock.NewRows([]string{"key", "value"}).
			AddRow("obsolete", "old").
			AddRow("env", "staging"))

	mock.ExpectQuery("UPDATE model_aliases").
		WithArgs(aliasID, "fast-gpt", modelID, providerID, sqlmock.AnyArg(), true).
		WillReturnRows(sqlmock.NewRows([]string{"updated_at"}).AddRow(now))

	// ReplaceTags clears all previous tags and inserts only the new ones.
	mock.ExpectBegin()
	mock.ExpectExec("DELETE FROM model_alias_tags WHERE model_alias_id = \\$1").
		WithArgs(aliasID).
		WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectExec("INSERT INTO model_alias_tags").
		WithArgs(aliasID, "env", "prod").
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()

	payload, _ := json.Marshal(UpdateAliasRequest{
		Tags: map[string]string{"env": "prod"},
	})
	req := httptest.NewRequest(http.MethodPut, "/admin/aliases/"+aliasID.String(), bytes.NewReader(payload))
	rec := httptest.NewRecorder()
	handler.Update(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", rec.Code, rec.Body.String())
	}
	if registry.reloadCount != 1 {
		t.Fatalf("expected 1 synchronous registry reload on Update, got %d", registry.reloadCount)
	}
	if registry.reloadContextErr != nil {
		t.Fatalf("expected non-canceled context during reload, got %v", registry.reloadContextErr)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

func TestAdminAliasesHandler_DeleteReloadsSynchronously(t *testing.T) {
	sqlDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer sqlDB.Close()

	db := storage.NewDBWithSQLX(sqlx.NewDb(sqlDB, "sqlmock"))
	registry := &spyRegistry{}
	handler := NewAdminAliasesHandler(db, registry)

	aliasID := uuid.New()
	modelID := uuid.New()
	providerID := uuid.New()
	now := time.Now().UTC()

	mock.ExpectQuery("FROM model_aliases\\s+WHERE id = \\$1").
		WithArgs(aliasID).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "alias", "target_model_id", "provider_id", "custom_config", "enabled", "created_at", "updated_at",
		}).AddRow(aliasID, "fast-gpt", modelID, providerID, nil, true, now, now))
	mock.ExpectQuery("FROM model_alias_tags\\s+WHERE model_alias_id = \\$1").
		WithArgs(aliasID).
		WillReturnRows(sqlmock.NewRows([]string{"key", "value"}))
	mock.ExpectExec("DELETE FROM model_aliases WHERE id = \\$1").
		WithArgs(aliasID).
		WillReturnResult(sqlmock.NewResult(0, 1))

	req := httptest.NewRequest(http.MethodDelete, "/admin/aliases/"+aliasID.String(), nil)
	rec := httptest.NewRecorder()
	handler.Delete(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 No Content, got %d: %s", rec.Code, rec.Body.String())
	}
	if registry.reloadCount != 1 {
		t.Fatalf("expected 1 synchronous registry reload on Delete, got %d", registry.reloadCount)
	}
	if registry.reloadContextErr != nil {
		t.Fatalf("expected non-canceled context during reload, got %v", registry.reloadContextErr)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}
