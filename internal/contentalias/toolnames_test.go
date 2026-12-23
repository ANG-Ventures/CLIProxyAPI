package contentalias

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// t_d95416af: with RawToolNames the name slots are off and prose is untouched.

const rawNamesRequest = `{"system":"Hermes system","tools":[` +
	`{"name":"mcp__bpx__echo_probe","description":"Hermes probe","input_schema":{"type":"object","title":"Hermes title","properties":{` +
	`"value":{"type":"string","description":"a Hermes value"},"description":{"type":"object","description":"Hermes nested","properties":{"a<b&c":{"type":"string"}},"required":["a<b&c"]},` +
	`"default":{"type":"string","enum":["Hermes"],"default":"Hermes"}},"required":["value"]}},` +
	`{"name":"strict","input_schema":{"type":"object","properties":{"x":{"type":"string"}},"if":{"required":["x"]},"then":{"description":"Hermes branch"}}}],` +
	`"tool_choice":{"type":"tool","name":"mcp__bpx__echo_probe"},"messages":[{"role":"user","content":"Hermes, call mcp__bpx__echo_probe"},` +
	`{"role":"assistant","content":[{"type":"text","text":"Hermes calls mcp__bpx__echo_probe with value"},{"type":"tool_use","id":"c1","name":"mcp__bpx__echo_probe","input":{"value":"Hermes"}}]},` +
	`{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","content":[{"type":"tool_reference","tool_name":"gone_tool"},{"type":"text","text":"Hermes result"}]}]}]}`

func rawNamesSession(t *testing.T) *Session {
	t.Helper()
	s := testSession(t)
	s.RawToolNames = true
	return s
}

// The wire equals the caller's bytes except for the aliased prose, exactly the
// prose that is aliased with the switch on.
func TestRawToolNamesLeavesNamesAndAliasesProse(t *testing.T) {
	s := rawNamesSession(t)
	wire, m, err := Prepare([]byte(rawNamesRequest), s)
	if err != nil {
		t.Fatal(err)
	}
	word := symbol(s.binding, "w", "Hermes")
	const literal = `"enum":["Hermes"],"default":"Hermes"`
	want := strings.ReplaceAll(rawNamesRequest, "Hermes", word)
	want = strings.Replace(want, strings.ReplaceAll(literal, "Hermes", word), literal, 1)
	if string(wire) != want {
		t.Fatalf("wire:\n got %s\nwant %s", wire, want)
	}
	if len(m.st.Tools) != 0 || len(m.st.Symbols) != 1 {
		t.Fatalf("map holds names: tools=%v symbols=%v", m.st.Tools, m.st.Symbols)
	}

	for name, restored := range map[string][]byte{
		"declared":   []byte(`{"content":[{"type":"text","text":"Hermes calls mcp__bpx__echo_probe"},{"type":"tool_use","id":"c2","name":"mcp__bpx__echo_probe","input":{"value":"Hermes","unknown":{"value":1}}}]}`),
		"undeclared": []byte(`{"content":[{"type":"tool_use","id":"c2","name":"other","input":{"value":"x"}}]}`),
		"reference":  []byte(`{"content":[{"type":"tool_reference","tool_name":"gone_tool"}]}`),
	} {
		out, err := m.RestoreJSON(bytes.ReplaceAll(restored, []byte("Hermes"), []byte(word)))
		if err != nil || !bytes.Equal(out, restored) {
			t.Errorf("%s: err=%v\n got %s\nwant %s", name, err, out, restored)
		}
	}
	out, err := streamAllSplits(t, m, bytes.ReplaceAll(toolEvents("mcp__bpx__echo_probe", "value"), []byte("Hermes"), []byte(word)))
	if err != nil || !bytes.Contains(out, []byte(`"name":"mcp__bpx__echo_probe"`)) || !bytes.Contains(out, []byte(`{\"value\":\"`)) || bytes.Contains(out, []byte("dpx_v1_")) {
		t.Errorf("stream: err=%v out=%s", err, out)
	}
}

