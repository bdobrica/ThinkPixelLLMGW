package logging

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	requestLogFilePerm     os.FileMode = 0640
	maxRequestLogReadBytes int64       = 10 << 20 // 10 MiB; matches gateway JSON body limit
)

type multiReadCloser struct {
	io.Reader
	io.Closer
}

// RequestLog defines the JSON structure for a log entry.
type RequestLog struct {
	Timestamp  time.Time           `json:"timestamp"`
	Method     string              `json:"method"`
	URL        string              `json:"url"`
	Headers    map[string][]string `json:"headers"`
	RemoteAddr string              `json:"remote_addr"`
	Body       string              `json:"body"`
}

// RequestLogger implements asynchronous, buffered logging with rotation and periodic flush.
type RequestLogger struct {
	fileTemplate  string        // template for log file name e.g. "/var/log/api-gateway/requests-%s.jsonl"
	maxSize       int64         // maximum size in bytes before rotation
	maxFiles      int           // maximum number of rotated files to keep
	flushInterval time.Duration // flush the buffer every flushInterval if not empty

	mu          sync.Mutex
	currentFile string // current active file name (populated from fileTemplate)
	file        *os.File
	writer      *bufio.Writer
	currentSize int64

	logCh   chan RequestLog
	doneCh  chan struct{}
	wg      sync.WaitGroup
	closed  bool
	privacy PrivacyPolicy
}

var sensitiveHeaderNames = map[string]struct{}{
	"authorization":       {},
	"x-api-key":           {},
	"x-auth-token":        {},
	"cookie":              {},
	"set-cookie":          {},
	"proxy-authorization": {},
}

func isSensitiveHeader(headerName string) bool {
	_, ok := sensitiveHeaderNames[strings.ToLower(headerName)]
	return ok
}

func sanitizeBodyForLogging(body []byte) string {
	if len(body) == 0 {
		return ""
	}

	sum := sha256.Sum256(body)
	return fmt.Sprintf("sha256:%s;bytes:%d", hex.EncodeToString(sum[:]), len(body))
}

// newFileName generates a new log filename by applying the current timestamp
// to the fileTemplate. The timestamp format used is "20060102150405".
func (logger *RequestLogger) newFileName() string {
	timestamp := time.Now().Format("20060102150405")
	return fmt.Sprintf(logger.fileTemplate, timestamp)
}

// openFile opens (or creates) the active log file using the file template and prepares the buffered writer.
// It also ensures that the directory for the log file exists.
func (logger *RequestLogger) openFile() error {
	logger.currentFile = logger.newFileName()
	// Ensure the directory exists
	dir := filepath.Dir(logger.currentFile)
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		if err := os.MkdirAll(dir, 0750); err != nil {
			return fmt.Errorf("failed to create directory %s: %w", dir, err)
		}
	}

	file, err := os.OpenFile(logger.currentFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, requestLogFilePerm)
	if err != nil {
		return err
	}
	if err := file.Chmod(requestLogFilePerm); err != nil {
		file.Close()
		return err
	}
	fi, err := file.Stat()
	if err != nil {
		file.Close()
		return err
	}
	logger.currentSize = fi.Size()
	logger.file = file
	logger.writer = bufio.NewWriter(file)
	return nil
}

// rotateIfNeeded checks if adding n bytes would exceed the max file size,
// and if so rotates the file by closing the current file and opening a new one.
func (logger *RequestLogger) rotateIfNeeded(n int) error {
	logger.mu.Lock()
	defer logger.mu.Unlock()

	// if we haven't reached the max size yet, nothing to do
	if logger.currentSize+int64(n) < logger.maxSize {
		return nil
	}

	// flush and close current file
	if err := logger.writer.Flush(); err != nil {
		return err
	}
	if err := logger.file.Close(); err != nil {
		return err
	}

	// Open a new file (which will have a new timestamp)
	if err := logger.openFile(); err != nil {
		return err
	}
	return nil
}

// cleanupOldFiles removes the oldest rotated files if more than maxFiles exist.
func (logger *RequestLogger) cleanupOldFiles() error {
	// Build the glob pattern by replacing "%s" with "*"
	pattern := fmt.Sprintf(logger.fileTemplate, "*")
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return err
	}

	// Sort files by modification time.
	sort.Slice(matches, func(i, j int) bool {
		fi, err1 := os.Stat(matches[i])
		fj, err2 := os.Stat(matches[j])
		if err1 != nil || err2 != nil {
			return false
		}
		return fi.ModTime().Before(fj.ModTime())
	})

	// Delete oldest files if there are more than maxFiles.
	excess := len(matches) - logger.maxFiles
	for i := 0; i < excess; i++ {
		_ = os.Remove(matches[i])
	}
	return nil
}

// run is the goroutine that listens for log entries and writes them to disk.
// It also uses a ticker to periodically flush the buffer.
func (logger *RequestLogger) run() {
	defer logger.wg.Done()
	ticker := time.NewTicker(logger.flushInterval)
	defer ticker.Stop()

	for {
		select {
		case entry := <-logger.logCh:
			logger.writeEntry(entry)
		case <-ticker.C:
			// Flush and perform maintenance periodically.
			logger.mu.Lock()
			_ = logger.writer.Flush()
			logger.mu.Unlock()
			_ = logger.cleanupOldFiles()
		case <-logger.doneCh:
			// Drain remaining log entries.
			for {
				select {
				case entry := <-logger.logCh:
					logger.writeEntry(entry)
				default:
					logger.mu.Lock()
					_ = logger.writer.Flush()
					_ = logger.file.Close()
					logger.mu.Unlock()
					return
				}
			}
		}
	}
}

