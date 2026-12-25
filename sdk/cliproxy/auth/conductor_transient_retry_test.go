package auth

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// transientDropError mirrors the codex executor's incomplete-stream error: a
// request-scoped 408 that the upstream produced by closing the stream before
// response.completed. It may be retried on another login.
type transientDropError struct{ code int }

func (e transientDropError) Error() string {
	return "stream error: stream disconnected before completion: stream closed before response.completed"
}
func (e transientDropError) StatusCode() int     { return e.code }
func (transientDropError) IsRequestScoped() bool { return true }
func (transientDropError) RetryElsewhere() bool  { return true }

// requestFaultError is a request-scoped client fault (never retried elsewhere).
type requestFaultError struct{}

func (requestFaultError) Error() string         { return "invalid_request_error: bad field" }
func (requestFaultError) StatusCode() int       { return http.StatusBadRequest }
func (requestFaultError) IsRequestScoped() bool { return true }

type transientStreamMode int

const (
	transientStreamReturnErr  transientStreamMode = iota // ExecuteStream returns the error (bootstrap-buffered path)
	transientStreamErrChunk                              // first chunk is the error, zero payload bytes
	transientStreamAfterBytes                            // a payload chunk, then the error
	transientStreamEmpty                                 // the stream closes with no chunk at all
)

// transientRetryExecutor fails the first `failures` calls with `failErr`, then succeeds.
type transientRetryExecutor struct {
	identifier string
	failures   int
	failErr    error
	thenErr    error // when set, every failure after the first
	streamMode transientStreamMode

	mu    sync.Mutex
	calls []string
}

func (e *transientRetryExecutor) Identifier() string { return e.identifier }

func (e *transientRetryExecutor) record(id string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls = append(e.calls, id)
	return len(e.calls)
}

func (e *transientRetryExecutor) errFor(call int) error {
	if call > 1 && e.thenErr != nil {
		return e.thenErr
	}
	return e.failErr
}

func (e *transientRetryExecutor) callIDs() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.calls...)
}

func (e *transientRetryExecutor) Execute(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	if n := e.record(auth.ID); n <= e.failures {
		return cliproxyexecutor.Response{}, e.errFor(n)
	}
	return cliproxyexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
}

func (e *transientRetryExecutor) ExecuteStream(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	n := e.record(auth.ID)
	if n > e.failures {
		ch := make(chan cliproxyexecutor.StreamChunk, 1)
		ch <- cliproxyexecutor.StreamChunk{Payload: []byte("data: ok\n\n")}
		close(ch)
		return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
	}
	switch e.streamMode {
	case transientStreamErrChunk:
		ch := make(chan cliproxyexecutor.StreamChunk, 1)
		ch <- cliproxyexecutor.StreamChunk{Err: e.failErr}
		close(ch)
		return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
	case transientStreamAfterBytes:
		ch := make(chan cliproxyexecutor.StreamChunk, 2)
		ch <- cliproxyexecutor.StreamChunk{Payload: []byte("data: partial\n\n")}
		ch <- cliproxyexecutor.StreamChunk{Err: e.failErr}
		close(ch)
		return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
	case transientStreamEmpty:
		ch := make(chan cliproxyexecutor.StreamChunk)
		close(ch)
		return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
	default:
		return nil, e.errFor(n)
	}
}

func (*transientRetryExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	return auth, nil
}

func (e *transientRetryExecutor) CountTokens(_ context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return e.Execute(context.Background(), auth, req, opts)
}

func (*transientRetryExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

func newTransientRetryManager(t *testing.T, requestRetry int, exec *transientRetryExecutor, model string, authIDs ...string) *Manager {
	t.Helper()
	manager := NewManager(nil, nil, nil)
	manager.SetRetryConfig(requestRetry, 20e9, 0)
	manager.RegisterExecutor(exec)
	reg := registry.GetGlobalRegistry()
	for _, id := range authIDs {
		reg.RegisterClient(id, exec.identifier, []*registry.ModelInfo{{ID: model}})
		id := id
		t.Cleanup(func() { reg.UnregisterClient(id) })
		if _, errRegister := manager.Register(context.Background(), &Auth{ID: id, Provider: exec.identifier}); errRegister != nil {
			t.Fatalf("register %s: %v", id, errRegister)
		}
	}
	return manager
}

func drainStream(t *testing.T, result *cliproxyexecutor.StreamResult) ([]string, error) {
	t.Helper()
	if result == nil || result.Chunks == nil {
		t.Fatal("stream result is nil")
	}
	var payloads []string
	var streamErr error
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			streamErr = chunk.Err
			continue
		}
		payloads = append(payloads, string(chunk.Payload))
	}
	return payloads, streamErr
}

