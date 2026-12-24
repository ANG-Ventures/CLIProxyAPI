package executor_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/redisqueue"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/openai"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executionregistry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// The x-pool-* response headers must not change what goes to the usage queue. This file runs real
// requests (/v1/responses handler, conductor, Codex executor, usage manager, redisqueue sink)
// against an in-process RoundTripper with fake credentials, and compares the bytes of every queued
// row with a golden recorded on the commit the headers were added to.
//
// The file uses only symbols that exist on that commit, so the same harness runs on both sides.
// To record: copy this file into a worktree of the base commit and run there
//
//	USAGE_ROWS_GOLDEN_OUT=<path> go test ./internal/runtime/executor/ -run '^TestUsageRowsMatchBaseGolden$'
//
// A deliberate change to the row contract records a new golden from the commit that makes it.

const (
	rowsGolden     = "testdata/usage_rows_base.golden"
	rowsGoldenBase = "e8eccce01b9c0d773db47e0297dbfbdd6aad876f"

	rowsModel       = "gpt-5.4"
	rowsPluginModel = "rows-plugin-model"
	rowsSeatA       = "rows-golden-seat-a"
	rowsSeatB       = "rows-golden-seat-b"
	rowsRequestID   = "rowsgold"

	rowsCreated   = `{"type":"response.created","response":{"id":"r1"}}`
	rowsDelta     = `{"type":"response.output_text.delta","item_id":"m1","output_index":0,"content_index":0,"delta":"hi"}`
	rowsUsage     = `"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}`
	rowsCompleted = `{"type":"response.completed","response":{"id":"r1","status":"completed","output":[],` + rowsUsage + `}}`
	rowsToolUsage = `{"type":"response.completed","response":{"id":"r1","status":"completed","output":[],` + rowsUsage + `,"tool_usage":{"image_gen":{"input_tokens":3,"output_tokens":4,"total_tokens":7}}}}`
)

var (
	rowsUUID      = regexp.MustCompile(`"[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}"`)
	rowsExecution = regexp.MustCompile(`"execution_id":` + rowsUUID.String())
	rowsTimestamp = regexp.MustCompile(`"timestamp":"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?(Z|[+-]\d\d:\d\d)"`)
	rowsDuration  = regexp.MustCompile(`"(latency_ms|ttft_ms)":\d+`)
)

// normalizeUsageRows replaces the values that differ between two runs of the same commit, and
// nothing else. Every other byte, including field order and presence, is compared as queued.
//   - execution_id: a random UUIDv4 per row. It becomes its order of first appearance, so a
//     repeated ID still shows. An ID of any other shape is left as is.
//   - timestamp: the wall clock when the reporter was created.
//   - latency_ms, ttft_ms: measured durations.
func normalizeUsageRows(rows [][]byte) string {
	var out strings.Builder
	seen := map[string]int{}
	for _, row := range rows {
		row = rowsExecution.ReplaceAllFunc(row, func(match []byte) []byte {
			id := string(rowsUUID.Find(match))
			if seen[id] == 0 {
				seen[id] = len(seen) + 1
			}
			return fmt.Appendf(nil, `"execution_id":"<uuid %d>"`, seen[id])
		})
		row = rowsTimestamp.ReplaceAll(row, []byte(`"timestamp":"<time>"`))
		row = rowsDuration.ReplaceAll(row, []byte(`"$1":"<ms>"`))
		out.Write(row)
		out.WriteByte('\n')
	}
	return out.String()
}

type rowsTransport func(*http.Request) (*http.Response, error)

func (f rowsTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func (f rowsTransport) RoundTripperFor(*cliproxyauth.Auth) http.RoundTripper { return f }

// rowsExecutor is the Codex executor with a token refresh that never leaves the process, and an
// optional nested model call on seat B from inside seat A's execution.
type rowsExecutor struct {
	*executor.CodexExecutor
	nested func(ctx context.Context, stream bool)
}

func (rowsExecutor) Refresh(_ context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	refreshed := auth.Clone()
	refreshed.Metadata["access_token"] = "fake-refreshed"
	return refreshed, nil
}

func (e rowsExecutor) Execute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	if e.nested != nil && auth.ID == rowsSeatA {
		e.nested(ctx, false)
	}
	return e.CodexExecutor.Execute(ctx, auth, req, opts)
}

