package test

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/redisqueue"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// Inert fixtures only: a loopback httptest upstream, fake api keys, synthetic auth IDs.

var (
	servedByRE = regexp.MustCompile(`^[0-9a-f]{16}$`)
	routeIDRE  = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

const (
	saModel     = "gpt-5.4"
	saCreated   = `{"type":"response.created","response":{"id":"r1"}}`
	saCompleted = `{"type":"response.completed","response":{"id":"r1","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`
)

type saUsageCapture struct {
	prefix  string
	mu      sync.Mutex
	records []coreusage.Record
}

func (p *saUsageCapture) HandleUsage(_ context.Context, record coreusage.Record) {
	if strings.HasPrefix(record.AuthID, p.prefix) {
		p.mu.Lock()
		p.records = append(p.records, record)
		p.mu.Unlock()
	}
}

func (p *saUsageCapture) snapshot() []coreusage.Record {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]coreusage.Record(nil), p.records...)
}

type saRig struct {
	t       *testing.T
	manager *cliproxyauth.Manager
	capture *saUsageCapture
	indexes map[string]string // auth index -> seat label
	hitsMu  sync.Mutex
	hits    map[string]int
}

// newSARig registers two seats against a loopback upstream. behaviour[key] picks the reply.
func newSARig(t *testing.T, prefix string, behaviour map[string]int) *saRig {
	t.Helper()
	rig := &saRig{t: t, hits: map[string]int{}, indexes: map[string]string{}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		rig.hitsMu.Lock()
		rig.hits[key]++
		rig.hitsMu.Unlock()
		// Upstream tries to substitute the wire identity; it must never reach the caller.
		w.Header().Set("x-pool-served-by", "ffffffffffffffff")
		w.Header().Set("x-pool-route-id", strings.Repeat("e", 32))
		if status := behaviour[key]; status != 0 && status != http.StatusOK {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":{"type":"rate_limit_exceeded","message":"slow down"}}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: %s\n\ndata: %s\n\n", saCreated, saCompleted)
	}))
	t.Cleanup(server.Close)

	rig.capture = &saUsageCapture{prefix: prefix}
	coreusage.RegisterPlugin(rig.capture)

	rig.manager = cliproxyauth.NewManager(nil, &cliproxyauth.RoundRobinSelector{}, nil)
	rig.manager.SetRetryConfig(3, 10*time.Millisecond, 0)
	rig.manager.RegisterExecutor(runtimeexecutor.NewCodexExecutor(&config.Config{}))
	for i, key := range []string{"seat-a", "seat-b"} {
		id := prefix + key
		registry.GetGlobalRegistry().RegisterClient(id, "codex", []*registry.ModelInfo{{ID: saModel}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
		if _, err := rig.manager.Register(context.Background(), &cliproxyauth.Auth{
			ID: id, Provider: "codex", Status: cliproxyauth.StatusActive,
			Attributes: map[string]string{"priority": fmt.Sprint(9 - i), "base_url": server.URL, "api_key": key},
		}); err != nil {
			t.Fatal(err)
		}
		auth, _ := rig.manager.GetByID(id)
		rig.indexes[auth.EnsureIndex()] = key
	}
	return rig
}

func (rig *saRig) index(seat string) string {
	for idx, s := range rig.indexes {
		if s == seat {
			return idx
		}
	}
	return ""
}

// engine wires the real CPA trace middleware and a handler shaped like the SDK handlers:
// arm the receipt, execute through the conductor, pass upstream headers through.
func (rig *saRig) engine(stream, earlyCommit bool, model string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	e := gin.New()
	e.Use(internallogging.CPATraceIDMiddleware())
	e.POST("/v1/responses", func(c *gin.Context) {
		internallogging.SetGinRequestID(c, "req0001")
		meta := map[string]any{
			cliproxyexecutor.SelectedAuthIndexCallbackMetadataKey: internallogging.GinCPATraceIDCallback(c),
			cliproxyexecutor.AttemptReceiptMetadataKey:            cliproxyexecutor.AttemptReceipt(internallogging.GinCPAAttemptReceipt(c)),
		}
		req := cliproxyexecutor.Request{Model: model, Payload: []byte(fmt.Sprintf(`{"model":%q,"input":"hello"}`, model))}
		opts := cliproxyexecutor.Options{Stream: stream, SourceFormat: sdktranslator.FromString("openai-response"), Metadata: meta}
		ctx := context.WithValue(c.Request.Context(), "gin", c)
		if stream {
			if earlyCommit {
				c.Header("Content-Type", "text/event-stream")
				c.Writer.WriteHeader(http.StatusOK)
				_, _ = c.Writer.Write([]byte(": keepalive\n\n"))
				c.Writer.Flush()
			}
			result, err := rig.manager.ExecuteStream(ctx, []string{"codex"}, req, opts)
			if err != nil {
				writeSAError(c, err)
				return
			}
			for k, vs := range result.Headers {
				for _, v := range vs {
					c.Writer.Header().Add(k, v)
				}
			}
			c.Header("Content-Type", "text/event-stream")
			for chunk := range result.Chunks {
				if chunk.Err != nil {
					return
				}
				_, _ = c.Writer.Write(chunk.Payload)
				c.Writer.Flush()
			}
			return
		}
		resp, err := rig.manager.Execute(ctx, []string{"codex"}, req, opts)
		if err != nil {
			writeSAError(c, err)
			return
		}
		for k, vs := range resp.Headers {
			for _, v := range vs {
				c.Writer.Header().Add(k, v)
			}
		}
		c.Data(http.StatusOK, "application/json", resp.Payload)
	})
	return e
}

func writeSAError(c *gin.Context, err error) {
	status := http.StatusBadGateway
	var se interface{ StatusCode() int }
	if errors.As(err, &se) && se.StatusCode() > 0 {
		status = se.StatusCode()
	}
	c.JSON(status, gin.H{"error": err.Error()})
}

type saOutcome struct {
	Status   int
	Headers  http.Header
	Body     string
	Records  []coreusage.Record
	Ingested []map[string]any
}

func (rig *saRig) take(ch <-chan []byte, out *saOutcome, payload []byte) {
	var row map[string]any
	if json.Unmarshal(payload, &row) == nil {
		if _, ok := rig.indexes[fmt.Sprint(row["auth_index"])]; ok {
			out.Ingested = append(out.Ingested, row)
		}
	}
}

func (rig *saRig) do(t *testing.T, stream, earlyCommit bool, model string, wantRecords int) saOutcome {
	t.Helper()
	ch, cancel := redisqueue.SubscribeUsage()
	defer cancel()
	srv := httptest.NewServer(rig.engine(stream, earlyCommit, model))
	defer srv.Close()
	httpReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/responses", strings.NewReader("{}"))
	httpReq.Header.Set("Origin", "https://example.invalid")
	// Caller tries to substitute the wire identity.
	httpReq.Header.Set("x-pool-served-by", "aaaaaaaaaaaaaaaa")
	httpReq.Header.Set("x-pool-route-id", strings.Repeat("d", 32))
	resp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	out := saOutcome{Status: resp.StatusCode, Headers: resp.Header, Body: string(body)}

	deadline := time.After(5 * time.Second)
	for len(rig.capture.snapshot()) < wantRecords || len(out.Ingested) < wantRecords {
		select {
		case payload := <-ch:
			rig.take(ch, &out, payload)
		case <-time.After(50 * time.Millisecond):
		case <-deadline:
			t.Fatalf("usage: got %d records / %d ingested, want %d", len(rig.capture.snapshot()), len(out.Ingested), wantRecords)
		}
	}
	// Grace window to catch any unexpected extra rows.
	time.Sleep(200 * time.Millisecond)
	for drained := false; !drained; {
		select {
		case payload := <-ch:
			rig.take(ch, &out, payload)
		default:
			drained = true
		}
	}
	out.Records = rig.capture.snapshot()
	if len(out.Records) != wantRecords || len(out.Ingested) != wantRecords {
		t.Fatalf("usage: got %d records / %d ingested, want exactly %d: %+v", len(out.Records), len(out.Ingested), wantRecords, out.Ingested)
	}
	return out
}

func enableIngest(t *testing.T) {
	prevQ, prevU := redisqueue.Enabled(), redisqueue.UsageStatisticsEnabled()
	redisqueue.SetEnabled(true)
	redisqueue.SetUsageStatisticsEnabled(true)
	t.Cleanup(func() { redisqueue.SetEnabled(prevQ); redisqueue.SetUsageStatisticsEnabled(prevU) })
}

// ---- receipts ----

type saReceipt struct {
	Scenario       string           `json:"scenario"`
	Stream         bool             `json:"stream"`
	Status         int              `json:"status"`
	ServedBy       *string          `json:"x_pool_served_by"`
	RouteID        *string          `json:"x_pool_route_id"`
	TraceID        string           `json:"x_cpa_trace_id"`
	ServedSeat     string           `json:"served_seat_label,omitempty"`
	ExposeHeaders  string           `json:"access_control_expose_headers"`
	ForbiddenSeen  []string         `json:"forbidden_headers_seen"`
	UpstreamHits   map[string]int   `json:"upstream_hits"`
	UsageRecords   []map[string]any `json:"usage_records"`
	IngestedRows   []map[string]any `json:"ingested_redisqueue_rows"`
	Interpretation string           `json:"interpretation"`
}

var (
	saReceiptsMu sync.Mutex
	saReceipts   []saReceipt
)

func hdrPtr(h http.Header, name string) *string {
	if vs := h.Values(name); len(vs) > 0 {
		v := strings.Join(vs, ",")
		return &v
	}
	return nil
}

func (rig *saRig) receipt(name string, stream bool, out saOutcome, interp string) {
	r := saReceipt{
		Scenario: name, Stream: stream, Status: out.Status,
		ServedBy: hdrPtr(out.Headers, "x-pool-served-by"), RouteID: hdrPtr(out.Headers, "x-pool-route-id"),
		TraceID: out.Headers.Get("X-CPA-TRACE-ID"), ExposeHeaders: out.Headers.Get("Access-Control-Expose-Headers"),
		ForbiddenSeen: []string{}, Interpretation: interp, UpstreamHits: map[string]int{},
		UsageRecords: []map[string]any{}, IngestedRows: []map[string]any{},
	}
	if r.ServedBy != nil {
		r.ServedSeat = rig.indexes[*r.ServedBy]
	}
	for _, f := range []string{"X-CPA-Served-By", "X-CPA-Attempt-Id"} {
		if out.Headers.Get(f) != "" {
			r.ForbiddenSeen = append(r.ForbiddenSeen, f)
		}
	}
	rig.hitsMu.Lock()
	for k, v := range rig.hits {
		r.UpstreamHits[k] = v
	}
	rig.hitsMu.Unlock()
	recs := append([]coreusage.Record(nil), out.Records...)
	sort.SliceStable(recs, func(i, j int) bool { return recs[i].RequestedAt.Before(recs[j].RequestedAt) })
	for _, rec := range recs {
		r.UsageRecords = append(r.UsageRecords, map[string]any{
			"request_id": rec.RequestID, "attempt_id": rec.AttemptID, "auth_index": rec.AuthIndex,
			"seat_label": rig.indexes[rec.AuthIndex], "failed": rec.Failed, "status_code": rec.Fail.StatusCode,
			"stream": rec.Stream, "trace_id": rec.TraceID,
		})
	}
	for _, row := range out.Ingested {
		r.IngestedRows = append(r.IngestedRows, map[string]any{
			"request_id": row["request_id"], "execution_id": row["execution_id"], "attempt_id": row["attempt_id"],
			"auth_index": row["auth_index"], "failed": row["failed"],
		})
	}
	saReceiptsMu.Lock()
	saReceipts = append(saReceipts, r)
	writeSAReceiptsLocked()
	saReceiptsMu.Unlock()
}

// -cpa-receipts=<path|-> (or CPA_RECEIPTS_OUT) writes the machine-readable receipts; "-" = stdout
// (the cumulative document is reprinted after each scenario; take the last block).
// The file is rewritten after every scenario (no TestMain: package test already owns one on darwin).
var saReceiptsOut = flag.String("cpa-receipts", os.Getenv("CPA_RECEIPTS_OUT"), "write wire-identity receipts JSON to this path (- for stdout)")

func writeSAReceiptsLocked() {
	path := *saReceiptsOut
	if path == "" || len(saReceipts) == 0 {
		return
	}
	doc := map[string]any{
		"schema":       "cpa-wire-identity-receipts/v2",
		"generated_by": "test/cpa_served_attempt_test.go via go test (inert loopback fixtures, real conductor/executor/usage/redisqueue code)",
		"contract": map[string]any{
			"x-pool-served-by": "16 lowercase hex auth index of the serving credential; \"none\" on a non-2xx answer with no serving attempt; absent if headers committed before any attempt was confirmed",
			"x-pool-route-id":  "32 lowercase hex attempt id: the serving attempt, or the last dispatched attempt when all failed; absent when nothing was dispatched",
			"usage_join":       "usage attempt_id == x-pool-route-id; request_id/execution_id unique per row and never the attempt id",
		},
		"scenarios": saReceipts,
	}
	b, _ := json.MarshalIndent(doc, "", "  ")
	if path == "-" {
		fmt.Printf("CPA_RECEIPTS_BEGIN\n%s\nCPA_RECEIPTS_END\n", b)
	} else if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "write receipts:", err)
	}
}

