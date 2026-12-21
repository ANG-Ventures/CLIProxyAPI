package realtime

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/middleware"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type upstream struct {
	mu       sync.Mutex
	calls    int
	auths    []string
	bodies   []string
	statuses []int // per call; last one repeats
}

func (u *upstream) handler(w http.ResponseWriter, r *http.Request) {
	u.mu.Lock()
	defer u.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	u.auths = append(u.auths, r.Header.Get("Authorization"))
	u.bodies = append(u.bodies, string(body))
	status := http.StatusOK
	if len(u.statuses) > 0 {
		i := u.calls
		if i >= len(u.statuses) {
			i = len(u.statuses) - 1
		}
		status = u.statuses[i]
	}
	u.calls++
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if status == http.StatusOK {
		_, _ = w.Write([]byte(`{"value":"xai-secret-test","expires_at":1797890000}`))
		return
	}
	_, _ = w.Write([]byte(`{"error":"denied"}`))
}

type rig struct {
	router   *gin.Engine
	up       *upstream
	fallback *[]string
}

func newRig(t *testing.T, pin string, seats ...*auth.Auth) rig {
	t.Helper()
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{}
	cfg.XAI.RealtimeMintAuth = pin
	manager := auth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(executor.NewXAIExecutor(cfg))
	for _, s := range seats {
		if _, err := manager.Register(context.Background(), s); err != nil {
			t.Fatalf("register %s: %v", s.ID, err)
		}
	}
	up := &upstream{}
	srv := httptest.NewServer(http.HandlerFunc(up.handler))
	t.Cleanup(srv.Close)
	m := NewMinter(manager, func() *config.Config { return cfg })
	m.upstreamURL = srv.URL + "/v1/realtime/client_secrets"
	var fallbackBodies []string
	fallback := func(c *gin.Context) {
		b, _ := io.ReadAll(c.Request.Body)
		fallbackBodies = append(fallbackBodies, string(b))
		c.JSON(http.StatusTeapot, gin.H{"codex": true})
	}
	router := gin.New()
	router.POST("/v1/realtime/client_secrets", m.Dispatch(fallback))
	return rig{router: router, up: up, fallback: &fallbackBodies}
}

func (r rig) post(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/realtime/client_secrets", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.router.ServeHTTP(rec, req)
	return rec
}

func oauthSeat(id, email string) *auth.Auth {
	return &auth.Auth{ID: id, Provider: "xai", Status: auth.StatusActive,
		Metadata: map[string]any{"type": "xai", "auth_kind": "oauth", "access_token": "oauth-" + id, "email": email}}
}

const grokBody = `{"model":"grok-voice-3.0","expires_after":{"seconds":120}}`

func TestNonGrokModelGoesToCodexWithBodyIntact(t *testing.T) {
	r := newRig(t, "alex@example.com", oauthSeat("xai-alex.json", "alex@example.com"))
	body := `{"session":{"type":"realtime","model":"gpt-realtime"}}`
	rec := r.post(t, body)
	if rec.Code != http.StatusTeapot || len(*r.fallback) != 1 || (*r.fallback)[0] != body {
		t.Fatalf("code=%d fallback=%v", rec.Code, *r.fallback)
	}
	if r.up.calls != 0 {
		t.Fatalf("upstream called %d times", r.up.calls)
	}
	rec = r.post(t, "")
	if rec.Code != http.StatusTeapot || len(*r.fallback) != 2 {
		t.Fatalf("empty body: code=%d", rec.Code)
	}
}

func TestMintFromPinnedOAuthSeat(t *testing.T) {
	r := newRig(t, "ALEX@example.com", oauthSeat("xai-alex.json", "alex@example.com"), oauthSeat("xai-kyz.json", "kyz@example.com"))
	rec := r.post(t, grokBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("cache-control=%q", rec.Header().Get("Cache-Control"))
	}
	var got map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if got["value"] != "xai-secret-test" {
		t.Fatalf("body=%s", rec.Body.String())
	}
	if r.up.calls != 1 || r.up.auths[0] != "Bearer oauth-xai-alex.json" {
		t.Fatalf("upstream auths=%v", r.up.auths)
	}
	if r.up.bodies[0] != `{"expires_after":{"seconds":120}}` {
		t.Fatalf("upstream body=%s", r.up.bodies[0])
	}
}

