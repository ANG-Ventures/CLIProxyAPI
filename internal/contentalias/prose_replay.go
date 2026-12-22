package contentalias

import (
	"container/list"
	"crypto/sha256"
	"encoding/json"
	"slices"
	"sync"
	"unicode/utf8"
)

// The prose round trip (t_9d7b44d4). proseOriginal hands the caller its own
// tool names and property keys, and the caller replays that text in the next
// request. Two rules keep the real names off the wire and the cached prefix
// intact:
//
//  1. Exact replay. For each restored text block, proseReplay remembers where a
//     tool or property symbol stood, keyed by the restored text AND the block's
//     origin. An assistant text that matches both gets exactly those symbols
//     back, so upstream reads the bytes it wrote. A property key is often a
//     common word ("text"), so only this rule ever re-encodes one.
//  2. Otherwise (another unit wrote the turn, the entry was evicted, the client
//     edited or cut the text) every whole word run that is a tool name declared
//     by this request becomes that tool's alias. Property keys stay as they are.
//
// The origin is needed because different upstream blocks can restore to the same
// text: a key declared by two tools, or a name written raw in one block and as
// its alias in the other. Text alone would replay one block with the other's
// symbols, raw tool name included. The origin is the id of the next tool_use in
// the message, or for a text with none after it the conversation before it
// (proseTrail). Two blocks that still share text and origin but not symbols are
// ambiguous: neither mapping is used, rule 2 applies.
//
// The memory is the process's: a unit mints a new binding when it starts, so no
// symbol outlives the process that remembers it.

// proseSpan is one tool or property symbol: alias stood where text[start:end] is.
type proseSpan struct {
	start, end int
	alias      string
}

// replayBudget bounds the memory in units of one per block plus one per span.
const replayBudget = 1 << 17

type replayEntry struct {
	key       [32]byte
	spans     []proseSpan
	ambiguous bool
}

type proseReplay struct {
	mu      sync.Mutex
	budget  int
	used    int
	entries map[[32]byte]*list.Element
	recent  *list.List // front = most recently written or replayed
}

func newProseReplay(budget int) *proseReplay {
	return &proseReplay{budget: budget, entries: map[[32]byte]*list.Element{}, recent: list.New()}
}

var replays = newProseReplay(replayBudget)

// proseTrail is a running hash of a conversation's text blocks and tool ids: the
// parts a client sends back unchanged (cache_control and the string or block
// form of a text are not in it).
type proseTrail [32]byte

func (t proseTrail) add(kind string, digest [32]byte) proseTrail {
	raw := append(t[:len(t):len(t)], kind...)
	return sha256.Sum256(append(raw, digest[:]...))
}

// proseTurn follows one message and settles each text block with its replay key
// once the block's origin is known, in block order.
type proseTurn struct {
	root   [32]byte // the binding
	role   string
	trail  proseTrail
	open   []proseBlock
	settle func(key [32]byte, spans []proseSpan)
}

type proseBlock struct {
	digest [32]byte // of the restored text
	before proseTrail
	spans  []proseSpan
}

func (t *proseTurn) text(digest [32]byte, spans []proseSpan) {
	t.open = append(t.open, proseBlock{digest, t.trail, spans})
	t.trail = t.trail.add(t.role+" text", digest)
}

func (t *proseTurn) tool(id string) {
	digest := sha256.Sum256([]byte(id))
	for _, b := range t.open {
		t.settle(proseTrail(t.root).add("tool", digest).add("text", b.digest), b.spans)
	}
	t.open = nil
	t.trail = t.trail.add(t.role+" tool", digest)
}

func (t *proseTurn) end() {
	for _, b := range t.open {
		t.settle(proseTrail(t.root).add("trail", b.before).add("text", b.digest), b.spans)
	}
	t.open = nil
}

// follow runs a whole request message through the turn. It visits the texts
// forwardContent encodes, in the same order.
func (t *proseTurn) follow(content *node) {
	text := func(n *node) {
		if n != nil && n.kind == '"' {
			t.text(sha256.Sum256([]byte(n.text)), nil)
		}
	}
	if content != nil {
		text(content)
		for _, block := range content.items {
			switch block.get("type").str() {
			case "text":
				if !block.has("signature") {
					text(block.get("text"))
				}
			case "tool_use":
				t.tool(block.get("id").str())
			case "tool_result":
				t.tool(block.get("tool_use_id").str())
			}
		}
	}
	t.end()
}

func bindingRoot(b Binding) [32]byte {
	raw, _ := json.Marshal(b)
	return sha256.Sum256(raw)
}

// followMessage advances the request's trail over one message and returns the
// replay keys of its texts.
func (m *RequestMap) followMessage(st *state, message *node) (keys [][32]byte) {
	turn := proseTurn{root: bindingRoot(st.Binding), role: message.get("role").str(), trail: m.trail,
		settle: func(key [32]byte, _ []proseSpan) { keys = append(keys, key) }}
	turn.follow(message.get("content"))
	m.trail = turn.trail
	return keys
}

// answer is the turn that records the response to this request.
func (m *RequestMap) answer() *proseTurn {
	return &proseTurn{root: bindingRoot(m.st.Binding), role: "assistant", trail: m.trail, settle: replays.put}
}

func (r *proseReplay) put(key [32]byte, spans []proseSpan) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if old, ok := r.entries[key]; ok {
		r.recent.MoveToFront(old)
		if entry := old.Value.(*replayEntry); !slices.Equal(entry.spans, spans) {
			entry.ambiguous = true
		}
		return
	}
	r.entries[key] = r.recent.PushFront(&replayEntry{key: key, spans: spans})
	r.used += 1 + len(spans)
	for r.used > r.budget {
		r.drop(r.recent.Back())
	}
}

func (r *proseReplay) drop(e *list.Element) {
	entry := r.recent.Remove(e).(*replayEntry)
	delete(r.entries, entry.key)
	r.used -= 1 + len(entry.spans)
}

func (r *proseReplay) get(key [32]byte) ([]proseSpan, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.entries[key]
	if !ok {
		return nil, false
	}
	r.recent.MoveToFront(e)
	entry := e.Value.(*replayEntry)
	return entry.spans, !entry.ambiguous
}

// encodeAssistantText is encodeText for replayed assistant text; key is the
// text's replay key.
func (m *RequestMap) encodeAssistantText(st *state, key [32]byte, text string) (string, error) {
	spans, ok := replays.get(key)
	if ok {
		check := RequestMap{st: *st}
		for _, s := range spans {
			if original, held := check.proseOriginal(s.alias); !held || original != text[s.start:s.end] {
				ok = false
				break
			}
		}
	}
	if !ok {
		spans = m.toolSpans(st, text)
	}
	return st.encodeSpans(text, spans)
}

// toolSpans finds every whole word run (wordRune, the encodeText token) that is
// exactly the name of a tool this request declares.
func (m *RequestMap) toolSpans(st *state, text string) []proseSpan {
	if len(m.allowed) == 0 {
		return nil
	}
	var spans []proseSpan
	start := -1
	flush := func(end int) {
		if start >= 0 {
			if name := text[start:end]; m.allowed[name] {
				spans = append(spans, proseSpan{start, end, st.Tools[name].Alias})
			}
		}
		start = -1
	}
	for pos := 0; pos < len(text); {
		r, size := utf8.DecodeRuneInString(text[pos:])
		if !wordRune(r) {
			flush(pos)
		} else if start < 0 {
			start = pos
		}
		pos += size
	}
	flush(len(text))
	return spans
}