// ---- assertions ----

func assertNoForbidden(t *testing.T, h http.Header, wantTrace bool) {
	t.Helper()
	for _, f := range []string{"X-CPA-Served-By", "X-CPA-Attempt-Id"} {
		if h.Get(f) != "" {
			t.Fatalf("forbidden header %s emitted", f)
		}
	}
	if v := h.Values("x-pool-served-by"); len(v) > 1 {
		t.Fatalf("x-pool-served-by repeated: %v", v)
	}
	if v := h.Values("x-pool-route-id"); len(v) > 1 {
		t.Fatalf("x-pool-route-id repeated: %v", v)
	}
	if strings.Contains(strings.ToLower(h.Get("Access-Control-Expose-Headers")), "x-pool") {
		t.Fatalf("x-pool headers CORS-exposed: %q", h.Get("Access-Control-Expose-Headers"))
	}
	if wantTrace && h.Get("X-CPA-TRACE-ID") == "" {
		t.Fatal("X-CPA-TRACE-ID missing")
	}
	if h.Get("x-pool-served-by") == "aaaaaaaaaaaaaaaa" || h.Get("x-pool-served-by") == "ffffffffffffffff" ||
		h.Get("x-pool-route-id") == strings.Repeat("d", 32) || h.Get("x-pool-route-id") == strings.Repeat("e", 32) {
		t.Fatalf("caller/upstream identity substituted: %v", h)
	}
}

