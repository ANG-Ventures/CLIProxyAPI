package logging

import (
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/httpwire"
)

// CPATraceIDHeader is the downstream response header used to correlate requests with selected credentials.
const CPATraceIDHeader = "X-CPA-TRACE-ID"

const ginCPATraceStateKey = "__cpa_trace_state__"

// CPAServedByHeader is the claude-pool relay's existing wire identity header. CPA emits the
// serving credential's opaque auth index (16 lowercase hex) here, or "none" when a non-2xx
// answer was not served by any attempt. Wire identity only: never read back for routing.
// Absent when headers committed before any attempt was confirmed (pre-first-token keep-alive).
const CPAServedByHeader = "x-pool-served-by"

// CPARouteIDHeader is the relay's existing attempt-correlation header: 32 lowercase hex (UUID,
// no dashes). It names the serving attempt, or on a non-2xx answer the LAST dispatched attempt.
// It exists only on the wire: no usage row carries it. Absent when no attempt reached an upstream
// transport boundary (no dispatch), so "none"+absent = no dispatch and
// "none"+route id = dispatched attempts all failed.
const CPARouteIDHeader = "x-pool-route-id"

// CPAServedByNone mirrors claude-pool POOL_IDENTITY_UNKNOWN.
const CPAServedByNone = "none"

var (
	cpaAuthIndexRE = regexp.MustCompile(`^[0-9a-f]{16}$`)
	cpaRouteIDRE   = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

// FormatCPATraceID builds a CPA trace ID from the selection time, auth index, and request ID.
func FormatCPATraceID(selectedAt time.Time, authIndex, requestID string) string {
	authIndex = strings.TrimSpace(authIndex)
	requestID = strings.TrimSpace(requestID)
	if selectedAt.IsZero() || authIndex == "" || requestID == "" {
		return ""
	}
	return selectedAt.Format("20060102150405") + "-" + authIndex + "-" + requestID
}

// cpaTraceState is stored in the Gin context, which plugins can reach through the request context.
// It has no exported method; the attempt receipt is a separate object behind an unexported field.
type cpaTraceState struct {
	mu      sync.RWMutex
	traceID string
	attempt *cpaAttemptState
}

// cpaAttemptState is the attempt receipt behind the identity headers.
type cpaAttemptState struct {
	mu           sync.RWMutex
	armed        bool
	served       bool
	servedBy     string
	servedID     string
	dispatchedID string
}

// Arm marks the request as executed through the conductor, so a non-2xx answer reports
// served-by none. The conductor arms it on entry (executor.AcceptAttemptReceipt); a path that
// never reaches the conductor (direct executor plugins) stays unarmed and emits nothing.
func (s *cpaAttemptState) Arm() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.armed = true
	s.mu.Unlock()
}

// Dispatched records the most recent attempt that reached an upstream transport boundary.
func (s *cpaAttemptState) Dispatched(attemptID string) {
	if s == nil || !cpaRouteIDRE.MatchString(attemptID) {
		return
	}
	s.mu.Lock()
	s.dispatchedID = attemptID
	s.mu.Unlock()
}

// Served records the confirmed serving attempt. An index outside the 16-hex grammar is never
// emitted (it becomes "none"); an attempt id outside the 32-hex grammar is dropped.
func (s *cpaAttemptState) Served(authIndex, attemptID string) {
	if s == nil {
		return
	}
	if !cpaAuthIndexRE.MatchString(authIndex) {
		authIndex = CPAServedByNone
	}
	if !cpaRouteIDRE.MatchString(attemptID) {
		attemptID = ""
	}
	s.mu.Lock()
	s.served = true
	s.servedBy = authIndex
	s.servedID = attemptID
	s.mu.Unlock()
}

