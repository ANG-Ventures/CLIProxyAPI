package handlers

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// modelCaseUpstream behaves like the live codex / xai upstreams on
// 2026-12-15: it serves only the exact catalogue spelling and refuses any
// other spelling with that provider's own wording.
type modelCaseUpstream struct {
	id       string
	accepted string
	refusal  func(model string) error

	mu   sync.Mutex
	seen []string
}

func (e *modelCaseUpstream) Identifier() string { return e.id }

func (e *modelCaseUpstream) Execute(ctx context.Context, _ *coreauth.Auth, req coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	coreexecutor.MarkUpstreamAttempt(ctx)
	e.mu.Lock()
	e.seen = append(e.seen, req.Model)
	e.mu.Unlock()
	// Real executors strip the thinking suffix before the upstream call.
	if thinking.ParseSuffix(req.Model).ModelName != e.accepted {
		return coreexecutor.Response{}, e.refusal(req.Model)
	}
	return coreexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
}

func (e *modelCaseUpstream) ExecuteStream(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	return nil, errors.New("not implemented")
}

func (e *modelCaseUpstream) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}

func (e *modelCaseUpstream) CountTokens(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, errors.New("not implemented")
}

func (e *modelCaseUpstream) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, errors.New("not implemented")
}

func (e *modelCaseUpstream) models() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.seen...)
}

func codexModelNotSupported(model string) error {
	return &coreauth.Error{
		HTTPStatus: http.StatusBadRequest,
		Message:    `{"error":{"code":"model_not_found","message":"The '` + model + `' model is not supported when using Codex with a ChatGPT account."}}`,
	}
}

func xaiModelDoesNotExist(model string) error {
	return &coreauth.Error{
		HTTPStatus: http.StatusNotFound,
		Message:    `{"error":"The model ` + model + ` does not exist or your team does not have access to it."}`,
	}
}

func newModelCaseHandler(t *testing.T, provider, catalogueID string, refusal func(string) error) (*BaseAPIHandler, *modelCaseUpstream, string) {
	t.Helper()
	return newModelCaseHandlerWithAlias(t, provider, catalogueID, "", refusal)
}

func newModelCaseHandlerWithAlias(t *testing.T, provider, catalogueID, alias string, refusal func(string) error) (*BaseAPIHandler, *modelCaseUpstream, string) {
	t.Helper()
	manager := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
	models := []*registry.ModelInfo{{ID: catalogueID}}
	if alias != "" {
		manager.SetOAuthModelAlias(map[string][]internalconfig.OAuthModelAlias{
			provider: {{Name: catalogueID, Alias: alias}},
		})
		models = append(models, &registry.ModelInfo{ID: alias})
	}
	authID := provider + "-model-case-" + uuid.NewString()
	if _, err := manager.Register(context.Background(), &coreauth.Auth{
		ID:         authID,
		Provider:   provider,
		Status:     coreauth.StatusActive,
		Attributes: map[string]string{coreauth.AttributeAuthKind: coreauth.AuthKindOAuth},
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	registry.GetGlobalRegistry().RegisterClient(authID, provider, models)
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })
	exec := &modelCaseUpstream{id: provider, accepted: catalogueID, refusal: refusal}
	manager.RegisterExecutor(exec)
	return NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager), exec, authID
}

func execModel(h *BaseAPIHandler, model string) *interfaces_ErrorMessage {
	_, _, errMsg := h.ExecuteWithAuthManager(context.Background(), "openai", model, []byte(`{"model":"`+model+`"}`), "")
	if errMsg == nil {
		return nil
	}
	return &interfaces_ErrorMessage{status: errMsg.StatusCode, err: errMsg.Error}
}

type interfaces_ErrorMessage struct {
	status int
	err    error
}

// The 2026-12-15 fault: one request whose model id differed from the
// catalogue id only by letter case went upstream as typed, was refused, and
// the refusal benched the real id on that auth for 12 hours. A name the
// catalogue does not hold in this exact spelling is now answered locally.
func TestWrongCaseModelIDRefusedLocallyAndExactIDServed(t *testing.T) {
	cases := []struct {
		name      string
		provider  string
		catalogue string
		suffix    string
		refusal   func(string) error
	}{
		{"codex_model_not_supported", "codex", "gpt-6.2-sol-mc-" + uuid.NewString()[:8], "", codexModelNotSupported},
		{"xai_model_does_not_exist", "xai", "grok-4.7-mc-" + uuid.NewString()[:8], "", xaiModelDoesNotExist},
		{"codex_thinking_suffix", "codex", "gpt-6.2-sol-mc-" + uuid.NewString()[:8], "(high)", codexModelNotSupported},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, exec, _ := newModelCaseHandler(t, tc.provider, tc.catalogue, tc.refusal)
			wrong := upperASCII(tc.catalogue) + tc.suffix

			first := execModel(h, wrong)
			second := execModel(h, tc.catalogue+tc.suffix)
			if second != nil {
				t.Errorf("exact id %q after a request for %q: status %d err %v (benched by the wrong-case request); upstream saw %q",
					tc.catalogue, wrong, second.status, second.err, exec.models())
			}
			if first == nil || first.status != http.StatusBadRequest || !strings.Contains(first.err.Error(), "model_not_found") {
				t.Errorf("wrong-case id %q: want local 400 model_not_found, got %+v", wrong, first)
			}
			for _, got := range exec.models() {
				if thinking.ParseSuffix(got).ModelName != tc.catalogue {
					t.Errorf("upstream received model %q; only the catalogue spelling %q may go upstream", got, tc.catalogue)
				}
			}
		})
	}
}

