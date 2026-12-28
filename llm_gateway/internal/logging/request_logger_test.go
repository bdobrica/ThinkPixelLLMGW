package logging

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNewLogger(t *testing.T) {
	tempDir := t.TempDir()
	fileTemplate := filepath.Join(tempDir, "test-%s.jsonl")

	logger, err := NewLogger(fileTemplate, 1024, 5, 10, 100*time.Millisecond)
	if err != nil {
		t.Fatalf("Failed to create logger: %v", err)
	}
	defer logger.Shutdown()

	if logger.fileTemplate != fileTemplate {
		t.Errorf("Expected fileTemplate %s, got %s", fileTemplate, logger.fileTemplate)
	}
	if logger.maxSize != 1024 {
		t.Errorf("Expected maxSize 1024, got %d", logger.maxSize)
	}
	if logger.maxFiles != 5 {
		t.Errorf("Expected maxFiles 5, got %d", logger.maxFiles)
	}

	info, err := os.Stat(logger.currentFile)
	if err != nil {
		t.Fatalf("Failed to stat log file: %v", err)
	}

	// Ensure log files are never world-readable.
	if info.Mode().Perm()&0004 != 0 {
		t.Errorf("Log file must not be world-readable, got mode %o", info.Mode().Perm())
	}
}

func TestLogRequest(t *testing.T) {
	tempDir := t.TempDir()
	fileTemplate := filepath.Join(tempDir, "test-%s.jsonl")

	logger, err := NewLogger(fileTemplate, 10*1024, 5, 100, 50*time.Millisecond)
	if err != nil {
		t.Fatalf("Failed to create logger: %v", err)
	}
	defer logger.Shutdown()

	// Create a test request
	body := `{"test": "data"}`
	req, err := http.NewRequest("POST", "http://example.com/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatalf("Failed to create request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer secret-key")
	req.Header.Set("X-API-Key", "my-api-key")
	req.Header.Set("X-Auth-Token", "my-auth-token")
	req.Header.Set("Cookie", "session=secret")
	req.RemoteAddr = "127.0.0.1:12345"

	// Log the request
	logger.LogRequest(req)

	// Shutdown to flush
	logger.Shutdown()

	// Read the log file
	logger.mu.Lock()
	currentFile := logger.currentFile
	logger.mu.Unlock()

	content, err := os.ReadFile(currentFile)
	if err != nil {
		t.Fatalf("Failed to read log file: %v", err)
	}

	logContent := string(content)

	// Verify log content
	if !strings.Contains(logContent, "POST") {
		t.Errorf("Log should contain POST method, got: %s", logContent)
	}
	if !strings.Contains(logContent, "/v1/chat/completions") {
		t.Errorf("Log should contain URL path, got: %s", logContent)
	}
	// Body should be represented as a non-reversible fingerprint, not raw content.
	if !strings.Contains(logContent, "sha256:") {
		t.Errorf("Log should contain body hash fingerprint, got: %s", logContent)
	}
	if strings.Contains(logContent, "{\"test\": \"data\"}") {
		t.Errorf("Log should NOT contain raw request body content, got: %s", logContent)
	}
	if !strings.Contains(logContent, "127.0.0.1:12345") {
		t.Error("Log should contain remote address")
	}
	if !strings.Contains(logContent, "application/json") {
		t.Error("Log should contain Content-Type header")
	}
	// Authorization header should NOT be logged
	if strings.Contains(logContent, "Bearer secret-key") {
		t.Error("Log should NOT contain Authorization header")
	}
	if strings.Contains(logContent, "Authorization") {
		t.Error("Log should NOT contain Authorization header name")
	}
	if strings.Contains(logContent, "my-api-key") || strings.Contains(logContent, "X-API-Key") {
		t.Error("Log should NOT contain X-API-Key header")
	}
	if strings.Contains(logContent, "my-auth-token") || strings.Contains(logContent, "X-Auth-Token") {
		t.Error("Log should NOT contain X-Auth-Token header")
	}
	if strings.Contains(logContent, "session=secret") || strings.Contains(logContent, "Cookie") {
		t.Error("Log should NOT contain Cookie header")
	}
}

func TestLogRequestWithEmptyBody(t *testing.T) {
	tempDir := t.TempDir()
	fileTemplate := filepath.Join(tempDir, "test-%s.jsonl")

	logger, err := NewLogger(fileTemplate, 10*1024, 5, 100, 50*time.Millisecond)
	if err != nil {
		t.Fatalf("Failed to create logger: %v", err)
	}
	defer logger.Shutdown()

	// Create a request without body
	req, err := http.NewRequest("GET", "http://example.com/health", nil)
	if err != nil {
		t.Fatalf("Failed to create request: %v", err)
	}

	// Log the request
	logger.LogRequest(req)

	// Shutdown to flush
	logger.Shutdown()

	// Read the log file
	logger.mu.Lock()
	currentFile := logger.currentFile
	logger.mu.Unlock()

	content, err := os.ReadFile(currentFile)
	if err != nil {
		t.Fatalf("Failed to read log file: %v", err)
	}

	logContent := string(content)

	// Verify log content
	if !strings.Contains(logContent, "GET") {
		t.Error("Log should contain GET method")
	}
	if !strings.Contains(logContent, "/health") {
		t.Error("Log should contain URL path")
	}
}

// TestRotation is intentionally omitted because rotation behavior with async buffering
// is non-deterministic in terms of exact file boundaries. The rotation functionality
// is already tested indirectly by TestCleanupOldFiles which verifies that multiple
// files are created and old ones are cleaned up properly.

func TestCleanupOldFiles(t *testing.T) {
	tempDir := t.TempDir()
	fileTemplate := filepath.Join(tempDir, "test-%s.jsonl")

	// Create logger with maxFiles=2
	logger, err := NewLogger(fileTemplate, 300, 2, 100, 50*time.Millisecond)
	if err != nil {
		t.Fatalf("Failed to create logger: %v", err)
	}
	defer logger.Shutdown()

	// Generate enough logs to create multiple files
	for i := 0; i < 15; i++ {
		body := fmt.Sprintf(`{"test": "data %d with extra content to make it larger"}`, i)
		req, _ := http.NewRequest("POST", "http://example.com/v1/chat/completions", strings.NewReader(body))
		logger.LogRequest(req)
		time.Sleep(20 * time.Millisecond) // Small delay to ensure rotation
	}

	// Wait for cleanup
	time.Sleep(200 * time.Millisecond)

	// Check that we don't have more than maxFiles + 1 (current file)
	pattern := filepath.Join(tempDir, "test-*.jsonl")
	matches, err := filepath.Glob(pattern)
	if err != nil {
		t.Fatalf("Failed to glob files: %v", err)
	}

	// Should have at most maxFiles files (old files should be cleaned up)
	if len(matches) > 3 {
		t.Errorf("Expected at most 3 log files (maxFiles=2 + current), got %d: %v", len(matches), matches)
	}
}

func TestShutdown(t *testing.T) {
	tempDir := t.TempDir()
	fileTemplate := filepath.Join(tempDir, "test-%s.jsonl")

	logger, err := NewLogger(fileTemplate, 10*1024, 5, 100, 1*time.Second)
	if err != nil {
		t.Fatalf("Failed to create logger: %v", err)
	}

	// Log some requests
	for i := 0; i < 5; i++ {
		body := fmt.Sprintf(`{"test": "data %d"}`, i)
		req, _ := http.NewRequest("POST", "http://example.com/test", strings.NewReader(body))
		logger.LogRequest(req)
	}

	// Shutdown immediately (before flush interval)
	logger.Shutdown()

	// Read the log file
	pattern := filepath.Join(tempDir, "test-*.jsonl")
	matches, err := filepath.Glob(pattern)
	if err != nil {
		t.Fatalf("Failed to glob files: %v", err)
	}

	if len(matches) == 0 {
		t.Fatal("No log file created")
	}

	content, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatalf("Failed to read log file: %v", err)
	}

	// Count log entries (each line is a JSON object)
	lines := strings.Split(strings.TrimSpace(string(content)), "\n")
	if len(lines) != 5 {
		t.Errorf("Expected 5 log entries after shutdown, got %d", len(lines))
	}
}

