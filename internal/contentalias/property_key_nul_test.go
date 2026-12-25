package contentalias

import (
	"encoding/json"
	"strings"
	"testing"
)

// A property key is any JSON string, NUL included. Its symbol reads back in
// prose as the whole key, and two properties never share a symbol.
func TestPropertyKeyWithNULRoundTrips(t *testing.T) {
	const child = `{"type":"object","properties":{"b\u0000c":{"type":"string"}}}`
	const tools = `[{"name":"probe","input_schema":{"type":"object","properties":{` +
		`"a\u0000b":{"type":"string"},"\u0000":{"type":"string"},"b":{"type":"string"},` +
		`"x":` + child + `,` +
		// The same tool, path and key bytes as x > b\0c when joined by NUL.
		`"x\u0000b":{"type":"object","properties":{"c":{"type":"string"}}}}}}]`
	request := func(messages ...wireMessage) []byte {
		raw, _ := json.Marshal(map[string]any{"model": "m", "tools": json.RawMessage(tools), "messages": messages})
		return raw
	}
	user := wireMessage{"user", "call it"}
	for name, sse := range map[string]bool{"sse": true, "json": false} {
		t.Run(name, func(t *testing.T) {
			freshReplays(t, replayBudget)
			s := testSession(t)
			wire, m, err := Prepare(request(user), s)
			if err != nil {
				t.Fatal(err)
			}
			n, _ := parse(wire)
			tool := n.get("tools").items[0]
			top := tool.get("input_schema").get("properties").fields
			aliases := []string{top[0].key.text, top[1].key.text, top[2].key.text,
				top[3].value.get("properties").fields[0].key.text, top[4].value.get("properties").fields[0].key.text}
			keys := []string{"a\x00b", "\x00", "b", "b\x00c", "c"}
			seen := map[string]bool{}
			for i, alias := range aliases {
				if seen[alias] {
					t.Errorf("key %q shares the symbol %s", keys[i], alias)
				}
				seen[alias] = true
			}
			upstream := "Set " + strings.Join(aliases, ", ") + "."
			want := "Set " + strings.Join(keys, ", ") + "."

			restored := restoreKeyText(t, m, tool.get("name").str(), upstream, sse)
			if restored != want {
				t.Fatalf("restored %q, want %q", restored, want)
			}
			// The caller replays it: upstream reads the bytes it wrote. The
			// session is reloaded from the store by Prepare.
			turn := toolTurn(restored, "toolu_1")
			turn[0].Content.([]any)[1].(map[string]any)["name"] = "probe"
			turn[0].Content.([]any)[1].(map[string]any)["input"] = map[string]string{"a\x00b": "v"}
			wire, _, err = Prepare(request(append([]wireMessage{user}, turn...)...), s)
			if err != nil {
				t.Fatal(err)
			}
			n, _ = parse(wire)
			if got := assistantText(n, 1); got != upstream {
				t.Errorf("replayed %q, upstream wrote %q", got, upstream)
			}
			if input := n.get("messages").items[1].get("content").items[1].get("input"); input.get(aliases[0]).str() != "v" {
				t.Errorf("tool_use input not aliased: %s", wire)
			}
		})
	}
}

// restoreKeyText is restoreText with the tool call named by the caller.
func restoreKeyText(t *testing.T, m *RequestMap, tool, text string, sse bool) string {
	t.Helper()
	m.st.Tools["mcp__bpx__echo_probe"] = storedTool{Alias: tool}
	defer delete(m.st.Tools, "mcp__bpx__echo_probe")
	return restoreText(t, m, text, "toolu_1", sse)
}

// A stored original this version cannot split into tool, path and key names no
// property: the turn is refused, never answered with a guessed key.
func TestUnsplittablePropertyOriginalIsRefused(t *testing.T) {
	m, toolAlias, propAlias := proseToolAliases(t)
	for _, original := range []string{"tool\x00#\x00a\x00b", "tool\x00key", "key", `["tool","#"]`, `["tool","#","k"]x`} {
		m.st.Symbols[propAlias] = entry{"p", original}
		if _, err := proseStream(t, m, "Set "+propAlias+".", toolAlias, propAlias); err == nil || !strings.Contains(err.Error(), "unknown_prose_symbol") {
			t.Errorf("%q: stream err = %v, want unknown_prose_symbol", original, err)
		}
		response, _ := json.Marshal(map[string]any{"content": []any{map[string]string{"type": "text", "text": "Set " + propAlias + "."}}})
		if _, err := m.RestoreJSON(response); err == nil || !strings.Contains(err.Error(), "unknown_prose_symbol") {
			t.Errorf("%q: json err = %v, want unknown_prose_symbol", original, err)
		}
	}
}

// The stored form of a property is what its alias hashes, so it is pinned, and
// it reads back as the same three parts.
func TestPropertyIDStoredForm(t *testing.T) {
	for want, id := range map[string]propertyID{
		"Read\x00#\x00file_path":          {"Read", "#", "file_path"},
		"t\x00#/properties/x\x00":         {"t", "#/properties/x", ""},
		`["probe","#","a\u0000b"]`:        {"probe", "#", "a\x00b"},
		`["probe","#/x\u0000b","\u003c"]`: {"probe", "#/x\x00b", "<"},
	} {
		if got := id.stored(); got != want {
			t.Errorf("%+v stored as %q, want %q", id, got, want)
		}
		if got, ok := parseProperty(want); !ok || got != id {
			t.Errorf("%q read as %+v %v, want %+v", want, got, ok, id)
		}
	}
}