func assertTwoDistinctCalls(t *testing.T, calls []string) {
	t.Helper()
	if len(calls) != 2 {
		t.Fatalf("upstream calls = %v, want exactly 2 (one failed, one retried)", calls)
	}
	if calls[0] == calls[1] {
		t.Fatalf("retry reused credential %q, want a different credential: %v", calls[0], calls)
	}
}

// (a) non-streaming: codex 408 drop on one credential, 200 on the other.
func TestTransientRetry_NonStream408RetriesOnOtherCredential(t *testing.T) {
	exec := &transientRetryExecutor{identifier: "transient-retry-a", failures: 1, failErr: transientDropError{code: http.StatusRequestTimeout}}
	manager := newTransientRetryManager(t, 3, exec, "transient-model-a", "tr-a-1", "tr-a-2")

	resp, err := manager.Execute(context.Background(), []string{exec.identifier}, cliproxyexecutor.Request{Model: "transient-model-a"}, cliproxyexecutor.Options{})
	if err != nil {
		t.Fatalf("Execute error = %v, want 200 after retry; calls=%v", err, exec.callIDs())
	}
	if string(resp.Payload) != `{"ok":true}` {
		t.Fatalf("payload = %q", resp.Payload)
	}
	assertTwoDistinctCalls(t, exec.callIDs())
}

// 5xx variants of the transient drop are retried too.
func TestTransientRetry_NonStream5xxRetries(t *testing.T) {
	for _, code := range []int{http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout} {
		exec := &transientRetryExecutor{identifier: "transient-retry-5xx", failures: 1, failErr: transientDropError{code: code}}
		manager := newTransientRetryManager(t, 3, exec, "transient-model-5xx", "tr-5-1", "tr-5-2")
		if _, err := manager.Execute(context.Background(), []string{exec.identifier}, cliproxyexecutor.Request{Model: "transient-model-5xx"}, cliproxyexecutor.Options{}); err != nil {
			t.Fatalf("status %d: Execute error = %v, want success after retry; calls=%v", code, err, exec.callIDs())
		}
		assertTwoDistinctCalls(t, exec.callIDs())
	}
}

// (b) streaming, error before any byte: retried on the other credential.
func TestTransientRetry_StreamZeroBytesRetries(t *testing.T) {
	for name, mode := range map[string]transientStreamMode{"returned-error": transientStreamReturnErr, "error-chunk": transientStreamErrChunk} {
		t.Run(name, func(t *testing.T) {
			exec := &transientRetryExecutor{identifier: "transient-retry-b-" + name, failures: 1, failErr: transientDropError{code: http.StatusRequestTimeout}, streamMode: mode}
			manager := newTransientRetryManager(t, 3, exec, "transient-model-b", "tr-b-1-"+name, "tr-b-2-"+name)

			result, err := manager.ExecuteStream(context.Background(), []string{exec.identifier}, cliproxyexecutor.Request{Model: "transient-model-b"}, cliproxyexecutor.Options{Stream: true})
			if err != nil {
				t.Fatalf("ExecuteStream error = %v, want retried stream; calls=%v", err, exec.callIDs())
			}
			payloads, streamErr := drainStream(t, result)
			if streamErr != nil || len(payloads) != 1 || payloads[0] != "data: ok\n\n" {
				t.Fatalf("stream payloads=%q err=%v, want one ok chunk; calls=%v", payloads, streamErr, exec.callIDs())
			}
			assertTwoDistinctCalls(t, exec.callIDs())
		})
	}
}