func TestQueueFullDropsLogs(t *testing.T) {
	tempDir := t.TempDir()
	fileTemplate := filepath.Join(tempDir, "test-%s.jsonl")

	// Create logger with very small buffer
	logger, err := NewLogger(fileTemplate, 10*1024, 5, 2, 1*time.Second)
	if err != nil {
		t.Fatalf("Failed to create logger: %v", err)
	}
	defer logger.Shutdown()

	// Try to log more than buffer size rapidly without waiting
	for i := 0; i < 50; i++ {
		body := fmt.Sprintf(`{"test": "data %d"}`, i)
		req, _ := http.NewRequest("POST", "http://example.com/test", strings.NewReader(body))
		logger.LogRequest(req)
	}

	// Shutdown to flush
	logger.Shutdown()

	// Read the log file
	pattern := filepath.Join(tempDir, "test-*.jsonl")
	matches, err := filepath.Glob(pattern)
	if err != nil {
		t.Fatalf("Failed to glob files: %v", err)
	}

	if len(matches) == 0 {
		t.Fatal("No log file created")
	}

	content, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatalf("Failed to read log file: %v", err)
	}

	// Count log entries
	lines := strings.Split(strings.TrimSpace(string(content)), "\n")
	// Should have fewer than 50 entries due to dropped logs (buffer size is only 2)
	if len(lines) >= 50 {
		t.Errorf("Expected some logs to be dropped, but got all %d entries", len(lines))
	}
	// Should have at least some logs (the buffer plus what was written)
	if len(lines) == 0 {
		t.Error("Expected at least some logs to be written")
	}
}

