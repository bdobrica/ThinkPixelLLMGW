package storage

import (
	"context"
	"database/sql"
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

func TestModelRepository_GetByAlias_CoalescesNullVersion(t *testing.T) {
	sqlDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer sqlDB.Close()

	db := NewDBWithSQLX(sqlx.NewDb(sqlDB, "sqlmock"))
	repo := NewModelRepository(db)

	modelID := uuid.New()
	now := time.Now().UTC()

	// First lookup by model_name returns no rows, triggering getByAlias.
	mock.ExpectQuery("FROM models\\s+WHERE model_name = \\$1").
		WithArgs("fast-alias").
		WillReturnError(sql.ErrNoRows)

	mock.ExpectQuery("COALESCE\\(m\\.version, ''\\) AS version").
		WithArgs("fast-alias").
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "model_name", "provider_id", "source", "version", "currency", "created_at", "updated_at",
		}).AddRow(modelID, "gpt-4o-mini", "openai", "openai", "", "USD", now, now))

	mock.ExpectQuery("FROM pricing_components\\s+WHERE model_id = \\$1").
		WithArgs(modelID).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "model_id", "code", "direction", "modality", "unit", "tier", "scope", "price", "price_nano_usd", "metadata_schema_version", "metadata",
		}))

	model, err := repo.GetByName(context.Background(), "fast-alias")
	if err != nil {
		t.Fatalf("GetByName(alias) returned error: %v", err)
	}
	if model.ModelName != "gpt-4o-mini" || model.Version != "" {
		t.Fatalf("unexpected model: %+v", model)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

func TestModelRepository_GetByProviderIDs(t *testing.T) {
	sqlDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer sqlDB.Close()

	db := NewDBWithSQLX(sqlx.NewDb(sqlDB, "sqlmock"))
	repo := NewModelRepository(db)

	providerUUID := uuid.New().String()
	m1 := uuid.New()
	m2 := uuid.New()
	now := time.Now().UTC()

	mock.ExpectQuery("WHERE provider_id IN \\(\\?, \\?\\)").
		WithArgs(providerUUID, "openai").
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "model_name", "provider_id", "source", "version", "currency", "created_at", "updated_at",
		}).
			AddRow(m1, "custom-gpt", providerUUID, "openai", "v1", "USD", now, now).
			AddRow(m2, "gpt-4o", "openai", "openai", "2024-11", "USD", now, now))

	mock.ExpectQuery("FROM pricing_components\\s+WHERE model_id IN \\(\\?, \\?\\)").
		WithArgs(m1, m2).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "model_id", "code", "direction", "modality", "unit", "tier", "scope", "price", "price_nano_usd", "metadata_schema_version", "metadata",
		}))

	modelsList, err := repo.GetByProviderIDs(context.Background(), []string{providerUUID, "openai"})
	if err != nil {
		t.Fatalf("GetByProviderIDs returned error: %v", err)
	}
	if len(modelsList) != 2 {
		t.Fatalf("expected 2 models, got %d", len(modelsList))
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}
