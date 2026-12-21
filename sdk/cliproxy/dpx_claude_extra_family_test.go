package cliproxy

import (
	"reflect"
	"testing"

	"github.com/MoeForge/moego/ojson"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/thinking/provider/claude"
)

// t_6fc7d435: an extra must never inherit a thinking-off form the vendor rejects on new models
// ("disabled", "between_tools") just because the newest-created catalog row happens to carry one.
func TestAppendDPXClaudeExtraModelsThinkingOffIsAdaptiveLowest(t *testing.T) {
	levels := []string{"low", "medium", "high", "xhigh", "max"}
	base := []*ModelInfo{
		{ID: "claude-opus-1-1", Type: "claude", OwnedBy: "anthropic", Created: 10, ContextLength: 111111, MaxCompletionTokens: 1111,
			Thinking: &registry.ThinkingSupport{ZeroAllowed: false, DynamicAllowed: true, Levels: levels}},
		{ID: "claude-sonnet-1-1", Type: "claude", OwnedBy: "anthropic", Created: 20, ContextLength: 222222, MaxCompletionTokens: 2222,
			Thinking: &registry.ThinkingSupport{ZeroAllowed: false, DynamicAllowed: true, Levels: levels}},
		// Newest row overall, sonnet-5-5-shaped: zero allowed and a between_tools disable form.
		{ID: "claude-sonnet-8-8", Type: "claude", OwnedBy: "anthropic", Created: 100, ContextLength: 333333, MaxCompletionTokens: 3333,
			Thinking: &registry.ThinkingSupport{ZeroAllowed: true, DynamicAllowed: true, DisableType: "between_tools", Levels: levels}},
	}
	got := appendDPXClaudeExtraModels(base, []config.DPXClaudeExtraModel{{ID: "claude-sonnet-9-9"}, {ID: "claude-opus-9-9"}})
	byID := map[string]*ModelInfo{}
	for _, m := range got {
		byID[m.ID] = m
	}
	if base[2].Thinking.DisableType != "between_tools" || !base[2].Thinking.ZeroAllowed {
		t.Fatal("catalog template mutated")
	}
	for _, id := range []string{"claude-sonnet-9-9", "claude-opus-9-9"} {
		info := byID[id]
		if info == nil {
			t.Fatalf("%s not registered", id)
		}
		body := []byte(`{"model":"` + id + `","messages":[{"role":"user","content":"hi"}],"thinking":{"type":"disabled"}}`)
		out, err := thinking.ApplyThinkingWithModelInfo(body, nil, id, "claude", "claude", "claude", info)
		if err != nil {
			t.Fatalf("%s ApplyThinking: %v", id, err)
		}
		if typ := ojson.GetBytes(out, "thinking.type").String(); typ != "adaptive" {
			t.Fatalf("%s thinking.type = %q, want adaptive; body=%s", id, typ, out)
		}
		if eff := ojson.GetBytes(out, "output_config.effort").String(); eff != "low" {
			t.Fatalf("%s effort = %q, want low; body=%s", id, eff, out)
		}
	}
	// Limits come from the same-family template.
	if m := byID["claude-opus-9-9"]; m.ContextLength != 111111 || m.MaxCompletionTokens != 1111 {
		t.Fatalf("opus extra limits = %d/%d, want opus template 111111/1111", m.ContextLength, m.MaxCompletionTokens)
	}
	if m := byID["claude-sonnet-9-9"]; m.ContextLength != 333333 || m.MaxCompletionTokens != 3333 {
		t.Fatalf("sonnet extra limits = %d/%d, want newest sonnet 333333/3333", m.ContextLength, m.MaxCompletionTokens)
	}
}

// Unknown family (no catalog row of that family): template stays the newest-created row, as before.
func TestAppendDPXClaudeExtraModelsUnknownFamilyFallsBackToNewest(t *testing.T) {
	base := []*ModelInfo{
		{ID: "claude-opus-1-1", Type: "claude", Created: 10, ContextLength: 111111},
		{ID: "claude-fable-1-1", Type: "claude", Created: 50, ContextLength: 555555},
	}
	got := appendDPXClaudeExtraModels(base, []config.DPXClaudeExtraModel{{ID: "claude-mythos-9-9"}})
	if m := got[len(got)-1]; m.ID != "claude-mythos-9-9" || m.ContextLength != 555555 {
		t.Fatalf("mythos extra = %s ctx %d, want newest template ctx 555555", m.ID, m.ContextLength)
	}
}

// D-3: ids with their own catalog row are untouched. Every Claude row of the embedded models.json,
// offered again as an extra beside new extras, keeps its pointer and its exact contents.
func TestAppendDPXClaudeExtraModelsCatalogRowsFrozen(t *testing.T) {
	base := registry.GetClaudeModels()
	if len(base) == 0 {
		t.Fatal("embedded Claude catalog is empty")
	}
	snapshot := make([]ModelInfo, len(base))
	thinkSnap := make([]*registry.ThinkingSupport, len(base))
	extras := []config.DPXClaudeExtraModel{{ID: "claude-opus-9-9"}, {ID: "claude-sonnet-9-9"}, {ID: "claude-mythos-9-9"}}
	for i, m := range base {
		snapshot[i] = *m
		if m.Thinking != nil {
			ts := *m.Thinking
			ts.Levels = append([]string(nil), m.Thinking.Levels...)
			thinkSnap[i] = &ts
		}
		extras = append(extras, config.DPXClaudeExtraModel{ID: m.ID})
	}
	got := appendDPXClaudeExtraModels(base, extras)
	if len(got) != len(base)+3 {
		t.Fatalf("len = %d, want %d", len(got), len(base)+3)
	}
	for i, m := range base {
		if got[i] != m {
			t.Fatalf("row %s replaced", m.ID)
		}
		cur := *got[i]
		cur.Thinking, snapshot[i].Thinking = nil, nil
		if !reflect.DeepEqual(cur, snapshot[i]) {
			t.Fatalf("row %s changed", m.ID)
		}
		if !reflect.DeepEqual(got[i].Thinking, thinkSnap[i]) {
			t.Fatalf("row %s thinking changed: %+v vs %+v", m.ID, got[i].Thinking, thinkSnap[i])
		}
	}
	for _, m := range got[len(base):] {
		if m.Thinking != nil && (m.Thinking.ZeroAllowed || m.Thinking.DisableType != "") {
			t.Fatalf("extra %s thinking = %+v, want strict form", m.ID, m.Thinking)
		}
	}
}