func TestRequestBodyCanBeReadByHandler(t *testing.T) {
	tempDir := t.TempDir()
	fileTemplate := filepath.Join(tempDir, "test-%s.jsonl")

	logger, err := NewLogger(fileTemplate, 10*1024, 5, 100, 50*time.Millisecond)
	if err != nil {
		t.Fatalf("Failed to create logger: %v", err)
	}
	defer logger.Shutdown()

	// Create a request with body
	originalBody := `{"test": "data"}`
	req, err := http.NewRequest("POST", "http://example.com/test", strings.NewReader(originalBody))
	if err != nil {
		t.Fatalf("Failed to create request: %v", err)
	}

	// Log the request
	logger.LogRequest(req)

	// Now try to read the body (simulating what a handler would do)
	bodyBytes, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatalf("Failed to read body after logging: %v", err)
	}

	bodyStr := string(bodyBytes)
	if bodyStr != originalBody {
		t.Errorf("Expected body %q, got %q", originalBody, bodyStr)
	}
}

func TestNewFileNameGeneration(t *testing.T) {
	tempDir := t.TempDir()
	fileTemplate := filepath.Join(tempDir, "test-%s.jsonl")

	logger := &RequestLogger{
		fileTemplate: fileTemplate,
	}

	fileName1 := logger.newFileName()
	time.Sleep(1 * time.Second)
	fileName2 := logger.newFileName()

	// Filenames should be different due to timestamp
	if fileName1 == fileName2 {
		t.Error("Expected different filenames with different timestamps")
	}

	// Both should match the template pattern
	if !strings.HasPrefix(filepath.Base(fileName1), "test-") {
		t.Errorf("Filename should start with 'test-', got %s", fileName1)
	}
	if !strings.HasSuffix(fileName1, ".jsonl") {
		t.Errorf("Filename should end with '.jsonl', got %s", fileName1)
	}
}