func assertUniqueRows(t *testing.T, recs []coreusage.Record, ingested []map[string]any) {
	t.Helper()
	seen := map[string]bool{}
	for _, r := range recs {
		if r.RequestID == "" || seen[r.RequestID] {
			t.Fatalf("usage row id empty or duplicated: %q", r.RequestID)
		}
		if r.RequestID == r.AttemptID {
			t.Fatalf("row id equals attempt id %q", r.RequestID)
		}
		seen[r.RequestID] = true
		if !routeIDRE.MatchString(r.AttemptID) {
			t.Fatalf("usage attempt_id %q not 32 hex", r.AttemptID)
		}
	}
	if len(ingested) != len(recs) {
		t.Fatalf("ingested %d rows, captured %d records", len(ingested), len(recs))
	}
	for _, row := range ingested {
		if !routeIDRE.MatchString(fmt.Sprint(row["attempt_id"])) {
			t.Fatalf("ingested attempt_id = %v", row["attempt_id"])
		}
		if !seen[fmt.Sprint(row["execution_id"])] {
			t.Fatalf("ingested execution_id %v not a captured row id", row["execution_id"])
		}
	}
}

func TestWireIdentityRetrySwitchesSeat(t *testing.T) {
	enableIngest(t)
	for _, stream := range []bool{false, true} {
		name := map[bool]string{false: "nonstream", true: "stream"}[stream]
		t.Run(name, func(t *testing.T) {
			rig := newSARig(t, "sa-retry-"+name+"-", map[string]int{"seat-a": http.StatusTooManyRequests})
			out := rig.do(t, stream, false, saModel, 2)
			assertNoForbidden(t, out.Headers, true)
			if out.Status != 200 {
				t.Fatalf("status %d body %s", out.Status, out.Body)
			}
			served, route := out.Headers.Get("x-pool-served-by"), out.Headers.Get("x-pool-route-id")
			if !servedByRE.MatchString(served) || served != rig.index("seat-b") {
				t.Fatalf("served-by %q, want seat-b %q", served, rig.index("seat-b"))
			}
			if !routeIDRE.MatchString(route) {
				t.Fatalf("route id %q", route)
			}
			assertUniqueRows(t, out.Records, out.Ingested)
			var okRow, failRow *coreusage.Record
			for i := range out.Records {
				r := &out.Records[i]
				if r.AuthIndex == served && !r.Failed {
					okRow = r
				}
				if r.AuthIndex == rig.index("seat-a") && r.Failed {
					failRow = r
				}
			}
			if okRow == nil || okRow.AttemptID != route {
				t.Fatalf("serving row attempt %+v != route %q", okRow, route)
			}
			if failRow == nil || failRow.AttemptID == route {
				t.Fatalf("failed seat-a row missing or shares route id: %+v", failRow)
			}
			rig.receipt("retry_switches_seat_"+name, stream, out, "seat-a 429 then seat-b served; route id joins seat-b's success row only")
		})
	}
}

