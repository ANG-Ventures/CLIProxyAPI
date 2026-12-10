package helps

import (
	"net/http"
	"testing"
)

func TestApplyClaudeFleetCLIWireParity(t *testing.T) {
	const betas = "claude-code-20250219,oauth-2025-04-20,prompt-caching-scope-2026-01-05,tool-provenance-2026-10-26,thinking-token-count-2026-05-13,cache-diagnosis-2026-04-07"
	const stripped = "claude-code-20250219,oauth-2025-04-20,prompt-caching-scope-2026-01-05,thinking-token-count-2026-05-13,cache-diagnosis-2026-04-07"
	for _, tc := range []struct {
		name       string
		ua         string
		incoming   http.Header
		wantBetas  string
		wantPlover string
	}{
		{name: "pinned 2.1.290 drops both", ua: "claude-cli/2.1.290 (external, cli)", wantBetas: stripped},
		{name: "sdk-ts entrypoint on 2.1.290", ua: "claude-cli/2.1.290 (external, sdk-ts, agent-sdk/0.3.290)", wantBetas: stripped},
		{name: "2.1.321 keeps upstream completion", ua: "claude-cli/2.1.321 (external, cli)", wantBetas: betas, wantPlover: "[]"},
		{name: "non-CLI user agent untouched", ua: "CLIProxyAPI/8.1.18", wantBetas: betas, wantPlover: "[]"},
		{
			name:       "caller's own values pass through",
			ua:         "claude-cli/2.1.290 (external, cli)",
			incoming:   http.Header{"Anthropic-Beta": {"claude-code-20250219,tool-provenance-2026-10-26"}, "X-Claude-Code-Sandy-Plover": {"[]"}},
			wantBetas:  betas,
			wantPlover: "[]",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := http.Header{}
			out.Set("User-Agent", tc.ua)
			out.Set("Anthropic-Beta", betas)
			out.Set("X-Claude-Code-Sandy-Plover", "[]")
			ApplyClaudeFleetCLIWireParity(out, tc.incoming)
			if got := out.Get("Anthropic-Beta"); got != tc.wantBetas {
				t.Errorf("Anthropic-Beta = %q, want %q", got, tc.wantBetas)
			}
			if got := out.Get("X-Claude-Code-Sandy-Plover"); got != tc.wantPlover {
				t.Errorf("X-Claude-Code-Sandy-Plover = %q, want %q", got, tc.wantPlover)
			}
		})
	}
}

func TestFleetClaudePromptIDSeed(t *testing.T) {
	id := func(cred, session, text string) string {
		return ClaudeDeterministicPromptID(FleetClaudePromptIDSeed(cred, session, text))
	}
	base := id("id:sub-a", "s1", "Say ok.")
	if !IsValidClaudePromptID(base) {
		t.Fatalf("prompt id %q is not a UUIDv4", base)
	}
	if again := id("id:sub-a", "s1", "Say ok."); again != base {
		t.Errorf("a retry of the same prompt in the same session changed id: %q != %q", again, base)
	}
	for name, other := range map[string]string{
		"other subscription": id("id:sub-b", "s1", "Say ok."),
		"other session":      id("id:sub-a", "s2", "Say ok."),
		"other prompt":       id("id:sub-a", "s1", "Say no."),
		"upstream text hash": ClaudeDeterministicPromptID("cpa:prompt:Say ok."),
	} {
		if other == base {
			t.Errorf("%s shares prompt id %q", name, base)
		}
	}
}
