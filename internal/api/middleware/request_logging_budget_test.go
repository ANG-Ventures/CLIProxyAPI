package middleware

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
)

func withErrorOnlyCaptureBudget(t *testing.T, limit int64) *captureByteBudget {
	t.Helper()
	previous := errorOnlyCaptureMemoryBudget
	budget := &captureByteBudget{limit: limit}
	errorOnlyCaptureMemoryBudget = budget
	t.Cleanup(func() { errorOnlyCaptureMemoryBudget = previous })
	return budget
}

// captureThrough feeds body through a deferred capture in readSize chunks and returns
// what an error log would receive (Bytes plus status marker).
func captureThrough(t *testing.T, logger logging.RequestLogger, body io.Reader, contentLength int64, readSize int) ([]byte, string, *deferredRequestBodyCapture) {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "/v1/messages", body)
	request.ContentLength = contentLength
	request.Header.Set("Content-Type", "application/json")
	info := &RequestInfo{Headers: map[string][]string{}}
	capture := attachDeferredRequestBodyCapture(request, logger, info, false, false)
	if capture == nil {
		t.Fatal("capture not attached")
	}
	buf := make([]byte, readSize)
	for {
		_, errRead := request.Body.Read(buf)
		if errRead != nil {
			break
		}
	}
	captured, marker, errBytes := capture.Bytes()
	if errBytes != nil {
		t.Fatalf("capture bytes: %v", errBytes)
	}
	return captured, marker, capture
}

// The memory path and the disk-spill path must hand the error log identical bytes and
// markers for complete, truncated (>32 MiB) and incomplete bodies.
func TestErrorOnlyMemoryCaptureMatchesDiskSpillCapture(t *testing.T) {
	cases := []struct {
		name          string
		size          int
		sent          int
		contentLength func(size int) int64
	}{
		{"exactly 1 MiB", 1 << 20, 1 << 20, func(s int) int64 { return int64(s) }},
		{"1 MiB plus 1", (1 << 20) + 1, (1 << 20) + 1, func(s int) int64 { return int64(s) }},
		{"3 MiB unknown length", 3 << 20, 3 << 20, func(int) int64 { return -1 }},
		{"33 MiB truncated", 33 << 20, 33 << 20, func(s int) int64 { return int64(s) }},
		{"aborted at 2 MiB of 4", 4 << 20, 2 << 20, func(s int) int64 { return int64(s) }},
	}
	for _, tc := range cases {
		for _, readSize := range []int{512, 32 << 10, 1 << 20} {
			t.Run(fmt.Sprintf("%s read %d", tc.name, readSize), func(t *testing.T) {
				payload := bytes.Repeat([]byte("0123456789abcdef"), tc.size/16+1)[:tc.size]
				reader := func() io.Reader {
					return &failingAfterReader{data: payload[:tc.sent], err: io.EOF}
				}
				if tc.sent < tc.size {
					reader = func() io.Reader {
						return &failingAfterReader{data: payload[:tc.sent], err: io.ErrUnexpectedEOF}
					}
				}

				spillLogger, _ := newSpillCountingLogger(t)
				withErrorOnlyCaptureBudget(t, 0)
				diskBody, diskMarker, diskCapture := captureThrough(t, spillLogger, reader(), tc.contentLength(tc.size), readSize)
				diskCapture.Cleanup()
				if tc.size > 1<<20 && spillLogger.spills.Load() != 1 {
					t.Fatalf("zero budget spools = %d, want 1", spillLogger.spills.Load())
				}

				memLogger, _ := newSpillCountingLogger(t)
				budget := withErrorOnlyCaptureBudget(t, 64<<20)
				memBody, memMarker, memCapture := captureThrough(t, memLogger, reader(), tc.contentLength(tc.size), readSize)
				if memLogger.spills.Load() != 0 {
					t.Fatalf("memory path spools = %d, want 0", memLogger.spills.Load())
				}
				if used := budget.used.Load(); used > budget.limit {
					t.Fatalf("budget used %d exceeds limit %d", used, budget.limit)
				}
				memCapture.Cleanup()
				if used := budget.used.Load(); used != 0 {
					t.Fatalf("budget used after cleanup = %d, want 0", used)
				}

				if !bytes.Equal(diskBody, memBody) {
					t.Fatalf("captured bodies differ: disk %d bytes, memory %d bytes", len(diskBody), len(memBody))
				}
				if diskMarker != memMarker {
					t.Fatalf("markers differ: disk %q, memory %q", diskMarker, memMarker)
				}
				if want := min(tc.sent, int(maxDeferredErrorRequestBodyBytes)); len(memBody) != want {
					t.Fatalf("captured %d bytes, want %d", len(memBody), want)
				}
			})
		}
	}
}

