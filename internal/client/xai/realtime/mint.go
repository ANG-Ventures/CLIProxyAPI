// Package realtime mints short-lived xAI realtime client secrets for Grok Voice callers.
//
// Fleet route (ANG-Ventures card t_477d617a): POST /v1/realtime/client_secrets with a top-level or
// session model of grok-voice-* returns an xAI ephemeral client secret minted with ONE pinned xAI
// OAuth seat (config xai.realtime-mint-auth). The caller then opens wss://api.x.ai/v1/realtime itself,
// so call audio never passes through this proxy and no long-lived token leaves this host.
//
// Rails:
//   - Only an OAuth seat mints. A seat that carries an API key, or any non-OAuth credential, is refused
//     (403): a metered xAI key is never used for voice.
//   - Off unless xai.realtime-mint-auth is set; unset answers 503 and nothing is sent upstream.
//   - A disabled seat still mints (ruling D: the pool gate disables a seat on its 7-day Grok Build text
//     quota, and that hold must not block a rare fallback call); one log line says so.
//   - The secret is never logged.
package realtime

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const (
	// DefaultUpstreamURL is xAI's client secret endpoint; realtime lives on api.x.ai whatever the seat's chat base.
	DefaultUpstreamURL = "https://api.x.ai/v1/realtime/client_secrets"
	modelPrefix        = "grok-voice"
	defaultTTLSeconds  = 120
	minTTLSeconds      = 10
	maxTTLSeconds      = 300
	maxBodyBytes       = 64 << 10
	upstreamTimeout    = 15 * time.Second
	maxUpstreamBody    = 64 << 10
)

// Minter holds what a mint needs: the auth manager (seat lookup, credential injection, refresh) and the
// live config getter (hot reload of xai.realtime-mint-auth).
type Minter struct {
	authManager *auth.Manager
	config      func() *config.Config
	upstreamURL string
}

// NewMinter builds a Minter. cfg must return the current config (it is read on every request).
func NewMinter(authManager *auth.Manager, cfg func() *config.Config) *Minter {
	return &Minter{authManager: authManager, config: cfg, upstreamURL: DefaultUpstreamURL}
}

type peek struct {
	Model   string `json:"model"`
	Session struct {
		Model string `json:"model"`
	} `json:"session"`
	ExpiresAfter *struct {
		Seconds int64 `json:"seconds"`
	} `json:"expires_after"`
}

// IsGrokVoiceModel reports whether a requested realtime model belongs to this minter.
func IsGrokVoiceModel(model string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(model)), modelPrefix)
}

// Dispatch returns a handler for POST /v1/realtime/client_secrets: grok-voice-* requests mint here, every other
// request goes to fallback (the Codex live handler) with its body untouched.
func (m *Minter) Dispatch(fallback gin.HandlerFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		body, errRead := io.ReadAll(io.LimitReader(c.Request.Body, maxBodyBytes+1))
		if errRead != nil {
			writeError(c, http.StatusBadRequest, "failed to read client secret request", "invalid_request_error", "invalid_request")
			return
		}
		if len(body) > maxBodyBytes {
			writeError(c, http.StatusRequestEntityTooLarge, "client secret request too large", "invalid_request_error", "invalid_request")
			return
		}
		var p peek
		if len(bytes.TrimSpace(body)) > 0 {
			_ = json.Unmarshal(body, &p) // a body the codex handler rejects is still its to reject
		}
		model := p.Model
		if model == "" {
			model = p.Session.Model
		}
		if !IsGrokVoiceModel(model) {
			c.Request.Body = io.NopCloser(bytes.NewReader(body))
			c.Request.ContentLength = int64(len(body))
			fallback(c)
			return
		}
		ttl := int64(defaultTTLSeconds)
		if p.ExpiresAfter != nil && p.ExpiresAfter.Seconds > 0 {
			ttl = p.ExpiresAfter.Seconds
		}
		if ttl < minTTLSeconds || ttl > maxTTLSeconds {
			writeError(c, http.StatusBadRequest, fmt.Sprintf("expires_after.seconds must be between %d and %d", minTTLSeconds, maxTTLSeconds),
				"invalid_request_error", "invalid_expires_after")
			return
		}
		m.mint(c, strings.TrimSpace(model), ttl)
	}
}