func TestWireIdentityAllAttemptsFailed(t *testing.T) {
	enableIngest(t)
	for _, stream := range []bool{false, true} {
		name := map[bool]string{false: "nonstream", true: "stream"}[stream]
		t.Run(name, func(t *testing.T) {
			rig := newSARig(t, "sa-fail-"+name+"-", map[string]int{"seat-a": http.StatusTooManyRequests, "seat-b": http.StatusTooManyRequests})
			out := rig.do(t, stream, false, saModel, 2)
			assertNoForbidden(t, out.Headers, true)
			if out.Status < 400 {
				t.Fatalf("status %d", out.Status)
			}
			if got := out.Headers.Get("x-pool-served-by"); got != "none" {
				t.Fatalf("served-by %q, want none (no seat guess)", got)
			}
			route := out.Headers.Get("x-pool-route-id")
			if !routeIDRE.MatchString(route) {
				t.Fatalf("failed attempts must carry last dispatched route id, got %q", route)
			}
			assertUniqueRows(t, out.Records, out.Ingested)
			joined := 0
			for _, r := range out.Records {
				if !r.Failed {
					t.Fatalf("unexpected success row %+v", r)
				}
				if r.AttemptID == route {
					joined++
				}
			}
			if joined != 1 {
				t.Fatalf("route id joins %d failed rows, want 1", joined)
			}
			rig.receipt("all_attempts_failed_"+name, stream, out, "every dispatched attempt failed: served-by none, route id = last dispatched attempt, joins exactly one Failed row")
		})
	}
}

