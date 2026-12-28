package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"llm_gateway/internal/auth"
	"llm_gateway/internal/config"
	"llm_gateway/internal/logging"
	"llm_gateway/internal/metrics"
)

type denyAllAPIKeys struct{}

func (denyAllAPIKeys) Lookup(context.Context, string) (*auth.APIKeyRecord, error) {
	return nil, errors.New("invalid api key")
}

func TestRegisterRoutesLogsAPIAndAdminRequestsButSkipsProbes(t *testing.T) {
	dir := t.TempDir()
	template := filepath.Join(dir, "requests-%s.jsonl")
	reqLogger, err := logging.NewLogger(template, 10*1024, 5, 100, 50*time.Millisecond)
	if err != nil {
		t.Fatalf("NewLogger: %v", err)
	}

	mux := http.NewServeMux()
	deps := &Dependencies{
		APIKeys:       denyAllAPIKeys{},
		Metrics:       metrics.NewPrometheusMetrics(),
		RequestLogger: reqLogger,
	}
	cfg := &config.Config{
		JWTSecret:        []byte("01234567890123456789012345678901"),
		MetricsAuthToken: "01234567890123456789012345678901",
		HTTPServer:       config.HTTPServerConfig{ReadinessTimeout: time.Second},
		Responses:        config.ResponsesConfig{Enabled: true},
	}
	registerRoutes(mux, deps, cfg)

	// Probe/scrape endpoints must not clutter the request audit log.
	mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/health", nil))
	mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/metrics", nil))

	// API and admin routes must be logged with sensitive headers stripped.
	chatReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o"}`))
	chatReq.Header.Set("Authorization", "Bearer sk-test-secret")
	mux.ServeHTTP(httptest.NewRecorder(), chatReq)

	respReq := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-4o","input":"hi"}`))
	respReq.Header.Set("Authorization", "Bearer sk-test-secret")
	mux.ServeHTTP(httptest.NewRecorder(), respReq)

	adminReq := httptest.NewRequest(http.MethodGet, "/admin/me", nil)
	mux.ServeHTTP(httptest.NewRecorder(), adminReq)

	reqLogger.Shutdown()

	matches, err := filepath.Glob(filepath.Join(dir, "requests-*.jsonl"))
	if err != nil || len(matches) == 0 {
		t.Fatalf("expected request log file, matches=%v err=%v", matches, err)
	}
	contentBytes, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	content := string(contentBytes)
	for _, want := range []string{"/v1/chat/completions", "/v1/responses", "/admin/me", "sha256:"} {
		if !strings.Contains(content, want) {
			t.Errorf("request log missing %q:\n%s", want, content)
		}
	}
	for _, forbidden := range []string{"/health", "/metrics", "sk-test-secret", `"input":"hi"`} {
		if strings.Contains(content, forbidden) {
			t.Errorf("request log unexpectedly contained %q:\n%s", forbidden, content)
		}
	}
}