func (m *Minter) pinned() string {
	if m == nil || m.config == nil {
		return ""
	}
	cfg := m.config()
	if cfg == nil {
		return ""
	}
	return strings.TrimSpace(cfg.XAI.RealtimeMintAuth)
}

// seat finds the one xai auth named by pin (auth id, file name, label or account email; case-insensitive).
func (m *Minter) seat(pin string) (*auth.Auth, int) {
	var found *auth.Auth
	n := 0
	for _, a := range m.authManager.List() {
		if a == nil || !strings.EqualFold(strings.TrimSpace(a.Provider), "xai") {
			continue
		}
		if seatMatches(a, pin) {
			n++
			found = a
		}
	}
	return found, n
}

func seatMatches(a *auth.Auth, pin string) bool {
	names := []string{a.ID, a.Label, filepath.Base(a.FileName)}
	if a.Metadata != nil {
		if email, ok := a.Metadata["email"].(string); ok {
			names = append(names, email)
		}
	}
	for _, n := range names {
		n = strings.TrimSpace(n)
		if n != "" && n != "." && strings.EqualFold(n, pin) {
			return true
		}
	}
	return false
}

// oauthOnly refuses any seat that could put an API key on the wire: the xai executor prefers attributes.api_key
// over the OAuth access token, so a seat carrying one is refused even if it is also an OAuth login.
func oauthOnly(a *auth.Auth) error {
	if a.AuthKind() != auth.AuthKindOAuth {
		return fmt.Errorf("seat is not an OAuth login (kind %q)", a.AuthKind())
	}
	if a.Attributes != nil && strings.TrimSpace(a.Attributes["api_key"]) != "" {
		return fmt.Errorf("seat carries an API key")
	}
	// the xai executor applies the seat's custom headers AFTER the OAuth bearer, so one of these would replace it
	for k := range a.Attributes {
		if name, ok := strings.CutPrefix(k, "header:"); ok {
			if n := strings.TrimSpace(name); strings.EqualFold(n, "Authorization") || strings.EqualFold(n, "x-api-key") {
				return fmt.Errorf("seat sets a custom %s header", n)
			}
		}
	}
	if a.Metadata == nil {
		return fmt.Errorf("seat has no OAuth token")
	}
	if tok, _ := a.Metadata["access_token"].(string); strings.TrimSpace(tok) == "" {
		return fmt.Errorf("seat has no OAuth token")
	}
	return nil
}

