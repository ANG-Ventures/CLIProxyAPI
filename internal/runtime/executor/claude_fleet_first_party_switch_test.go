package executor

import (
	"context"
	"fmt"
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

// enableFleetClaudeFirstPartyCompletion turns upstream 704d76b3's passthrough
// completion on for one (non-parallel) test, for the upstream tests that pin it.
func enableFleetClaudeFirstPartyCompletion(t *testing.T) {
	t.Helper()
	prev := helps.FleetClientProfile.PassthroughFirstPartyCompletion
	helps.FleetClientProfile.PassthroughFirstPartyCompletion = true
	t.Cleanup(func() { helps.FleetClientProfile.PassthroughFirstPartyCompletion = prev })
}

type fleetFirstPartyCapture struct {
	header http.Header
	body   []byte
}

// fleetSystemShape is how the caller's billing block arrives: as system.0.text
// (the CLI's shape), as no system at all, or as a string-form system. The last
// two take the OAuth CCH fallback, which prepends its own billing block.
type fleetSystemShape int

const (
	fleetSystemArray fleetSystemShape = iota
	fleetSystemNone
	fleetSystemString
)

// sendFleetFirstPartyTurns sends three turns (prompt, tool continuation, second
// prompt) of a confirmed Claude Code session through the executor to the default
// api.anthropic.com base (the units' credential has no base_url, no cloak_mode)
// and returns what left the executor.
func sendFleetFirstPartyTurns(t *testing.T, version, entrypoint string, stream bool, shape fleetSystemShape, extraHeaders http.Header, billingExtra, bodyExtra string) []fleetFirstPartyCapture {
	t.Helper()
	helps.ResetClaudeDiagnosticsForTest()
	t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

	var captured []fleetFirstPartyCapture
	call := 0
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(req.Body)
		captured = append(captured, fleetFirstPartyCapture{header: req.Header.Clone(), body: body})
		call++
		msgID := fmt.Sprintf("msg_fleet_fp_%d", call)
		hdr := http.Header{"request-id": {fmt.Sprintf("req_fleet_fp_%d", call)}}
		if stream {
			hdr.Set("Content-Type", "text/event-stream")
			return &http.Response{StatusCode: http.StatusOK, Header: hdr, Request: req, Body: io.NopCloser(strings.NewReader(
				"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"" + msgID + "\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-opus-5-5\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"))}, nil
		}
		hdr.Set("Content-Type", "application/json")
		return &http.Response{StatusCode: http.StatusOK, Header: hdr, Request: req, Body: io.NopCloser(strings.NewReader(
			`{"id":"` + msgID + `","type":"message","model":"claude-opus-5-5","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`))}, nil
	})
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))

	sessionID := uuid.NewString()
	auth := directClaudeOAuthAuth()
	auth.ID = "oauth-fleet-fp-" + uuid.NewString()
	identity := claudeCodeCLIIdentity
	if entrypoint != config.ClaudeCloakEntrypointCLI {
		identity = claudeCodeSDKCLIIdentity
	}
	incoming := http.Header{
		"User-Agent":     {"claude-cli/" + version + " (external, " + entrypoint + ")"},
		"X-App":          {"cli"},
		"Anthropic-Beta": {"claude-code-20250219,interleaved-thinking-2025-05-14,context-management-2025-06-27,thinking-token-count-2026-05-13"},
		"Anthropic-Dangerous-Direct-Browser-Access": {"true"},
		"X-Claude-Code-Session-Id":                  {sessionID},
		"X-Stainless-Package-Version":               {"0.128.0"},
		"X-Stainless-Runtime-Version":               {"v26.3.0"},
		"X-Stainless-Os":                            {"MacOS"},
		"X-Stainless-Arch":                          {"arm64"},
	}
	for k, v := range extraHeaders {
		if k == "Anthropic-Beta" {
			incoming.Set(k, incoming.Get(k)+","+v[0])
			continue
		}
		incoming[k] = v
	}
	fp := computeFingerprint("first prompt", version)
	userID := `{"device_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","account_uuid":"11111111-2222-4333-8444-555555555555","session_id":"` + sessionID + `"}`
	build := func(messages string) []byte {
		billing := "x-anthropic-billing-header: cc_version=" + version + "." + fp + "; cc_entrypoint=" + entrypoint + ";" + billingExtra
		system := `"system":[{"type":"text","text":"` + billing + `"},{"type":"text","text":"` + identity + `","cache_control":{"type":"ephemeral"}}],`
		switch shape {
		case fleetSystemNone:
			system = ""
		case fleetSystemString:
			system = `"system":"` + billing + `",`
		}
		return []byte(`{"model":"claude-opus-5-5","max_tokens":64,` + system + `"messages":` + messages + `,"metadata":{"user_id":"` + strings.ReplaceAll(userID, `"`, `\"`) + `"}` + bodyExtra + `}`)
	}
	turns := [][]byte{
		build(`[{"role":"user","content":"first prompt"}]`),
		build(`[{"role":"user","content":"first prompt"},{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}]}]`),
		build(`[{"role":"user","content":"first prompt"},{"role":"assistant","content":"done"},{"role":"user","content":"second prompt"}]`),
	}
	// The units pin the outgoing UA to the CLI they run (scripts/dpx/claude-ua-override.txt).
	cfg := &config.Config{}
	cfg.ClaudeHeaderDefaults.UserAgent = "claude-cli/" + version + " (external, cli)"
	if det := helps.DetectClaudeCodeRequest(incoming, turns[0], false, cfg); !det.Confirmed {
		t.Fatal("fixture must be detected as confirmed native Claude Code")
	}
	exec := NewClaudeExecutor(cfg)
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, Headers: incoming}
	for _, payload := range turns {
		req := cliproxyexecutor.Request{Model: "claude-opus-5-5", Payload: payload}
		if stream {
			res, err := exec.ExecuteStream(ctx, auth, req, opts)
			if err != nil {
				t.Fatalf("ExecuteStream() error = %v", err)
			}
			for chunk := range res.Chunks {
				if chunk.Err != nil {
					t.Fatalf("stream chunk error = %v", chunk.Err)
				}
			}
			continue
		}
		if _, err := exec.Execute(ctx, auth, req, opts); err != nil {
			t.Fatalf("Execute() error = %v", err)
		}
	}
	if len(captured) != len(turns) {
		t.Fatalf("captured %d upstream requests, want %d", len(captured), len(turns))
	}
	return captured
}