func (s *cpaAttemptState) receipt() (armed, served bool, servedBy, servedID, dispatchedID string) {
	if s == nil {
		return
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.armed, s.served, s.servedBy, s.servedID, s.dispatchedID
}

func (s *cpaTraceState) attemptState() *cpaAttemptState {
	if s == nil {
		return nil
	}
	return s.attempt
}

func (s *cpaTraceState) set(traceID string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.traceID = strings.TrimSpace(traceID)
	s.mu.Unlock()
}

func (s *cpaTraceState) get() string {
	if s == nil {
		return ""
	}
	s.mu.RLock()
	traceID := s.traceID
	s.mu.RUnlock()
	return traceID
}

func ginCPATraceState(c *gin.Context) *cpaTraceState {
	if c == nil {
		return nil
	}
	if value, exists := c.Get(ginCPATraceStateKey); exists {
		if state, ok := value.(*cpaTraceState); ok && state != nil {
			return state
		}
	}
	state := &cpaTraceState{attempt: &cpaAttemptState{}}
	c.Set(ginCPATraceStateKey, state)
	return state
}

// GinCPATraceIDCallback returns a callback that is safe to invoke after the Gin context is released.
func GinCPATraceIDCallback(c *gin.Context) func(string) {
	state := ginCPATraceState(c)
	if state == nil {
		return nil
	}
	requestID := GetGinRequestID(c)
	if requestID == "" && c.Request != nil {
		requestID = GetRequestID(c.Request.Context())
	}
	requestID = strings.TrimSpace(requestID)
	if requestID == "" {
		return nil
	}
	return func(authIndex string) {
		if traceID := FormatCPATraceID(time.Now(), authIndex, requestID); traceID != "" {
			state.set(traceID)
		}
	}
}

// CPAAttemptReceipt receives attempt facts from the conductor (executor.AttemptReceipt).
type CPAAttemptReceipt interface {
	Arm()
	Dispatched(attemptID string)
	Served(authIndex, attemptID string)
}

// GinCPAAttemptReceipt returns the receipt the conductor reports attempts to. Creating it does
// not arm the identity headers; the conductor arms them when the request enters it. Safe after
// the Gin context is released.
func GinCPAAttemptReceipt(c *gin.Context) CPAAttemptReceipt {
	state := ginCPATraceState(c)
	if state == nil {
		return nil
	}
	return state.attempt
}

// SetGinCPATraceID stores the trace ID until the downstream response headers are committed.
func SetGinCPATraceID(c *gin.Context, authIndex string) {
	if callback := GinCPATraceIDCallback(c); callback != nil {
		callback(authIndex)
	}
}

// GetGinCPATraceID returns the trace ID stored for the current request.
func GetGinCPATraceID(c *gin.Context) string {
	if c == nil {
		return ""
	}
	value, exists := c.Get(ginCPATraceStateKey)
	if !exists {
		return ""
	}
	state, _ := value.(*cpaTraceState)
	return state.get()
}

// CPATraceIDMiddleware injects a stored trace ID immediately before response headers are committed.
func CPATraceIDMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		state := ginCPATraceState(c)
		c.Writer = &cpaTraceResponseWriter{ResponseWriter: c.Writer, state: state}
		c.Next()
	}
}

type cpaTraceResponseWriter struct {
	gin.ResponseWriter
	state *cpaTraceState
}

func (w *cpaTraceResponseWriter) Unwrap() http.ResponseWriter {
	if w == nil {
		return nil
	}
	return w.ResponseWriter
}

func (w *cpaTraceResponseWriter) WriteHeader(statusCode int) {
	w.applyTraceHeaderStatus(statusCode)
	w.ResponseWriter.WriteHeader(statusCode)
}

func (w *cpaTraceResponseWriter) WriteHeaderNow() {
	w.applyTraceHeaderStatus(w.ResponseWriter.Status())
	w.ResponseWriter.WriteHeaderNow()
}

func (w *cpaTraceResponseWriter) Write(data []byte) (int, error) {
	w.applyTraceHeader()
	return w.ResponseWriter.Write(data)
}

func (w *cpaTraceResponseWriter) WriteString(data string) (int, error) {
	w.applyTraceHeader()
	return w.ResponseWriter.WriteString(data)
}

func (w *cpaTraceResponseWriter) Flush() {
	_ = w.FlushError()
}

// FlushError preserves trace headers while forwarding transport errors.
func (w *cpaTraceResponseWriter) FlushError() error {
	w.applyTraceHeader()
	return httpwire.FlushResponse(w.ResponseWriter)
}

func (w *cpaTraceResponseWriter) applyTraceHeader() {
	if w == nil || w.ResponseWriter == nil {
		return
	}
	w.applyTraceHeaderStatus(w.ResponseWriter.Status())
}

func (w *cpaTraceResponseWriter) applyTraceHeaderStatus(status int) {
	if w == nil || w.ResponseWriter == nil || w.ResponseWriter.Written() {
		return
	}
	header := w.ResponseWriter.Header()
	if traceID := w.state.get(); traceID != "" {
		header.Set(CPATraceIDHeader, traceID)
	}
	// Never trust a caller- or upstream-supplied copy of the identity headers.
	header.Del(CPAServedByHeader)
	header.Del(CPARouteIDHeader)
	armed, served, servedBy, servedID, dispatchedID := w.state.attemptState().receipt()
	failed := status < 200 || status >= 300
	switch {
	case served && !failed:
		header.Set(CPAServedByHeader, servedBy)
		if servedID != "" {
			header.Set(CPARouteIDHeader, servedID)
		}
	case (armed || served) && failed:
		// A non-2xx answer was served by no attempt, even when the conductor confirmed one
		// before the handler failed (e.g. a stream that closed before any deliverable frame).
		header.Set(CPAServedByHeader, CPAServedByNone)
		if dispatchedID == "" {
			dispatchedID = servedID
		}
		if dispatchedID != "" {
			header.Set(CPARouteIDHeader, dispatchedID)
		}
	}
}
