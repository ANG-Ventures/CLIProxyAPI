package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// Throwaway: dumps what leaves the executor so two trees can be diffed (t_a20e5b34).
func TestZZWireDump(t *testing.T) {
	out, err := os.Create(os.Getenv("WIRE_DUMP"))
	if err != nil {
		t.Skip("WIRE_DUMP not set")
	}
	defer out.Close()
	n := 0
	emit := func(name string, req *http.Request, err error) {
		n++
		if req == nil {
			fmt.Fprintf(out, "%s\tERR\t%v\n", name, err)
			return
		}
		body, _ := io.ReadAll(req.Body)
		enc := req.Header.Get("Content-Encoding")
		if enc == "zstd" {
			d, _ := zstd.NewReader(nil)
			body, _ = d.DecodeAll(body, nil)
		}
		keys := []string{}
		for k, v := range req.Header {
			keys = append(keys, k+"="+strings.Join(v, "|"))
		}
		sort.Strings(keys)
		h, _ := json.Marshal(keys)
		fmt.Fprintf(out, "%s\t%s %s\t%s\t%s\n", name, req.Method, req.URL.String(), h, body)
	}

	const sid = "11111111-2222-4333-8444-555555555555"
	models := []string{"claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5", "claude-fable-5-2", "claude-opus-5-6", "claude-sonnet-5-6", "claude-sonnet-4-6"}
	thinkings := map[string]string{"none": "", "adaptive": `,"thinking":{"type":"adaptive","display":"updates"}`, "owned": `,"thinking":{"type":"adaptive","block_binding":{"prefix_mismatch_behavior":"error"}}`, "disabled": `,"thinking":{"type":"disabled"}`}
	histories := map[string]string{
		"first":  `[{"role":"user","content":"first prompt"}]`,
		"tool":   `[{"role":"user","content":"first prompt"},{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok","cache_control":{"type":"ephemeral","ttl":"1h"}}]}]`,
		"signed": dpxSignedThinkingTurn,
	}
	for _, ver := range []string{"2.1.290", "2.1.354"} {
		for _, ep := range []string{"cli", "sdk-ts"} {
			for _, prod := range []bool{false, true} {
				for _, model := range models {
					for tn, th := range thinkings {
						for hn, hist := range histories {
							for _, mode := range []string{"exec", "stream", "count", "agent"} {
								name := fmt.Sprintf("claude/%s/%s/prod=%v/%s/%s/%s/%s", ver, ep, prod, model, tn, hn, mode)
								in := http.Header{
									"User-Agent": {"claude-cli/" + ver + " (external, " + ep + ")"}, "X-App": {"cli"},
									"Anthropic-Beta": {"claude-code-20250219,interleaved-thinking-2025-05-14,context-management-2025-06-27,thinking-token-count-2026-05-13"},
									"Anthropic-Dangerous-Direct-Browser-Access": {"true"}, "X-Claude-Code-Session-Id": {sid},
									"X-Stainless-Package-Version": {"0.128.0"}, "X-Stainless-Runtime-Version": {"v26.3.0"}, "X-Stainless-Os": {"MacOS"}, "X-Stainless-Arch": {"arm64"},
								}
								tags := ""
								if prod {
									tags = " cc_prompt_id=99999999-2222-4333-8444-555555555555; cc_prompt_index=1; cc_turn_index=2; cc_turn_origin=user;"
									in.Set("X-Claude-Code-Prompt-Id", "99999999-2222-4333-8444-555555555555")
									in.Set("X-Claude-Code-Request-Class", "main")
								}
								if mode == "agent" {
									in.Set("X-Claude-Code-Agent-Id", "agent-7")
								}
								identity := claudeCodeCLIIdentity
								if ep != "cli" {
									identity = claudeCodeSDKCLIIdentity
								}
								uid, _ := json.Marshal(`{"device_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","account_uuid":"` + sid + `","session_id":"` + sid + `"}`)
								stream := ""
								if mode == "stream" {
									stream = `,"stream":true`
								}
								payload := []byte(`{"model":"` + model + `","max_tokens":4096` + stream + th + `,"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=` + ver + "." + computeFingerprint("first prompt", ver) + `; cc_entrypoint=` + ep + `;` + tags + `"},{"type":"text","text":"` + identity + `","cache_control":{"type":"ephemeral"}}],"messages":` + hist + `,"tools":[{"name":"Bash","input_schema":{"type":"object","properties":{}}}],"metadata":{"user_id":` + string(uid) + `}}`)
								var got *http.Request
								rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
									b, _ := io.ReadAll(r.Body)
									got = r.Clone(context.Background())
									got.Body = io.NopCloser(bytes.NewReader(b))
									h := http.Header{"Content-Type": {"application/json"}}
									body := `{"id":"msg_1","type":"message","model":"` + model + `","role":"assistant","content":[{"type":"text","text":"ok"}],"input_tokens":1,"usage":{"input_tokens":1,"output_tokens":1}}`
									if stream != "" {
										h.Set("Content-Type", "text/event-stream")
										body = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"" + model + "\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
									}
									return &http.Response{StatusCode: 200, Header: h, Request: r, Body: io.NopCloser(strings.NewReader(body))}, nil
								})
								ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
								cfg := &config.Config{}
								cfg.ClaudeHeaderDefaults.UserAgent = "claude-cli/" + ver + " (external, cli)"
								auth := directClaudeOAuthAuth()
								auth.ID = "wire-dump"
								auth.Metadata["account_uuid"] = sid
								auth.Metadata["claude_device_ids"] = []string{strings.Repeat("b", 64)}
								e := NewClaudeExecutor(cfg)
								req := cliproxyexecutor.Request{Model: model, Payload: payload}
								opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, Headers: in, OriginalRequest: payload, Stream: stream != ""}
								var err error
								switch mode {
								case "count":
									_, err = e.CountTokens(ctx, auth, req, opts)
								case "stream":
									var res *cliproxyexecutor.StreamResult
									if res, err = e.ExecuteStream(ctx, auth, req, opts); err == nil {
										for range res.Chunks {
										}
									}
								default:
									_, err = e.Execute(ctx, auth, req, opts)
								}
								emit(name, got, err)
							}
						}
					}
				}
			}
		}
	}

	// DPX alias on, signed history, every model.
	for _, model := range models {
		for _, stream := range []bool{false, true} {
			run := runDPXSignedWith(t, dpxStockBlockNoCC, stream, dpxSignedThinkingTurn, func(p string) string {
				return strings.Replace(p, `"model":"claude-sonnet-4-6"`, `"model":"`+model+`","thinking":{"type":"adaptive"}`, 1)
			}, model)
			n++
			fmt.Fprintf(out, "alias/%s/stream=%v\t-\t-\t%s\n", model, stream, run.body)
		}
	}

	// Codex, API-key and OAuth, with and without a caller cache key, plain and session header.
	var got *http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = r.Clone(context.Background())
		got.Body = io.NopCloser(bytes.NewReader(b))
		w.Header().Set("Content-Type", "text/event-stream")
		if strings.HasSuffix(r.URL.Path, "/compact") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"r1","object":"response","status":"completed","model":"gpt-5.4","output":[]}`)
			return
		}
		_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"r1\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"gpt-5.4\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n")
	}))
	defer srv.Close()
	chat := `{"model":"gpt-5.4","messages":[{"role":"system","content":"sys"},{"role":"user","content":"hello"}],"tools":[{"type":"function","function":{"name":"exec","parameters":{"type":"object","properties":{}}}}]%s}`
	resp := `{"model":"gpt-5.4","instructions":"sys","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}],"service_tier":"priority","reasoning":{"effort":"high"}%s}`
	for _, kind := range []string{"apikey", "oauth"} {
		for _, form := range []string{"openai", "openai-response"} {
			for _, extra := range []string{"", `,"prompt_cache_key":"caller-key"`} {
				for _, meta := range []string{"none", "derived"} {
					for _, sess := range []bool{false, true} {
						for _, mode := range []string{"exec", "stream", "compact"} {
							if mode == "compact" && form == "openai" {
								continue
							}
							auth := &cliproxyauth.Auth{ID: "codex-dump", Provider: "codex", Attributes: map[string]string{"base_url": srv.URL}}
							if kind == "apikey" {
								auth.Attributes["api_key"] = "offline-synthetic"
							} else {
								auth.Metadata = map[string]any{"access_token": "offline-synthetic", "account_id": "acct"}
							}
							tpl := chat
							if form != "openai" {
								tpl = resp
							}
							payload := []byte(fmt.Sprintf(tpl, extra))
							h := http.Header{"User-Agent": {"probe/1"}}
							if sess {
								h.Set("X-Session-Id", sid)
							}
							md := map[string]any{}
							if meta == "derived" {
								md[cliproxyexecutor.PromptCacheKeyMetadataKey] = "derived-key"
								md[cliproxyexecutor.PromptCacheKeyModeMetadataKey] = "enforce"
							}
							opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString(form), Headers: h, OriginalRequest: payload, Metadata: md, Stream: mode == "stream"}
							if mode == "compact" {
								opts.Alt = "responses/compact"
							}
							req := cliproxyexecutor.Request{Model: "gpt-5.4", Payload: payload, Metadata: md}
							got = nil
							e := NewCodexExecutor(&config.Config{})
							var err error
							if mode == "stream" {
								var res *cliproxyexecutor.StreamResult
								if res, err = e.ExecuteStream(context.Background(), auth, req, opts); err == nil {
									for range res.Chunks {
									}
								}
							} else {
								_, err = e.Execute(context.Background(), auth, req, opts)
							}
							if got != nil {
								got.URL.Host = ""
							}
							emit(fmt.Sprintf("codex/%s/%s/callerkey=%v/%s/sess=%v/%s", kind, form, extra != "", meta, sess, mode), got, err)
						}
					}
				}
			}
		}
	}
	t.Logf("arms=%d", n)
}