func TestWireIdentityNoDispatch(t *testing.T) {
	enableIngest(t)
	for _, stream := range []bool{false, true} {
		name := map[bool]string{false: "nonstream", true: "stream"}[stream]
		t.Run(name, func(t *testing.T) {
			rig := newSARig(t, "sa-nodispatch-"+name+"-", nil)
			out := rig.do(t, stream, false, "gpt-9.9-unregistered", 0)
			assertNoForbidden(t, out.Headers, false)
			if out.Status < 400 {
				t.Fatalf("status %d", out.Status)
			}
			if got := out.Headers.Get("x-pool-served-by"); got != "none" {
				t.Fatalf("served-by %q, want none", got)
			}
			if got := out.Headers.Get("x-pool-route-id"); got != "" {
				t.Fatalf("no-dispatch route id %q, want absent", got)
			}
			if len(out.Records) != 0 || len(out.Ingested) != 0 {
				t.Fatalf("no-dispatch produced usage rows: %v", out.Records)
			}
			rig.hitsMu.Lock()
			hits := len(rig.hits)
			rig.hitsMu.Unlock()
			if hits != 0 {
				t.Fatalf("upstream hit on no-dispatch: %v", rig.hits)
			}
			rig.receipt("no_dispatch_"+name, stream, out, "nothing reached upstream: served-by none, route id absent, zero usage rows")
		})
	}
}

// saPrepareFailExecutor is the codex executor with a credential-preparation step that reaches
// the network and fails, the way Antigravity's OAuth refresh / project discovery does: it marks
// the upstream attempt tracker, then errors before any model request is sent.
type saPrepareFailExecutor struct {
	*runtimeexecutor.CodexExecutor
	prepares int
	mu       sync.Mutex
}