func (m *Minter) mint(c *gin.Context, model string, ttl int64) {
	start := time.Now()
	// set before any status is written: with no Content-Type the request logger infers streaming from a
	// "stream": true in the request body and logs chunks, where the secret redaction below is never read
	c.Header("Content-Type", "application/json")
	if m == nil || m.authManager == nil {
		writeError(c, http.StatusServiceUnavailable, "xai realtime mint unavailable", "server_error", "xai_realtime_mint_unavailable")
		return
	}
	if m.authManager.HomeEnabled() {
		writeError(c, http.StatusNotImplemented, "xai realtime mint is not supported in Home mode", "not_supported_error", "xai_realtime_mint_unsupported")
		return
	}
	pin := m.pinned()
	if pin == "" {
		writeError(c, http.StatusServiceUnavailable, "xai realtime mint is not configured (xai.realtime-mint-auth)", "server_error", "xai_realtime_mint_not_configured")
		return
	}
	seat, n := m.seat(pin)
	if n != 1 {
		log.Warnf("xai realtime mint: pin %q matches %d xai seats; refusing", pin, n)
		writeError(c, http.StatusServiceUnavailable, fmt.Sprintf("xai realtime mint: pinned seat matches %d xai logins", n), "server_error", "xai_realtime_mint_seat")
		return
	}
	if errKind := oauthOnly(seat); errKind != nil {
		log.Warnf("xai realtime mint: seat %s refused: %v", seat.ID, errKind)
		writeError(c, http.StatusForbidden, "xai realtime mint: "+errKind.Error()+"; only an OAuth seat mints", "permission_error", "xai_realtime_mint_not_oauth")
		return
	}
	if seat.Disabled || seat.Status == auth.StatusDisabled {
		log.Infof("xai realtime mint: seat %s is disabled (pool-gate quota hold or operator); minting anyway (t_477d617a ruling D)", seat.ID)
	}
	payload, _ := json.Marshal(map[string]any{"expires_after": map[string]any{"seconds": ttl}})
	ctx, cancel := context.WithTimeout(c.Request.Context(), upstreamTimeout)
	defer cancel()

	status, body, errDo := m.post(ctx, seat, payload)
	refreshed := false
	if errDo == nil && (status == http.StatusUnauthorized || status == http.StatusForbidden) {
		// a token xAI revoked before its expiry looks fresh to the manager; only a forced refresh replaces it
		if fresh, errRefresh := m.authManager.ForceRefreshAuth(ctx, seat.ID); errRefresh == nil && fresh != nil {
			if errKind := oauthOnly(fresh); errKind == nil {
				refreshed = true
				status, body, errDo = m.post(ctx, fresh, payload)
			}
		} else if errRefresh != nil {
			log.Warnf("xai realtime mint: refresh of seat %s after %d failed: %v", seat.ID, status, errRefresh)
		}
	}
	ms := time.Since(start).Milliseconds()
	if errDo != nil {
		log.Warnf("xai realtime mint: seat %s model %s upstream error after %d ms: %v", seat.ID, model, ms, errDo)
		writeError(c, http.StatusBadGateway, "xai realtime mint: upstream unreachable", "server_error", "xai_realtime_mint_upstream")
		return
	}
	log.Infof("xai realtime mint: seat %s model %s ttl %ds status %d refreshed=%t %d ms", seat.ID, model, ttl, status, refreshed, ms)
	// the request logger captures what c.Data writes; give it a copy with the secret blanked (caller gets the real body)
	c.Set(responseBodyOverrideContextKey, redactSecret(body))
	c.Header("Cache-Control", "no-store")
	c.Data(status, "application/json", body)
}

// responseBodyOverrideContextKey is the request logger's response-body override (internal/api/middleware).
const responseBodyOverrideContextKey = "RESPONSE_BODY_OVERRIDE"

const redactedValue = "[redacted]"

// redactSecret returns the mint response with every "value" field (top level and client_secret.value) blanked.
// A body that is not a JSON object is replaced whole: the log never gets bytes this function cannot vouch for.
func redactSecret(body []byte) []byte {
	var top map[string]json.RawMessage
	if json.Unmarshal(body, &top) != nil || top == nil {
		return []byte(`{"redacted":"xai realtime mint response withheld from the request log"}`)
	}
	blank, _ := json.Marshal(redactedValue)
	if _, ok := top["value"]; ok {
		top["value"] = blank
	}
	if raw, ok := top["client_secret"]; ok {
		var inner map[string]json.RawMessage
		if json.Unmarshal(raw, &inner) == nil && inner != nil {
			if _, ok := inner["value"]; ok {
				inner["value"] = blank
				top["client_secret"], _ = json.Marshal(inner)
			}
		} else {
			top["client_secret"] = blank
		}
	}
	out, err := json.Marshal(top)
	if err != nil {
		return []byte(`{"redacted":"xai realtime mint response withheld from the request log"}`)
	}
	return out
}

func (m *Minter) post(ctx context.Context, seat *auth.Auth, payload []byte) (int, []byte, error) {
	headers := http.Header{}
	headers.Set("Content-Type", "application/json")
	req, errReq := m.authManager.NewHttpRequest(ctx, seat, http.MethodPost, m.upstreamURL, payload, headers)
	if errReq != nil {
		return 0, nil, errReq
	}
	resp, errDo := m.authManager.HttpRequest(ctx, seat, req)
	if errDo != nil {
		return 0, nil, errDo
	}
	defer func() { _ = resp.Body.Close() }()
	body, errRead := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamBody))
	if errRead != nil {
		return 0, nil, errRead
	}
	return resp.StatusCode, body, nil
}

func writeError(c *gin.Context, status int, message, errorType, code string) {
	c.JSON(status, gin.H{"error": gin.H{"message": message, "type": errorType, "param": nil, "code": code}})
}