func TestErrorOnlyCaptureSpillsWhenMemoryBudgetIsExhausted(t *testing.T) {
	gin.SetMode(gin.TestMode)
	budget := withErrorOnlyCaptureBudget(t, 512<<10)
	logger, logsDir := newSpillCountingLogger(t)
	payload := spillTestPayload("budget-exhausted", 3<<20)
	router := gin.New()
	router.Use(RequestLoggingMiddleware(logger))
	router.POST("/v1/messages", func(c *gin.Context) {
		_, _ = io.ReadAll(c.Request.Body)
		c.JSON(http.StatusBadGateway, gin.H{"error": "upstream failed"})
	})
	request := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(payload))
	request.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(httptest.NewRecorder(), request)

	if got := logger.spills.Load(); got != 1 {
		t.Fatalf("request-body spools = %d, want 1 once the budget is exhausted", got)
	}
	if got := budget.used.Load(); got != 0 {
		t.Fatalf("budget used after request = %d, want 0", got)
	}
	if got := requestBodySpoolsIn(t, logsDir); got != 0 {
		t.Fatalf("request-body spool dirs left on disk = %d, want 0", got)
	}
	logs := errorLogContents(t, logsDir)
	if len(logs) != 1 || !bytes.Contains(logs[0], payload) {
		t.Fatal("error log does not carry the full spilled request body")
	}
}

// Sixteen 2 MiB captures held open at once against a 4 MiB budget: the shared limit
// holds, the rest spill as before, and every error log keeps its exact body.
func TestErrorOnlyCaptureBudgetHoldsUnderConcurrency(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const limit = 4 << 20
	budget := withErrorOnlyCaptureBudget(t, limit)
	logger, logsDir := newSpillCountingLogger(t)
	var peakMu sync.Mutex
	peak := int64(0)
	release := make(chan struct{})
	var reading sync.WaitGroup
	router := gin.New()
	router.Use(RequestLoggingMiddleware(logger))
	router.POST("/v1/messages", func(c *gin.Context) {
		_, _ = io.ReadAll(c.Request.Body)
		peakMu.Lock()
		if used := budget.used.Load(); used > peak {
			peak = used
		}
		peakMu.Unlock()
		reading.Done()
		<-release // hold every capture open at once
		c.JSON(http.StatusBadGateway, gin.H{"error": "upstream failed"})
	})

	const workers = 16
	payloads := make([][]byte, workers)
	var done sync.WaitGroup
	reading.Add(workers)
	for i := 0; i < workers; i++ {
		payloads[i] = spillTestPayload(fmt.Sprintf("c%02d-budget", i), 2<<20)
		done.Add(1)
		go func(payload []byte) {
			defer done.Done()
			request := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(payload))
			request.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(httptest.NewRecorder(), request)
		}(payloads[i])
	}
	reading.Wait()
	close(release)
	done.Wait()

	if peak > limit {
		t.Fatalf("peak budget use %d exceeds limit %d", peak, limit)
	}
	if got := budget.used.Load(); got != 0 {
		t.Fatalf("budget used after all requests = %d, want 0", got)
	}
	spills := logger.spills.Load()
	// Each 2 MiB body needs 4 x 256 KiB segments past its first MiB, so at most 4 fit in
	// memory; a capture that loses the race part-way spills and releases what it held.
	if spills < workers-4 || spills > workers {
		t.Fatalf("spools = %d, want between %d and %d", spills, workers-4, workers)
	}
	logs := errorLogContents(t, logsDir)
	if len(logs) != workers {
		t.Fatalf("error logs = %d, want %d", len(logs), workers)
	}
	for i, payload := range payloads {
		found := 0
		for _, content := range logs {
			if bytes.Contains(content, payload) {
				found++
			}
		}
		if found != 1 {
			t.Fatalf("payload %d in %d error logs, want 1", i, found)
		}
	}
	if got := requestBodySpoolsIn(t, logsDir); got != 0 {
		t.Fatalf("request-body spool dirs left on disk = %d, want 0", got)
	}
}

func TestErrorOnlyCaptureReleasesBudgetWhenHandlerPanics(t *testing.T) {
	gin.SetMode(gin.TestMode)
	budget := withErrorOnlyCaptureBudget(t, 64<<20)
	logger, _ := newSpillCountingLogger(t)
	router := gin.New()
	router.Use(gin.CustomRecovery(func(c *gin.Context, _ any) { c.AbortWithStatus(http.StatusInternalServerError) }))
	router.Use(RequestLoggingMiddleware(logger))
	router.POST("/v1/messages", func(c *gin.Context) {
		_, _ = io.ReadAll(c.Request.Body)
		if budget.used.Load() == 0 {
			panic("expected an in-memory reservation while the request is open")
		}
		panic("boom")
	})
	request := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(spillTestPayload("panic", 2<<20)))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", response.Code)
	}
	if got := budget.used.Load(); got != 0 {
		t.Fatalf("budget used after panic = %d, want 0", got)
	}
	if got := logger.spills.Load(); got != 0 {
		t.Fatalf("spools = %d, want 0", got)
	}
}