func TestSessionModelAlsoRoutesAndDefaultTTL(t *testing.T) {
	r := newRig(t, "xai-alex.json", oauthSeat("xai-alex.json", "alex@example.com"))
	rec := r.post(t, `{"session":{"model":"grok-voice-3.0"}}`)
	if rec.Code != http.StatusOK || r.up.bodies[0] != `{"expires_after":{"seconds":120}}` {
		t.Fatalf("code=%d bodies=%v", rec.Code, r.up.bodies)
	}
}

func TestUnsetPinIsOff(t *testing.T) {
	r := newRig(t, "", oauthSeat("xai-alex.json", "alex@example.com"))
	rec := r.post(t, grokBody)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "xai_realtime_mint_not_configured") {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	if r.up.calls != 0 {
		t.Fatalf("upstream called")
	}
}

func TestAPIKeySeatIsRefused(t *testing.T) {
	keySeat := &auth.Auth{ID: "xai-key", Provider: "xai", Status: auth.StatusActive, Label: "alex@example.com",
		Attributes: map[string]string{"api_key": "xai-metered"}}
	r := newRig(t, "alex@example.com", keySeat)
	rec := r.post(t, grokBody)
	if rec.Code != http.StatusForbidden || r.up.calls != 0 {
		t.Fatalf("code=%d calls=%d body=%s", rec.Code, r.up.calls, rec.Body.String())
	}
	// an OAuth login that ALSO carries an api_key would put the key on the wire: refused too
	mixed := oauthSeat("xai-alex.json", "alex@example.com")
	mixed.Attributes = map[string]string{"api_key": "xai-metered"}
	r = newRig(t, "alex@example.com", mixed)
	rec = r.post(t, grokBody)
	if rec.Code != http.StatusForbidden || r.up.calls != 0 {
		t.Fatalf("mixed: code=%d calls=%d", rec.Code, r.up.calls)
	}
}

func TestDisabledSeatStillMints(t *testing.T) {
	seat := oauthSeat("xai-alex.json", "alex@example.com")
	seat.Disabled = true
	seat.Status = auth.StatusDisabled
	r := newRig(t, "alex@example.com", seat)
	rec := r.post(t, grokBody)
	if rec.Code != http.StatusOK || r.up.calls != 1 {
		t.Fatalf("code=%d calls=%d body=%s", rec.Code, r.up.calls, rec.Body.String())
	}
}

func TestAmbiguousOrMissingPinRefuses(t *testing.T) {
	r := newRig(t, "same@example.com", oauthSeat("a.json", "same@example.com"), oauthSeat("b.json", "same@example.com"))
	if rec := r.post(t, grokBody); rec.Code != http.StatusServiceUnavailable || r.up.calls != 0 {
		t.Fatalf("ambiguous: code=%d", rec.Code)
	}
	r = newRig(t, "nobody@example.com", oauthSeat("a.json", "a@example.com"))
	if rec := r.post(t, grokBody); rec.Code != http.StatusServiceUnavailable || r.up.calls != 0 {
		t.Fatalf("missing: code=%d", rec.Code)
	}
}

func TestTTLBounds(t *testing.T) {
	r := newRig(t, "alex@example.com", oauthSeat("xai-alex.json", "alex@example.com"))
	for _, s := range []string{"5", "301"} {
		rec := r.post(t, `{"model":"grok-voice-3.0","expires_after":{"seconds":`+s+`}}`)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("ttl %s: code=%d", s, rec.Code)
		}
	}
	if r.up.calls != 0 {
		t.Fatalf("upstream called")
	}
}

func TestUpstreamRefusalIsPassedThroughAfterOneRetry(t *testing.T) {
	r := newRig(t, "alex@example.com", oauthSeat("xai-alex.json", "alex@example.com"))
	r.up.statuses = []int{http.StatusUnauthorized}
	rec := r.post(t, grokBody)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	if r.up.calls > 2 {
		t.Fatalf("upstream called %d times; at most one retry", r.up.calls)
	}
}

