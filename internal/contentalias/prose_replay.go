package contentalias

import (
	"container/list"
	"crypto/sha256"
	"encoding/json"
	"sync"
	"unicode/utf8"
)

// The prose round trip (t_9d7b44d4). proseOriginal hands the caller its own
// tool names and property keys, and the caller replays that text in the next
// request. Two rules keep the real names off the wire and the cached prefix
// intact:
//
//  1. Exact replay. For each restored text block, proseReplay remembers where a
//     tool or property symbol stood, keyed by a hash of the restored text. An
//     assistant text that matches gets exactly those symbols back, so upstream
//     reads the bytes it wrote. A property key is often a common word ("text"),
//     so only this rule ever re-encodes one.
//  2. Otherwise (another unit wrote the turn, the entry was evicted, the client
//     edited or cut the text) every whole word run that is a tool name declared
//     by this request becomes that tool's alias. Property keys stay as they are.
//
// The memory is the process's: a unit mints a new binding when it starts, so no
// symbol outlives the process that remembers it.

// proseSpan is one tool or property symbol: alias stood where text[start:end] is.
type proseSpan struct {
	start, end int
	alias      string
}

const (
	// replayBudget bounds the memory in units of one per block plus one per span.
	replayBudget = 1 << 17
	// maxReplayText is the longest restored block that is remembered.
	maxReplayText = 1 << 20
)

type replayEntry struct {
	key   [32]byte
	spans []proseSpan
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

func replayKey(b Binding, text string) [32]byte {
	h := sha256.New()
	_ = json.NewEncoder(h).Encode(b)
	h.Write([]byte(text))
	return [32]byte(h.Sum(nil))
}

func (r *proseReplay) put(key [32]byte, spans []proseSpan) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if old, ok := r.entries[key]; ok {
		r.recent.MoveToFront(old)
		// The same restored text from two different originals: keep the one with
		// symbols, so a real name is never preferred over its alias.
		if len(old.Value.(*replayEntry).spans) > 0 || len(spans) == 0 {
			return
		}
		r.drop(old)
	}
	r.entries[key] = r.recent.PushFront(&replayEntry{key, spans})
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
	return e.Value.(*replayEntry).spans, true
}

// rememberProse records a restored text block. A block with no symbol is
// recorded only if it holds a declared tool name upstream itself wrote raw:
// rule 2 would alias that name on replay and change the bytes.
func (m *RequestMap) rememberProse(text string, spans []proseSpan) {
	if len(spans) == 0 && len(m.toolSpans(&m.st, text)) == 0 {
		return
	}
	replays.put(replayKey(m.st.Binding, text), spans)
}

// encodeAssistantText is encodeText for replayed assistant text.
func (m *RequestMap) encodeAssistantText(st *state, text string) (string, error) {
	spans, ok := replays.get(replayKey(st.Binding, text))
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
