package executor

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/contentalias"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// ownershipAnswer is what the conductor does with one failure: whether the login
// that returned it is blamed (error recorded on it), whether the request then
// moves to the other login, and whether the first login is put in cooldown.
type ownershipAnswer struct {
	blame, retryElsewhere, cooldown bool
}

// ownershipExecutor returns err on its first call and succeeds afterwards. A nil
// err on a stream closes the stream without a payload.
type ownershipExecutor struct {
	id  string
	err error

	mu    sync.Mutex
	calls []string
}

func (e *ownershipExecutor) Identifier() string { return e.id }

func (e *ownershipExecutor) first(auth *cliproxyauth.Auth) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls = append(e.calls, auth.ID)
	return len(e.calls) == 1
}

func (e *ownershipExecutor) Execute(_ context.Context, auth *cliproxyauth.Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	if e.first(auth) {
		return cliproxyexecutor.Response{}, e.err
	}
	return cliproxyexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
}

func (e *ownershipExecutor) ExecuteStream(_ context.Context, auth *cliproxyauth.Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	ch := make(chan cliproxyexecutor.StreamChunk, 1)
	if !e.first(auth) {
		ch <- cliproxyexecutor.StreamChunk{Payload: []byte("data: ok\n\n")}
	} else if e.err != nil {
		ch <- cliproxyexecutor.StreamChunk{Err: e.err}
	}
	close(ch)
	return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
}

func (e *ownershipExecutor) CountTokens(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return e.Execute(ctx, auth, req, opts)
}

func (*ownershipExecutor) Refresh(_ context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	return auth, nil
}

func (*ownershipExecutor) HttpRequest(context.Context, *cliproxyauth.Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

// observeOwnership runs one request over two logins and reads the answer from the
// conductor's behaviour, not from the error's marker methods.
func observeOwnership(t *testing.T, name, mode string, err error) ownershipAnswer {
	t.Helper()
	id := "ownership-" + strings.ToLower(strings.NewReplacer(" ", "-", "/", "-").Replace(name+"-"+mode))
	model := id + "-model"
	exec := &ownershipExecutor{id: id, err: err}
	manager := cliproxyauth.NewManager(nil, nil, nil)
	manager.SetRetryConfig(1, time.Millisecond, 0)
	manager.RegisterExecutor(exec)
	for _, authID := range []string{id + "-1", id + "-2"} {
		registry.GetGlobalRegistry().RegisterClient(authID, id, []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })
		if _, errRegister := manager.Register(context.Background(), &cliproxyauth.Auth{ID: authID, Provider: id}); errRegister != nil {
			t.Fatalf("register: %v", errRegister)
		}
	}
	req := cliproxyexecutor.Request{Model: model}
	switch mode {
	case "stream":
		result, errStream := manager.ExecuteStream(context.Background(), []string{id}, req, cliproxyexecutor.Options{Stream: true})
		if errStream == nil {
			for range result.Chunks {
			}
		}
	case "count":
		_, _ = manager.ExecuteCount(context.Background(), []string{id}, req, cliproxyexecutor.Options{})
	default:
		_, _ = manager.Execute(context.Background(), []string{id}, req, cliproxyexecutor.Options{})
	}

	exec.mu.Lock()
	calls := slices.Clone(exec.calls)
	exec.mu.Unlock()
	if len(calls) == 0 {
		t.Fatal("executor was never called")
	}
	failed, ok := manager.GetByID(calls[0])
	if !ok {
		t.Fatalf("login %q is gone", calls[0])
	}
	var got ownershipAnswer
	got.retryElsewhere = len(calls) > 1 && calls[1] != calls[0]
	got.blame = failed.LastError != nil
	got.cooldown = !failed.NextRetryAfter.IsZero()
	for _, state := range failed.ModelStates {
		got.blame = got.blame || state.LastError != nil
		got.cooldown = got.cooldown || !state.NextRetryAfter.IsZero()
	}
	return got
}