func TestCustomAuthHeaderSeatIsRefused(t *testing.T) {
	// the executor applies header:* attributes after the OAuth bearer, so either would replace it on the wire
	for _, name := range []string{"Authorization", "authorization", "X-Api-Key"} {
		seat := oauthSeat("xai-alex.json", "alex@example.com")
		seat.Attributes = map[string]string{"header:" + name: "Bearer metered-test-key", "header:X-Other": "ok"}
		r := newRig(t, "alex@example.com", seat)
		rec := r.post(t, grokBody)
		if rec.Code != http.StatusForbidden || r.up.calls != 0 {
			t.Fatalf("%s: code=%d calls=%d auths=%v", name, rec.Code, r.up.calls, r.up.auths)
		}
	}
	// any other custom header is left alone and the seat still mints with its OAuth bearer
	seat := oauthSeat("xai-alex.json", "alex@example.com")
	seat.Attributes = map[string]string{"header:X-Other": "ok"}
	r := newRig(t, "alex@example.com", seat)
	if rec := r.post(t, grokBody); rec.Code != http.StatusOK || r.up.auths[0] != "Bearer oauth-xai-alex.json" {
		t.Fatalf("other header: code=%d auths=%v", rec.Code, r.up.auths)
	}
}

func TestMintedSecretStaysOutOfRequestLog(t *testing.T) {
	assertSecretNotLogged(t, grokBody)
}

// A "stream": true hint in the request must not send the mint answer down the logger's streaming path.
func TestMintedSecretStaysOutOfRequestLogWithStreamHint(t *testing.T) {
	assertSecretNotLogged(t, `{"model":"grok-voice-3.0","stream":true}`)
}

func assertSecretNotLogged(t *testing.T, body string) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{}
	cfg.XAI.RealtimeMintAuth = "alex@example.com"
	manager := auth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(executor.NewXAIExecutor(cfg))
	if _, err := manager.Register(context.Background(), oauthSeat("xai-alex.json", "alex@example.com")); err != nil {
		t.Fatal(err)
	}
	up := &upstream{}
	srv := httptest.NewServer(http.HandlerFunc(up.handler))
	t.Cleanup(srv.Close)
	m := NewMinter(manager, func() *config.Config { return cfg })
	m.upstreamURL = srv.URL + "/v1/realtime/client_secrets"

	logsDir := t.TempDir()
	router := gin.New()
	router.Use(middleware.RequestLoggingMiddleware(logging.NewFileRequestLogger(true, logsDir, "", 10)))
	router.POST("/v1/realtime/client_secrets", m.Dispatch(func(c *gin.Context) { c.Status(http.StatusTeapot) }))

	req := httptest.NewRequest(http.MethodPost, "/v1/realtime/client_secrets", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"xai-secret-test"`) {
		t.Fatalf("caller must still get the secret: code=%d body=%s", rec.Code, rec.Body.String())
	}

	entries, err := os.ReadDir(logsDir)
	if err != nil {
		t.Fatal(err)
	}
	var logged []byte
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".log") {
			continue
		}
		b, errRead := os.ReadFile(filepath.Join(logsDir, e.Name()))
		if errRead != nil {
			t.Fatal(errRead)
		}
		logged = append(logged, b...)
	}
	if len(logged) == 0 {
		t.Fatalf("no request log written in %s (entries %v)", logsDir, entries)
	}
	if strings.Contains(string(logged), "xai-secret-test") {
		t.Fatalf("minted secret reached the request log:\n%s", logged)
	}
	if !strings.Contains(string(logged), redactedValue) {
		t.Fatalf("request log lacks the redacted response:\n%s", logged)
	}
}

func TestRedactSecret(t *testing.T) {
	cases := [][2]string{
		{`{"value":"s1","expires_at":5}`, `{"expires_at":5,"value":"[redacted]"}`},
		{`{"client_secret":{"value":"s2","expires_at":5}}`, `{"client_secret":{"expires_at":5,"value":"[redacted]"}}`},
		{`{"error":"denied"}`, `{"error":"denied"}`},
		{`not json s3`, `{"redacted":"xai realtime mint response withheld from the request log"}`},
		{`{"client_secret":"s4"}`, `{"client_secret":"[redacted]"}`},
	}
	for _, tc := range cases {
		in, want := tc[0], tc[1]
		if got := string(redactSecret([]byte(in))); got != want {
			t.Fatalf("redactSecret(%s) = %s, want %s", in, got, want)
		}
	}
}
