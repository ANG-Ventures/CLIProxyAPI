package middleware

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
)

// spillCountingLogger counts request-body temp spools created in error-only mode.
type spillCountingLogger struct {
	*logging.FileRequestLogger
	spills atomic.Int64
}

func (l *spillCountingLogger) NewFileBodySource(prefix string) (*logging.FileBodySource, error) {
	if prefix == "request-body" {
		l.spills.Add(1)
	}
	return l.FileRequestLogger.NewFileBodySource(prefix)
}

func newSpillCountingLogger(t *testing.T) (*spillCountingLogger, string) {
	t.Helper()
	logsDir := t.TempDir()
	return &spillCountingLogger{FileRequestLogger: logging.NewFileRequestLogger(false, logsDir, "", 1000)}, logsDir
}

func spillTestPayload(marker string, size int) []byte {
	prefix := []byte(`{"marker":"` + marker + `","padding":"`)
	suffix := []byte(`"}`)
	pad := size - len(prefix) - len(suffix)
	if pad < 0 {
		pad = 0
	}
	payload := append(prefix, bytes.Repeat([]byte(marker[:1]), pad)...)
	return append(payload, suffix...)
}

func requestBodySpoolsIn(t *testing.T, logsDir string) int {
	t.Helper()
	entries, err := os.ReadDir(logsDir)
	if err != nil {
		t.Fatalf("read logs dir: %v", err)
	}
	n := 0
	for _, entry := range entries {
		if strings.Contains(entry.Name(), "request-body") {
			n++
		}
	}
	return n
}

func errorLogContents(t *testing.T, logsDir string) [][]byte {
	t.Helper()
	entries, err := os.ReadDir(logsDir)
	if err != nil {
		t.Fatalf("read logs dir: %v", err)
	}
	var out [][]byte
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "error-") && strings.HasSuffix(entry.Name(), ".log") {
			content, errRead := os.ReadFile(filepath.Join(logsDir, entry.Name()))
			if errRead != nil {
				t.Fatalf("read error log: %v", errRead)
			}
			out = append(out, content)
		}
	}
	return out
}

func TestErrorOnlyLargeRequestBodyIsNotSpooledToDisk(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name          string
		status        int
		contentLength bool
	}{
		{"success known length", http.StatusOK, true},
		{"success unknown length", http.StatusOK, false},
		{"error known length", http.StatusBadRequest, true},
		{"error unknown length", http.StatusBadRequest, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger, logsDir := newSpillCountingLogger(t)
			payload := spillTestPayload("large-"+strings.ReplaceAll(tc.name, " ", "-"), 3<<20)
			spoolsDuringHandler := -1
			router := gin.New()
			router.Use(RequestLoggingMiddleware(logger))
			router.POST("/v1/chat/completions", func(c *gin.Context) {
				body, errRead := io.ReadAll(c.Request.Body)
				if errRead != nil || !bytes.Equal(body, payload) {
					c.Status(http.StatusInternalServerError)
					return
				}
				spoolsDuringHandler = requestBodySpoolsIn(t, logsDir)
				c.JSON(tc.status, gin.H{"status": tc.status})
			})
			request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(payload))
			if !tc.contentLength {
				request.ContentLength = -1
			}
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)

			if response.Code != tc.status {
				t.Fatalf("status = %d, want %d", response.Code, tc.status)
			}
			if got := logger.spills.Load(); got != 0 {
				t.Fatalf("request-body spools created = %d, want 0", got)
			}
			if spoolsDuringHandler != 0 {
				t.Fatalf("request-body spool dirs on disk during handler = %d, want 0", spoolsDuringHandler)
			}
			logs := errorLogContents(t, logsDir)
			if tc.status < http.StatusBadRequest {
				if len(logs) != 0 {
					t.Fatalf("error logs = %d, want 0", len(logs))
				}
				return
			}
			if len(logs) != 1 {
				t.Fatalf("error logs = %d, want 1", len(logs))
			}
			if !bytes.Contains(logs[0], payload) {
				t.Fatal("error log does not carry the full request body")
			}
			if bytes.Contains(logs[0], []byte("REQUEST BODY TRUNCATED")) || bytes.Contains(logs[0], []byte("CAPTURE INCOMPLETE")) {
				t.Fatal("error log marks a complete 3 MiB body as truncated or incomplete")
			}
		})
	}
}