func (e rowsExecutor) ExecuteStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	if e.nested != nil && auth.ID == rowsSeatA {
		e.nested(ctx, true)
	}
	return e.CodexExecutor.ExecuteStream(ctx, auth, req, opts)
}

// rowsPluginHost routes rowsPluginModel to a plugin executor that answers by itself.
type rowsPluginHost struct{ fail bool }

func (h *rowsPluginHost) HasModelRouters() bool { return true }

func (h *rowsPluginHost) RouteModel(_ context.Context, req pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
	if req.RequestedModel != rowsPluginModel {
		return pluginapi.ModelRouteResponse{}, false
	}
	return pluginapi.ModelRouteResponse{Handled: true, TargetKind: pluginapi.ModelRouteTargetExecutor, Target: "rows-plugin"}, true
}

func (h *rowsPluginHost) ExecutePluginExecutor(context.Context, string, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	if h.fail {
		return cliproxyexecutor.Response{}, errors.New("plugin upstream failed")
	}
	return cliproxyexecutor.Response{Payload: []byte(`{"id":"r1","object":"response","status":"completed","output":[],` + rowsUsage + `}`)}, nil
}

func (h *rowsPluginHost) ExecutePluginExecutorStream(context.Context, string, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	if h.fail {
		return nil, errors.New("plugin upstream failed")
	}
	chunks := make(chan cliproxyexecutor.StreamChunk, 2)
	chunks <- cliproxyexecutor.StreamChunk{Payload: []byte("data: " + rowsCreated + "\n\n")}
	chunks <- cliproxyexecutor.StreamChunk{Payload: []byte("data: " + rowsCompleted + "\n\n")}
	close(chunks)
	return &cliproxyexecutor.StreamResult{Chunks: chunks}, nil
}

func (h *rowsPluginHost) CountPluginExecutor(context.Context, string, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, errors.New("not used")
}

// rowsReceiptPlugin is an installed executor plugin whose token count depends on what the host
// shows it: input_tokens is 2 when the request metadata has an attempt receipt, 1 otherwise.
type rowsReceiptPlugin struct {
	// observe, when set, sees everything the host hands to the plugin.
	observe func(ctx context.Context, req pluginapi.ExecutorRequest)
}

func (*rowsReceiptPlugin) Identifier() string { return "rows-plugin-provider" }

func (p *rowsReceiptPlugin) usage(ctx context.Context, req pluginapi.ExecutorRequest) string {
	if p.observe != nil {
		p.observe(ctx, req)
	}
	input := 1
	if _, seen := req.Metadata["attempt_receipt"]; seen {
		input = 2
	}
	return fmt.Sprintf(`"usage":{"input_tokens":%d,"output_tokens":1,"total_tokens":%d}`, input, input+1)
}

func (p *rowsReceiptPlugin) Execute(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
	return pluginapi.ExecutorResponse{Payload: []byte(`{"id":"r1","object":"response","status":"completed","output":[],` + p.usage(ctx, req) + `}`)}, nil
}

func (p *rowsReceiptPlugin) ExecuteStream(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
	completed := `{"type":"response.completed","response":{"id":"r1","status":"completed","output":[],` + p.usage(ctx, req) + `}}`
	chunks := make(chan pluginapi.ExecutorStreamChunk, 2)
	chunks <- pluginapi.ExecutorStreamChunk{Payload: []byte("data: " + rowsCreated + "\n\n")}
	chunks <- pluginapi.ExecutorStreamChunk{Payload: []byte("data: " + completed + "\n\n")}
	close(chunks)
	return pluginapi.ExecutorStreamResponse{Chunks: chunks}, nil
}

func (p *rowsReceiptPlugin) CountTokens(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
	p.usage(ctx, req)
	return pluginapi.ExecutorResponse{Payload: []byte(`{"input_tokens":1}`)}, nil
}

func (*rowsReceiptPlugin) HttpRequest(context.Context, pluginapi.ExecutorHTTPRequest) (pluginapi.ExecutorHTTPResponse, error) {
	return pluginapi.ExecutorHTTPResponse{}, errors.New("not used")
}