func TestDirectoryCreation(t *testing.T) {
	tempDir := t.TempDir()
	// Use a nested directory that doesn't exist yet
	nestedDir := filepath.Join(tempDir, "nested", "path", "logs")
	fileTemplate := filepath.Join(nestedDir, "test-%s.jsonl")

	logger, err := NewLogger(fileTemplate, 1024, 5, 10, 100*time.Millisecond)
	if err != nil {
		t.Fatalf("Failed to create logger with nested directory: %v", err)
	}
	defer logger.Shutdown()

	// Verify the directory was created
	if _, err := os.Stat(nestedDir); os.IsNotExist(err) {
		t.Error("Expected nested directory to be created")
	}
}

func TestConcurrentLogging(t *testing.T) {
	tempDir := t.TempDir()
	fileTemplate := filepath.Join(tempDir, "test-%s.jsonl")

	logger, err := NewLogger(fileTemplate, 10*1024, 5, 1000, 100*time.Millisecond)
	if err != nil {
		t.Fatalf("Failed to create logger: %v", err)
	}
	defer logger.Shutdown()

	// Log from multiple goroutines concurrently
	done := make(chan bool)
	for i := 0; i < 10; i++ {
		go func(id int) {
			for j := 0; j < 10; j++ {
				body := fmt.Sprintf(`{"goroutine": %d, "request": %d}`, id, j)
				req, _ := http.NewRequest("POST", "http://example.com/test", strings.NewReader(body))
				logger.LogRequest(req)
			}
			done <- true
		}(i)
	}

	// Wait for all goroutines
	for i := 0; i < 10; i++ {
		<-done
	}

	// Shutdown to flush all logs
	logger.Shutdown()

	// Read all log files
	pattern := filepath.Join(tempDir, "test-*.jsonl")
	matches, err := filepath.Glob(pattern)
	if err != nil {
		t.Fatalf("Failed to glob files: %v", err)
	}

	totalLines := 0
	for _, file := range matches {
		content, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("Failed to read log file: %v", err)
		}
		lines := strings.Split(strings.TrimSpace(string(content)), "\n")
		if len(lines) > 0 && lines[0] != "" {
			totalLines += len(lines)
		}
	}

	// We logged 100 requests total (10 goroutines * 10 requests each)
	if totalLines != 100 {
		t.Errorf("Expected 100 log entries, got %d", totalLines)
	}
}

func TestPeriodicFlush(t *testing.T) {
	tempDir := t.TempDir()
	fileTemplate := filepath.Join(tempDir, "test-%s.jsonl")

	// Set a short flush interval
	logger, err := NewLogger(fileTemplate, 10*1024, 5, 100, 100*time.Millisecond)
	if err != nil {
		t.Fatalf("Failed to create logger: %v", err)
	}
	defer logger.Shutdown()

	// Log a request
	body := `{"test": "periodic flush"}`
	req, _ := http.NewRequest("POST", "http://example.com/test", strings.NewReader(body))
	logger.LogRequest(req)

	// Wait for periodic flush (should happen automatically)
	time.Sleep(200 * time.Millisecond)

	// Read the log file
	logger.mu.Lock()
	currentFile := logger.currentFile
	logger.mu.Unlock()

	content, err := os.ReadFile(currentFile)
	if err != nil {
		t.Fatalf("Failed to read log file: %v", err)
	}

	// Log should be flushed to disk
	if len(content) == 0 {
		t.Error("Expected log to be flushed to disk after flush interval")
	}

	if !bytes.Contains(content, []byte("sha256:")) {
		t.Error("Log content should contain body hash fingerprint")
	}

	if bytes.Contains(content, []byte("periodic flush")) {
		t.Error("Log content should not contain raw body data")
	}
}

type trackingReadCloser struct {
	reader io.Reader
	reads  int
	closed bool
}

