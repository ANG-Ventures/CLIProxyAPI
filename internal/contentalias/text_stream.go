package contentalias

import (
	"bytes"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Ordinary text retains only a namespace-prefix suffix. A token containing a
// codec symbol is held until the next whitespace or backtick; that pending
// data shares the response's explicit 8 MiB budget.
type textDecoder struct {
	m       *RequestMap
	pending []byte
	symbol  bool
	// tolerant leaves an unknown symbol verbatim instead of failing the
	// stream (WordCodec consumers; the Claude response path stays strict).
	tolerant bool
	// restored is the strict decoder's output so far and spans its tool and
	// property symbols, for the replay memory (prose_replay.go). untracked is
	// set once the block outgrows maxReplayText.
	restored  []byte
	spans     []proseSpan
	untracked bool
}

func (d *textDecoder) flush() (string, error) {
	pending := string(d.pending)
	d.pending = nil
	d.symbol = false
	if d.tolerant {
		return d.m.decodeValue(pending)
	}
	out, spans, err := d.m.decodeToken(pending)
	if err != nil {
		return "", err
	}
	if !d.untracked {
		for _, s := range spans {
			d.spans = append(d.spans, proseSpan{len(d.restored) + s.start, len(d.restored) + s.end, s.alias})
		}
	}
	d.track(out)
	return out, nil
}
func (d *textDecoder) track(out string) {
	if d.tolerant || d.untracked {
		return
	}
	if len(d.restored)+len(out) > maxReplayText {
		d.restored, d.spans, d.untracked = nil, nil, true
		return
	}
	d.restored = append(d.restored, out...)
}
func (d *textDecoder) feed(text string) (string, error) {
	// Encode aliases inside backtick spans and resource tokens too (t_cb095320),
	// so decode restores symbols everywhere; whitespace and backticks bound a token.
	var out strings.Builder
	for _, r := range text {
		if unicode.IsSpace(r) || r == '`' {
			v, err := d.flush()
			if err != nil {
				return "", err
			}
			out.WriteString(v)
			out.WriteRune(r)
			d.track(string(r))
			continue
		}
		d.pending = utf8.AppendRune(d.pending, r)
		if !d.symbol {
			d.symbol = bytes.Contains(d.pending, []byte("dpx_v1_"))
			if !d.symbol && len(d.pending) > 7 {
				n := len(d.pending) - 7
				for n > 0 && !utf8.RuneStart(d.pending[n]) {
					n--
				}
				out.Write(d.pending[:n])
				d.track(string(d.pending[:n]))
				d.pending = append(d.pending[:0], d.pending[n:]...)
			}
		}
		if len(d.pending) > maxPending {
			return "", Error("stream_limit")
		}
	}
	return out.String(), nil
}
func (d *textDecoder) finish() (string, error) {
	out, err := d.flush()
	if err == nil && !d.tolerant && !d.untracked {
		d.m.rememberProse(string(d.restored), d.spans)
	}
	return out, err
}
