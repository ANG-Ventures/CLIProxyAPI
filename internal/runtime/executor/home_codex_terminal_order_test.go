package executor

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executionregistry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// endSignalLifecycle forwards to the Home selection and closes ended once the
// executor has finished ending it (End or EndWebsocketTurn returned).
type endSignalLifecycle struct {
	inner cliproxyexecutor.ExecutionLifecycle
	once  sync.Once
	ended chan struct{}
}

func (l *endSignalLifecycle) Bind(closeFn func() error) error { return l.inner.Bind(closeFn) }

func (l *endSignalLifecycle) End(reason string) {
	l.inner.End(reason)
	l.once.Do(func() { close(l.ended) })
}

func (l *endSignalLifecycle) Retain() {
	if retained, ok := l.inner.(interface{ Retain() }); ok {
		retained.Retain()
	}
}

func (l *endSignalLifecycle) EndWebsocketTurn(ctx context.Context, reason string) {
	if owner, ok := l.inner.(interface {
		EndWebsocketTurn(context.Context, string)
	}); ok {
		owner.EndWebsocketTurn(ctx, reason)
	} else {
		l.inner.End(reason)
	}
	l.once.Do(func() { close(l.ended) })
}

// selectionEndsFirstExecutor holds the first stream attempt until the executor
// has ended its Home selection on the terminal upstream frame. The conductor then
// reads the stream bootstrap and checks its attempt context only after that end,
// which is the interleaving that intermittently failed
// TestHomeCodexTerminalStreamFailureUsesFreshDispatchOnNextRequest.
type selectionEndsFirstExecutor struct {
	*CodexWebsocketsExecutor
	t     *testing.T
	calls atomic.Int32
}

func (e *selectionEndsFirstExecutor) ExecuteStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	if e.calls.Add(1) != 1 || opts.ExecutionLifecycle == nil {
		return e.CodexWebsocketsExecutor.ExecuteStream(ctx, auth, req, opts)
	}
	gate := &endSignalLifecycle{inner: opts.ExecutionLifecycle, ended: make(chan struct{})}
	opts.ExecutionLifecycle = gate
	result, errStream := e.CodexWebsocketsExecutor.ExecuteStream(ctx, auth, req, opts)
	if errStream != nil {
		return result, errStream
	}
	select {
	case <-gate.ended:
	case <-time.After(10 * time.Second):
		e.t.Errorf("first attempt: Home selection was not ended after the terminal upstream frame")
	}
	return result, nil
}

// TestHomeCodexTerminalStreamFailureAfterSelectionEnd forces the order in which
// the executor ends the Home selection (on the terminal frame that follows
// response.created) before the conductor checks the attempt context after its
// stream bootstrap. The first request must still deliver the 502 in-stream
// without a second Home dispatch, and the next request must take a fresh Home
// dispatch on a new upstream connection. The upstream answers every request on
// every connection after the first, like the real Codex websocket does, so a
// wrong order shows up as wrong counts rather than an idle-timeout stall.
func TestHomeCodexTerminalStreamFailureAfterSelectionEnd(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	var connections atomic.Int32
	var reusedRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, errUpgrade := upgrader.Upgrade(w, r, nil)
		if errUpgrade != nil {
			t.Errorf("upgrade websocket: %v", errUpgrade)
			return
		}
		defer func() { _ = conn.Close() }()
		if _, _, errRead := conn.ReadMessage(); errRead != nil {
			return
		}
		if connections.Add(1) == 1 {
			_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "response-1"}})
			_ = conn.WriteJSON(map[string]any{"type": "error", "status": http.StatusBadGateway, "error": map[string]any{"message": "terminal failure"}})
			for {
				if _, _, errRead := conn.ReadMessage(); errRead != nil {
					return
				}
			}
		}
		for {
			_ = conn.WriteJSON(map[string]any{"type": "response.completed", "response": map[string]any{"id": "response-2", "output": []any{}}})
			if _, _, errRead := conn.ReadMessage(); errRead != nil {
				return
			}
			reusedRequests.Add(1)
		}
	}))
	defer server.Close()

	dispatcher := &terminalCodexHomeDispatcher{auth: cliproxyauth.Auth{
		ID:       "home-codex",
		Provider: "codex",
		Status:   cliproxyauth.StatusActive,
		Attributes: map[string]string{
			"api_key":  "test-key",
			"base_url": server.URL,
		},
	}}
	manager := cliproxyauth.NewManager(nil, nil, nil)
	manager.SetConfig(&config.Config{Home: config.HomeConfig{Enabled: true}})
	manager.PublishHomeDispatch(dispatcher, executionregistry.New(), 1)
	inner := NewCodexWebsocketsExecutor(&config.Config{})
	inner.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
	exec := &selectionEndsFirstExecutor{CodexWebsocketsExecutor: inner, t: t}
	manager.RegisterExecutor(exec)

	const sessionID = "terminal-home-selection-ends-first"
	ctx, cancel := context.WithTimeout(cliproxyexecutor.WithDownstreamWebsocket(context.Background()), 20*time.Second)
	defer cancel()
	opts := cliproxyexecutor.Options{
		Stream:         true,
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
		Metadata: map[string]any{
			cliproxyexecutor.ExecutionSessionMetadataKey: sessionID,
		},
	}
	request := cliproxyexecutor.Request{Model: "gpt-5-codex", Payload: []byte(`{"model":"gpt-5-codex","input":[]}`)}

	first, errFirst := manager.ExecuteStream(ctx, []string{"codex"}, request, opts)
	if errFirst != nil {
		t.Fatalf("first ExecuteStream() error = %v", errFirst)
	}
	var firstErr error
	for chunk := range first.Chunks {
		if chunk.Err != nil {
			firstErr = chunk.Err
		}
	}
	firstRPOP := dispatcher.calls.Load()
	firstConnections := connections.Load()

	second, errSecond := manager.ExecuteStream(ctx, []string{"codex"}, request, opts)
	if errSecond != nil {
		t.Fatalf("second ExecuteStream() error = %v", errSecond)
	}
	var secondErr error
	for chunk := range second.Chunks {
		if chunk.Err != nil {
			secondErr = chunk.Err
		}
	}
	manager.CloseExecutionSession(sessionID)

	t.Logf("order: first request rpop=%d conns=%d err=%v; total rpop=%d conns=%d reused=%d",
		firstRPOP, firstConnections, firstErr, dispatcher.calls.Load(), connections.Load(), reusedRequests.Load())
	if statusErr, ok := firstErr.(interface{ StatusCode() int }); !ok || statusErr.StatusCode() != http.StatusBadGateway {
		t.Errorf("first stream error = %v (%T), want the upstream 502 delivered in-stream", firstErr, firstErr)
	}
	if firstRPOP != 1 || firstConnections != 1 {
		t.Errorf("first request: Home RPOP calls = %d, connections = %d, want 1 and 1 (no replay after response.created)", firstRPOP, firstConnections)
	}
	if secondErr != nil {
		t.Errorf("second stream error = %v, want nil", secondErr)
	}
	if got := dispatcher.calls.Load() - firstRPOP; got != 1 {
		t.Errorf("second request: Home RPOP calls = %d, want 1 (fresh dispatch after terminal failure)", got)
	}
	if got := reusedRequests.Load(); got != 0 {
		t.Errorf("second request reused an upstream connection %d time(s), want a new connection", got)
	}
}
