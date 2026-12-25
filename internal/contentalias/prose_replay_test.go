package contentalias

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

const replayTools = `[{"name":"mcp__bpx__echo_probe","input_schema":{"type":"object","properties":{"text":{"type":"string"}}}},{"name":"mcp__bpx__send","input_schema":{"type":"object","properties":{"text":{"type":"string"}}}},{"name":"Read","input_schema":{"type":"object","properties":{"file_path":{"type":"string"}}}}]`

type wireMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

func prepareTurn(t *testing.T, s *Session, messages ...wireMessage) (*node, *RequestMap) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"model": "m", "tools": json.RawMessage(replayTools), "messages": messages})
	if err != nil {
		t.Fatal(err)
	}
	wire, m, err := Prepare(raw, s)
	if err != nil {
		t.Fatal(err)
	}
	n, err := parse(wire)
	if err != nil {
		t.Fatal(err)
	}
	return n, m
}

func freshReplays(t *testing.T, budget int) {
	t.Helper()
	old := replays
	replays = newProseReplay(budget)
	t.Cleanup(func() { replays = old })
}

func declaredAliases(n *node) (names, keys []string) {
	for _, tool := range n.get("tools").items {
		names = append(names, tool.get("name").str())
		keys = append(keys, tool.get("input_schema").get("properties").fields[0].key.text)
	}
	return names, keys
}

// restoreText is what the caller receives for upstream text, by SSE and by JSON.
// A toolID adds a call of the first declared tool after the text.
func restoreText(t *testing.T, m *RequestMap, text, toolID string, sse bool) string {
	t.Helper()
	call := map[string]any{"type": "tool_use", "id": toolID, "name": m.st.Tools["mcp__bpx__echo_probe"].Alias, "input": map[string]any{}}
	if !sse {
		content := []any{map[string]string{"type": "text", "text": text}}
		if toolID != "" {
			content = append(content, call)
		}
		raw, _ := json.Marshal(map[string]any{"content": content})
		out, err := m.RestoreJSON(raw)
		if err != nil {
			t.Fatal(err)
		}
		n, _ := parse(out)
		return n.get("content").items[0].get("text").str()
	}
	raw := event(map[string]any{"type": "message_start", "message": map[string]any{"content": []any{}}})
	raw = append(raw, event(map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]string{"type": "text", "text": ""}})...)
	for len(text) > 0 {
		cut := min(5, len(text)) // ASCII fixtures: symbols straddle many deltas
		raw = append(raw, event(map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]string{"type": "text_delta", "text": text[:cut]}})...)
		text = text[cut:]
	}
	raw = append(raw, event(map[string]any{"type": "content_block_stop", "index": 0})...)
	if toolID != "" {
		raw = append(raw, event(map[string]any{"type": "content_block_start", "index": 1, "content_block": call})...)
		raw = append(raw, event(map[string]any{"type": "content_block_stop", "index": 1})...)
	}
	raw = append(raw, event(map[string]string{"type": "message_stop"})...)
	out, err := m.RestoreSSE(raw)
	if err != nil {
		t.Fatal(err)
	}
	var got strings.Builder
	for _, line := range strings.Split(string(out), "\n") {
		var ev struct {
			Delta struct{ Text string }
		}
		if data, ok := strings.CutPrefix(line, "data: "); ok && json.Unmarshal([]byte(data), &ev) == nil {
			got.WriteString(ev.Delta.Text)
		}
	}
	return got.String()
}

func assistantText(n *node, message int) string {
	return n.get("messages").items[message].get("content").items[0].get("text").str()
}

// toolTurn is a finished tool turn as the caller replays it.
func toolTurn(text, id string) []wireMessage {
	return []wireMessage{
		{"assistant", []any{
			map[string]string{"type": "text", "text": text},
			map[string]any{"type": "tool_use", "id": id, "name": "mcp__bpx__echo_probe", "input": map[string]string{"text": "hello"}},
		}},
		{"user", []any{map[string]any{"type": "tool_result", "tool_use_id": id, "content": "hello"}}},
	}
}

