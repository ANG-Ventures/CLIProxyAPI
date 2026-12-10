package executor

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// Fleet seam (CLI wire parity, card t_1913da66): a unit forwarding the pinned
// Claude Code CLI (2.1.290) to api.anthropic.com must send what that CLI sends
// first-party. The CLI sends neither tool-provenance-2026-10-26 nor
// X-Claude-Code-Sandy-Plover, and draws a fresh cc_prompt_id per prompt, so two
// sessions with the same prompt text must not share one. Upstream's 2.1.321
// completion is kept for a 2.1.321 client.
func TestClaudeExecutor_FleetCLIWireParity(t *testing.T) {
	for _, tc := range []struct {
		version         string
		wantProvenance  bool
		wantSandyPlover bool
	}{
		{version: "2.1.290", wantProvenance: false, wantSandyPlover: false},
		{version: "2.1.321", wantProvenance: true, wantSandyPlover: true},
	} {
		t.Run(tc.version, func(t *testing.T) {
			helps.ResetClaudeDiagnosticsForTest()
			t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

			var headers []http.Header
			var bodies [][]byte
			transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				body, _ := io.ReadAll(req.Body)
				bodies = append(bodies, body)
				headers = append(headers, req.Header.Clone())
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}, "request-id": {"req_fleet_parity"}},
					Body:       io.NopCloser(strings.NewReader(`{"id":"msg_fleet_parity","type":"message","model":"claude-opus-5-5","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`)),
					Request:    req,
				}, nil
			})
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
			ua := "claude-cli/" + tc.version + " (external, cli)"
			cfg := &config.Config{}
			cfg.ClaudeHeaderDefaults.UserAgent = ua
			exec := NewClaudeExecutor(cfg)
			auth := directClaudeOAuthAuth()
			auth.ID = "oauth-fleet-parity-" + tc.version

			const prompt = "Say ok."
			fp := computeFingerprint(prompt, tc.version)
			send := func(sessionID string) {
				// A genuine CLI behind a proxy base URL: no first-party completions.
				incoming := http.Header{
					"User-Agent":     {ua},
					"X-App":          {"cli"},
					"Anthropic-Beta": {"claude-code-20250219,interleaved-thinking-2025-05-14,redact-thinking-2026-02-12,context-management-2025-06-27,thinking-token-count-2026-05-13"},
					"Anthropic-Dangerous-Direct-Browser-Access": {"true"},
					"X-Claude-Code-Session-Id":                  {sessionID},
					"X-Stainless-Package-Version":               {"0.128.0"},
					"X-Stainless-Runtime-Version":               {"v26.12.1"},
					"X-Stainless-Os":                            {"MacOS"},
					"X-Stainless-Arch":                          {"arm64"},
				}
				userID := `{\"device_id\":\"` + strings.Repeat("a", 64) + `\",\"account_uuid\":\"11111111-2222-4333-8444-555555555555\",\"session_id\":\"` + sessionID + `\"}`
				billing := "x-anthropic-billing-header: cc_version=" + tc.version + "." + fp + "; cc_entrypoint=cli;"
				payload := []byte(`{"model":"claude-opus-5-5","max_tokens":64,"system":[{"type":"text","text":"` + billing + `"},{"type":"text","text":"` + claudeCodeCLIIdentity + `","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"` + prompt + `"}],"metadata":{"user_id":"` + userID + `"}}`)
				if det := helps.DetectClaudeCodeRequest(incoming, payload, false, cfg); !det.Confirmed {
					t.Fatal("fixture must be detected as confirmed native Claude Code")
				}
				if _, err := exec.Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5-5", Payload: payload}, cliproxyexecutor.Options{
					SourceFormat: sdktranslator.FormatClaude,
					Headers:      incoming,
				}); err != nil {
					t.Fatalf("Execute() error = %v", err)
				}
			}
			send(uuid.NewString())
			send(uuid.NewString())
			if len(bodies) != 2 {
				t.Fatalf("upstream requests = %d, want 2", len(bodies))
			}

			promptIDs := make([]string, 0, 2)
			for i, h := range headers {
				betas := helps.HeaderValueCaseInsensitive(h, "Anthropic-Beta")
				if got := strings.Contains(betas, "tool-provenance-2026-10-26"); got != tc.wantProvenance {
					t.Errorf("request %d tool-provenance present = %v, want %v (betas %q)", i, got, tc.wantProvenance, betas)
				}
				plover := helps.HeaderValueCaseInsensitive(h, "X-Claude-Code-Sandy-Plover")
				if got := plover != ""; got != tc.wantSandyPlover {
					t.Errorf("request %d X-Claude-Code-Sandy-Plover present = %v, want %v", i, got, tc.wantSandyPlover)
				}
				if !strings.Contains(betas, "cache-diagnosis-2026-04-07") {
					t.Errorf("request %d lost cache-diagnosis-2026-04-07 the CLI sends (betas %q)", i, betas)
				}
				billingText := ojson.GetBytes(bodies[i], "system.0.text").String()
				promptID := extractBillingTagValueFor8693(billingText, "cc_prompt_id")
				if !helps.IsValidClaudePromptID(promptID) {
					t.Fatalf("request %d cc_prompt_id = %q, want a UUIDv4 (billing %q)", i, promptID, billingText)
				}
				if hdr := helps.HeaderValueCaseInsensitive(h, "X-Claude-Code-Prompt-Id"); hdr != promptID {
					t.Errorf("request %d X-Claude-Code-Prompt-Id = %q, want billing cc_prompt_id %q", i, hdr, promptID)
				}
				if promptID == helps.ClaudeDeterministicPromptID("cpa:prompt:"+prompt) {
					t.Errorf("request %d cc_prompt_id %q is the prompt-text hash every unit would share", i, promptID)
				}
				promptIDs = append(promptIDs, promptID)
			}
			if promptIDs[0] == promptIDs[1] {
				t.Errorf("two sessions with the same prompt share cc_prompt_id %q; the CLI draws one per prompt", promptIDs[0])
			}
		})
	}
}

