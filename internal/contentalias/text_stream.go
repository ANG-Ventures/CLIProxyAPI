package contentalias

import (
	"bytes"
	"crypto/sha256"
	"hash"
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
	// restored hashes the strict decoder's output so far (size bytes) and spans
	// are its tool and property symbols, for the replay memory (prose_replay.go).
	restored hash.Hash
	size     int
	spans    []proseSpan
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
	for _, s := range spans {
		d.spans = append(d.spans, proseSpan{d.size + s.start, d.size + s.end, s.alias})
	}
	d.track(out)
	return out, nil
}
func (d *textDecoder) track(out string) {
	if d.tolerant {
		return
	}
	if d.restored == nil {
		d.restored = sha256.New()
	}
	d.restored.Write([]byte(out))
	d.size += len(out)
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
func (d *textDecoder) finish() (string, error) { return d.flush() }

// whole decodes a complete text.
func (d *textDecoder) whole(text string) (string, error) {
	first, err := d.feed(text)
	if err != nil {
		return "", err
	}
	last, err := d.finish()
	return first + last, err
}

// settle hands the finished block to the turn that remembers it.
func (d *textDecoder) settle(turn *proseTurn) {
	turn.text([32]byte(d.restored.Sum(nil)), d.spans)
}
