package test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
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

type saPost struct{ seat, attemptID string }

type saRig struct {
	manager *cliproxyauth.Manager
	indexes map[string]string // auth index -> seat label
	mu      sync.Mutex
	sent    []saPost // every upstream POST, with the attempt id in force when it was sent
}

func (rig *saRig) RoundTripperFor(*cliproxyauth.Auth) http.RoundTripper { return rig }

func (rig *saRig) RoundTrip(req *http.Request) (*http.Response, error) {
	rig.mu.Lock()
	rig.sent = append(rig.sent, saPost{
		seat: strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer "), attemptID: cliproxyexecutor.AttemptIDFromContext(req.Context()),
	})
	rig.mu.Unlock()
	return http.DefaultTransport.RoundTrip(req)
}

// posts returns the upstream POSTs in order and requires that each had its own attempt id.
func (rig *saRig) posts(t *testing.T, want int) []saPost {
	t.Helper()
	rig.mu.Lock()
	defer rig.mu.Unlock()
	if len(rig.sent) != want {
		t.Fatalf("upstream POSTs = %+v, want %d", rig.sent, want)
	}
	seen := map[string]bool{}
	for _, post := range rig.sent {
		if !routeIDRE.MatchString(post.attemptID) || seen[post.attemptID] {
			t.Fatalf("upstream POSTs do not each have their own attempt id: %+v", rig.sent)
		}
		seen[post.attemptID] = true
	}
	return append([]saPost(nil), rig.sent...)
}

// newSARig registers two seats against a loopback upstream. behaviour[key] picks the reply.
func newSARig(t *testing.T, prefix string, behaviour map[string]int) *saRig {
	t.Helper()
	rig := &saRig{indexes: map[string]string{}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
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

	rig.manager = cliproxyauth.NewManager(nil, &cliproxyauth.RoundRobinSelector{}, nil)
	rig.manager.SetRetryConfig(3, 10*time.Millisecond, 0)
	rig.manager.SetRoundTripperProvider(rig)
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
	Status  int
	Headers http.Header
	Body    string
}

func (rig *saRig) do(t *testing.T, stream, earlyCommit bool, model string) saOutcome {
	t.Helper()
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
	return saOutcome{Status: resp.StatusCode, Headers: resp.Header, Body: string(body)}
}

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

func TestWireIdentityRetrySwitchesSeat(t *testing.T) {
	for _, stream := range []bool{false, true} {
		name := map[bool]string{false: "nonstream", true: "stream"}[stream]
		t.Run(name, func(t *testing.T) {
			rig := newSARig(t, "sa-retry-"+name+"-", map[string]int{"seat-a": http.StatusTooManyRequests})
			out := rig.do(t, stream, false, saModel)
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
			if posts := rig.posts(t, 2); posts[0].seat != "seat-a" || posts[1].seat != "seat-b" || route != posts[1].attemptID {
				t.Fatalf("route id %q, want seat-b's POST of %+v", route, posts)
			}
		})
	}
}

func TestWireIdentityAllAttemptsFailed(t *testing.T) {
	for _, stream := range []bool{false, true} {
		name := map[bool]string{false: "nonstream", true: "stream"}[stream]
		t.Run(name, func(t *testing.T) {
			rig := newSARig(t, "sa-fail-"+name+"-", map[string]int{"seat-a": http.StatusTooManyRequests, "seat-b": http.StatusTooManyRequests})
			out := rig.do(t, stream, false, saModel)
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
			if posts := rig.posts(t, 2); route != posts[1].attemptID {
				t.Fatalf("route id %q, want the last POST of %+v", route, posts)
			}
		})
	}
}

func TestWireIdentityNoDispatch(t *testing.T) {
	for _, stream := range []bool{false, true} {
		name := map[bool]string{false: "nonstream", true: "stream"}[stream]
		t.Run(name, func(t *testing.T) {
			rig := newSARig(t, "sa-nodispatch-"+name+"-", nil)
			out := rig.do(t, stream, false, "gpt-9.9-unregistered")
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
			rig.posts(t, 0)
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
	for _, stream := range []bool{false, true} {
		name := map[bool]string{false: "nonstream", true: "stream"}[stream]
		t.Run(name, func(t *testing.T) {
			rig := newSARig(t, "sa-prepfail-"+name+"-", nil)
			exec := &saPrepareFailExecutor{CodexExecutor: runtimeexecutor.NewCodexExecutor(&config.Config{})}
			rig.manager.RegisterExecutor(exec)
			out := rig.do(t, stream, false, saModel)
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
			rig.posts(t, 0)
		})
	}
}

// A count the executor answers locally (codex: tiktoken) never reaches an upstream, so it is
// not a served attempt: a 2xx with neither identity header.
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
	rig.posts(t, 0)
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
// names no seat and carries no route id.
func TestWireIdentityLocalTakeoverIsNotAnAttempt(t *testing.T) {
	for _, stream := range []bool{false, true} {
		name := map[bool]string{false: "nonstream", true: "stream"}[stream]
		t.Run(name, func(t *testing.T) {
			exec := &saLocalAnswerExecutor{CodexExecutor: runtimeexecutor.NewCodexExecutor(&config.Config{})}
			rig := newSARig(t, "sa-takeover-"+name+"-", nil)
			rig.manager.RegisterExecutor(exec)
			out := rig.do(t, stream, false, saModel)
			assertNoForbidden(t, out.Headers, false)
			if out.Status != http.StatusOK {
				t.Fatalf("status %d body %s", out.Status, out.Body)
			}
			if exec.answered() == 0 {
				t.Fatal("local-answer executor never ran")
			}
			if got, route := out.Headers.Get("x-pool-served-by"), out.Headers.Get("x-pool-route-id"); got != "" || route != "" {
				t.Fatalf("local takeover reported as served attempt: served-by %q (seat %q) route %q", got, rig.indexes[got], route)
			}
			rig.posts(t, 0)
		})
	}
}

func TestWireIdentityEarlyHeaderCommit(t *testing.T) {
	rig := newSARig(t, "sa-early-", nil)
	out := rig.do(t, true, true, saModel)
	if out.Headers.Get("x-pool-served-by") != "" || out.Headers.Get("x-pool-route-id") != "" {
		t.Fatalf("identity emitted after early commit: %v", out.Headers)
	}
	for _, f := range []string{"X-CPA-Served-By", "X-CPA-Attempt-Id"} {
		if out.Headers.Get(f) != "" {
			t.Fatalf("forbidden header %s", f)
		}
	}
	rig.posts(t, 1)
}
