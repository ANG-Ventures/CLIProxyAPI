package thinking_test

import (
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/thinking/provider/claude"
)

// claude-opus-5-6 and claude-sonnet-5-6 reject both thinking.type "disabled"
// and "between_tools" (vendor 400, measured 2026-12-21: "Use thinking.type.adaptive
// and to minimize thinking, set output_config.effort to low"). Thinking-off
// (ModeNone) must resolve, from the catalog row, to adaptive at effort low.
// claude-sonnet-5-5 still accepts between_tools and must keep it.
func TestApplyThinking_Claude56ThinkingOffFallsBackToAdaptiveLow(t *testing.T) {
	const msgs = `"messages":[{"role":"user","content":"hi"}]`
	inputs := []struct {
		name   string
		body   func(model string) string
		suffix string
	}{
		{name: "disabled", body: func(m string) string {
			return `{"model":"` + m + `",` + msgs + `,"thinking":{"type":"disabled"}}`
		}},
		{name: "suffix none", suffix: "(none)", body: func(m string) string {
			return `{"model":"` + m + `",` + msgs + `,"thinking":{"type":"adaptive"},"output_config":{"effort":"high"}}`
		}},
		{name: "zero budget", body: func(m string) string {
			return `{"model":"` + m + `",` + msgs + `,"thinking":{"type":"enabled","budget_tokens":0}}`
		}},
	}
	for _, model := range []string{"claude-opus-5-6", "claude-sonnet-5-6"} {
		for _, in := range inputs {
			t.Run(model+"/"+in.name, func(t *testing.T) {
				out, err := thinking.ApplyThinking([]byte(in.body(model)), model+in.suffix, "claude", "claude", "claude")
				if err != nil {
					t.Fatalf("ApplyThinking: %v", err)
				}
				typ := ojson.GetBytes(out, "thinking.type").String()
				if typ == "between_tools" || typ == "disabled" {
					t.Fatalf("thinking.type = %q (vendor 400 on %s); body=%s", typ, model, out)
				}
				if typ != "adaptive" {
					t.Fatalf("thinking.type = %q, want adaptive; body=%s", typ, out)
				}
				if got := ojson.GetBytes(out, "output_config.effort").String(); got != "low" {
					t.Fatalf("output_config.effort = %q, want low; body=%s", got, out)
				}
			})
		}
	}

	t.Run("claude-sonnet-5-5 keeps between_tools", func(t *testing.T) {
		body := `{"model":"claude-sonnet-5-5",` + msgs + `,"thinking":{"type":"disabled"}}`
		out, err := thinking.ApplyThinking([]byte(body), "claude-sonnet-5-5", "claude", "claude", "claude")
		if err != nil {
			t.Fatalf("ApplyThinking: %v", err)
		}
		if got := ojson.GetBytes(out, "thinking").Raw; got != `{"type":"between_tools"}` {
			t.Fatalf("thinking = %s, want {\"type\":\"between_tools\"}; body=%s", got, out)
		}
	})
}