// sameTextBlocks are upstream texts that all restore to one caller text.
func sameTextBlocks(names, keys []string) []string {
	return []string{
		names[0] + " then mcp__bpx__send with text",
		"mcp__bpx__echo_probe then " + names[1] + " with text",
		names[0] + " then " + names[1] + " with " + keys[0],
		names[0] + " then " + names[1] + " with " + keys[1],
		"mcp__bpx__echo_probe then mcp__bpx__send with text",
	}
}

const sameText = "mcp__bpx__echo_probe then mcp__bpx__send with text"

// Blocks that restore to one text but were written with different symbols each
// go back as written: the tool call after a block says which one it is, also
// when all of them answered the same request.
func TestSameTextToolTurnsKeepTheirOwnSymbols(t *testing.T) {
	for name, sse := range map[string]bool{"sse": true, "json": false} {
		t.Run(name, func(t *testing.T) {
			freshReplays(t, replayBudget)
			s := testSession(t)
			user := wireMessage{"user", "call it"}
			first, m := prepareTurn(t, s, user)
			blocks := sameTextBlocks(declaredAliases(first))
			all := []wireMessage{user}
			for i, upstream := range blocks {
				id := fmt.Sprintf("toolu_%d", i)
				if got := restoreText(t, m, upstream, id, sse); got != sameText {
					t.Fatalf("restored %q", got)
				}
				all = append(all, toolTurn(sameText, id)...)
			}
			history, _ := prepareTurn(t, s, all...)
			for i, upstream := range blocks {
				alone, _ := prepareTurn(t, s, append([]wireMessage{user}, toolTurn(sameText, fmt.Sprintf("toolu_%d", i))...)...)
				if got := assistantText(alone, 1); got != upstream {
					t.Errorf("continuation %d = %q, upstream wrote %q", i, got, upstream)
				}
				if got := assistantText(history, 1+2*i); got != upstream {
					t.Errorf("history block %d = %q, upstream wrote %q", i, got, upstream)
				}
			}
		})
	}
}

// Without a tool call after it, a block is told apart by the conversation
// before it, whatever cache_control or string form the client gives that.
func TestSameTextAnswersKeepTheirOwnSymbols(t *testing.T) {
	for name, sse := range map[string]bool{"sse": true, "json": false} {
		t.Run(name, func(t *testing.T) {
			freshReplays(t, replayBudget)
			s := testSession(t)
			history := []wireMessage{{"user", "again"}}
			first, m := prepareTurn(t, s, history...)
			blocks := sameTextBlocks(declaredAliases(first))
			for i, upstream := range blocks {
				if got := restoreText(t, m, upstream, "", sse); got != sameText {
					t.Fatalf("restored %q", got)
				}
				history[len(history)-1].Content = []any{map[string]any{"type": "text", "text": "again", "cache_control": map[string]string{"type": "ephemeral"}}}
				history = append(history, wireMessage{"assistant", []any{map[string]string{"type": "text", "text": sameText}}}, wireMessage{"user", "again"})
				var n *node
				n, m = prepareTurn(t, s, history...)
				for j := range i + 1 {
					if got := assistantText(n, 1+2*j); got != blocks[j] {
						t.Errorf("turn %d block %d = %q, upstream wrote %q", i, j, got, blocks[j])
					}
				}
			}
		})
	}
}

// Two answers to one request with no tool call after them cannot be told apart:
// neither mapping is used, and no declared tool name goes out raw.
func TestSameTextSameOriginUsesNeitherMapping(t *testing.T) {
	for name, sse := range map[string]bool{"sse": true, "json": false} {
		t.Run(name, func(t *testing.T) {
			s := testSession(t)
			user := wireMessage{"user", "x"}
			first, m := prepareTurn(t, s, user)
			names, keys := declaredAliases(first)
			blocks := sameTextBlocks(names, keys)
			want := names[0] + " then " + names[1] + " with text"
			for i := range blocks {
				for j := range blocks {
					if i == j {
						continue
					}
					freshReplays(t, replayBudget)
					restoreText(t, m, blocks[i], "", sse)
					restoreText(t, m, blocks[j], "", sse)
					n, _ := prepareTurn(t, s, user, wireMessage{"assistant", []any{map[string]string{"type": "text", "text": sameText}}})
					if got := assistantText(n, 1); got != want {
						t.Errorf("blocks %d, %d: %q, want %q", i, j, got, want)
					}
				}
			}
		})
	}
}

