package executor

import (
	"errors"
	"net/http"
	"testing"

	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// A zero-output failure that follows the upstream's emitted error event keeps
// the error-event marker; one with no error event before it does not.
func TestGeminiZeroOutputStreamErrKeepsUpstreamErrorEventMarker(t *testing.T) {
	event := newGeminiTranslatedClaudeErrorStatusErr(`{"type":"error","error":{"type":"api_error","message":"Gemini response finished with MALFORMED_FUNCTION_CALL"}}`)
	cases := []struct {
		name string
		prev error
		want bool
	}{
		{name: "after_error_event", prev: event, want: true},
		{name: "no_error_event", prev: nil, want: false},
		{name: "after_unmarked_error", prev: statusErr{code: http.StatusBadGateway, msg: "plain"}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := newGeminiZeroOutputStreamErr(tc.prev, "zero output")
			marked, ok := errors.AsType[cliproxyexecutor.UpstreamErrorEventError](err)
			if got := ok && marked.IsUpstreamErrorEvent(); got != tc.want {
				t.Fatalf("IsUpstreamErrorEvent() = %v, want %v", got, tc.want)
			}
			if err.StatusCode() != http.StatusBadGateway || err.ErrorCode() != cliproxyauth.ErrorCodeTransientTransport {
				t.Fatalf("zero-output error = (%d, %q), want (502, %q)", err.StatusCode(), err.ErrorCode(), cliproxyauth.ErrorCodeTransientTransport)
			}
		})
	}
}