var fleetFirstPartyHeaders = []string{"X-Claude-Code-Prompt-Id", "X-Claude-Code-Request-Class", "X-Claude-Code-Sandy-Plover", "X-Claude-1P-Request-Class"}
var fleetFirstPartyBetas = []string{claudeToolProvenanceBeta, claudeCacheDiagnosisBeta}
var fleetFirstPartyBillingTags = []string{"cc_prompt_id", "cc_prompt_index", "cc_turn_index", "cc_turn_origin"}

var fleetFirstPartyCases = []struct {
	name, version, entrypoint string
	stream                    bool
}{
	{"cli pinned stream", helps.FleetClientProfile.ClaudeCodeVersion, "cli", true},
	{"sdk-ts pinned execute", helps.FleetClientProfile.ClaudeCodeVersion, "sdk-ts", false},
	{"cli 2.1.290 stream", "2.1.290", "cli", true},
	{"sdk-ts 2.1.290 execute", "2.1.290", "sdk-ts", false},
	{"cli 2.1.321 execute", "2.1.321", "cli", false},
	{"sdk-ts 2.1.321 stream", "2.1.321", "sdk-ts", true},
	{"cli 2.1.351 stream", "2.1.351", "cli", true}, // first range where upstream adds X-Claude-1P-Request-Class
}

// With the fleet switch off, none of upstream 704d76b3's synthesised fields leave
// the unit unless the caller sent them (operator ruling, CLIProxyAPI#16).
func TestFleetClaudePassthrough_NoSynthesisedFirstPartyFields(t *testing.T) {
	if helps.FleetClientProfile.PassthroughFirstPartyCompletion {
		t.Fatal("fleet default must be off")
	}
	const callerPromptID = "11111111-2222-4333-8444-555555555555"
	shapes := []struct {
		name         string
		shape        fleetSystemShape
		billingExtra string
		callerTags   []string // tags the caller's own billing carries
	}{
		{"billing system.0", fleetSystemArray, "", nil},
		{"no system", fleetSystemNone, "", nil},
		{"string billing with prompt id", fleetSystemString, " cc_prompt_id=" + callerPromptID + ";", []string{"cc_prompt_id"}},
	}
	for _, sc := range shapes {
		for _, tc := range fleetFirstPartyCases {
			t.Run(sc.name+"/"+tc.name, func(t *testing.T) {
				for i, c := range sendFleetFirstPartyTurns(t, tc.version, tc.entrypoint, tc.stream, sc.shape, nil, sc.billingExtra, "") {
					for _, h := range fleetFirstPartyHeaders {
						if v := helps.HeaderValueCaseInsensitive(c.header, h); v != "" {
							t.Errorf("request %d: %s = %q, caller sent none", i+1, h, v)
						}
					}
					betas := fleetAllHeaderValues(c.header, "Anthropic-Beta")
					if !strings.Contains(betas, claudeCodeBeta) || helps.HeaderValueCaseInsensitive(c.header, "X-Claude-Code-Session-Id") == "" {
						t.Fatalf("request %d: capture does not see the forwarded headers (betas %q)", i+1, betas)
					}
					for _, b := range fleetFirstPartyBetas {
						if strings.Contains(betas, b) {
							t.Errorf("request %d: beta %s present, caller sent none: %s", i+1, b, betas)
						}
					}
					if ojson.GetBytes(c.body, "diagnostics").Exists() {
						t.Errorf("request %d: diagnostics body field present, caller sent none", i+1)
					}
					blocks := fleetBillingBlocks(c.body)
					if len(blocks) == 0 {
						t.Fatalf("request %d: no billing block on the wire: %s", i+1, c.body)
					}
					for _, billing := range blocks {
						for _, tag := range fleetFirstPartyBillingTags {
							if strings.Contains(billing, tag+"=") && !fleetContains(sc.callerTags, tag) {
								t.Errorf("request %d: billing has %s, caller sent none: %s", i+1, tag, billing)
							}
						}
						if strings.Contains(billing, "cc_prompt_id=") && !strings.Contains(billing, "cc_prompt_id="+callerPromptID+";") {
							t.Errorf("request %d: caller cc_prompt_id replaced: %s", i+1, billing)
						}
					}
				}
			})
		}
	}
}

