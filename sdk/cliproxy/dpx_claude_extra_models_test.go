package cliproxy

import (
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

// t_4daada69: a DPX unit whose seat serves Mythos registers it beside the catalog; before this the
// Claude OAuth credential only carried the catalog ids and routing answered 400 "unknown provider".
func TestAppendDPXClaudeExtraModelsRegistersSeatIDs(t *testing.T) {
	base := registry.GetClaudeModels()
	if len(base) == 0 {
		t.Fatal("embedded Claude catalog is empty")
	}
	var newest *ModelInfo
	for _, m := range base {
		if newest == nil || m.Created > newest.Created {
			newest = m
		}
	}
	extras := []config.DPXClaudeExtraModel{
		{ID: "claude-mythos-5-2", ContextLength: 1000000},
		{ID: "claude-mythos-5-1"},
		{ID: "claude-mythos-5-2"}, // repeat: skipped
		{ID: "  "},                // blank: skipped
		{ID: base[0].ID},          // already in the catalog: skipped
	}
	got := appendDPXClaudeExtraModels(base, extras)
	if len(got) != len(base)+2 {
		t.Fatalf("len = %d, want %d", len(got), len(base)+2)
	}
	byID := map[string]*ModelInfo{}
	for _, m := range got {
		byID[m.ID] = m
	}
	m52, m51 := byID["claude-mythos-5-2"], byID["claude-mythos-5-1"]
	if m52 == nil || m51 == nil {
		t.Fatalf("extras missing: %v", byID)
	}
	if m52.Type != "claude" || m52.OwnedBy != "anthropic" || m52.DisplayName != "claude-mythos-5-2" {
		t.Fatalf("extra identity = %+v", m52)
	}
	if m52.ContextLength != 1000000 {
		t.Fatalf("context = %d, want 1000000", m52.ContextLength)
	}
	if m51.ContextLength != newest.ContextLength {
		t.Fatalf("unset context = %d, want template %d", m51.ContextLength, newest.ContextLength)
	}
	if (newest.Thinking == nil) != (m52.Thinking == nil) {
		t.Fatalf("thinking not copied from template %s", newest.ID)
	}
	if newest.Thinking != nil && m52.Thinking == newest.Thinking {
		t.Fatal("thinking shares the catalog pointer")
	}
	if newest.ID == "claude-mythos-5-2" || newest.DisplayName == "claude-mythos-5-2" {
		t.Fatal("template unexpectedly mutated")
	}
}

// `auto` (GetFirstAvailableModel) ranks by Created; a cloned template timestamp made it pick a Mythos id.
func TestAppendDPXClaudeExtraModelsAutoPickUnchanged(t *testing.T) {
	// Template newest and its id sorts after "claude-mythos": a copied Created would tie it and win on id.
	base := []*ModelInfo{{ID: "claude-opus-t4d", Type: "claude", Created: 4000000000},
		{ID: "claude-haiku-t4d", Type: "claude", Created: 1}}
	reg := registry.GetGlobalRegistry()
	const client = "t_4daada69-dpx-extra-auto"
	defer reg.UnregisterClient(client)
	reg.RegisterClient(client, "claude", base)
	want, err := reg.GetFirstAvailableModel("claude")
	if err != nil {
		t.Fatal(err)
	}
	reg.RegisterClient(client, "claude", appendDPXClaudeExtraModels(base, []config.DPXClaudeExtraModel{
		{ID: "claude-mythos-5-2", ContextLength: 1000000}, {ID: "claude-mythos-5-1"}}))
	got, err := reg.GetFirstAvailableModel("claude")
	if err != nil {
		t.Fatal(err)
	}
	if want != "claude-opus-t4d" || got != want {
		t.Fatalf("auto with extras = %q, without = %q", got, want)
	}
}

func TestAppendDPXClaudeExtraModelsNoExtrasIsIdentity(t *testing.T) {
	base := registry.GetClaudeModels()
	got := appendDPXClaudeExtraModels(base, nil)
	if len(got) != len(base) {
		t.Fatalf("len = %d, want %d", len(got), len(base))
	}
	for i := range base {
		if got[i] != base[i] {
			t.Fatalf("model %d replaced", i)
		}
	}
}

func TestDPXClaudeExtraModelsConfigParses(t *testing.T) {
	// The shape claude-dpx dpx_unit.cpa_config renders (t_4daada69).
	var cfg config.Config
	src := "port: 1\ndpx-claude-extra-models:\n  - id: \"claude-mythos-5-2\"\n    context-length: 1000000\n  - id: \"claude-mythos-5-1\"\n"
	if err := yaml.Unmarshal([]byte(src), &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.DPXClaudeExtraModels) != 2 || cfg.DPXClaudeExtraModels[0].ID != "claude-mythos-5-2" ||
		cfg.DPXClaudeExtraModels[0].ContextLength != 1000000 || cfg.DPXClaudeExtraModels[1].ContextLength != 0 {
		t.Fatalf("parsed = %+v", cfg.DPXClaudeExtraModels)
	}
}
