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
	"github.com/lib/pq"

	"llm_gateway/internal/storage"
)

func TestAdminAPIKeysHandler_ListReturnsExactTotalCount(t *testing.T) {
	sqlDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer sqlDB.Close()

	db := storage.NewDBWithSQLX(sqlx.NewDb(sqlDB, "sqlmock"))
	handler := NewAdminAPIKeysHandler(db)

	keyID := uuid.New()
	now := time.Now().UTC()

	mock.ExpectQuery("SELECT COUNT\\(\\*\\) FROM api_keys").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(47))

	mock.ExpectQuery("FROM api_keys\\s+ORDER BY created_at DESC\\s+LIMIT \\$1 OFFSET \\$2").
		WithArgs(1, 0).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "name", "key_hash", "allowed_models", "rate_limit_per_minute",
			"monthly_budget_nano_usd", "enabled", "expires_at", "created_at", "updated_at",
		}).AddRow(keyID, "Primary Key", "hash1", pq.StringArray{"gpt-4o"}, 60, nil, true, nil, now, now))

	mock.ExpectQuery("FROM api_key_tags\\s+WHERE api_key_id = \\$1").
		WithArgs(keyID).
		WillReturnRows(sqlmock.NewRows([]string{"key", "value"}))

	req := httptest.NewRequest(http.MethodGet, "/admin/keys?page=1&page_size=1", nil)
	rec := httptest.NewRecorder()
	handler.List(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp struct {
		Items      []APIKeyResponse `json:"items"`
		TotalCount int              `json:"total_count"`
		Page       int              `json:"page"`
		PageSize   int              `json:"page_size"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if resp.TotalCount != 47 {
		t.Fatalf("total_count = %d, want 47", resp.TotalCount)
	}
	if len(resp.Items) != 1 {
		t.Fatalf("items length = %d, want 1", len(resp.Items))
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

func TestAdminAPIKeysHandler_UpdateReplacesAndDeletesRemovedTags(t *testing.T) {
	sqlDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer sqlDB.Close()

	db := storage.NewDBWithSQLX(sqlx.NewDb(sqlDB, "sqlmock"))
	handler := NewAdminAPIKeysHandler(db)

	keyID := uuid.New()
	now := time.Now().UTC()

	mock.ExpectQuery("FROM api_keys\\s+WHERE id = \\$1").
		WithArgs(keyID).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "name", "key_hash", "allowed_models", "rate_limit_per_minute",
			"monthly_budget_nano_usd", "enabled", "expires_at", "created_at", "updated_at",
		}).AddRow(keyID, "Key 1", "hash1", pq.StringArray{"gpt-4o"}, 60, nil, true, nil, now, now))
	mock.ExpectQuery("FROM api_key_tags\\s+WHERE api_key_id = \\$1").
		WithArgs(keyID).
		WillReturnRows(sqlmock.NewRows([]string{"key", "value"}).
			AddRow("legacy", "remove-me").
			AddRow("team", "old"))

	mock.ExpectQuery("SELECT key_hash FROM api_keys WHERE id = \\$1").
		WithArgs(keyID).
		WillReturnRows(sqlmock.NewRows([]string{"key_hash"}).AddRow("hash1"))
	mock.ExpectQuery("UPDATE api_keys").
		WithArgs(keyID, "Key 1", "hash1", pq.StringArray{"gpt-4o"}, 60, nil, true, nil).
		WillReturnRows(sqlmock.NewRows([]string{"updated_at"}).AddRow(now))

	mock.ExpectBegin()
	mock.ExpectExec("DELETE FROM api_key_tags WHERE api_key_id = \\$1").
		WithArgs(keyID).
		WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectExec("INSERT INTO api_key_tags").
		WithArgs(keyID, "team", "platform").
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
	mock.ExpectQuery("SELECT key_hash FROM api_keys WHERE id = \\$1").
		WithArgs(keyID).
		WillReturnRows(sqlmock.NewRows([]string{"key_hash"}).AddRow("hash1"))

	payload, _ := json.Marshal(UpdateAPIKeyRequest{
		Tags: map[string]string{"team": "platform"},
	})
	req := httptest.NewRequest(http.MethodPut, "/admin/keys/"+keyID.String(), bytes.NewReader(payload))
	rec := httptest.NewRecorder()
	handler.Update(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp APIKeyResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if len(resp.Tags) != 1 || resp.Tags["team"] != "platform" {
		t.Fatalf("unexpected tags in response: %#v", resp.Tags)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}