// A genuine "this account cannot use this model" answer for the exact
// catalogue id still cools the model down.
func TestExactModelIDModelNotSupportedStillCoolsDown(t *testing.T) {
	catalogue := "gpt-6.2-sol-mc-" + uuid.NewString()[:8]
	h, exec, _ := newModelCaseHandler(t, "codex", catalogue, codexModelNotSupported)
	exec.accepted = "nothing-is-accepted"
	assertExactIDCoolsDown(t, h, exec, catalogue)
}

// A quota 429 for the exact catalogue id still cools the model down.
func TestExactModelIDQuota429StillCoolsDown(t *testing.T) {
	coreauth.SetQuotaCooldownDisabled(false)
	catalogue := "gpt-6.2-sol-mc-" + uuid.NewString()[:8]
	h, exec, _ := newModelCaseHandler(t, "codex", catalogue, func(string) error {
		retry := time.Hour
		return &modelCaseStatusError{status: http.StatusTooManyRequests, msg: "usage_limit_reached: quota exhausted", retryAfter: &retry}
	})
	exec.accepted = "nothing-is-accepted"
	assertExactIDCoolsDown(t, h, exec, catalogue)
}

func assertExactIDCoolsDown(t *testing.T, h *BaseAPIHandler, exec *modelCaseUpstream, catalogue string) {
	t.Helper()
	if first := execModel(h, catalogue); first == nil {
		t.Fatal("first request: want the upstream refusal, got success")
	}
	calls := len(exec.models())
	if calls == 0 {
		t.Fatal("first request never reached upstream")
	}
	if second := execModel(h, catalogue); second == nil {
		t.Fatal("second request: want a cooldown refusal, got success")
	}
	if got := len(exec.models()); got != calls {
		t.Fatalf("second request reached upstream (%d -> %d calls); the exact-id refusal must cool the model down", calls, got)
	}
}

type modelCaseStatusError struct {
	status     int
	msg        string
	retryAfter *time.Duration
}

func (e *modelCaseStatusError) Error() string              { return e.msg }
func (e *modelCaseStatusError) StatusCode() int            { return e.status }
func (e *modelCaseStatusError) RetryAfter() *time.Duration { return e.retryAfter }

// A configured alias still resolves to its target.
func TestModelAliasStillResolves(t *testing.T) {
	target := "gpt-6.2-sol-mc-" + uuid.NewString()[:8]
	alias := "sol-mc-" + uuid.NewString()[:8]
	h, exec, _ := newModelCaseHandlerWithAlias(t, "codex", target, alias, codexModelNotSupported)
	for _, model := range []string{alias, target} {
		if errMsg := execModel(h, model); errMsg != nil {
			t.Fatalf("request %q: status %d err %v; upstream saw %q", model, errMsg.status, errMsg.err, exec.models())
		}
	}
	for _, got := range exec.models() {
		if got != target {
			t.Fatalf("upstream received model %q, want the alias target %q", got, target)
		}
	}
}

// An id the catalogue does not hold is refused locally and never reaches an upstream.
func TestUnknownModelIDNeverReachesUpstream(t *testing.T) {
	catalogue := "gpt-6.2-sol-mc-" + uuid.NewString()[:8]
	h, exec, _ := newModelCaseHandler(t, "codex", catalogue, codexModelNotSupported)
	if errMsg := execModel(h, catalogue+"-nonexistent"); errMsg == nil || errMsg.status != http.StatusBadRequest {
		t.Fatalf("unknown id: want local 400, got %+v", errMsg)
	}
	if n := len(exec.models()); n != 0 {
		t.Fatalf("unknown id reached upstream %d times", n)
	}
	if errMsg := execModel(h, catalogue); errMsg != nil {
		t.Fatalf("exact id after an unknown id: %d %v", errMsg.status, errMsg.err)
	}
}

func upperASCII(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'a' && c <= 'z' {
			b[i] = c - 'a' + 'A'
		}
	}
	return string(b)
}
