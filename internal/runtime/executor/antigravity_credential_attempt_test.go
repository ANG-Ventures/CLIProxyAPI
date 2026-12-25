package executor

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// Project discovery and token refresh run lazily inside a model execution. When they fail, no
// model request was sent: the execution counts as attempted, but reports no dispatched attempt,
// so the answer carries no route id.
func TestAntigravityCredentialWorkIsNotADispatchedAttempt(t *testing.T) {
	request := cliproxyexecutor.Request{Model: "gemini-3.1-pro-preview", Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)}
	options := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini}
	expired := map[string]any{"access_token": "fake", "refresh_token": "fake", "project_id": "p", "expired": time.Now().Add(-time.Hour).Format(time.RFC3339)}
	for _, tc := range []struct {
		name     string
		metadata map[string]any
		run      func(context.Context, *AntigravityExecutor, *cliproxyauth.Auth) error
	}{
		{"token refresh/nonstream", expired, func(ctx context.Context, exec *AntigravityExecutor, auth *cliproxyauth.Auth) error {
			_, err := exec.Execute(ctx, auth, request, options)
			return err
		}},
		{"token refresh/stream", expired, func(ctx context.Context, exec *AntigravityExecutor, auth *cliproxyauth.Auth) error {
			_, err := exec.ExecuteStream(ctx, auth, request, options)
			return err
		}},
		{"project discovery", map[string]any{"access_token": "fake"}, func(ctx context.Context, exec *AntigravityExecutor, auth *cliproxyauth.Auth) error {
			_, err := exec.projectIDForRequest(ctx, auth, "fake", true)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var paths []string
			ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", http.RoundTripper(roundTripFunc(func(r *http.Request) (*http.Response, error) {
				paths = append(paths, r.URL.Path)
				return &http.Response{StatusCode: http.StatusInternalServerError, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":"down"}`)), Request: r}, nil
			})))
			dispatched := 0
			ctx = cliproxyexecutor.WithUpstreamAttemptTrackerHook(ctx, func() { dispatched++ })
			auth := &cliproxyauth.Auth{ID: "credential-" + uuid.NewString(), Provider: "antigravity", Metadata: tc.metadata}
			if err := tc.run(ctx, NewAntigravityExecutor(&config.Config{}), auth); err == nil || len(paths) == 0 {
				t.Fatalf("credential work did not fail on the network: err=%v paths=%v", err, paths)
			}
			for _, path := range paths {
				if strings.Contains(strings.ToLower(path), "generatecontent") {
					t.Fatalf("a model request was sent: %v", paths)
				}
			}
			if !cliproxyexecutor.UpstreamAttempted(ctx) {
				t.Fatal("credential failure lost its upstream attribution")
			}
			if dispatched != 0 {
				t.Fatalf("credential work (%v) reported %d dispatched model attempts", paths, dispatched)
			}
		})
	}
}