// Fleet seam (CLI wire parity, card t_1913da66 round 2): cc_prompt_index and
// cc_turn_index equal the pinned CLI's over one session. Measured first-party
// on 2.1.290 (three prompts, prompt 2 answered with a tool_use): tui
// 1/1, 2/2, 2/2 (tool_result continuation), 3/3; sdk 0/1, 0/2, 0/2, 0/3.
// A 2.1.321 client keeps upstream's counting.
func TestClaudeExecutor_FleetCLITurnPosition(t *testing.T) {
	type pos struct{ prompt, turn string }
	for _, tc := range []struct {
		name, version, entrypoint string
		want                      []pos
	}{
		{name: "2.1.290 cli", version: "2.1.290", entrypoint: "cli", want: []pos{{"1", "1"}, {"2", "2"}, {"2", "2"}, {"3", "3"}}},
		{name: "2.1.290 sdk-ts", version: "2.1.290", entrypoint: "sdk-ts", want: []pos{{"0", "1"}, {"0", "2"}, {"0", "2"}, {"0", "3"}}},
		{name: "2.1.321 cli keeps upstream", version: "2.1.321", entrypoint: "cli", want: []pos{{"0", "1"}, {"1", "1"}, {"1", "2"}, {"2", "1"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			helps.ResetClaudeDiagnosticsForTest()
			t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

			var bodies [][]byte
			transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				body, _ := io.ReadAll(req.Body)
				bodies = append(bodies, body)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}, "request-id": {"req_fleet_turns"}},
					Body:       io.NopCloser(strings.NewReader(`{"id":"msg_fleet_turns","type":"message","model":"claude-opus-5-5","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`)),
					Request:    req,
				}, nil
			})
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
			ua := "claude-cli/" + tc.version + " (external, " + tc.entrypoint + ")"
			cfg := &config.Config{}
			cfg.ClaudeHeaderDefaults.UserAgent = "claude-cli/" + tc.version + " (external, cli)"
			exec := NewClaudeExecutor(cfg)
			auth := directClaudeOAuthAuth()
			auth.ID = "oauth-fleet-turns-" + tc.version + "-" + tc.entrypoint
			sessionID := uuid.NewString()

			const first = "Say ok."
			fp := computeFingerprint(first, tc.version)
			user := func(text string) string { return `{"role":"user","content":[{"type":"text","text":"` + text + `"}]}` }
			assistant := `{"role":"assistant","content":[{"type":"text","text":"ok"}]}`
			toolUse := `{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"NoSuchTool","input":{}}]}`
			toolResult := `{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"No such tool available: NoSuchTool","is_error":true}]}`
			transcripts := [][]string{
				{user(first)},
				{user(first), assistant, user("Say ok again.")},
				{user(first), assistant, user("Say ok again."), toolUse, toolResult},
				{user(first), assistant, user("Say ok again."), toolUse, toolResult, assistant, user("Say ok a third time.")},
			}
			for _, msgs := range transcripts {
				// A genuine CLI behind a proxy base URL: no first-party turn fields.
				incoming := http.Header{
					"User-Agent":     {ua},
					"X-App":          {"cli"},
					"Anthropic-Beta": {"claude-code-20250219,interleaved-thinking-2025-05-14,redact-thinking-2026-02-12,context-management-2025-06-27,thinking-token-count-2026-05-13"},
					"Anthropic-Dangerous-Direct-Browser-Access": {"true"},
					"X-Claude-Code-Session-Id":                  {sessionID},
					"X-Stainless-Package-Version":               {"0.128.0"},
					"X-Stainless-Runtime-Version":               {"v26.12.1"},
					"X-Stainless-Os":                            {"MacOS"},
					"X-Stainless-Arch":                          {"arm64"},
				}
				userID := `{\"device_id\":\"` + strings.Repeat("a", 64) + `\",\"account_uuid\":\"11111111-2222-4333-8444-555555555555\",\"session_id\":\"` + sessionID + `\"}`
				billing := "x-anthropic-billing-header: cc_version=" + tc.version + "." + fp + "; cc_entrypoint=" + tc.entrypoint + ";"
				payload := []byte(`{"model":"claude-opus-5-5","max_tokens":64,"system":[{"type":"text","text":"` + billing + `"},{"type":"text","text":"` + claudeCodeCLIIdentity + `","cache_control":{"type":"ephemeral"}}],"messages":[` + strings.Join(msgs, ",") + `],"metadata":{"user_id":"` + userID + `"}}`)
				if _, err := exec.Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5-5", Payload: payload}, cliproxyexecutor.Options{
					SourceFormat: sdktranslator.FormatClaude,
					Headers:      incoming,
				}); err != nil {
					t.Fatalf("Execute() error = %v", err)
				}
			}
			if len(bodies) != len(tc.want) {
				t.Fatalf("upstream requests = %d, want %d", len(bodies), len(tc.want))
			}
			for i, body := range bodies {
				billingText := ojson.GetBytes(body, "system.0.text").String()
				got := pos{extractBillingTagValueFor8693(billingText, "cc_prompt_index"), extractBillingTagValueFor8693(billingText, "cc_turn_index")}
				if got != tc.want[i] {
					t.Errorf("request %d prompt/turn index = %s/%s, want %s/%s (billing %q)", i, got.prompt, got.turn, tc.want[i].prompt, tc.want[i].turn, billingText)
				}
			}
		})
	}
}