func (e *saPrepareFailExecutor) ShouldPrepareRequestAuth(*cliproxyauth.Auth) bool { return true }

func (e *saPrepareFailExecutor) PrepareRequestAuth(ctx context.Context, _ *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	e.mu.Lock()
	e.prepares++
	e.mu.Unlock()
	cliproxyexecutor.MarkUpstreamAttempt(ctx)
	return nil, &cliproxyauth.Error{Code: "token_refresh_failed", Message: "oauth refresh failed", HTTPStatus: http.StatusServiceUnavailable}
}

func TestWireIdentityPrepareFailureIsNotAnAttempt(t *testing.T) {
	enableIngest(t)
	for _, stream := range []bool{false, true} {
		name := map[bool]string{false: "nonstream", true: "stream"}[stream]
		t.Run(name, func(t *testing.T) {
			rig := newSARig(t, "sa-prepfail-"+name+"-", nil)
			exec := &saPrepareFailExecutor{CodexExecutor: runtimeexecutor.NewCodexExecutor(&config.Config{})}
			rig.manager.RegisterExecutor(exec)
			out := rig.do(t, stream, false, saModel, 0)
			assertNoForbidden(t, out.Headers, false)
			if out.Status < 400 {
				t.Fatalf("status %d body %s", out.Status, out.Body)
			}
			exec.mu.Lock()
			prepares := exec.prepares
			exec.mu.Unlock()
			if prepares == 0 {
				t.Fatal("credential preparation never ran")
			}
			if got := out.Headers.Get("x-pool-served-by"); got != "none" {
				t.Fatalf("served-by %q, want none", got)
			}
			if got := out.Headers.Get("x-pool-route-id"); got != "" {
				t.Fatalf("credential preparation surfaced as route id %q", got)
			}
			if len(out.Records) != 0 || len(out.Ingested) != 0 {
				t.Fatalf("credential preparation produced usage rows: %v", out.Records)
			}
			rig.hitsMu.Lock()
			hits := len(rig.hits)
			rig.hitsMu.Unlock()
			if hits != 0 {
				t.Fatalf("model upstream hit although preparation failed: %v", rig.hits)
			}
			rig.receipt("prepare_failed_"+name, stream, out, "credential preparation touched the network and failed; no model attempt: served-by none, route id absent, zero usage rows")
		})
	}
}

// A count the executor answers locally (codex: tiktoken) never reaches an upstream, so it is
// not a served attempt: a 2xx with neither identity header, and no usage row.
func TestWireIdentityLocalCountIsNotAnAttempt(t *testing.T) {
	rig := newSARig(t, "sa-count-", nil)
	gin.SetMode(gin.TestMode)
	e := gin.New()
	e.Use(internallogging.CPATraceIDMiddleware())
	e.POST("/v1/responses/input_tokens", func(c *gin.Context) {
		meta := map[string]any{
			cliproxyexecutor.SelectedAuthIndexCallbackMetadataKey: internallogging.GinCPATraceIDCallback(c),
			cliproxyexecutor.AttemptReceiptMetadataKey:            cliproxyexecutor.AttemptReceipt(internallogging.GinCPAAttemptReceipt(c)),
		}
		req := cliproxyexecutor.Request{Model: saModel, Payload: []byte(fmt.Sprintf(`{"model":%q,"input":"hello"}`, saModel))}
		opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("openai-response"), Metadata: meta}
		resp, err := rig.manager.ExecuteCount(context.WithValue(c.Request.Context(), "gin", c), []string{"codex"}, req, opts)
		if err != nil {
			writeSAError(c, err)
			return
		}
		c.Data(http.StatusOK, "application/json", resp.Payload)
	})
	srv := httptest.NewServer(e)
	defer srv.Close()
	resp, err := http.Post(srv.URL+"/v1/responses/input_tokens", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d body %s", resp.StatusCode, body)
	}
	if got, route := resp.Header.Get("x-pool-served-by"), resp.Header.Get("x-pool-route-id"); got != "" || route != "" {
		t.Fatalf("local count reported as served attempt: served-by %q route %q", got, route)
	}
	rig.hitsMu.Lock()
	hits := len(rig.hits)
	rig.hitsMu.Unlock()
	if hits != 0 {
		t.Fatalf("count reached upstream: %v", rig.hits)
	}
}

