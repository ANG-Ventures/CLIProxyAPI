package contentalias

import (
	"bytes"
	"container/list"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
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
//  2. Otherwise (another store wrote the turn, the entry was evicted, the client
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
// The memory is the store's: replay.log beside map.json holds every block, so a
// process that opens the store later replays what an earlier one was sent. It is
// not in map.json, which every request decodes whole and which must not change
// for a request that adds no symbol (CONTENTALIAS.md, "Performance invariants").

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
	path    string // the log
	mu      sync.Mutex
	logged  int // units in the log, forgotten blocks included
	budget  int
	used    int
	entries map[[32]byte]*list.Element
	recent  *list.List // front = most recently written or replayed
}

// newProseReplay reads the memory back from the log at path, if there is one.
func newProseReplay(path string, budget int) *proseReplay {
	r := &proseReplay{path: path, budget: budget, entries: map[[32]byte]*list.Element{}, recent: list.New()}
	r.load()
	return r
}

// replays holds one memory per store directory for the life of the process.
var (
	replaysMu sync.Mutex
	replays   = map[string]*proseReplay{}
)

func replayFor(dir string) *proseReplay {
	replaysMu.Lock()
	defer replaysMu.Unlock()
	r := replays[dir]
	if r == nil {
		r = newProseReplay(filepath.Join(dir, "replay.log"), replayBudget)
		replays[dir] = r
	}
	return r
}

// replayRecord is one line of the log: the state of one block. A later line for
// the same key replaces it. It holds hashes, offsets and aliases, no text.
type replayRecord struct {
	Key       []byte
	Spans     []proseSpan `json:",omitempty"`
	Ambiguous bool        `json:",omitempty"`
}

func (s proseSpan) MarshalJSON() ([]byte, error) {
	return json.Marshal([]any{s.start, s.end, s.alias})
}

func (s *proseSpan) UnmarshalJSON(raw []byte) error {
	return json.Unmarshal(raw, &[]any{&s.start, &s.end, &s.alias})
}

func (e *replayEntry) cost() int { return 1 + len(e.spans) }

// line starts with the newline, so a line cut short by a kill spoils only itself.
func (e *replayEntry) line() []byte {
	raw, _ := json.Marshal(replayRecord{e.key[:], e.spans, e.ambiguous})
	return append([]byte{'\n'}, raw...)
}

func (r *proseReplay) load() {
	f, err := os.OpenFile(r.path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return
	}
	defer f.Close()
	raw, _ := io.ReadAll(f)
	for line := range bytes.SplitSeq(raw, []byte{'\n'}) {
		var rec replayRecord
		if json.Unmarshal(line, &rec) != nil || len(rec.Key) != sha256.Size {
			continue
		}
		e := &replayEntry{[32]byte(rec.Key), rec.Spans, rec.Ambiguous}
		r.set(e)
		r.logged += e.cost()
	}
}

// record appends e to the log and rewrites the log once forgotten blocks
// outweigh the budget. It is best effort and unsynced: a lost line costs a later
// process rule 1 for that block, and this one still remembers it.
func (r *proseReplay) record(e *replayEntry) {
	r.logged += e.cost()
	if r.logged <= 2*r.budget {
		_ = writeLog(r.path, os.O_APPEND, e.line())
		return
	}
	var all []byte
	for at := r.recent.Back(); at != nil; at = at.Prev() {
		all = append(all, at.Value.(*replayEntry).line()...)
	}
	r.logged = r.used
	if writeLog(r.path+".new", os.O_TRUNC, all) == nil {
		_ = os.Rename(r.path+".new", r.path)
	}
}

func writeLog(path string, mode int, raw []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|syscall.O_NOFOLLOW|mode, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(raw)
	return errors.Join(err, f.Close())
}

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
	return &proseTurn{root: bindingRoot(m.st.Binding), role: "assistant", trail: m.trail, settle: m.st.replay.put}
}

func (r *proseReplay) put(key [32]byte, spans []proseSpan) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := &replayEntry{key: key, spans: spans}
	if at, ok := r.entries[key]; ok {
		old := at.Value.(*replayEntry)
		if old.ambiguous || slices.Equal(old.spans, spans) {
			r.recent.MoveToFront(at)
			return
		}
		e.spans, e.ambiguous = old.spans, true
	}
	r.set(e)
	r.record(e)
}

// set makes e the newest entry, in place of any other for its key.
func (r *proseReplay) set(e *replayEntry) {
	if old, ok := r.entries[e.key]; ok {
		r.drop(old)
	}
	r.entries[e.key] = r.recent.PushFront(e)
	r.used += e.cost()
	for r.used > r.budget {
		r.drop(r.recent.Back())
	}
}

func (r *proseReplay) drop(e *list.Element) {
	entry := r.recent.Remove(e).(*replayEntry)
	delete(r.entries, entry.key)
	r.used -= entry.cost()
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
	spans, ok := st.replay.get(key)
	if ok {
		check := RequestMap{st: *st}
		pos := 0
		for _, s := range spans {
			if s.start < pos || s.end < s.start || s.end > len(text) {
				ok = false // a damaged log line
				break
			}
			pos = s.end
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
