package contentalias

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// t_9d7b44d4: the model names the tool it is about to call (or its argument
// key) in visible text before the tool_use block. Those are declared symbols of
// this request; before the fix the strict prose decode accepted only word and
// literal symbols and refused the turn with unknown_prose_symbol (dtlr, opus-5-6,
// 4 of 8 tool turns on 2026-12-21).
const proseToolRequest = `{"model":"m","tools":[{"name":"mcp__bpx__echo_probe","description":"Echo.","input_schema":{"type":"object","properties":{"text":{"type":"string"}},"required":["text"]}}],"messages":[{"role":"user","content":"call it"}]}`

func proseToolAliases(t *testing.T) (*RequestMap, string, string) {
	t.Helper()
	wire, m, err := Prepare([]byte(proseToolRequest), testSession(t))
	if err != nil {
		t.Fatal(err)
	}
	n, _ := parse(wire)
	tool := n.get("tools").items[0]
	toolAlias := tool.get("name").str()
	props := tool.get("input_schema").get("properties")
	if !strings.HasPrefix(toolAlias, "dpx_v1_t_") || props == nil || len(props.fields) != 1 {
		t.Fatalf("unexpected wire: %s", wire)
	}
	return m, toolAlias, props.fields[0].key.text
}

func proseStream(t *testing.T, m *RequestMap, text, toolAlias, propAlias string) ([]byte, error) {
	t.Helper()
	raw := event(map[string]any{"type": "message_start", "message": map[string]any{"content": []any{}}})
	raw = append(raw, event(map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]string{"type": "text", "text": ""}})...)
	// Split mid-alias: the decoder must hold the token across deltas.
	cut := len(text) / 2
	raw = append(raw, event(map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]string{"type": "text_delta", "text": text[:cut]}})...)
	raw = append(raw, event(map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]string{"type": "text_delta", "text": text[cut:]}})...)
	raw = append(raw, event(map[string]any{"type": "content_block_stop", "index": 0})...)
	input, _ := json.Marshal(map[string]string{propAlias: "hello"})
	raw = append(raw, event(map[string]any{"type": "content_block_start", "index": 1, "content_block": map[string]any{"type": "tool_use", "id": "toolu_1", "name": toolAlias, "input": map[string]any{}}})...)
	raw = append(raw, event(map[string]any{"type": "content_block_delta", "index": 1, "delta": map[string]string{"type": "input_json_delta", "partial_json": string(input)}})...)
	raw = append(raw, event(map[string]any{"type": "content_block_stop", "index": 1})...)
	raw = append(raw, event(map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": "tool_use"}})...)
	raw = append(raw, event(map[string]string{"type": "message_stop"})...)
	s := m.NewStream()
	out, err := s.Feed(raw)
	if err != nil {
		return nil, err
	}
	if _, err := s.Finish(); err != nil {
		return nil, err
	}
	return out, nil
}

func TestProseNamesDeclaredToolAndPropertyStream(t *testing.T) {
	m, toolAlias, propAlias := proseToolAliases(t)
	text := "I'll call `" + toolAlias + "` once, with " + propAlias + " set to hello. Calling " + toolAlias + "."
	out, err := proseStream(t, m, text, toolAlias, propAlias)
	if err != nil {
		t.Fatalf("turn refused: %v", err)
	}
	got := string(out)
	if strings.Contains(got, "dpx_v1_") {
		t.Fatalf("alias reached the caller: %s", got)
	}
	var text2 strings.Builder
	for _, line := range strings.Split(got, "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var ev struct {
			Delta struct{ Text string } `json:"delta"`
		}
		_ = json.Unmarshal([]byte(line[6:]), &ev)
		text2.WriteString(ev.Delta.Text)
	}
	want := "I'll call `mcp__bpx__echo_probe` once, with text set to hello. Calling mcp__bpx__echo_probe."
	if text2.String() != want {
		t.Fatalf("restored prose = %q, want %q", text2.String(), want)
	}
	if !strings.Contains(got, `"name":"mcp__bpx__echo_probe"`) || !strings.Contains(got, `{\"text\":\"hello\"}`) {
		t.Fatalf("tool_use not restored: %s", got)
	}
}

func TestProseNamesDeclaredToolAndPropertyJSON(t *testing.T) {
	m, toolAlias, propAlias := proseToolAliases(t)
	response, _ := json.Marshal(map[string]any{"content": []any{
		map[string]string{"type": "text", "text": "Calling " + toolAlias + " with " + propAlias + "."},
		map[string]any{"type": "tool_use", "id": "toolu_1", "name": toolAlias, "input": map[string]string{propAlias: "hello"}},
	}})
	out, err := m.RestoreJSON(response)
	if err != nil {
		t.Fatalf("turn refused: %v", err)
	}
	n, _ := parse(out)
	if got := n.get("content").items[0].get("text").str(); got != "Calling mcp__bpx__echo_probe with text." {
		t.Fatalf("restored prose = %q", got)
	}
}

// The refusal itself stays: an alias-shaped token the map does not hold.
func TestProseUnknownSymbolStillRefused(t *testing.T) {
	m, toolAlias, propAlias := proseToolAliases(t)
	for _, bogus := range []string{"dpx_v1_t_zzzzz_zzzzz", toolAlias + "x", "dpx_v1_p_" + strings.Repeat("0", 24)} {
		_, err := proseStream(t, m, "Calling "+bogus+" now.", toolAlias, propAlias)
		if !errors.Is(err, Error("unknown_prose_symbol")) && (err == nil || !strings.Contains(err.Error(), "unknown_prose_symbol")) {
			t.Fatalf("%s: stream err = %v, want unknown_prose_symbol", bogus, err)
		}
		response, _ := json.Marshal(map[string]any{"content": []any{map[string]string{"type": "text", "text": "Calling " + bogus + "."}}})
		if _, err := m.RestoreJSON(response); err == nil || !strings.Contains(err.Error(), "unknown_prose_symbol") {
			t.Fatalf("%s: json err = %v, want unknown_prose_symbol", bogus, err)
		}
	}
}