// fleetAllHeaderValues joins every value of every case-variant of name, so a
// second header line cannot hide a value from the assertion.
func fleetAllHeaderValues(h http.Header, name string) string {
	var all []string
	for k, vs := range h {
		if strings.EqualFold(k, name) {
			all = append(all, vs...)
		}
	}
	return strings.Join(all, ",")
}

// fleetBillingBlocks returns every billing text on the wire: a string-form system
// and every system text block that starts with the billing prefix.
func fleetBillingBlocks(body []byte) []string {
	var out []string
	sys := ojson.GetBytes(body, "system")
	if sys.Type == ojson.String {
		if strings.HasPrefix(sys.String(), "x-anthropic-billing-header:") {
			out = append(out, sys.String())
		}
		return out
	}
	for _, block := range sys.Array() {
		if text := block.Get("text").String(); strings.HasPrefix(text, "x-anthropic-billing-header:") {
			out = append(out, text)
		}
	}
	return out
}

func fleetContains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// What the caller sent is forwarded as sent, never replaced.
func TestFleetClaudePassthrough_CallerFirstPartyFieldsForwardedUntouched(t *testing.T) {
	const promptID = "11111111-2222-4333-8444-555555555555"
	const billingTags = " cc_prompt_id=" + promptID + "; cc_turn_origin=human; cc_prompt_index=7; cc_turn_index=9;"
	const diagnostics = `,"diagnostics":{"previous_message_id":"msg_caller"}`
	extra := http.Header{
		"X-Claude-Code-Prompt-Id":     {promptID},
		"X-Claude-Code-Request-Class": {"main"},
		"X-Claude-Code-Sandy-Plover":  {`["caller"]`},
		"Anthropic-Beta":              {claudeToolProvenanceBeta + "," + claudeCacheDiagnosisBeta},
	}
	for _, tc := range fleetFirstPartyCases[:2] {
		t.Run(tc.name, func(t *testing.T) {
			for i, c := range sendFleetFirstPartyTurns(t, tc.version, tc.entrypoint, tc.stream, fleetSystemArray, extra, billingTags, diagnostics) {
				for _, h := range fleetFirstPartyHeaders {
					if got, want := helps.HeaderValueCaseInsensitive(c.header, h), extra.Get(h); got != want {
						t.Errorf("request %d: %s = %q, caller sent %q", i+1, h, got, want)
					}
				}
				betas := fleetAllHeaderValues(c.header, "Anthropic-Beta")
				for _, b := range fleetFirstPartyBetas {
					if strings.Count(betas, b) != 1 {
						t.Errorf("request %d: caller beta %s not forwarded once: %s", i+1, b, betas)
					}
				}
				if got := ojson.GetBytes(c.body, "diagnostics.previous_message_id").String(); got != "msg_caller" {
					t.Errorf("request %d: diagnostics.previous_message_id = %q, caller sent msg_caller", i+1, got)
				}
				billing := ojson.GetBytes(c.body, "system.0.text").String()
				if !strings.Contains(billing, strings.TrimSpace(billingTags)) {
					t.Errorf("request %d: caller billing tags changed: %s", i+1, billing)
				}
			}
		})
	}
}