// An upstream stream that closes before its first payload (empty_stream) is retried too.
func TestTransientRetry_StreamEmptyRetries(t *testing.T) {
	exec := &transientRetryExecutor{identifier: "transient-retry-empty", failures: 1, streamMode: transientStreamEmpty}
	manager := newTransientRetryManager(t, 3, exec, "transient-model-empty", "tr-empty-1", "tr-empty-2")

	result, err := manager.ExecuteStream(context.Background(), []string{exec.identifier}, cliproxyexecutor.Request{Model: "transient-model-empty"}, cliproxyexecutor.Options{Stream: true})
	if err != nil {
		t.Fatalf("ExecuteStream error = %v, want retried stream; calls=%v", err, exec.callIDs())
	}
	payloads, streamErr := drainStream(t, result)
	if streamErr != nil || len(payloads) != 1 {
		t.Fatalf("stream payloads=%q err=%v, want one ok chunk; calls=%v", payloads, streamErr, exec.callIDs())
	}
	assertTwoDistinctCalls(t, exec.callIDs())
}

// (c) streaming, error after a chunk reached the caller: never retried.
func TestTransientRetry_StreamAfterBytesNotRetried(t *testing.T) {
	exec := &transientRetryExecutor{identifier: "transient-retry-c", failures: 1, failErr: transientDropError{code: http.StatusRequestTimeout}, streamMode: transientStreamAfterBytes}
	manager := newTransientRetryManager(t, 3, exec, "transient-model-c", "tr-c-1", "tr-c-2")

	result, err := manager.ExecuteStream(context.Background(), []string{exec.identifier}, cliproxyexecutor.Request{Model: "transient-model-c"}, cliproxyexecutor.Options{Stream: true})
	if err != nil {
		t.Fatalf("ExecuteStream error = %v, want stream that carries the error", err)
	}
	payloads, streamErr := drainStream(t, result)
	if len(payloads) != 1 || payloads[0] != "data: partial\n\n" || streamErr == nil {
		t.Fatalf("payloads=%q err=%v, want partial chunk then the error", payloads, streamErr)
	}
	if calls := exec.callIDs(); len(calls) != 1 {
		t.Fatalf("upstream calls = %v, want 1 (no retry after first byte)", calls)
	}
}

// (d) a 400 request fault is never retried.
func TestTransientRetry_400NotRetried(t *testing.T) {
	exec := &transientRetryExecutor{identifier: "transient-retry-d", failures: 1, failErr: requestFaultError{}}
	manager := newTransientRetryManager(t, 3, exec, "transient-model-d", "tr-d-1", "tr-d-2")

	if _, err := manager.Execute(context.Background(), []string{exec.identifier}, cliproxyexecutor.Request{Model: "transient-model-d"}, cliproxyexecutor.Options{}); err == nil {
		t.Fatal("Execute error = nil, want the 400")
	}
	if calls := exec.callIDs(); len(calls) != 1 {
		t.Fatalf("upstream calls = %v, want 1", calls)
	}
}

// (e) request-retry 0 disables the transient retry.
func TestTransientRetry_RequestRetryZeroDisables(t *testing.T) {
	exec := &transientRetryExecutor{identifier: "transient-retry-e", failures: 1, failErr: transientDropError{code: http.StatusRequestTimeout}}
	manager := newTransientRetryManager(t, 0, exec, "transient-model-e", "tr-e-1", "tr-e-2")

	_, err := manager.Execute(context.Background(), []string{exec.identifier}, cliproxyexecutor.Request{Model: "transient-model-e"}, cliproxyexecutor.Options{})
	if err == nil || statusCodeFromError(err) != http.StatusRequestTimeout {
		t.Fatalf("Execute error = %v, want the 408 surfaced", err)
	}
	if calls := exec.callIDs(); len(calls) != 1 {
		t.Fatalf("upstream calls = %v, want 1", calls)
	}
}

// The retry budget is request-retry: with every credential dropping, attempts stop at 1+N.
func TestTransientRetry_BudgetBoundedByRequestRetry(t *testing.T) {
	exec := &transientRetryExecutor{identifier: "transient-retry-f", failures: 100, failErr: transientDropError{code: http.StatusRequestTimeout}}
	manager := newTransientRetryManager(t, 2, exec, "transient-model-f", "tr-f-1", "tr-f-2", "tr-f-3", "tr-f-4", "tr-f-5")

	_, err := manager.Execute(context.Background(), []string{exec.identifier}, cliproxyexecutor.Request{Model: "transient-model-f"}, cliproxyexecutor.Options{})
	if err == nil || statusCodeFromError(err) != http.StatusRequestTimeout {
		t.Fatalf("Execute error = %v, want the 408 after the budget", err)
	}
	if calls := exec.callIDs(); len(calls) != 3 {
		t.Fatalf("upstream calls = %v, want 3 (1 + request-retry 2)", calls)
	}
}

