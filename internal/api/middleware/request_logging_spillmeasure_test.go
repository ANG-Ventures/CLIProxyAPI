package middleware

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func procSelfWchar(t *testing.T) int64 {
	t.Helper()
	f, err := os.Open("/proc/self/io")
	if err != nil {
		t.Skipf("no /proc/self/io: %v", err)
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		if v, ok := strings.CutPrefix(scanner.Text(), "wchar: "); ok {
			n, _ := strconv.ParseInt(v, 10, 64)
			return n
		}
	}
	t.Fatal("wchar missing from /proc/self/io")
	return 0
}

// TestMeasureErrorOnlyRequestBodySpill measures write(2) bytes and heap per POST for a
// workload shaped like t_92711a6c's NAS window (49 bodies over 1 MiB, mean ~1.47 MB).
// Opt-in: CPA_SPILL_MEASURE=1 go test -run TestMeasureErrorOnlyRequestBodySpill -v
func TestMeasureErrorOnlyRequestBodySpill(t *testing.T) {
	if os.Getenv("CPA_SPILL_MEASURE") != "1" {
		t.Skip("set CPA_SPILL_MEASURE=1 to run the spill measurement")
	}
	gin.SetMode(gin.TestMode)
	for _, status := range []int{http.StatusOK, http.StatusBadGateway} {
		for _, concurrency := range []int{1, 8} {
			t.Run(fmt.Sprintf("status %d conc %d", status, concurrency), func(t *testing.T) {
				measureErrorOnlyRequestBodySpill(t, status, concurrency)
			})
		}
	}
}

func measureErrorOnlyRequestBodySpill(t *testing.T, status, concurrency int) {
	logger, logsDir := newSpillCountingLogger(t)
	router := gin.New()
	router.Use(RequestLoggingMiddleware(logger))
	router.POST("/v1/chat/completions", func(c *gin.Context) {
		_, _ = io.ReadAll(c.Request.Body)
		c.JSON(status, gin.H{"status": status})
	})
	const requests = 49
	payloads := make([][]byte, requests)
	var bodyBytes int64
	for i := range payloads {
		size := 1_150_000 + i*13_000 // 1.15 MB .. 1.77 MB, mean ~1.46 MB
		payloads[i] = spillTestPayload(fmt.Sprintf("m%02d", i), size)
		bodyBytes += int64(size)
	}

	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	var peakHeap atomic.Uint64
	stop := make(chan struct{})
	sampled := make(chan struct{})
	var stopOnce sync.Once
	stopSampler := func() {
		stopOnce.Do(func() {
			close(stop)
			<-sampled
		})
	}
	// Stop and join the sampler on every exit, including t.Fatal/t.Skip below.
	defer stopSampler()
	go func() {
		defer close(sampled)
		var ms runtime.MemStats
		for {
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
				runtime.ReadMemStats(&ms)
				if ms.HeapInuse > peakHeap.Load() {
					peakHeap.Store(ms.HeapInuse)
				}
			}
		}
	}()
	w0 := procSelfWchar(t)
	start := time.Now()
	var wg sync.WaitGroup
	next := atomic.Int64{}
	for w := 0; w < concurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := next.Add(1) - 1
				if i >= requests {
					return
				}
				request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(payloads[i]))
				request.Header.Set("Content-Type", "application/json")
				router.ServeHTTP(httptest.NewRecorder(), request)
			}
		}()
	}
	wg.Wait()
	elapsed := time.Since(start)
	w1 := procSelfWchar(t)
	stopSampler()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)

	var errorLogBytes int64
	entries, _ := os.ReadDir(logsDir)
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "error-") {
			if info, err := entry.Info(); err == nil {
				errorLogBytes += info.Size()
			}
		}
	}
	written := w1 - w0
	t.Logf("MEASURE status=%d conc=%d requests=%d body_mean_B=%d spools=%d write_B=%d write_B_per_req=%d error_log_B=%d non_errorlog_write_B_per_req=%d alloc_B_per_req=%d peak_heap_inuse_over_start_B=%d elapsed=%s",
		status, concurrency, requests, bodyBytes/requests, logger.spills.Load(), written, written/requests,
		errorLogBytes, (written-errorLogBytes)/requests, int64(after.TotalAlloc-before.TotalAlloc)/requests,
		int64(peakHeap.Load())-int64(before.HeapInuse), elapsed.Round(time.Millisecond))
}
