package egg

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"strings"
)

var errCodexTranscriptIdentity = errors.New("Codex transcript does not match the recorded provider session")

func validateCodexTranscriptIdentity(r io.Reader, id string) error {
	p := codexIdentityParser{r: bufio.NewReader(r)}
	p.space()
	valid := p.object(1, codexMeta)
	p.space()
	if p.err != nil && p.err != io.EOF {
		return p.err
	}
	if !valid || p.err != io.EOF || p.kind != "session_meta" || p.id != id {
		return errCodexTranscriptIdentity
	}
	return nil
}

type codexIdentityScope int

const (
	codexIgnored codexIdentityScope = iota
	codexMeta
	codexPayload
)

// Walk the JSON grammar without retaining ignored values. Decoder.Token would
// allocate each complete string or number, including oversized ignored fields.
type codexIdentityParser struct {
	r        *bufio.Reader
	err      error
	kind, id string
	// An ID can use at most six encoded bytes per decoded byte.
	quotedBytes [6*maxLifecycleID + 2]byte
}

func (p *codexIdentityParser) peek() byte {
	if p.err == nil {
		var b []byte
		b, p.err = p.r.Peek(1)
		if p.err == nil {
			return b[0]
		}
	}
	return 0
}

func (p *codexIdentityParser) take(c byte) bool {
	if p.peek() != c || p.err != nil {
		return false
	}
	_, _ = p.r.ReadByte()
	return true
}

func (p *codexIdentityParser) space() {
	for {
		switch p.peek() {
		case ' ', '\t', '\r', '\n':
			_, _ = p.r.ReadByte()
		default:
			return
		}
	}
}

func (p *codexIdentityParser) object(depth int, scope codexIdentityScope) bool {
	if depth > 10000 || !p.take('{') { // Match encoding/json's nesting limit.
		return false
	}
	p.space()
	if p.take('}') {
		return true
	}
	for {
		key, ok := p.quoted(scope != codexIgnored)
		p.space()
		if !ok || !p.take(':') {
			return false
		}
		p.space()
		switch {
		case scope == codexMeta && strings.EqualFold(key, "type"):
			ok = p.identityString(&p.kind)
		case scope == codexMeta && strings.EqualFold(key, "payload"):
			if p.peek() == 'n' {
				ok = p.literal("null")
			} else {
				ok = p.object(depth+1, codexPayload)
			}
		case scope == codexPayload && strings.EqualFold(key, "id"):
			ok = p.identityString(&p.id)
		default:
			ok = p.value(depth + 1)
		}
		if !ok {
			return false
		}
		p.space()
		if !p.take(',') {
			return p.take('}')
		}
		p.space()
	}
}

func (p *codexIdentityParser) identityString(dst *string) bool {
	if p.peek() == 'n' {
		return p.literal("null") // Unmarshaling null into a Go string leaves it alone.
	}
	s, ok := p.quoted(true)
	*dst = s
	return ok
}

func (p *codexIdentityParser) value(depth int) bool {
	switch p.peek() {
	case '{':
		return p.object(depth, codexIgnored)
	case '[':
		if depth > 10000 {
			return false
		}
		p.take('[')
		p.space()
		if p.take(']') {
			return true
		}
		for p.value(depth + 1) {
			p.space()
			if !p.take(',') {
				return p.take(']')
			}
			p.space()
		}
		return false
	case '"':
		_, ok := p.quoted(false)
		return ok
	case 't':
		return p.literal("true")
	case 'f':
		return p.literal("false")
	case 'n':
		return p.literal("null")
	default:
		return p.number()
	}
}

func (p *codexIdentityParser) literal(s string) bool {
	for i := range len(s) {
		if !p.take(s[i]) {
			return false
		}
	}
	return true
}

func (p *codexIdentityParser) number() bool {
	p.take('-')
	if !p.take('0') && !p.digits() {
		return false
	}
	if p.take('.') && !p.digits() {
		return false
	}
	if p.take('e') || p.take('E') {
		if !p.take('+') {
			p.take('-')
		}
		return p.digits()
	}
	return true
}

func (p *codexIdentityParser) digits() bool {
	any := false
	for c := p.peek(); c >= '0' && c <= '9'; c = p.peek() {
		_, _ = p.r.ReadByte()
		any = true
	}
	return any
}

func (p *codexIdentityParser) quoted(capture bool) (string, bool) {
	if !p.take('"') {
		return "", false
	}
	// Longer strings cannot match any identity or field name.
	raw := p.quotedBytes[:]
	raw[0] = '"'
	n := 1
	escape, hex := false, 0
	for {
		c, err := p.r.ReadByte()
		if err != nil {
			p.err = err
			return "", false
		}
		if capture && n < len(raw) {
			raw[n] = c
			n++
		} else {
			capture = false
		}
		switch {
		case hex > 0:
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
				return "", false
			}
			hex--
		case escape:
			escape = false
			if c == 'u' {
				hex = 4
			} else if !strings.ContainsRune(`"\/bfnrt`, rune(c)) {
				return "", false
			}
		case c == '\\':
			escape = true
		case c == '"':
			if !capture {
				return "", true
			}
			var decoded string
			err := json.Unmarshal(raw[:n], &decoded)
			return decoded, err == nil
		case c < 0x20:
			return "", false
		}
	}
}