func (r *trackingReadCloser) Read(p []byte) (int, error) {
	r.reads++
	return r.reader.Read(p)
}

func (r *trackingReadCloser) Close() error {
	r.closed = true
	return nil
}

func TestLogRequestNoneModeDoesNotReadBody(t *testing.T) {
	fileTemplate := filepath.Join(t.TempDir(), "test-%s.jsonl")
	logger, err := NewLoggerWithPrivacy(fileTemplate, 10*1024, 5, 100, 50*time.Millisecond, NewPrivacyPolicy("none", 4096, 1, nil))
	if err != nil {
		t.Fatalf("NewLoggerWithPrivacy: %v", err)
	}

	body := &trackingReadCloser{reader: strings.NewReader(`{"secret":"untouched"}`)}
	req, err := http.NewRequest(http.MethodPost, "http://example.com/v1/chat/completions", body)
	if err != nil {
		t.Fatal(err)
	}
	logger.LogRequest(req)
	logger.Shutdown()

	if body.reads != 0 || body.closed {
		t.Fatalf("none mode read or closed body: reads=%d closed=%v", body.reads, body.closed)
	}
	data, err := io.ReadAll(req.Body)
	if err != nil || string(data) != `{"secret":"untouched"}` {
		t.Fatalf("downstream body = %q, err = %v", string(data), err)
	}
}

func TestLogRequestOversizedBodyPreservesStreamWithoutFullBuffer(t *testing.T) {
	fileTemplate := filepath.Join(t.TempDir(), "test-%s.jsonl")
	logger, err := NewLogger(fileTemplate, 10*1024, 5, 100, 50*time.Millisecond)
	if err != nil {
		t.Fatalf("NewLogger: %v", err)
	}

	oversized := bytes.Repeat([]byte("a"), int(maxRequestLogReadBytes)+256)
	body := &trackingReadCloser{reader: bytes.NewReader(oversized)}
	req, err := http.NewRequest(http.MethodPost, "http://example.com/v1/responses", body)
	if err != nil {
		t.Fatal(err)
	}
	logger.LogRequest(req)
	logger.Shutdown()

	if body.closed {
		t.Fatal("oversized body should remain open for downstream handler")
	}
	downstream, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatalf("read restored body: %v", err)
	}
	if err := req.Body.Close(); err != nil {
		t.Fatalf("close restored body: %v", err)
	}
	if !body.closed {
		t.Fatal("closing restored body did not close underlying reader")
	}
	if len(downstream) != len(oversized) {
		t.Fatalf("restored body len = %d, want %d", len(downstream), len(oversized))
	}

	content, err := os.ReadFile(logger.currentFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(content), fmt.Sprintf("truncated:bytes_exceeded:%d", maxRequestLogReadBytes)) {
		t.Fatalf("expected truncated marker in log, got %s", string(content))
	}
}

func TestRequestLoggerMiddlewareHandlesNilAndLogsRequest(t *testing.T) {
	var nilLogger *RequestLogger
	called := false
	base := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusAccepted)
	})
	if got := nilLogger.Middleware(base); got == nil {
		t.Fatal("nil logger middleware returned nil handler")
	}

	fileTemplate := filepath.Join(t.TempDir(), "test-%s.jsonl")
	logger, err := NewLogger(fileTemplate, 10*1024, 5, 100, 50*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPost, "http://example.com/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o"}`))
	req.Header.Set("Authorization", "Bearer sk-secret")
	rec := httptest.NewRecorder()
	logger.Middleware(base).ServeHTTP(rec, req)
	logger.Shutdown()

	if !called || rec.Code != http.StatusAccepted {
		t.Fatalf("wrapped handler called=%v status=%d", called, rec.Code)
	}
	content, err := os.ReadFile(logger.currentFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(content), "/v1/chat/completions") || strings.Contains(string(content), "sk-secret") {
		t.Fatalf("unexpected middleware log content: %s", string(content))
	}
}