// The continuation of a tool turn: the restored preamble comes back beside its
// tool_use, and upstream must read exactly the bytes it wrote in turn 1.
func TestReplayedPreambleReachesUpstreamByteIdentical(t *testing.T) {
	for name, sse := range map[string]bool{"sse": true, "json": false} {
		t.Run(name, func(t *testing.T) {
			freshReplays(t, replayBudget)
			s := testSession(t)
			user := wireMessage{"user", "call it"}
			first, m := prepareTurn(t, s, user)
			names, keys := declaredAliases(first)
			brand, err := m.st.encodeText("Hermes")
			if err != nil {
				t.Fatal(err)
			}
			for _, upstream := range []string{
				"I'll call `" + names[0] + "` once, with " + keys[0] + " set to the text hello. Calling " + names[0] + ".",
				names[1] + ":" + keys[1] + "," + keys[0], // two keys with one spelling
				"glued" + names[0] + "-ish text",
				"Read the text, then mcp__bpx__send it.", // raw names upstream wrote itself
				brand + " uses " + names[2] + " on " + keys[2],
			} {
				restored := restoreText(t, m, upstream, "toolu_1", sse)
				if strings.Contains(restored, "dpx_v1_") {
					t.Fatalf("alias reached the caller: %q", restored)
				}
				second, _ := prepareTurn(t, s, append([]wireMessage{user}, toolTurn(restored, "toolu_1")...)...)
				if got := assistantText(second, 1); got != upstream {
					t.Fatalf("turn 2 assistant text = %q, upstream wrote %q", got, upstream)
				}
			}
		})
	}
}

// With no memory of the block (another unit, an eviction, an edited text) a
// declared tool name still never goes upstream raw in assistant text.
func TestUnrememberedAssistantTextAliasesDeclaredTools(t *testing.T) {
	freshReplays(t, replayBudget)
	s := testSession(t)
	first, _ := prepareTurn(t, s, wireMessage{"user", "x"})
	names, _ := declaredAliases(first)
	text := "Use `mcp__bpx__echo_probe`, (mcp__bpx__send) not mcp__bpx__echo_probe2, xmcp__bpx__send, Read-only, read or mcp__other__tool with text."
	want := "Use `" + names[0] + "`, (" + names[1] + ") not mcp__bpx__echo_probe2, xmcp__bpx__send, Read-only, read or mcp__other__tool with text."
	n, _ := prepareTurn(t, s, wireMessage{"user", text}, wireMessage{"assistant", []any{map[string]string{"type": "text", "text": text}}}, wireMessage{"assistant", text})
	if got := n.get("messages").items[0].get("content").str(); got != text {
		t.Fatalf("user text changed: %q", got)
	}
	if got := assistantText(n, 1); got != want {
		t.Fatalf("assistant block = %q, want %q", got, want)
	}
	if got := n.get("messages").items[2].get("content").str(); got != want {
		t.Fatalf("assistant string = %q, want %q", got, want)
	}
}

func TestReplayMemoryIsBounded(t *testing.T) {
	r := newProseReplay(6)
	key := func(s string) [32]byte { return sha256.Sum256([]byte(s)) }
	span := []proseSpan{{0, 1, "a"}}
	r.put(key("1"), span)
	r.put(key("2"), span)
	r.put(key("3"), span)
	r.get(key("1"))
	r.put(key("4"), span)
	if _, ok := r.get(key("2")); ok || r.used != 6 || len(r.entries) != 3 || r.recent.Len() != 3 {
		t.Fatalf("least recent entry kept: used %d, entries %d", r.used, len(r.entries))
	}
	if _, ok := r.get(key("1")); !ok {
		t.Fatal("replayed entry evicted")
	}
	r.put(key("big"), make([]proseSpan, 7))
	if r.used != 0 || len(r.entries) != 0 {
		t.Fatalf("over budget: used %d, entries %d", r.used, len(r.entries))
	}
}