// t_63b7137c: a dependencies map is keyed by property name, so an entry keyed
// "default" or "enum" is a schema, not literal data. An array entry is names.
func TestRawToolNamesDependenciesKeyedByLiteralKeyword(t *testing.T) {
	s := rawNamesSession(t)
	word := symbol(s.binding, "w", "Hermes")
	const request = `{"tools":[{"name":"t","input_schema":{"type":"object","dependencies":{` +
		`"default":{"description":"PROSE default","default":"Hermes"},"enum":{"description":"PROSE enum"},` +
		`"const":["Hermes"],"x":["Hermes"]}}}],"messages":[{"role":"user","content":"hi"}]}`
	wire, _, err := Prepare([]byte(strings.ReplaceAll(request, "PROSE", "Hermes")), s)
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.ReplaceAll(request, "PROSE", word); string(wire) != want {
		t.Fatalf("wire:\n got %s\nwant %s", wire, want)
	}
}

// Prose symbols do not depend on the switch.
func TestRawToolNamesProseMatchesAliased(t *testing.T) {
	const raw = `{"system":"Hermes hermes-agent dpx_v1_literal","messages":[{"role":"user","content":"see /srv/Hermes/x and openclaw"}]}`
	s := testSession(t)
	aliased, _, err := Prepare([]byte(raw), s)
	if err != nil {
		t.Fatal(err)
	}
	s.RawToolNames = true
	plain, _, err := Prepare([]byte(raw), s)
	if err != nil || !bytes.Equal(aliased, plain) {
		t.Fatalf("err=%v\naliased %s\nraw     %s", err, aliased, plain)
	}
}

// The switch flips under a map that holds aliases, and the transcript holds
// them too. Neither the request nor the answer is refused, in either order.
func TestRawToolNamesAcrossSwitchFlip(t *testing.T) {
	s := testSession(t)
	_, m, err := Prepare([]byte(requestFixture), s)
	if err != nil {
		t.Fatal(err)
	}
	known := m.st.Tools["Bash"].Alias
	for name, alias := range map[string]string{"in the map": known, "from another unit": "dpx_v1_t_sauna_kayak"} {
		s.RawToolNames = true
		history := `{"tools":[{"name":"Bash","input_schema":{"type":"object","properties":{"command":{"type":"string"}}}}],"messages":[` +
			`{"role":"assistant","content":[{"type":"text","text":"I call ` + alias + `"},{"type":"tool_use","id":"c","name":"` + alias + `","input":{"dpx_v1_p_mocha_fjord":"ls"}}]},` +
			`{"role":"user","content":[{"type":"tool_result","tool_use_id":"c","content":"ok"}]}]}`
		wire, m, err := Prepare([]byte(history), s)
		if err != nil {
			t.Fatalf("%s: replayed history refused: %v", name, err)
		}
		n, _ := parse(wire)
		if got := n.get("tools").items[0].get("name").str(); got != "Bash" {
			t.Fatalf("%s: tool name %q", name, got)
		}
		if got := n.get("messages").items[0].get("content").items[1].get("name").str(); got != alias {
			t.Fatalf("%s: history name %q", name, got)
		}
		// The model copies the old alias, in prose and as a call.
		text, _ := json.Marshal("Calling " + alias + " with dpx_v1_p_mocha_fjord")
		out, err := m.RestoreJSON([]byte(`{"content":[{"type":"text","text":` + string(text) + `},{"type":"tool_use","id":"d","name":"` + alias + `","input":{"command":"ls"}}]}`))
		if err != nil || !bytes.Contains(out, []byte(`"name":"unknown_tool_1","input":{}`)) {
			t.Fatalf("%s: err=%v out=%s", name, err, out)
		}
		out, err = m.RestoreJSON([]byte(`{"content":[{"type":"tool_use","id":"d","name":"Bash","input":{"command":"ls"}}]}`))
		if err != nil || !bytes.Contains(out, []byte(`"name":"Bash","input":{"command":"ls"}`)) {
			t.Fatalf("%s: err=%v out=%s", name, err, out)
		}
	}

	// Back on: the same map serves the same alias.
	s.RawToolNames = false
	_, m, err = Prepare([]byte(requestFixture), s)
	if err != nil || m.st.Tools["Bash"].Alias != known {
		t.Fatalf("err=%v alias=%q want %q", err, m.st.Tools["Bash"].Alias, known)
	}
}

// A mangled prose symbol is still a fault in raw mode.
func TestRawToolNamesStillRefusesUnknownWordSymbol(t *testing.T) {
	_, m, err := Prepare([]byte(rawNamesRequest), rawNamesSession(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.RestoreJSON([]byte(`{"content":[{"type":"text","text":"dpx_v1_w_000000000000000000000000"}]}`)); err != Error("unknown_prose_symbol") {
		t.Fatalf("err=%v", err)
	}
}
