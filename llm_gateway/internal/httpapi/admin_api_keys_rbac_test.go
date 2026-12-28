package httpapi

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"llm_gateway/internal/auth"
	"llm_gateway/internal/config"
	"llm_gateway/internal/metrics"
)

func signTestAdminJWT(t *testing.T, cfg *config.Config, roles []string) string {
	t.Helper()
	token, _, err := auth.GenerateJWTWithClaims(&auth.AdminClaims{
		AdminID:  uuid.New().String(),
		AuthType: auth.AdminAuthTypeUser,
		Roles:    roles,
		Email:    "user@example.test",
	}, cfg)
	if err != nil {
		t.Fatalf("sign jwt: %v", err)
	}
	return token
}

func TestAdminAPIKeyRegenerateRoute_RejectsGetAndEnforcesAdminRole(t *testing.T) {
	cfg := &config.Config{JWTSecret: []byte("0123456789abcdef0123456789abcdef")}
	mux := http.NewServeMux()
	registerRoutes(mux, &Dependencies{Metrics: metrics.NewNoopMetrics()}, cfg)

	viewerJWT := signTestAdminJWT(t, cfg, []string{auth.RoleViewer.String()})
	keyPath := "/admin/keys/" + uuid.New().String() + "/regenerate"

	// GET /admin/keys/{id}/regenerate must never reach GetByID/Regenerate.
	getReq := httptest.NewRequest(http.MethodGet, keyPath, nil)
	getReq.Header.Set("Authorization", "Bearer "+viewerJWT)
	getRec := httptest.NewRecorder()
	mux.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET %s status = %d, want %d (body: %s)", keyPath, getRec.Code, http.StatusMethodNotAllowed, getRec.Body.String())
	}
	if allow := getRec.Header().Get("Allow"); allow != http.MethodPost {
		t.Fatalf("Allow = %q, want %q", allow, http.MethodPost)
	}

	// POST /admin/keys/{id}/regenerate must require admin role.
	postReq := httptest.NewRequest(http.MethodPost, keyPath, nil)
	postReq.Header.Set("Authorization", "Bearer "+viewerJWT)
	postRec := httptest.NewRecorder()
	mux.ServeHTTP(postRec, postReq)
	if postRec.Code != http.StatusForbidden {
		t.Fatalf("POST %s as viewer status = %d, want %d", keyPath, postRec.Code, http.StatusForbidden)
	}

	// Direct GetByID call must also reject a /regenerate sub-path.
	handler := NewAdminAPIKeysHandler(nil)
	directRec := httptest.NewRecorder()
	handler.GetByID(directRec, httptest.NewRequest(http.MethodGet, keyPath, nil))
	if directRec.Code != http.StatusBadRequest {
		t.Fatalf("direct GetByID on %s status = %d, want %d", keyPath, directRec.Code, http.StatusBadRequest)
	}
}