// The Count prepare site: credential preparation that touches the network and fails is not a
// model attempt, so the failed count answers served-by none with no route id.
func TestWireIdentityCountPrepareFailureIsNotAnAttempt(t *testing.T) {
	rig := newSARig(t, "sa-count-prepfail-", nil)
	exec := &saPrepareFailExecutor{CodexExecutor: runtimeexecutor.NewCodexExecutor(&config.Config{})}
	rig.manager.RegisterExecutor(exec)
	gin.SetMode(gin.TestMode)
	e := gin.New()
	e.Use(internallogging.CPATraceIDMiddleware())
	e.POST("/v1/responses/input_tokens", func(c *gin.Context) {
		meta := map[string]any{
			cliproxyexecutor.AttemptReceiptMetadataKey: cliproxyexecutor.AttemptReceipt(internallogging.GinCPAAttemptReceipt(c)),
		}
		req := cliproxyexecutor.Request{Model: saModel, Payload: []byte(fmt.Sprintf(`{"model":%q,"input":"hello"}`, saModel))}
		opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("openai-response"), Metadata: meta}
		resp, err := rig.manager.ExecuteCount(context.WithValue(c.Request.Context(), "gin", c), []string{"codex"}, req, opts)
		if err != nil {
			writeSAError(c, err)
			return
		}
		c.Data(http.StatusOK, "application/json", resp.Payload)
	})
	srv := httptest.NewServer(e)
	defer srv.Close()
	resp, err := http.Post(srv.URL+"/v1/responses/input_tokens", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode < 400 {
		t.Fatalf("status %d body %s", resp.StatusCode, body)
	}
	exec.mu.Lock()
	prepares := exec.prepares
	exec.mu.Unlock()
	if prepares == 0 {
		t.Fatal("credential preparation never ran")
	}
	if got := resp.Header.Get("x-pool-served-by"); got != "none" {
		t.Fatalf("served-by %q, want none", got)
	}
	if got := resp.Header.Get("x-pool-route-id"); got != "" {
		t.Fatalf("count credential preparation surfaced as route id %q", got)
	}
}

// saLocalAnswerExecutor answers locally with no upstream call, the way a full compaction-plugin
// takeover does inside a built-in executor.
type saLocalAnswerExecutor struct {
	*runtimeexecutor.CodexExecutor
	mu    sync.Mutex
	calls int
}

// ForAPIKey keeps the api-key seats on this executor instead of a fresh codex executor.
func (e *saLocalAnswerExecutor) ForAPIKey() cliproxyauth.ProviderExecutor { return e }

func (e *saLocalAnswerExecutor) answered() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.calls
}

func (e *saLocalAnswerExecutor) Execute(_ context.Context, _ *cliproxyauth.Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.mu.Lock()
	e.calls++
	e.mu.Unlock()
	return cliproxyexecutor.Response{Payload: []byte(saCompleted)}, nil
}

func (e *saLocalAnswerExecutor) ExecuteStream(_ context.Context, _ *cliproxyauth.Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	e.mu.Lock()
	e.calls++
	e.mu.Unlock()
	chunks := make(chan cliproxyexecutor.StreamChunk, 2)
	chunks <- cliproxyexecutor.StreamChunk{Payload: []byte("data: " + saCreated + "\n\n")}
	chunks <- cliproxyexecutor.StreamChunk{Payload: []byte("data: " + saCompleted + "\n\n")}
	close(chunks)
	return &cliproxyexecutor.StreamResult{Chunks: chunks}, nil
}

