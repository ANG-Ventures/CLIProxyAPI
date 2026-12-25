package brandalias

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/format"
	"maps"
	"os"
	"slices"
	"testing"
)

const (
	policyFilePath  = "testdata/cpa-brand-scrub-policy.json"
	policyTablePath = "policy_table.go"
)

type policyFile struct {
	Default     string            `json:"default"`
	Exceptions  map[string]string `json:"exceptions"`
	RequiredOn  []string          `json:"required_on"`
	LaneAliases map[string]string `json:"lane_aliases"`
}

// The policy file folds openai into codex and gemini into antigravity; the
// plugin sees them as separate executor lanes with the same verdict. These are
// the only spellings the plugin resolves differently from the policy file.
var (
	separateLanes = []string{"openai", "gemini"}
	pluginAliases = map[string]string{"google": "gemini", "vertex": "gemini", "aistudio": "gemini"}
)

func readPolicyFile(t *testing.T) policyFile {
	t.Helper()
	raw, err := os.ReadFile(policyFilePath)
	if err != nil {
		t.Fatal(err)
	}
	var p policyFile
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatal(err)
	}
	if len(p.Exceptions) == 0 || len(p.RequiredOn) == 0 || len(p.LaneAliases) == 0 {
		t.Fatalf("policy file is missing a verdict field: %+v", p)
	}
	return p
}

func renderPolicyTable(t *testing.T, p policyFile) []byte {
	t.Helper()
	aliases := maps.Clone(p.LaneAliases)
	for _, lane := range separateLanes {
		delete(aliases, lane)
	}
	maps.Copy(aliases, pluginAliases)
	var required []string
	for _, lane := range p.RequiredOn {
		if raw, ok := aliases[lane]; ok {
			lane = raw
		}
		if !slices.Contains(required, lane) {
			required = append(required, lane)
		}
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, "// Code generated from %s by go generate; DO NOT EDIT.\n\npackage brandalias\n\nvar (\n", policyFilePath)
	fmt.Fprintf(&b, "// requiredOn lanes MUST be aliased. The plugin itself only acts on configured Lanes.\nrequiredOn = %#v\n", required)
	b.WriteString("// exceptions are OFF by ruling: refused even when a config lists them.\nexceptions = map[string]bool{\n")
	for _, lane := range slices.Sorted(maps.Keys(p.Exceptions)) {
		if p.Exceptions[lane] != "off" {
			t.Fatalf("exception %q is %q, want off", lane, p.Exceptions[lane])
		}
		fmt.Fprintf(&b, "%q: true,\n", lane)
	}
	b.WriteString("}\n// laneAliases: other spelling -> raw lane.\nlaneAliases = map[string]string{\n")
	for _, name := range slices.Sorted(maps.Keys(aliases)) {
		fmt.Fprintf(&b, "%q: %q,\n", name, aliases[name])
	}
	b.WriteString("}\n)\n")
	out, err := format.Source(b.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestPolicyTableMatchesPolicyFile(t *testing.T) {
	want := renderPolicyTable(t, readPolicyFile(t))
	if os.Getenv("UPDATE_POLICY_TABLE") != "" {
		if err := os.WriteFile(policyTablePath, want, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	got, err := os.ReadFile(policyTablePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s is not generated from %s; run go generate. want:\n%s", policyTablePath, policyFilePath, want)
	}
}

// Every name the policy file knows has the same verdict in the compiled table.
func TestPolicyVerdictsAgree(t *testing.T) {
	p := readPolicyFile(t)
	if p.Default != "on" {
		t.Fatalf("default %q: reporting an unlisted provider assumes unlisted means ON", p.Default)
	}
	names := append(slices.Collect(maps.Keys(p.Exceptions)), p.RequiredOn...)
	for name, lane := range p.LaneAliases {
		names = append(names, name, lane)
	}
	for _, name := range names {
		canonical := name
		if lane, ok := p.LaneAliases[name]; ok {
			canonical = lane
		}
		if want := p.Exceptions[canonical] == "off"; IsException(name) != want {
			t.Errorf("%q: exception=%v, policy file says %v", name, !want, want)
		}
		if want := slices.Contains(p.RequiredOn, canonical); slices.Contains(requiredOn, canonicalLane(name)) != want {
			t.Errorf("%q: required=%v, policy file says %v", name, !want, want)
		}
	}
}