// writeEntry serializes a RequestLog to JSON and writes it, rotating if needed.
func (logger *RequestLogger) writeEntry(entry RequestLog) {
	data, err := json.Marshal(entry)
	if err != nil {
		// If marshaling fails, skip the log entry.
		return
	}
	line := string(data) + "\n"
	n := len(line)
	// Check and perform rotation if needed.
	if err := logger.rotateIfNeeded(n); err != nil {
		// In a real system, you might want to log this error somewhere.
	}
	logger.mu.Lock()
	_, _ = logger.writer.WriteString(line)
	logger.currentSize += int64(n)
	logger.mu.Unlock()

}

// Middleware wraps an http.Handler so each request is recorded by the logger
// before delegating to next. A nil receiver is a no-op.
func (logger *RequestLogger) Middleware(next http.Handler) http.Handler {
	if logger == nil || next == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		logger.LogRequest(r)
		next.ServeHTTP(w, r)
	})
}

// LogRequest queues a request for logging. If the queue is full, the log entry is dropped.
func (logger *RequestLogger) LogRequest(r *http.Request) {
	if logger == nil || r == nil {
		return
	}
	if logger.privacy.SampleRate <= 0 || (logger.privacy.SampleRate < 1 && rand.Float64() >= logger.privacy.SampleRate) {
		return
	}
	headers := make(map[string][]string, len(r.Header))
	for k, v := range r.Header {
		if isSensitiveHeader(k) {
			continue
		}
		clean := make([]string, len(v))
		for i := range v {
			clean[i] = redactCredentialPatterns(v[i])
		}
		headers[k] = clean
	}

	// Read up to maxRequestLogReadBytes when body logging is enabled, preserving
	// the full request body stream for downstream handlers and body-limit checks.
	var bodyStr string
	if logger.privacy.BodyMode != "none" && r.Body != nil && r.Body != http.NoBody {
		origBody := r.Body
		bodyBytes, err := io.ReadAll(io.LimitReader(origBody, maxRequestLogReadBytes+1))
		if int64(len(bodyBytes)) > maxRequestLogReadBytes {
			r.Body = &multiReadCloser{
				Reader: io.MultiReader(bytes.NewReader(bodyBytes), origBody),
				Closer: origBody,
			}
			bodyStr = fmt.Sprintf("truncated:bytes_exceeded:%d", maxRequestLogReadBytes)
		} else {
			_ = origBody.Close()
			r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
			if err == nil {
				switch logger.privacy.BodyMode {
				case "hash":
					bodyStr = sanitizeBodyForLogging(bodyBytes)
				case "redacted":
					if len(bodyBytes) > logger.privacy.MaxBodyBytes {
						bodyStr = sanitizeBodyForLogging(bodyBytes)
					} else {
						var value any
						if json.Unmarshal(bodyBytes, &value) == nil {
							redacted, _ := json.Marshal(redactJSONValue(value, logger.privacy.SensitiveFields))
							bodyStr = string(redacted)
						} else {
							bodyStr = sanitizeBodyForLogging(bodyBytes)
						}
					}
				}
			}
		}
	}

	entry := RequestLog{
		Timestamp:  time.Now(),
		Method:     r.Method,
		URL:        sanitizeURL(r, logger.privacy),
		Headers:    headers,
		RemoteAddr: r.RemoteAddr,
		Body:       bodyStr,
	}
	select {
	case logger.logCh <- entry:
	default:
		// Queue full; dropping log entry.
	}
}

func sanitizeURL(r *http.Request, policy PrivacyPolicy) string {
	if r == nil || r.URL == nil {
		return ""
	}
	copy := *r.URL
	query := copy.Query()
	for key := range query {
		if _, sensitive := policy.SensitiveFields[strings.ToLower(key)]; sensitive {
			query.Set(key, "[REDACTED]")
		}
	}
	copy.RawQuery = query.Encode()
	return copy.String()
}

// Shutdown signals the logger to flush its buffer and close the file.
// Call Shutdown() from your application's graceful shutdown handler.
func (logger *RequestLogger) Shutdown() {
	logger.mu.Lock()
	if logger.closed {
		logger.mu.Unlock()
		return
	}
	logger.closed = true
	logger.mu.Unlock()

	close(logger.doneCh)
	logger.wg.Wait()
}

// NewLogger creates a new RequestLogger.
// bufferSize determines how many log entries can be queued before writes block.
// flushInterval defines how often the logger should flush its buffer.
func NewLogger(fileTemplate string, maxSize int64, maxFiles, bufferSize int, flushInterval time.Duration) (*RequestLogger, error) {
	return NewLoggerWithPrivacy(fileTemplate, maxSize, maxFiles, bufferSize, flushInterval, DefaultPrivacyPolicy())
}

func NewLoggerWithPrivacy(fileTemplate string, maxSize int64, maxFiles, bufferSize int, flushInterval time.Duration, privacy PrivacyPolicy) (*RequestLogger, error) {
	logger := &RequestLogger{
		fileTemplate:  fileTemplate,
		maxSize:       maxSize,
		maxFiles:      maxFiles,
		flushInterval: flushInterval,
		logCh:         make(chan RequestLog, bufferSize),
		doneCh:        make(chan struct{}),
		privacy:       privacy,
	}

	if err := logger.openFile(); err != nil {
		return nil, err
	}

	logger.wg.Add(1)
	go logger.run()

	return logger, nil
}