// capabilities declares an OAuth executor that accepts Home credentials.
func (p *rowsReceiptPlugin) capabilities() pluginapi.Capabilities {
	return pluginapi.Capabilities{
		Executor: p, ExecutorModelScope: pluginapi.ExecutorModelScopeOAuth, ExecutorAuthProviders: []string{"rows-home"},
		ExecutorInputFormats: []string{"responses"}, ExecutorOutputFormats: []string{"responses"},
	}
}

// rowsHome is a Home that sends every request to the plugin executor with one credential.
type rowsHome struct{}

func (rowsHome) HeartbeatOK() bool { return true }

func (rowsHome) AbortAmbiguousDispatch() {}

func (rowsHome) RPopAuth(context.Context, string, string, http.Header, int) ([]byte, error) {
	return []byte(`{"model":"` + rowsPluginModel + `","provider":"rows-home","executor_plugin":"rows-plugin","auth_index":"rows-home-auth","request_retry":0,` +
		`"auth":{"id":"rows-home-auth","provider":"rows-home","status":"active","attributes":{"source":"home"}}}`), nil
}

// routeThroughHome turns Home on and installs the plugin that serves its dispatches.
func (rig *rowsRig) routeThroughHome(capabilities pluginapi.Capabilities) *pluginhost.Host {
	host := pluginhost.New()
	host.RegisterPluginForTest("rows-plugin", pluginapi.Plugin{Metadata: pluginapi.Metadata{Name: "rows-plugin"}, Capabilities: capabilities})
	rig.base.AuthManager.SetConfig(&config.Config{Home: config.HomeConfig{Enabled: true}})
	rig.base.AuthManager.SetHomePluginExecutorResolver(host)
	rig.base.AuthManager.PublishHomeDispatch(rowsHome{}, executionregistry.New(), 1)
	return host
}

type rowsRig struct {
	t      *testing.T
	base   *handlers.BaseAPIHandler
	engine http.Handler
	exec   *rowsExecutor
	seats  map[string]string // auth index -> seat
	usage  <-chan []byte
}

// newRowsRig registers seat A (preferred) and seat B on the Codex executor behind transport.
func newRowsRig(t *testing.T, cfg *config.Config, transport rowsTransport) *rowsRig {
	t.Helper()
	gin.SetMode(gin.TestMode)
	manager := cliproxyauth.NewManager(nil, &cliproxyauth.RoundRobinSelector{}, nil)
	manager.SetRoundTripperProvider(transport)
	rig := &rowsRig{t: t, exec: &rowsExecutor{CodexExecutor: executor.NewCodexExecutor(cfg)}, seats: map[string]string{}}
	manager.RegisterExecutor(rig.exec)
	for i, id := range []string{rowsSeatA, rowsSeatB} {
		registry.GetGlobalRegistry().RegisterClient(id, "codex", []*registry.ModelInfo{{ID: rowsModel}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
		if _, err := manager.Register(context.Background(), &cliproxyauth.Auth{
			ID: id, Provider: "codex", Status: cliproxyauth.StatusActive,
			Attributes: map[string]string{"priority": fmt.Sprint(9 - i)},
			Metadata:   map[string]any{"access_token": "fake-" + id, "refresh_token": "fake-refresh", "account_id": "fake-account", "email": "nobody@example.invalid"},
		}); err != nil {
			t.Fatal(err)
		}
		auth, _ := manager.GetByID(id)
		rig.seats[auth.EnsureIndex()] = id
	}

	rig.base = handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)
	engine := gin.New()
	engine.Use(logging.CPATraceIDMiddleware())
	engine.Use(func(c *gin.Context) {
		logging.SetGinRequestID(c, rowsRequestID)
		c.Request = c.Request.WithContext(logging.WithRequestID(c.Request.Context(), rowsRequestID))
		c.Next()
	})
	engine.POST("/v1/responses", openai.NewOpenAIResponsesAPIHandler(rig.base).Responses)
	rig.engine = engine

	enabled, statistics := redisqueue.Enabled(), redisqueue.UsageStatisticsEnabled()
	redisqueue.SetEnabled(true)
	redisqueue.SetUsageStatisticsEnabled(true)
	usage, unsubscribe := redisqueue.SubscribeUsage()
	rig.usage = usage
	t.Cleanup(func() {
		unsubscribe()
		redisqueue.SetEnabled(enabled)
		redisqueue.SetUsageStatisticsEnabled(statistics)
	})
	return rig
}

func (rig *rowsRig) post(ctx context.Context, model string, stream bool) (*http.Response, error) {
	rig.t.Helper()
	return rig.postAt(ctx, "/v1/responses", model, stream)
}

func (rig *rowsRig) postAt(ctx context.Context, path, model string, stream bool) (*http.Response, error) {
	rig.t.Helper()
	server := httptest.NewServer(rig.engine)
	rig.t.Cleanup(server.Close)
	body := fmt.Sprintf(`{"model":%q,"stream":%t,"input":%q}`, model, stream, strings.Repeat("hello ", 400))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+path, strings.NewReader(body))
	if err != nil {
		rig.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "rows-golden/1")
	return http.DefaultClient.Do(req)
}