func TestErrorOnlyConcurrentLargeRequestBodiesKeepExactDiagnostics(t *testing.T) {
	gin.SetMode(gin.TestMode)
	logger, logsDir := newSpillCountingLogger(t)
	router := gin.New()
	router.Use(RequestLoggingMiddleware(logger))
	router.POST("/v1/messages", func(c *gin.Context) {
		body, errRead := io.ReadAll(c.Request.Body)
		if errRead != nil {
			c.Status(http.StatusInternalServerError)
			return
		}
		if bytes.Contains(body[:64], []byte(`"marker":"e`)) {
			c.JSON(http.StatusBadGateway, gin.H{"error": "upstream failed"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})

	const workers = 24
	payloads := make([][]byte, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		kind := "s"
		if i%2 == 0 {
			kind = "e"
		}
		payloads[i] = spillTestPayload(fmt.Sprintf("%s%02d-concurrent", kind, i), (1<<20)+(i+1)*(24<<10))
		wg.Add(1)
		go func(payload []byte) {
			defer wg.Done()
			request := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(payload))
			request.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(httptest.NewRecorder(), request)
		}(payloads[i])
	}
	wg.Wait()

	if got := logger.spills.Load(); got != 0 {
		t.Fatalf("request-body spools created = %d, want 0", got)
	}
	logs := errorLogContents(t, logsDir)
	if len(logs) != workers/2 {
		t.Fatalf("error logs = %d, want %d", len(logs), workers/2)
	}
	for i := 0; i < workers; i += 2 {
		found := 0
		for _, content := range logs {
			if bytes.Contains(content, payloads[i]) {
				found++
			}
		}
		if found != 1 {
			t.Fatalf("payload %d found in %d error logs, want exactly 1", i, found)
		}
	}
}

func TestErrorOnlyStreamingErrorKeepsLargeRequestBodyWithoutSpool(t *testing.T) {
	gin.SetMode(gin.TestMode)
	logger, logsDir := newSpillCountingLogger(t)
	payload := spillTestPayload("streaming-large", 2<<20)
	router := gin.New()
	router.Use(RequestLoggingMiddleware(logger))
	router.POST("/v1/chat/completions", func(c *gin.Context) {
		if _, errRead := io.ReadAll(c.Request.Body); errRead != nil {
			c.Status(http.StatusInternalServerError)
			return
		}
		c.Header("Content-Type", "text/event-stream")
		executorCtx := context.WithValue(context.Background(), "gin", c)
		helps.RecordAPIRequest(executorCtx, &config.Config{}, helps.UpstreamRequestLog{
			URL:    "https://api.example.com/v1/messages",
			Method: http.MethodPost,
			Body:   []byte(`{"model":"m"}`),
		})
		c.Writer.WriteHeader(http.StatusOK)
		_, _ = c.Writer.Write([]byte("data: {\"delta\":\"x\"}\n\n"))
		c.Set("API_RESPONSE_ERROR", []*interfaces.ErrorMessage{{StatusCode: http.StatusBadRequest, Error: errors.New("mid-stream failure")}})
	})
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(payload))
	request.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(httptest.NewRecorder(), request)

	if got := logger.spills.Load(); got != 0 {
		t.Fatalf("request-body spools created = %d, want 0", got)
	}
	logs := errorLogContents(t, logsDir)
	if len(logs) != 1 {
		t.Fatalf("error logs = %d, want 1", len(logs))
	}
	if !bytes.Contains(logs[0], payload) {
		t.Fatal("streaming error log does not carry the full request body")
	}
}

type failingAfterReader struct {
	data []byte
	err  error
}

func (r *failingAfterReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, r.err
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

func TestErrorOnlyClientAbortMidBodyKeepsPartialBodyWithoutSpool(t *testing.T) {
	gin.SetMode(gin.TestMode)
	logger, logsDir := newSpillCountingLogger(t)
	full := spillTestPayload("aborted-large", 4<<20)
	sent := full[:2<<20]
	router := gin.New()
	router.Use(RequestLoggingMiddleware(logger))
	router.POST("/v1/chat/completions", func(c *gin.Context) {
		if _, errRead := io.ReadAll(c.Request.Body); errRead != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": errRead.Error()})
			return
		}
		c.Status(http.StatusOK)
	})
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", &failingAfterReader{data: sent, err: io.ErrUnexpectedEOF})
	request.ContentLength = int64(len(full))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)

	if response.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", response.Code)
	}
	if got := logger.spills.Load(); got != 0 {
		t.Fatalf("request-body spools created = %d, want 0", got)
	}
	logs := errorLogContents(t, logsDir)
	if len(logs) != 1 {
		t.Fatalf("error logs = %d, want 1", len(logs))
	}
	if !bytes.Contains(logs[0], sent) {
		t.Fatal("error log does not carry the bytes received before the abort")
	}
	want := fmt.Sprintf("[REQUEST BODY CAPTURE INCOMPLETE: consumed %d of %d bytes]", len(sent), len(full))
	if !bytes.Contains(logs[0], []byte(want)) {
		t.Fatalf("error log lacks %q", want)
	}
}