// With one login the retry reuses it instead of failing the pick.
func TestTransientRetry_OnlyLoginIsReused(t *testing.T) {
	for name, run := range transientRetryRunners {
		t.Run(name, func(t *testing.T) {
			exec := &transientRetryExecutor{identifier: "transient-retry-g-" + name, failures: 1, failErr: transientDropError{code: http.StatusRequestTimeout}}
			manager := newTransientRetryManager(t, 1, exec, "transient-model-g", "tr-g-1-"+name)
			if err := run(manager, exec.identifier, "transient-model-g"); err != nil {
				t.Fatalf("error = %v, want success on the same login; calls=%v", err, exec.callIDs())
			}
			if calls := exec.callIDs(); len(calls) != 2 {
				t.Fatalf("upstream calls = %v, want 2", calls)
			}
		})
	}
}

// Every login is tried once before a dropped one is used again.
func TestTransientRetry_EachDropMovesToAFreshLogin(t *testing.T) {
	for name, run := range transientRetryRunners {
		t.Run(name, func(t *testing.T) {
			exec := &transientRetryExecutor{identifier: "transient-retry-h-" + name, failures: 3, failErr: transientDropError{code: http.StatusRequestTimeout}}
			manager := newTransientRetryManager(t, 3, exec, "transient-model-h", "tr-h-1-"+name, "tr-h-2-"+name, "tr-h-3-"+name)
			if err := run(manager, exec.identifier, "transient-model-h"); err != nil {
				t.Fatalf("error = %v, want success on the fourth call; calls=%v", err, exec.callIDs())
			}
			calls := exec.callIDs()
			if len(calls) != 4 || calls[0] == calls[1] || calls[0] == calls[2] || calls[1] == calls[2] {
				t.Fatalf("upstream calls = %v, want three different logins, then a reuse", calls)
			}
		})
	}
}

// A login that dropped is not picked again inside the retry round, so a second,
// different failure does not add calls beyond request-retry.
func TestTransientRetry_DroppedLoginStaysOutOfTheRetryRound(t *testing.T) {
	for name, run := range transientRetryRunners {
		t.Run(name, func(t *testing.T) {
			exec := &transientRetryExecutor{identifier: "transient-retry-i-" + name, failures: 100, failErr: transientDropError{code: http.StatusRequestTimeout}, thenErr: &Error{HTTPStatus: http.StatusInternalServerError, Message: "boom"}}
			manager := newTransientRetryManager(t, 1, exec, "transient-model-i", "tr-i-1-"+name, "tr-i-2-"+name)
			if err := run(manager, exec.identifier, "transient-model-i"); err == nil {
				t.Fatal("error = nil, want the second failure")
			}
			assertTwoDistinctCalls(t, exec.callIDs())
		})
	}
}

// Empty streams on every login retry within the request-retry budget and wait out
// a cooldown only when it fits in max-retry-interval.
func TestTransientRetry_StreamEmptyEverywhere(t *testing.T) {
	prev := transientErrorCooldownSeconds.Load()
	t.Cleanup(func() { transientErrorCooldownSeconds.Store(prev) })
	for _, tc := range []struct {
		name            string
		logins, retries int
		cooldownSeconds int64
		wantCalls       int
	}{
		{"no cooldown, one login", 1, 2, -1, 3},
		{"no cooldown, two logins", 2, 2, -1, 6},
		{"cooldown fits the wait", 1, 1, 1, 2},
		{"cooldown exceeds the wait", 2, 2, 60, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transientErrorCooldownSeconds.Store(tc.cooldownSeconds)
			exec := &transientRetryExecutor{identifier: fmt.Sprintf("transient-retry-j-%d-%d", tc.logins, tc.cooldownSeconds), failures: 100, streamMode: transientStreamEmpty}
			ids := []string{exec.identifier + "-a", exec.identifier + "-b"}[:tc.logins]
			manager := newTransientRetryManager(t, tc.retries, exec, "transient-model-j", ids...)
			if err := transientRetryRunners["stream"](manager, exec.identifier, "transient-model-j"); err == nil {
				t.Fatal("error = nil, want empty_stream")
			}
			if calls := exec.callIDs(); len(calls) != tc.wantCalls {
				t.Fatalf("upstream calls = %v, want %d", calls, tc.wantCalls)
			}
		})
	}
}

