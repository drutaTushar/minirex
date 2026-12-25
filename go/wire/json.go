package wire

import (
	"bytes"
	"encoding/json"
	"fmt"
	"unicode/utf8"
)

// JSON encodes v the way Python's json.dumps does by default: ", " and ": " separators and
// non-ASCII escaped as \uXXXX. Payloads and printed events then read the same whichever
// daemon sent them.
func JSON(v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return []byte("null")
	}
	return pyStyle(bytes.TrimRight(buf.Bytes(), "\n"))
}

// pyStyle rewrites compact JSON with Python's separators and ASCII-only strings.
func pyStyle(in []byte) []byte {
	out := make([]byte, 0, len(in)+len(in)/8)
	inStr, esc := false, false
	for i := 0; i < len(in); {
		c := in[i]
		if inStr {
			if c >= 0x80 {
				r, n := utf8.DecodeRune(in[i:])
				if r >= 0x10000 {
					r -= 0x10000
					out = fmt.Appendf(out, `\u%04x\u%04x`, 0xD800+(r>>10), 0xDC00+(r&0x3FF))
				} else {
					out = fmt.Appendf(out, `\u%04x`, r)
				}
				i += n
				esc = false
				continue
			}
			out = append(out, c)
			switch {
			case esc:
				esc = false
			case c == '\\':
				esc = true
			case c == '"':
				inStr = false
			}
			i++
			continue
		}
		out = append(out, c)
		switch c {
		case '"':
			inStr = true
		case ':', ',':
			out = append(out, ' ')
		}
		i++
	}
	return out
}

// KV is one member of an Obj.
type KV struct {
	K string
	V any
}

// Obj is a JSON object that keeps its keys in order, like a Python dict.
type Obj []KV

func (o Obj) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, kv := range o {
		if i > 0 {
			buf.WriteByte(',')
		}
		k, _ := json.Marshal(kv.K)
		buf.Write(k)
		buf.WriteByte(':')
		var vb bytes.Buffer
		enc := json.NewEncoder(&vb)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(kv.V); err != nil {
			return nil, err
		}
		buf.Write(bytes.TrimRight(vb.Bytes(), "\n"))
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// Get returns the value under k, or nil.
func (o Obj) Get(k string) any {
	for _, kv := range o {
		if kv.K == k {
			return kv.V
		}
	}
	return nil
}
