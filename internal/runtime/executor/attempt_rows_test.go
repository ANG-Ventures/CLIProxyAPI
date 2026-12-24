package executor_test

import (
	"context"
	"encoding/json"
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
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/redisqueue"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/openai"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// End-to-end queue rows: real /v1/responses handler, conductor, Codex executor, usage manager and
// redisqueue sink. The upstream is an in-process RoundTripper with fake credentials.
//
// This file only uses symbols that exist on the base branch, so the same scenarios can be run
// there to compare row counts.

const (
	rowsModel     = "gpt-5.4"
	rowsCreated   = `{"type":"response.created","response":{"id":"r1"}}`
	rowsDelta     = `{"type":"response.output_text.delta","item_id":"m1","output_index":0,"content_index":0,"delta":"hi"}`
	rowsUsage     = `"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}`
	rowsCompleted = `{"type":"response.completed","response":{"id":"r1","status":"completed","output":[],` + rowsUsage + `}}`
	rowsToolUsage = `{"type":"response.completed","response":{"id":"r1","status":"completed","output":[],` + rowsUsage + `,"tool_usage":{"image_gen":{"input_tokens":3,"output_tokens":4,"total_tokens":7}}}}`
)

var (
	rowsAttemptRE   = regexp.MustCompile(`^[0-9a-f]{32}$`)
	rowsExecutionRE = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z._:-]{7,127}$`)
)

type rowsTransport func(*http.Request) (*http.Response, error)

func (f rowsTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func (f rowsTransport) RoundTripperFor(*cliproxyauth.Auth) http.RoundTripper { return f }

// offlineRefreshExecutor is the Codex executor with a token refresh that never leaves the process.
type offlineRefreshExecutor struct{ *executor.CodexExecutor }

func (offlineRefreshExecutor) Refresh(_ context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	refreshed := auth.Clone()
	refreshed.Metadata["access_token"] = "fake-refreshed"
	return refreshed, nil
}

type queueRow struct {
	RequestID   string `json:"request_id"`
	ExecutionID string `json:"execution_id"`
	AttemptID   string `json:"attempt_id"`
	AuthIndex   string `json:"auth_index"`
	Model       string `json:"model"`
	Failed      bool   `json:"failed"`
	Tokens      struct {
		Total int64 `json:"total_tokens"`
	} `json:"tokens"`
	Fail struct {
		StatusCode int    `json:"status_code"`
		Body       string `json:"body"`
	} `json:"fail"`
}

type rowsRig struct {
	t       *testing.T
	engine  *gin.Engine
	indexes map[string]bool
	usage   <-chan []byte
}

func newRowsRig(t *testing.T, cfg *config.Config, transport rowsTransport) *rowsRig {
	t.Helper()
	gin.SetMode(gin.TestMode)
	manager := cliproxyauth.NewManager(nil, &cliproxyauth.RoundRobinSelector{}, nil)
	manager.SetRoundTripperProvider(transport)
	manager.RegisterExecutor(offlineRefreshExecutor{executor.NewCodexExecutor(cfg)})

	id := "rows-" + uuid.NewString()
	registry.GetGlobalRegistry().RegisterClient(id, "codex", []*registry.ModelInfo{{ID: rowsModel}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
	if _, err := manager.Register(context.Background(), &cliproxyauth.Auth{
		ID: id, Provider: "codex", Status: cliproxyauth.StatusActive,
		Metadata: map[string]any{"access_token": "fake-" + id, "refresh_token": "fake-refresh", "account_id": "fake-account", "email": "nobody@example.invalid"},
	}); err != nil {
		t.Fatal(err)
	}
	auth, _ := manager.GetByID(id)

	rig := &rowsRig{t: t, indexes: map[string]bool{auth.EnsureIndex(): true}}
	api := openai.NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager))
	rig.engine = gin.New()
	rig.engine.Use(logging.CPATraceIDMiddleware())
	rig.engine.Use(func(c *gin.Context) {
		logging.SetGinRequestID(c, "rows"+uuid.NewString()[:4])
		c.Next()
	})
	rig.engine.POST("/v1/responses", api.Responses)

	enabled := redisqueue.Enabled()
	redisqueue.SetEnabled(true)
	usage, unsubscribe := redisqueue.SubscribeUsage()
	rig.usage = usage
	t.Cleanup(func() { unsubscribe(); redisqueue.SetEnabled(enabled) })
	return rig
}

func (rig *rowsRig) post(ctx context.Context, stream bool) (*http.Response, error) {
	rig.t.Helper()
	server := httptest.NewServer(rig.engine)
	rig.t.Cleanup(server.Close)
	body := fmt.Sprintf(`{"model":%q,"stream":%t,"input":%q}`, rowsModel, stream, strings.Repeat("hello ", 400))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/v1/responses", strings.NewReader(body))
	if err != nil {
		rig.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	return http.DefaultClient.Do(req)
}

// rows returns every queue row this rig's credential published. The usage manager is FIFO, so a
// row published after the scenario bounds the wait.
func (rig *rowsRig) rows() []queueRow {
	rig.t.Helper()
	barrier := "barrier-" + uuid.NewString()
	coreusage.PublishRecord(context.Background(), coreusage.Record{
		Provider: "barrier", AuthIndex: barrier, HomeSelection: &coreusage.HomeSelection{}, SelectionID: barrier,
	})
	var rows []queueRow
	deadline := time.After(10 * time.Second)
	for {
		select {
		case payload := <-rig.usage:
			var row queueRow
			if json.Unmarshal(payload, &row) != nil {
				continue
			}
			if row.AuthIndex == barrier {
				return rows
			}
			if rig.indexes[row.AuthIndex] {
				rows = append(rows, row)
			}
		case <-deadline:
			rig.t.Fatal("usage barrier row never arrived")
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

func reply(req *http.Request, status int, contentType string, body io.ReadCloser) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {contentType}}, Body: body, Request: req}
}

func readAll(t *testing.T, resp *http.Response) string {
	t.Helper()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return string(body)
}

func streamName(stream bool) string {
	if stream {
		return "stream"
	}
	return "nonstream"
}

// requireOneAttemptRow asserts the contract of one served attempt: exactly one row carries the
// response's route id and no other row carries an attempt id.
func requireOneAttemptRow(t *testing.T, rows []queueRow, want int, route string) queueRow {
	t.Helper()
	if len(rows) != want {
		t.Fatalf("queue rows = %d, want %d: %+v", len(rows), want, rows)
	}
	if !rowsAttemptRE.MatchString(route) {
		t.Fatalf("x-pool-route-id = %q", route)
	}
	var main []queueRow
	executions := map[string]bool{}
	for _, row := range rows {
		if !rowsExecutionRE.MatchString(row.ExecutionID) || executions[row.ExecutionID] {
			t.Fatalf("execution_id %q malformed or repeated: %+v", row.ExecutionID, rows)
		}
		executions[row.ExecutionID] = true
		if row.RequestID == "" || row.RequestID != rows[0].RequestID {
			t.Fatalf("rows do not share the request id: %+v", rows)
		}
		if row.AttemptID != "" {
			main = append(main, row)
		}
	}
	if len(main) != 1 || main[0].AttemptID != route {
		t.Fatalf("rows with an attempt_id = %+v, want exactly one carrying route id %s", main, route)
	}
	return main[0]
}

// One plain response is one row, however often the upstream repeats its terminal event.
func TestAttemptRowsServedAttemptPublishesExactlyOneRow(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(streamName(stream), func(t *testing.T) {
			rig := newRowsRig(t, &config.Config{}, func(req *http.Request) (*http.Response, error) {
				return sse(req, rowsCreated, rowsDelta, rowsCompleted, rowsCompleted), nil
			})
			resp, err := rig.post(t.Context(), stream)
			if err != nil {
				t.Fatal(err)
			}
			if body := readAll(t, resp); resp.StatusCode != http.StatusOK {
				t.Fatalf("status %d: %s", resp.StatusCode, body)
			}
			row := requireOneAttemptRow(t, rig.rows(), 1, resp.Header.Get("x-pool-route-id"))
			if row.Failed || row.Tokens.Total != 2 {
				t.Fatalf("served row = %+v", row)
			}
			if got := resp.Header.Get("x-pool-served-by"); got != row.AuthIndex {
				t.Fatalf("x-pool-served-by = %q, row auth_index = %q", got, row.AuthIndex)
			}
		})
	}
}

// Tool usage in response.completed is billed as a second row. Only the main row is the attempt.
func TestAttemptRowsToolUsageRowCarriesNoAttemptID(t *testing.T) {
	for _, tc := range []struct {
		name              string
		stream, buffering bool
	}{{"nonstream", false, false}, {"stream", true, false}, {"stream_bootstrap_buffering", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{}
			cfg.Codex.StreamBootstrapBuffering = tc.buffering
			rig := newRowsRig(t, cfg, func(req *http.Request) (*http.Response, error) {
				return sse(req, rowsCreated, rowsToolUsage), nil
			})
			resp, err := rig.post(t.Context(), tc.stream)
			if err != nil {
				t.Fatal(err)
			}
			if body := readAll(t, resp); resp.StatusCode != http.StatusOK {
				t.Fatalf("status %d: %s", resp.StatusCode, body)
			}
			rows := rig.rows()
			main := requireOneAttemptRow(t, rows, 2, resp.Header.Get("x-pool-route-id"))
			if main.Model != rowsModel || main.Tokens.Total != 2 {
				t.Fatalf("the attempt id sits on the wrong row: %+v", rows)
			}
			for _, row := range rows {
				if row.AttemptID == "" && (row.Tokens.Total != 7 || row.Model == rowsModel) {
					t.Fatalf("tool usage row = %+v", row)
				}
			}
		})
	}
}

// Known gap, unchanged from the base branch: a client that leaves mid-stream, after upstream
// bytes reached it, leaves no usage row at all.
func TestAttemptRowsMidStreamClientCancelPublishesNoRow(t *testing.T) {
	closed := make(chan struct{})
	rig := newRowsRig(t, &config.Config{}, func(req *http.Request) (*http.Response, error) {
		return reply(req, http.StatusOK, "text/event-stream", &hangingBody{
			first: strings.NewReader("data: " + rowsCreated + "\n\n" + strings.Repeat("data: "+rowsDelta+"\n\n", 3)), done: req.Context().Done(), closed: closed,
		}), nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	resp, err := rig.post(ctx, true)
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
	if rows := rig.rows(); len(rows) != 0 {
		t.Fatalf("mid-stream cancel published %+v; the base branch publishes none", rows)
	}
}

// Known gap, unchanged from the base branch: a transport panic after the POST was sent unwinds
// through the deferred reporter, which only looks at a returned error, so no row is published.
func TestAttemptRowsTransportPanicPublishesNoRow(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(streamName(stream), func(t *testing.T) {
			sent := false
			rig := newRowsRig(t, &config.Config{}, func(req *http.Request) (*http.Response, error) {
				_, _ = io.Copy(io.Discard, req.Body)
				sent = true
				panic("transport panic after the POST")
			})
			recovered := make(chan any, 1)
			inner := rig.engine
			rig.engine = gin.New()
			rig.engine.POST("/v1/responses", func(c *gin.Context) {
				defer func() { recovered <- recover() }()
				inner.ServeHTTP(c.Writer, c.Request)
			})
			resp, err := rig.post(t.Context(), stream)
			if err == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
			if got := <-recovered; got == nil || !sent {
				t.Fatalf("panic did not unwind through the executor: sent=%t recovered=%v", sent, got)
			}
			if rows := rig.rows(); len(rows) != 0 {
				t.Fatalf("transport panic published %+v; the base branch publishes none", rows)
			}
		})
	}
}

// A client that leaves before the first upstream byte still leaves one failed row.
func TestAttemptRowsClientCancelBeforeFirstByteKeepsRow(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(streamName(stream), func(t *testing.T) {
			sent, returned := make(chan struct{}), make(chan struct{})
			var once sync.Once
			rig := newRowsRig(t, &config.Config{}, func(req *http.Request) (*http.Response, error) {
				_, _ = io.Copy(io.Discard, req.Body)
				once.Do(func() { close(sent) })
				<-req.Context().Done()
				return nil, req.Context().Err()
			})
			inner := rig.engine
			rig.engine = gin.New()
			rig.engine.POST("/v1/responses", func(c *gin.Context) {
				defer close(returned)
				inner.ServeHTTP(c.Writer, c.Request)
			})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			go func() { <-sent; cancel() }()
			if resp, err := rig.post(ctx, stream); err == nil {
				_ = resp.Body.Close()
				t.Fatalf("request survived its own cancel: %d", resp.StatusCode)
			} else if !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			waitFor(t, returned, "handler never returned")
			rows := rig.rows()
			if len(rows) != 1 || !rows[0].Failed || rows[0].ExecutionID == "" {
				t.Fatalf("cancel before the first byte left rows %+v, want one failed row", rows)
			}
			if !rowsAttemptRE.MatchString(rows[0].AttemptID) {
				t.Fatalf("the sent attempt's row has attempt_id %q", rows[0].AttemptID)
			}
		})
	}
}

// The two headers have no switch. With usage statistics off a served attempt still names itself
// on the wire, and queues exactly what the base branch queues: nothing.
func TestAttemptRowsStatisticsDisabledQueuesNothing(t *testing.T) {
	statistics := redisqueue.UsageStatisticsEnabled()
	redisqueue.SetUsageStatisticsEnabled(false)
	t.Cleanup(func() { redisqueue.SetUsageStatisticsEnabled(statistics) })
	for _, stream := range []bool{false, true} {
		t.Run(streamName(stream), func(t *testing.T) {
			rig := newRowsRig(t, &config.Config{}, func(req *http.Request) (*http.Response, error) {
				return sse(req, rowsCreated, rowsToolUsage), nil
			})
			resp, err := rig.post(t.Context(), stream)
			if err != nil {
				t.Fatal(err)
			}
			if body := readAll(t, resp); resp.StatusCode != http.StatusOK {
				t.Fatalf("status %d: %s", resp.StatusCode, body)
			}
			if rows := rig.rows(); len(rows) != 0 {
				t.Fatalf("statistics off, yet queued %+v", rows)
			}
			if route, seat := resp.Header.Get("x-pool-route-id"), resp.Header.Get("x-pool-served-by"); !rowsAttemptRE.MatchString(route) || !rig.indexes[seat] {
				t.Fatalf("headers with statistics off: route %q, served-by %q", route, seat)
			}
		})
	}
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