// A local takeover answers 2xx without reaching an upstream: no seat served it, so the answer
// names no seat and carries no route id, and no usage row is written.
func TestWireIdentityLocalTakeoverIsNotAnAttempt(t *testing.T) {
	enableIngest(t)
	for _, stream := range []bool{false, true} {
		name := map[bool]string{false: "nonstream", true: "stream"}[stream]
		t.Run(name, func(t *testing.T) {
			exec := &saLocalAnswerExecutor{CodexExecutor: runtimeexecutor.NewCodexExecutor(&config.Config{})}
			rig := newSARig(t, "sa-takeover-"+name+"-", nil)
			rig.manager.RegisterExecutor(exec)
			out := rig.do(t, stream, false, saModel, 0)
			assertNoForbidden(t, out.Headers, false)
			if out.Status != http.StatusOK {
				t.Fatalf("status %d body %s", out.Status, out.Body)
			}
			if exec.answered() == 0 {
				t.Fatalf("local-answer executor never ran (upstream hits %v)", rig.hits)
			}
			if got, route := out.Headers.Get("x-pool-served-by"), out.Headers.Get("x-pool-route-id"); got != "" || route != "" {
				t.Fatalf("local takeover reported as served attempt: served-by %q (seat %q) route %q", got, rig.indexes[got], route)
			}
			if len(out.Records) != 0 || len(out.Ingested) != 0 {
				t.Fatalf("local takeover produced usage rows: %v", out.Records)
			}
			rig.hitsMu.Lock()
			hits := len(rig.hits)
			rig.hitsMu.Unlock()
			if hits != 0 {
				t.Fatalf("local takeover reached upstream: %v", rig.hits)
			}
			rig.receipt("local_takeover_"+name, stream, out, "executor answered locally (compaction takeover) with no upstream call: 2xx, no seat named, no route id, zero usage rows")
		})
	}
}

func TestWireIdentityEarlyHeaderCommit(t *testing.T) {
	enableIngest(t)
	rig := newSARig(t, "sa-early-", nil)
	out := rig.do(t, true, true, saModel, 1)
	if out.Headers.Get("x-pool-served-by") != "" || out.Headers.Get("x-pool-route-id") != "" {
		t.Fatalf("identity emitted after early commit: %v", out.Headers)
	}
	for _, f := range []string{"X-CPA-Served-By", "X-CPA-Attempt-Id"} {
		if out.Headers.Get(f) != "" {
			t.Fatalf("forbidden header %s", f)
		}
	}
	assertUniqueRows(t, out.Records, out.Ingested)
	rig.receipt("early_header_commit_stream", true, out, "200 committed (keep-alive) before any attempt was confirmed: both identity headers absent, never guessed; the usage row still carries its attempt id")
}

// Several reporters inside ONE attempt keep unique row ids, even when a legacy execution request
// id is present on the context. The first row keeps the attempt id; a second one goes out without.
func TestUsageRowsUniqueAcrossReportersSameAttempt(t *testing.T) {
	attempt, other := coreusage.NewAttemptID(), coreusage.NewAttemptID()
	ctx := coreusage.WithAttemptID(context.Background(), attempt)
	ctx = coreusage.WithExecutionRequestID(ctx, "legacy-exec-id")
	auth := &cliproxyauth.Auth{ID: "sa-multi", Provider: "codex", Index: "0123456789abcdef"}
	r1 := helps.NewUsageReporter(ctx, "codex", saModel, auth)
	r2 := helps.NewUsageReporter(ctx, "codex", saModel, auth)
	if r1.RequestID() == r2.RequestID() || r1.RequestID() == attempt {
		t.Fatalf("reporter row ids not unique/independent: %q %q", r1.RequestID(), r2.RequestID())
	}
	capture := &saUsageCapture{prefix: "sa-multi"}
	coreusage.RegisterPlugin(capture)
	coreusage.PublishRecord(ctx, coreusage.Record{AuthID: "sa-multi", Model: saModel})
	coreusage.PublishRecord(ctx, coreusage.Record{AuthID: "sa-multi", Model: saModel, AttemptID: other})
	coreusage.PublishRecord(ctx, coreusage.Record{AuthID: "sa-multi", Model: saModel})
	deadline := time.Now().Add(3 * time.Second)
	for len(capture.snapshot()) < 3 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	recs := capture.snapshot()
	if len(recs) != 3 {
		t.Fatalf("records %d", len(recs))
	}
	if recs[0].AttemptID != attempt || recs[1].AttemptID != other || recs[2].AttemptID != "" {
		t.Fatalf("attempt ids = %q %q %q, want ctx fill, explicit, none", recs[0].AttemptID, recs[1].AttemptID, recs[2].AttemptID)
	}
	if recs[0].RequestID == recs[1].RequestID || recs[1].RequestID == recs[2].RequestID || recs[0].RequestID == recs[2].RequestID {
		t.Fatalf("row ids repeat: %q %q %q", recs[0].RequestID, recs[1].RequestID, recs[2].RequestID)
	}
}