// answer posts one request, requires the status, and returns the headers after the whole body.
func (rig *rowsRig) answer(model string, stream bool, status int) http.Header {
	rig.t.Helper()
	return rig.answerAt("/v1/responses", model, stream, status)
}

func (rig *rowsRig) answerAt(path, model string, stream bool, status int) http.Header {
	rig.t.Helper()
	resp, err := rig.postAt(rig.t.Context(), path, model, stream)
	if err != nil {
		rig.t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		rig.t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != status {
		rig.t.Fatalf("status %d, want %d: %s", resp.StatusCode, status, body)
	}
	return resp.Header
}

// rows returns the bytes of every queue row of this scenario. A handler can end the response before
// it publishes the row (a plugin stream publishes in a deferred call), so the first want rows are
// awaited: their arrival is the barrier. Then a marker row is published; the usage manager is FIFO,
// so a row published before the marker and not wanted is returned too, and fails the comparison.
// Rows of unrelated tests are skipped.
func (rig *rowsRig) rows(want int) [][]byte {
	rig.t.Helper()
	marker := "barrier-" + uuid.NewString()
	publishMarker := func() {
		coreusage.PublishRecord(context.Background(), coreusage.Record{
			Provider: "barrier", AuthIndex: marker, HomeSelection: &coreusage.HomeSelection{}, SelectionID: marker,
		})
	}
	var rows [][]byte
	if want == 0 {
		publishMarker()
	}
	deadline := time.After(30 * time.Second)
	for {
		select {
		case payload := <-rig.usage:
			if bytes.Contains(payload, []byte(marker)) {
				return rows
			}
			if bytes.Contains(payload, []byte(rowsRequestID)) || bytes.Contains(payload, []byte("rows-golden-seat-")) || bytes.Contains(payload, []byte("rows-plugin")) {
				rows = append(rows, bytes.Clone(payload))
				if len(rows) == want {
					publishMarker()
				}
			}
		case <-deadline:
			rig.t.Fatalf("got %d usage rows in 30s, want %d and the marker row: %s", len(rows), want, bytes.Join(rows, []byte("\n")))
		}
	}
}

func sse(req *http.Request, events ...string) *http.Response {
	var body strings.Builder
	for _, event := range events {
		body.WriteString("data: " + event + "\n\n")
	}
	return reply(req, http.StatusOK, "text/event-stream", io.NopCloser(strings.NewReader(body.String())))
}

func jsonReply(req *http.Request, status int, body string) *http.Response {
	return reply(req, status, "application/json", io.NopCloser(strings.NewReader(body)))
}

func reply(req *http.Request, status int, contentType string, body io.ReadCloser) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {contentType}}, Body: body, Request: req}
}

func served(events ...string) rowsTransport {
	return func(req *http.Request) (*http.Response, error) { return sse(req, events...), nil }
}

// seatOf returns the seat whose fake token the upstream request carries.
func seatOf(req *http.Request) string {
	return strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer fake-")
}

func rateLimited(req *http.Request) *http.Response {
	return jsonReply(req, http.StatusTooManyRequests, `{"error":{"type":"rate_limit_exceeded","message":"slow down"}}`)
}

func compressed() *config.Config {
	cfg := &config.Config{}
	cfg.Codex.UpstreamRequestCompression = true
	return cfg
}

