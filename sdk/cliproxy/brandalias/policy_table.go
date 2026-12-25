// Code generated from testdata/cpa-brand-scrub-policy.json by go generate; DO NOT EDIT.

package brandalias

var (
	// requiredOn lanes MUST be aliased. The plugin itself only acts on configured Lanes.
	requiredOn = []string{"claude", "antigravity", "gemini"}
	// exceptions are OFF by ruling: refused even when a config lists them.
	exceptions = map[string]bool{
		"codex":  true,
		"kimi":   true,
		"openai": true,
		"xai":    true,
	}
	// laneAliases: other spelling -> raw lane.
	laneAliases = map[string]string{
		"aistudio":  "gemini",
		"anthropic": "claude",
		"chatgpt":   "codex",
		"google":    "gemini",
		"grok":      "xai",
		"moonshot":  "kimi",
		"vertex":    "gemini",
	}
)
