package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"llm_gateway/internal/storage"
)

func TestAdminModelsHandler_CreateReturnsPricingComponentsAndTimestamps(t *testing.T) {
	sqlDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer sqlDB.Close()

	db := storage.NewDBWithSQLX(sqlx.NewDb(sqlDB, "sqlmock"))
	registry := &spyRegistry{}
	handler := NewAdminModelsHandler(db, registry)

	providerID := uuid.New()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)

	mock.ExpectQuery("FROM providers\\s+WHERE id = \\$1").
		WithArgs(providerID).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "name", "display_name", "provider_type", "encrypted_credentials", "config", "enabled", "created_at", "updated_at",
		}).AddRow(providerID, "openai-main", "OpenAI Main", "openai", nil, nil, true, now, now))

	mock.ExpectBegin()
	mock.ExpectQuery("INSERT INTO models").
		WillReturnRows(sqlmock.NewRows([]string{"created_at", "updated_at"}).AddRow(now, now))
	mock.ExpectExec("INSERT INTO pricing_components").
		WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), "input_tokens", "input", "text", "1k_tokens", "", "", 0.0025, nil, nil).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()

	payload, _ := json.Marshal(CreateModelRequest{
		ModelName:  "gpt-4o-custom",
		ProviderID: providerID.String(),
		Source:     "openai",
		Currency:   "USD",
		PricingComponents: []PricingComponentCreate{
			{
				Code:      "input_tokens",
				Direction: "input",
				Modality:  "text",
				Unit:      "1k_tokens",
				Price:     0.0025,
			},
		},
	})
	req := httptest.NewRequest(http.MethodPost, "/admin/models", bytes.NewReader(payload))
	rec := httptest.NewRecorder()
	handler.Create(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 Created, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp ModelResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if len(resp.PricingComponents) != 1 || resp.PricingComponents[0].Code != "input_tokens" || resp.PricingComponents[0].Price != 0.0025 {
		t.Fatalf("expected created pricing components in response, got %#v", resp.PricingComponents)
	}
	if resp.CreatedAt != now.Format(time.RFC3339) || resp.UpdatedAt != now.Format(time.RFC3339) {
		t.Fatalf("expected persisted timestamps, got created=%q updated=%q", resp.CreatedAt, resp.UpdatedAt)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

func TestAdminModelsHandler_UpdateReturnsUpdatedPricingComponents(t *testing.T) {
	sqlDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer sqlDB.Close()

	db := storage.NewDBWithSQLX(sqlx.NewDb(sqlDB, "sqlmock"))
	registry := &spyRegistry{}
	handler := NewAdminModelsHandler(db, registry)

	modelID := uuid.New()
	providerID := uuid.New()
	createdAt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	updatedAt := time.Date(2026, 12, 28, 12, 30, 0, 0, time.UTC)

	mock.ExpectQuery("FROM models\\s+WHERE id = \\$1").
		WithArgs(modelID).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "model_name", "provider_id", "source", "version", "currency", "created_at", "updated_at",
		}).AddRow(modelID, "gpt-4o-custom", providerID.String(), "openai", "v1", "USD", createdAt, createdAt))
	mock.ExpectQuery("FROM pricing_components\\s+WHERE model_id = \\$1").
		WithArgs(modelID).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "model_id", "code", "direction", "modality", "unit", "tier", "scope", "price", "price_nano_usd", "metadata_schema_version", "metadata",
		}).AddRow(uuid.New().String(), modelID.String(), "old_code", "input", "text", "1k_tokens", nil, nil, 0.01, int64(10000000), nil, nil))

	mock.ExpectBegin()
	mock.ExpectQuery("UPDATE models SET").
		WillReturnRows(sqlmock.NewRows([]string{"updated_at"}).AddRow(updatedAt))
	mock.ExpectExec("DELETE FROM pricing_components WHERE model_id = \\$1").
		WithArgs(modelID).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO pricing_components").
		WithArgs(sqlmock.AnyArg(), modelID, "new_output", "output", "text", "1k_tokens", "", "", 0.02, nil, nil).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()

	mock.ExpectQuery("FROM providers\\s+WHERE id = \\$1").
		WithArgs(providerID).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "name", "display_name", "provider_type", "encrypted_credentials", "config", "enabled", "created_at", "updated_at",
		}).AddRow(providerID, "openai-main", "OpenAI Main", "openai", nil, nil, true, createdAt, createdAt))

	newComponents := []PricingComponentCreate{
		{
			Code:      "new_output",
			Direction: "output",
			Modality:  "text",
			Unit:      "1k_tokens",
			Price:     0.02,
		},
	}
	payload, _ := json.Marshal(UpdateModelRequest{
		PricingComponents: &newComponents,
	})
	req := httptest.NewRequest(http.MethodPut, "/admin/models/"+modelID.String(), bytes.NewReader(payload))
	rec := httptest.NewRecorder()
	handler.Update(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp ModelResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if len(resp.PricingComponents) != 1 || resp.PricingComponents[0].Code != "new_output" || resp.PricingComponents[0].Price != 0.02 {
		t.Fatalf("expected updated pricing components in response, got %#v", resp.PricingComponents)
	}
	if resp.ProviderName != "openai-main" {
		t.Fatalf("provider_name = %q, want openai-main", resp.ProviderName)
	}
	if resp.UpdatedAt != updatedAt.Format(time.RFC3339) {
		t.Fatalf("updated_at = %q, want %q", resp.UpdatedAt, updatedAt.Format(time.RFC3339))
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}