// TestErrorOwnershipTable freezes the conductor's answer for every error type the
// fork owns. A row changes only when the policy for that failure is meant to change.
func TestErrorOwnershipTable(t *testing.T) {
	upstreamEvent := func(kind string) error {
		return contentalias.UpstreamStreamErrorFromEvent([]byte(`{"type":"error","error":{"type":"` + kind + `","message":"m"}}`))
	}
	cases := []struct {
		name string
		err  error
		want ownershipAnswer
	}{
		{"codex stream dropped early", newCodexIncompleteStreamError(), ownershipAnswer{retryElsewhere: true}},
		{"codex stream ended with no output", newCodexEmptyIncompleteStreamError(), ownershipAnswer{}},
		{"alias local failure", contentalias.Error("json"), ownershipAnswer{}},
		{"alias http 400", dpxAliasHTTPError{code: 400, msg: `{"error":{"message":"m"}}`}, ownershipAnswer{}},
		{"alias http 401", dpxAliasHTTPError{code: 401, msg: `{"error":{"message":"m"}}`}, ownershipAnswer{}},
		{"alias http 403", dpxAliasHTTPError{code: 403, msg: `{"error":{"message":"m"}}`}, ownershipAnswer{}},
		{"alias http 404", dpxAliasHTTPError{code: 404, msg: `{"error":{"message":"m"}}`}, ownershipAnswer{}},
		{"alias http 408", dpxAliasHTTPError{code: 408, msg: `{"error":{"message":"m"}}`}, ownershipAnswer{}},
		{"alias http 429", dpxAliasHTTPError{code: 429, msg: `{"error":{"message":"m"}}`}, ownershipAnswer{}},
		{"alias http 500", dpxAliasHTTPError{code: 500, msg: `{"error":{"message":"m"}}`}, ownershipAnswer{}},
		{"alias http 502", dpxAliasHTTPError{code: 502, msg: `{"error":{"message":"m"}}`}, ownershipAnswer{}},
		{"alias http 503", dpxAliasHTTPError{code: 503, msg: `{"error":{"message":"m"}}`}, ownershipAnswer{}},
		{"alias http 504", dpxAliasHTTPError{code: 504, msg: `{"error":{"message":"m"}}`}, ownershipAnswer{}},
		{"alias http 529", dpxAliasHTTPError{code: 529, msg: `{"error":{"message":"m"}}`}, ownershipAnswer{}},
		{"alias event overloaded_error", upstreamEvent("overloaded_error"), ownershipAnswer{}},
		{"alias event api_error", upstreamEvent("api_error"), ownershipAnswer{}},
		{"alias event rate_limit_error", upstreamEvent("rate_limit_error"), ownershipAnswer{}},
		{"alias event authentication_error", upstreamEvent("authentication_error"), ownershipAnswer{}},
		{"alias event permission_error", upstreamEvent("permission_error"), ownershipAnswer{}},
		{"alias event not_found_error", upstreamEvent("not_found_error"), ownershipAnswer{}},
		{"alias event invalid_request_error", upstreamEvent("invalid_request_error"), ownershipAnswer{}},
		{"alias event request_too_large", upstreamEvent("request_too_large"), ownershipAnswer{}},
		{"alias event timeout_error", upstreamEvent("timeout_error"), ownershipAnswer{}},
		{"alias event billing_error", upstreamEvent("billing_error"), ownershipAnswer{}},
		{"alias event unknown_error", upstreamEvent("unknown_error"), ownershipAnswer{}},
		// Not ours: shows the probe can report a blamed, cooled login.
		{"control plain http 500", statusErr{code: 500, msg: "boom"}, ownershipAnswer{blame: true, retryElsewhere: true, cooldown: true}},
		{"control plain http 429", statusErr{code: 429, msg: "slow down"}, ownershipAnswer{blame: true, retryElsewhere: true, cooldown: true}},
	}
	for _, tc := range cases {
		for _, mode := range []string{"execute", "count", "stream"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				if got := observeOwnership(t, tc.name, mode, tc.err); got != tc.want {
					t.Fatalf("got %+v, want %+v", got, tc.want)
				}
			})
		}
	}
	// A stream that closes before its first payload becomes the conductor's own
	// empty_stream error, so it only exists on the stream path.
	t.Run("empty_stream/stream", func(t *testing.T) {
		want := ownershipAnswer{blame: true, retryElsewhere: true, cooldown: true}
		if got := observeOwnership(t, "empty stream", "stream", nil); got != want {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})
}