func streamName(stream bool) string {
	if stream {
		return "stream"
	}
	return "nonstream"
}

func waitFor(t *testing.T, done <-chan struct{}, message string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal(message)
	}
}

// hangingBody delivers its first bytes, then blocks until the request is cancelled.
type hangingBody struct {
	first  io.Reader
	done   <-chan struct{}
	closed chan struct{}
	once   sync.Once
}

func (b *hangingBody) Read(p []byte) (int, error) {
	if n, _ := b.first.Read(p); n > 0 {
		return n, nil
	}
	<-b.done
	return 0, context.Canceled
}

func (b *hangingBody) Close() error {
	b.once.Do(func() { close(b.closed) })
	return nil
}

// usageRowScenarios each run one client request and return the rows it queued.
var usageRowScenarios = []struct {
	name string
	run  func(t *testing.T, stream bool) [][]byte
}{
	{"success", func(t *testing.T, stream bool) [][]byte {
		rig := newRowsRig(t, &config.Config{}, served(rowsCreated, rowsDelta, rowsCompleted))
		rig.answer(rowsModel, stream, http.StatusOK)
		return rig.rows(1)
	}},
	{"terminal event repeated", func(t *testing.T, stream bool) [][]byte {
		rig := newRowsRig(t, &config.Config{}, served(rowsCreated, rowsDelta, rowsCompleted, rowsCompleted))
		rig.answer(rowsModel, stream, http.StatusOK)
		return rig.rows(1)
	}},
	{"429 then 200", func(t *testing.T, stream bool) [][]byte {
		rig := newRowsRig(t, &config.Config{}, func(req *http.Request) (*http.Response, error) {
			if seatOf(req) == rowsSeatA {
				return rateLimited(req), nil
			}
			return sse(req, rowsCreated, rowsDelta, rowsCompleted), nil
		})
		rig.answer(rowsModel, stream, http.StatusOK)
		return rig.rows(2)
	}},
	{"429 then 429", func(t *testing.T, stream bool) [][]byte {
		rig := newRowsRig(t, &config.Config{}, func(req *http.Request) (*http.Response, error) { return rateLimited(req), nil })
		rig.answer(rowsModel, stream, http.StatusTooManyRequests)
		return rig.rows(2)
	}},
	{"401 refresh then 200", func(t *testing.T, stream bool) [][]byte {
		rig := newRowsRig(t, &config.Config{}, func(req *http.Request) (*http.Response, error) {
			if seatOf(req) == rowsSeatA {
				return jsonReply(req, http.StatusUnauthorized, `{"error":{"message":"expired","code":"token_expired"}}`), nil
			}
			return sse(req, rowsCreated, rowsDelta, rowsCompleted), nil
		})
		rig.answer(rowsModel, stream, http.StatusOK)
		return rig.rows(2)
	}},
	{"tool_usage image_gen", func(t *testing.T, stream bool) [][]byte {
		rig := newRowsRig(t, &config.Config{}, served(rowsCreated, rowsToolUsage))
		rig.answer(rowsModel, stream, http.StatusOK)
		return rig.rows(2)
	}},
	{"tool_usage image_gen, bootstrap buffering", func(t *testing.T, stream bool) [][]byte {
		cfg := &config.Config{}
		cfg.Codex.StreamBootstrapBuffering = true
		rig := newRowsRig(t, cfg, served(rowsCreated, rowsToolUsage))
		rig.answer(rowsModel, stream, http.StatusOK)
		return rig.rows(2)
	}},
	{"compression, first body accepted", func(t *testing.T, stream bool) [][]byte {
		var encodings []string
		rig := newRowsRig(t, compressed(), func(req *http.Request) (*http.Response, error) {
			encodings = append(encodings, req.Header.Get("Content-Encoding"))
			return sse(req, rowsCreated, rowsDelta, rowsCompleted), nil
		})
		rig.answer(rowsModel, stream, http.StatusOK)
		if fmt.Sprint(encodings) != "[zstd]" {
			t.Fatalf("wire encodings = %q", encodings)
		}
		return rig.rows(1)
	}},
	{"compression, first body rejected then second accepted", func(t *testing.T, stream bool) [][]byte {
		var encodings []string
		rig := newRowsRig(t, compressed(), func(req *http.Request) (*http.Response, error) {
			encodings = append(encodings, req.Header.Get("Content-Encoding"))
			if len(encodings) == 1 {
				return jsonReply(req, http.StatusBadRequest, `{"error":{"message":"bad encoding"}}`), nil
			}
			return sse(req, rowsCreated, rowsDelta, rowsCompleted), nil
		})
		rig.answer(rowsModel, stream, http.StatusOK)
		if len(encodings) != 2 || encodings[0] != "zstd" || encodings[1] != "" {
			t.Fatalf("wire encodings = %q, want zstd then plaintext", encodings)
		}
		return rig.rows(1)
	}},
	{"client cancel before first byte", func(t *testing.T, stream bool) [][]byte {
		sent, returned := make(chan struct{}), make(chan struct{})
		var once sync.Once
		rig := newRowsRig(t, &config.Config{}, func(req *http.Request) (*http.Response, error) {
			_, _ = io.Copy(io.Discard, req.Body)
			once.Do(func() { close(sent) })
			<-req.Context().Done()
			return nil, req.Context().Err()
		})
		inner := rig.engine
		rig.engine = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(returned)
			inner.ServeHTTP(w, r)
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() { <-sent; cancel() }()
		if resp, err := rig.post(ctx, rowsModel, stream); err == nil {
			_ = resp.Body.Close()
			t.Fatalf("request survived its own cancel: %d", resp.StatusCode)
		} else if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		waitFor(t, returned, "handler never returned")
		return rig.rows(1)
	}},
	// Known gap of the base branch: a client that leaves mid-stream leaves no row.
	{"client cancel mid-stream", func(t *testing.T, stream bool) [][]byte {
		if !stream {
			t.Skip("needs a stream")
		}
		closed := make(chan struct{})
		rig := newRowsRig(t, &config.Config{}, func(req *http.Request) (*http.Response, error) {
			return reply(req, http.StatusOK, "text/event-stream", &hangingBody{
				first: strings.NewReader("data: " + rowsCreated + "\n\n" + strings.Repeat("data: "+rowsDelta+"\n\n", 3)), done: req.Context().Done(), closed: closed,
			}), nil
		})
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		resp, err := rig.post(ctx, rowsModel, true)
		if err != nil {
			t.Fatal(err)
		}
		var seen strings.Builder
		for buf := make([]byte, 256); !strings.Contains(seen.String(), `"delta":"hi"`); {
			n, errRead := resp.Body.Read(buf)
			seen.Write(buf[:n])
			if errRead != nil {
				t.Fatalf("stream ended early: %v after %q", errRead, seen.String())
			}
		}
		cancel()
		_ = resp.Body.Close()
		waitFor(t, closed, "upstream body was never closed after the client left")
		return rig.rows(0)
	}},
	// Known gap of the base branch: a transport panic after the POST was sent leaves no row.
	{"transport panic after the POST", func(t *testing.T, stream bool) [][]byte {
		rig := newRowsRig(t, &config.Config{}, func(req *http.Request) (*http.Response, error) {
			_, _ = io.Copy(io.Discard, req.Body)
			panic("transport panic after the POST")
		})
		recovered := make(chan any, 1)
		inner := rig.engine
		rig.engine = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() { recovered <- recover() }()
			inner.ServeHTTP(w, r)
		})
		if resp, err := rig.post(t.Context(), rowsModel, stream); err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
		if got := <-recovered; got == nil {
			t.Fatal("panic did not unwind through the executor")
		}
		return rig.rows(0)
	}},
	{"usage statistics off", func(t *testing.T, stream bool) [][]byte {
		rig := newRowsRig(t, &config.Config{}, served(rowsCreated, rowsToolUsage))
		redisqueue.SetUsageStatisticsEnabled(false)
		rig.answer(rowsModel, stream, http.StatusOK)
		return rig.rows(0)
	}},
	{"plugin-dispatched call", func(t *testing.T, stream bool) [][]byte {
		rig := newRowsRig(t, &config.Config{}, served())
		rig.base.SetModelRouterHost(&rowsPluginHost{})
		rig.answer(rowsPluginModel, stream, http.StatusOK)
		return rig.rows(1)
	}},
	{"plugin-dispatched call fails", func(t *testing.T, stream bool) [][]byte {
		rig := newRowsRig(t, &config.Config{}, served())
		rig.base.SetModelRouterHost(&rowsPluginHost{fail: true})
		rig.answer(rowsPluginModel, stream, http.StatusInternalServerError)
		return rig.rows(1)
	}},
	// An installed executor plugin that serves a Home dispatch reports the tokens of the row, so
	// anything new the host shows it can change the row.
	{"Home-routed plugin call", func(t *testing.T, stream bool) [][]byte {
		rig := newRowsRig(t, &config.Config{}, served())
		rig.routeThroughHome((&rowsReceiptPlugin{}).capabilities())
		rig.answer(rowsPluginModel, stream, http.StatusOK)
		return rig.rows(1)
	}},
	{"nested conductor call", func(t *testing.T, stream bool) [][]byte {
		var seats []string
		rig := newRowsRig(t, &config.Config{}, func(req *http.Request) (*http.Response, error) {
			seats = append(seats, seatOf(req))
			return sse(req, rowsCreated, rowsDelta, rowsCompleted), nil
		})
		rig.exec.nested = func(ctx context.Context, stream bool) {
			req := handlers.ModelExecutionRequest{
				EntryProtocol: "openai-response", ExitProtocol: "openai-response", Model: rowsModel, Stream: stream,
				Body: fmt.Appendf(nil, `{"model":%q,"stream":%t,"input":"nested"}`, rowsModel, stream), AuthID: rowsSeatB,
			}
			if !stream {
				if _, errMsg := rig.base.ExecuteModel(ctx, req); errMsg != nil {
					t.Errorf("nested call: %v", errMsg.Error)
				}
				return
			}
			nested, errMsg := rig.base.ExecuteModelStream(ctx, req)
			if errMsg != nil {
				t.Errorf("nested call: %v", errMsg.Error)
				return
			}
			for range nested.Chunks {
			}
		}
		rig.answer(rowsModel, stream, http.StatusOK)
		if want := []string{rowsSeatB, rowsSeatA}; fmt.Sprint(seats) != fmt.Sprint(want) {
			t.Fatalf("upstream seats = %v, want %v", seats, want)
		}
		return rig.rows(2)
	}},
}

