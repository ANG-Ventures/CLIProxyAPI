package contentalias

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

var codecPattern = regexp.MustCompile(`dpx_v1_[A-Za-z0-9_]*`)
var decodePattern = regexp.MustCompile(`dpx_v1_[wl]_[0-9a-f]{24}|dpx_v1_[A-Za-z0-9_]*`)

func (st *state) encodeText(text string) (string, error) { return st.encodeSpans(text, nil) }

// encodeSpans is encodeText with each span (ascending, disjoint) replaced by its
// alias. A span bounds the word runs on both sides of it.
func (st *state) encodeSpans(text string, spans []proseSpan) (string, error) {
	// Every word run is scanned: prose, backtick spans and resource-shaped
	// tokens (paths, URLs, "subject:" prefixes) alike (t_cb095320). A run that
	// CONTAINS a manifest word (hermes-agent, HERMES_KANBAN_TASK) is aliased as
	// one symbol; decode restores the exact bytes wherever the symbol reappears,
	// including tool_use input values, so a copied path or identifier executes
	// unchanged.
	var out strings.Builder
	out.Grow(len(text))
	words := make([]string, 0, len(st.Manifest.Words))
	for _, word := range st.Manifest.Words {
		words = append(words, normalize(word))
	}
	spellings := map[string]string{}
	for alias, e := range st.Symbols {
		if e.Kind == "w" {
			spellings[e.Original] = alias
		}
	}
	for pos, whole := 0, text; pos < len(whole) || len(spans) > 0; {
		text := whole
		if len(spans) > 0 {
			if pos == spans[0].start {
				out.WriteString(spans[0].alias)
				pos, spans = spans[0].end, spans[1:]
				continue
			}
			text = whole[:spans[0].start]
		}
		// Escape source codec symbols once before spelling encoding, not recursively.
		// Only try the regexp where the remainder starts with its literal prefix
		// (t_129cf1ac): an unanchored FindStringIndex on text[pos:] scanned the whole
		// remainder at every position, O(n^2): 4 s per 444 KB prompt, held under the
		// store lock, so every request on the unit queued behind it.
		if strings.HasPrefix(text[pos:], "dpx_v1_") {
			if loc := codecPattern.FindStringIndex(text[pos:]); loc != nil && loc[0] == 0 {
				literal := text[pos : pos+loc[1]]
				alias, err := st.allocate("l", literal)
				if err != nil {
					return "", err
				}
				out.WriteString(alias)
				pos += loc[1]
				continue
			}
		}
		rr, sz := utf8.DecodeRuneInString(text[pos:])
		if !wordRune(rr) {
			out.WriteString(text[pos : pos+sz])
			pos += sz
			continue
		}
		end := pos + sz
		for end < len(text) {
			c, n := utf8.DecodeRuneInString(text[end:])
			if !wordRune(c) || strings.HasPrefix(text[end:], "dpx_v1_") {
				break
			}
			end += n
		}
		word := text[pos:end]
		if alias, ok := spellings[word]; ok {
			out.WriteString(alias)
		} else if containsAny(normalize(word), words) {
			alias, err := st.allocate("w", word)
			if err != nil {
				return "", err
			}
			spellings[word] = alias
			out.WriteString(alias)
		} else {
			out.WriteString(word)
		}
		pos = end
	}
	return out.String(), nil
}
func wordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-' }
func containsAny(s string, words []string) bool {
	for _, w := range words {
		if strings.Contains(s, w) {
			return true
		}
	}
	return false
}
func (m *RequestMap) decodeText(text string) (string, error) {
	d := textDecoder{m: m}
	first, err := d.feed(text)
	if err != nil {
		return "", err
	}
	last, err := d.finish()
	return first + last, err
}

// decodeValue restores the word and literal symbols in a tool_use input value.
// Anything else shaped like a symbol is what the model typed and passes through
// verbatim: a tool call is never refused over its argument text.
func (m *RequestMap) decodeValue(text string) (string, error) {
	return decodePattern.ReplaceAllStringFunc(text, func(alias string) string {
		if e, ok := m.st.Symbols[alias]; ok && (e.Kind == "w" || e.Kind == "l") {
			return e.Original
		}
		return alias
	}), nil
}

// decodeToken restores text's symbols. The spans are where tool and property
// symbols stood, as offsets into the restored text (prose_replay.go).
func (m *RequestMap) decodeToken(text string) (string, []proseSpan, error) {
	var out strings.Builder
	var spans []proseSpan
	pos := 0
	for _, loc := range decodePattern.FindAllStringIndex(text, -1) {
		alias := text[loc[0]:loc[1]]
		original, ok := m.proseOriginal(alias)
		if !ok {
			return "", nil, Error("unknown_prose_symbol")
		}
		out.WriteString(text[pos:loc[0]])
		if kind := m.st.Symbols[alias].Kind; kind == "t" || kind == "p" {
			spans = append(spans, proseSpan{out.Len(), out.Len() + len(original), alias})
		}
		out.WriteString(original)
		pos = loc[1]
	}
	out.WriteString(text[pos:])
	return out.String(), spans, nil
}

// proseOriginal is the caller's spelling of a symbol the model wrote in
// response prose. Word and literal symbols come from encodeText. Tool and
// property symbols come from tools[]: the model names the tool it is about to
// call ("I'll call `dpx_v1_t_grain_chalk`") or its argument key, and both
// read back as the caller's tool name and property key (t_9d7b44d4: before,
// such a turn was refused unknown_prose_symbol). A token that is not in the
// map is still refused.
func (m *RequestMap) proseOriginal(alias string) (string, bool) {
	e, ok := m.st.Symbols[alias]
	if !ok {
		return "", false
	}
	switch e.Kind {
	case "w", "l", "t":
		return e.Original, true
	case "p":
		// Original is tool NUL path NUL key (schema.go); the prose name is the key.
		return e.Original[strings.LastIndexByte(e.Original, 0)+1:], true
	}
	return "", false
}
func textEdit(n *node, encode func(string) (string, error), edits *[]edit) error {
	if n == nil || n.kind != '"' {
		return nil
	}
	out, err := encode(n.text)
	if err != nil {
		return err
	}
	if out != n.text {
		*edits = append(*edits, replace(n, out))
	}
	return nil
}
