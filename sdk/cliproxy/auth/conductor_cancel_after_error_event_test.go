package auth

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// cancelAfterErrorEventErr is the terminal error an executor sends after it has
// streamed the upstream's error event. errorEvent selects whether it carries the
// UpstreamErrorEventError marker.
type cancelAfterErrorEventErr struct {
	errorEvent bool
}

func (cancelAfterErrorEventErr) Error() string {
	return `{"type":"error","error":{"type":"api_error","message":"upstream error event"}}`
}
func (cancelAfterErrorEventErr) StatusCode() int              { return http.StatusBadGateway }
func (e cancelAfterErrorEventErr) IsUpstreamErrorEvent() bool { return e.errorEvent }

// cancelAfterErrorEventExecutor streams a content chunk and the upstream's error
// event, then holds the terminal error until the caller has canceled. The send
// ignores ctx, like a frame the executor already read, so every run reaches the
// conductor with the request context canceled before the error arrives.
type cancelAfterErrorEventExecutor struct {
	canceled <-chan struct{}
	err      error
}

func (*cancelAfterErrorEventExecutor) Identifier() string { return "cancel-after-error-event" }

func (*cancelAfterErrorEventExecutor) Execute(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, errors.New("not implemented")
}

func (e *cancelAfterErrorEventExecutor) ExecuteStream(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	chunks := make(chan cliproxyexecutor.StreamChunk)
	go func() {
		defer close(chunks)
		chunks <- cliproxyexecutor.StreamChunk{Payload: []byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\"}\n\n")}
		chunks <- cliproxyexecutor.StreamChunk{Payload: []byte("event: error\ndata: " + e.err.Error() + "\n\n")}
		<-e.canceled
		chunks <- cliproxyexecutor.StreamChunk{Err: e.err}
	}()
	return &cliproxyexecutor.StreamResult{Chunks: chunks}, nil
}

func (*cancelAfterErrorEventExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	return auth, nil
}

func (*cancelAfterErrorEventExecutor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, errors.New("not implemented")
}

func (*cancelAfterErrorEventExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, errors.New("not implemented")
}

type cancelAfterErrorEventHook struct {
	NoopHook
	authID  string
	results chan Result
}

func (h *cancelAfterErrorEventHook) OnResult(_ context.Context, result Result) {
	if result.AuthID != h.authID {
		return
	}
	select {
	case h.results <- result:
	default:
	}
}

// runCancelAfterErrorEvent drives one stream through the manager: the caller
// cancels as soon as it reads the error event, and only then does the executor
// hand the terminal error to the conductor. It returns the result recorded for
// the auth (nil when none) and the auth's counters.
func runCancelAfterErrorEvent(t *testing.T, streamErr error, waitForResult time.Duration) (*Result, *Auth) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	canceled := make(chan struct{})
	model := "cancel-after-error-event-model-" + uuid.NewString()
	auth := &Auth{ID: "cancel-after-error-event-auth-" + uuid.NewString(), Provider: "cancel-after-error-event", Status: StatusActive}
	hook := &cancelAfterErrorEventHook{authID: auth.ID, results: make(chan Result, 1)}
	manager := NewManager(nil, nil, hook)
	manager.SetRetryConfig(0, 0, 0)
	manager.RegisterExecutor(&cancelAfterErrorEventExecutor{canceled: canceled, err: streamErr})
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("Register() error = %v", errRegister)
	}

	streamResult, errStream := manager.ExecuteStream(ctx, []string{auth.Provider}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{Stream: true})
	if errStream != nil {
		t.Fatalf("ExecuteStream() error = %v", errStream)
	}
	sawErrorEvent := false
	for chunk := range streamResult.Chunks {
		if !sawErrorEvent && bytes.Contains(chunk.Payload, []byte("event: error")) {
			sawErrorEvent = true
			cancel()
			close(canceled)
		}
	}
	if !sawErrorEvent {
		t.Fatal("stream ended without forwarding the error event")
	}

	var recorded *Result
	select {
	case res := <-hook.results:
		recorded = &res
	case <-time.After(waitForResult):
	}
	current, ok := manager.GetByID(auth.ID)
	if !ok || current == nil {
		t.Fatalf("GetByID(%q) did not return auth", auth.ID)
	}
	return recorded, current
}

// A caller that cancels right after reading the upstream's error event must not
// hide that upstream failure: the conductor records the failed Result whether
// the terminal error reaches it before or after it notices the cancellation.
func TestCancelAfterUpstreamErrorEventRecordsFailure(t *testing.T) {
	res, current := runCancelAfterErrorEvent(t, cancelAfterErrorEventErr{errorEvent: true}, 5*time.Second)
	if res == nil {
		t.Fatalf("no conductor result recorded after cancel following the error event (failed=%d)", current.Failed)
	}
	if res.Success || res.Error == nil || res.Error.HTTPStatus != http.StatusBadGateway {
		t.Fatalf("conductor result = %+v, want failure with HTTP 502", res)
	}
	if current.Failed != 1 || current.Success != 0 {
		t.Fatalf("auth counters = (Success=%d, Failed=%d), want (0, 1)", current.Success, current.Failed)
	}
}

// The marker is what separates an upstream error event from a transport error
// caused by the cancel itself: an unmarked error after cancel stays unrecorded,
// as before.
func TestCancelAfterUnmarkedStreamErrorStaysUnrecorded(t *testing.T) {
	res, current := runCancelAfterErrorEvent(t, cancelAfterErrorEventErr{errorEvent: false}, 200*time.Millisecond)
	if res != nil {
		t.Fatalf("conductor recorded %+v for an unmarked error after cancel, want nothing", res)
	}
	if current.Failed != 0 || current.Unavailable {
		t.Fatalf("auth failed=%d unavailable=%v after an unmarked error following cancel, want 0/false", current.Failed, current.Unavailable)
	}
}