func TestUsageRowsMatchBaseGolden(t *testing.T) {
	record := os.Getenv("USAGE_ROWS_GOLDEN_OUT")
	want := map[string]string{}
	if record == "" {
		golden, err := os.ReadFile(rowsGolden)
		if err != nil {
			t.Fatal(err)
		}
		header, sections, _ := strings.Cut(string(golden), "\n## ")
		if !strings.Contains(header, rowsGoldenBase) {
			t.Fatalf("%s does not name base commit %s", rowsGolden, rowsGoldenBase)
		}
		for section := range strings.SplitSeq(sections, "\n## ") {
			name, rows, _ := strings.Cut(section, "\n")
			want[name] = rows
		}
	}

	var recorded strings.Builder
	fmt.Fprintf(&recorded, "# Usage queue rows of base commit %s\n# Recorded by TestUsageRowsMatchBaseGolden; usage_rows_golden_test.go lists the normalised fields.\n", rowsGoldenBase)
	for _, scenario := range usageRowScenarios {
		for _, stream := range []bool{false, true} {
			name := scenario.name + "/" + streamName(stream)
			t.Run(name, func(t *testing.T) {
				rows := scenario.run(t, stream)
				for _, row := range rows {
					if !json.Valid(row) {
						t.Fatalf("queued row is not JSON: %s", row)
					}
				}
				got := fmt.Sprintf("rows: %d\n%s", len(rows), normalizeUsageRows(rows))
				if record != "" {
					fmt.Fprintf(&recorded, "\n## %s\n%s", name, got)
					return
				}
				if base, ok := want[name]; !ok || got != base {
					t.Fatalf("queued rows differ from base %s\n got: %s\nwant: %s", rowsGoldenBase, got, base)
				}
			})
		}
	}
	if record != "" && !t.Failed() {
		if err := os.WriteFile(record, []byte(recorded.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}