// When the retry round picks a login whose upstream models are all cooling, that login
// is skipped without a call, and the login that dropped the request is reused.
func TestTransientRetry_DroppedLoginReusedAfterModellessPick(t *testing.T) {
	const alias = "transient-model-k"
	for name, run := range transientRetryRunners {
		t.Run(name, func(t *testing.T) {
			exec := &transientRetryExecutor{identifier: openAICompatPoolProviderKey, failures: 1, failErr: transientDropError{code: http.StatusRequestTimeout}}
			manager := NewManager(nil, &FillFirstSelector{}, nil)
			manager.SetRetryConfig(1, 20*time.Second, 0)
			manager.SetConfig(&internalconfig.Config{OpenAICompatibility: []internalconfig.OpenAICompatibility{{
				Name:   "pool",
				Models: []internalconfig.OpenAICompatibilityModel{{Name: "up-1", Alias: alias}, {Name: "up-2", Alias: alias}},
			}}})
			manager.RegisterExecutor(exec)
			dropped, modelless := "tr-k-a-"+name, "tr-k-b-"+name
			for id, priority := range map[string]string{dropped: "2", modelless: "1"} {
				auth := &Auth{ID: id, Provider: openAICompatPoolProviderKey, Status: StatusActive, Attributes: map[string]string{
					"api_key": "test-key", "compat_name": "pool", "provider_key": openAICompatPoolProviderKey, "priority": priority,
				}}
				if id == modelless {
					until := time.Now().Add(time.Hour)
					auth.ModelStates = map[string]*ModelState{
						"up-1": {Status: StatusError, Unavailable: true, NextRetryAfter: until},
						"up-2": {Status: StatusError, Unavailable: true, NextRetryAfter: until},
					}
				}
				registry.GetGlobalRegistry().RegisterClient(id, openAICompatPoolProviderKey, []*registry.ModelInfo{{ID: alias}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
				if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
					t.Fatalf("register %s: %v", id, errRegister)
				}
			}
			modellessAuth, _ := manager.GetByID(modelless)
			if models, _ := manager.preparedExecutionModels(modellessAuth, alias); len(models) != 0 {
				t.Fatalf("models on %s = %v, want none usable", modelless, models)
			}

			err := run(manager, openAICompatPoolProviderKey, alias)
			if calls := exec.callIDs(); err != nil || len(calls) != 2 || calls[0] != dropped || calls[1] != dropped {
				t.Fatalf("calls=%v err=%v, want [%s %s] and success", calls, err, dropped, dropped)
			}
		})
	}
}

// The dropped logins are released once per round. Releasing them again would loop when
// the reused login is skipped too.
func TestTransientRetry_DroppedLoginReleasedOncePerRound(t *testing.T) {
	exec := &transientRetryExecutor{identifier: "transient-retry-l"}
	manager := newTransientRetryManager(t, 1, exec, "transient-model-l", "tr-l-1")
	ctx := withRequestAttemptedAuths(context.Background())
	recordRequestDroppedAuths(ctx, map[string]struct{}{"tr-l-1": {}})

	tried := map[string]struct{}{}
	dropped := excludeDroppedLogins(ctx, tried)
	pick := func() (*Auth, error) {
		auth, _, _, err := manager.pickNextMixedAvoidingDropped(ctx, []string{exec.identifier}, "transient-model-l", cliproxyexecutor.Options{}, tried, nil, &dropped)
		return auth, err
	}
	auth, err := pick()
	if err != nil || auth.ID != "tr-l-1" {
		t.Fatalf("first pick = %v, %v, want the dropped login", auth, err)
	}
	tried[auth.ID] = struct{}{}
	if auth, err = pick(); err == nil {
		t.Fatalf("second pick = %s, want an error", auth.ID)
	}
}

var transientRetryRunners = map[string]func(*Manager, string, string) error{
	"execute": func(m *Manager, provider, model string) error {
		_, err := m.Execute(context.Background(), []string{provider}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
		return err
	},
	"count": func(m *Manager, provider, model string) error {
		_, err := m.ExecuteCount(context.Background(), []string{provider}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
		return err
	},
	"stream": func(m *Manager, provider, model string) error {
		result, err := m.ExecuteStream(context.Background(), []string{provider}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{Stream: true})
		if err != nil {
			return err
		}
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				err = chunk.Err
			}
		}
		return err
	},
}
