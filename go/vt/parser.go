// Package vt reads VT/xterm byte streams without emulating a screen: a tokenizer, the
// tracker of terminal modes that lets a new client be put into the app's state before the
// replay, and the annotations of minirex's debug view.
package vt

import (
	"strings"
	"unicode/utf8"
)

// Token kinds.
const (
	Text = "text" // printable text (UTF-8 decoded)
	C0   = "c0"   // C0 control byte: CR, LF, BS, BEL, TAB, ^C ...
	CSI  = "csi"  // ESC [ ...
	OSC  = "osc"  // ESC ] ... BEL|ST
	SS3  = "ss3"  // ESC O x (app-mode arrows and F-keys on input)
	Str  = "str"  // DCS (P), APC (_), PM (^), SOS (X)
	Esc  = "esc"  // other escapes: ESC 7, ESC =, ESC ( B ...
)

// Token is one element of the stream. Which fields are set depends on Kind.
type Token struct {
	Kind   string
	S      string // text, OSC body, SS3 char, ESC string, string-sequence body (first 240 bytes)
	B      byte   // C0 byte
	Prefix string // CSI: one of ? < = > or ""
	Params string // CSI
	Inter  string // CSI intermediates
	Final  string // CSI final byte
	Kind2  string // Str: P _ ^ X
	Len    int    // Str: the body's full length
}

const (
	ground = iota
	esc
	escInter
	csi
	osc
	oscEsc
	str
	strEsc
	ss3
)

const strKeep = 240

// Parser is an incremental tokenizer: Feed it chunks as they arrive; sequences and UTF-8
// characters split between chunks come out whole.
type Parser struct {
	in      bool // input direction: a lone ESC at the end of a chunk is the Esc key
	state   int
	buf     []byte
	text    []byte
	pending []byte // an incomplete UTF-8 character carried to the next text
	strKind string
	strLen  int
}

// NewParser makes a tokenizer for output ("out") or input ("in").
func NewParser(direction string) *Parser { return &Parser{in: direction == "in"} }

func latin1(b []byte) string {
	r := make([]rune, len(b))
	for i, c := range b {
		r[i] = rune(c)
	}
	return string(r)
}

func (p *Parser) flushText(out []Token) []Token {
	if len(p.text) == 0 {
		return out
	}
	data := append(p.pending, p.text...)
	p.text = p.text[:0]
	p.pending = nil
	cut := len(data)
	// keep an incomplete character at the end for the next text
	for i := len(data) - 1; i >= 0 && i >= len(data)-3; i-- {
		if utf8.RuneStart(data[i]) {
			if !utf8.FullRune(data[i:]) {
				cut = i
			}
			break
		}
	}
	if cut < len(data) {
		p.pending = append([]byte(nil), data[cut:]...)
	}
	if cut > 0 {
		out = append(out, Token{Kind: Text, S: strings.ToValidUTF8(string(data[:cut]), "\uFFFD")})
	}
	return out
}

// Feed tokenizes the next chunk.
func (p *Parser) Feed(data []byte) []Token {
	var out []Token
	for _, b := range data {
		switch p.state {
		case ground:
			switch {
			case b == 0x1B:
				out = p.flushText(out)
				p.state = esc
				p.buf = p.buf[:0]
			case b < 0x20 || b == 0x7F:
				out = p.flushText(out)
				out = append(out, Token{Kind: C0, B: b})
			default:
				p.text = append(p.text, b)
			}
		case esc:
			switch {
			case b == '[':
				p.state = csi
				p.buf = p.buf[:0]
			case b == ']':
				p.state = osc
				p.buf = p.buf[:0]
			case b == 'P' || b == '_' || b == '^' || b == 'X':
				p.state = str
				p.strKind = string(rune(b))
				p.strLen = 0
				p.buf = p.buf[:0]
			case b == 'O':
				p.state = ss3
			case b >= 0x20 && b <= 0x2F:
				p.buf = append(p.buf[:0], b)
				p.state = escInter
			case b == 0x1B:
				out = append(out, Token{Kind: Esc, S: ""}) // a lone ESC (the Esc key on input)
			default:
				out = append(out, Token{Kind: Esc, S: string(rune(b))})
				p.state = ground
			}
		case escInter:
			p.buf = append(p.buf, b)
			if !(b >= 0x20 && b <= 0x2F) {
				out = append(out, Token{Kind: Esc, S: latin1(p.buf)})
				p.state = ground
			}
		case csi:
			switch {
			case b >= 0x40 && b <= 0x7E:
				raw := latin1(p.buf)
				prefix := ""
				if raw != "" && strings.ContainsRune("?<=>", rune(raw[0])) {
					prefix, raw = raw[:1], raw[1:]
				}
				var inter, params strings.Builder
				for _, c := range raw {
					if c >= ' ' && c <= '/' {
						inter.WriteRune(c)
					} else {
						params.WriteRune(c)
					}
				}
				out = append(out, Token{Kind: CSI, Prefix: prefix, Params: params.String(), Inter: inter.String(),
					Final: string(rune(b))})
				p.state = ground
			case b == 0x1B:
				out = append(out, Token{Kind: Esc, S: "[" + latin1(p.buf) + "<aborted>"})
				p.state = esc
				p.buf = p.buf[:0]
			default:
				p.buf = append(p.buf, b)
			}
		case osc:
			switch b {
			case 0x07:
				out = append(out, Token{Kind: OSC, S: strings.ToValidUTF8(string(p.buf), "\uFFFD")})
				p.state = ground
			case 0x1B:
				p.state = oscEsc
			default:
				p.buf = append(p.buf, b)
			}
		case oscEsc:
			if b == '\\' { // ESC \ = ST
				out = append(out, Token{Kind: OSC, S: strings.ToValidUTF8(string(p.buf), "\uFFFD")})
				p.state = ground
			} else {
				p.buf = append(p.buf, 0x1B, b)
				p.state = osc
			}
		case str:
			switch {
			case b == 0x1B:
				p.state = strEsc
			case b == 0x07 && p.strKind != "P":
				out = append(out, Token{Kind: Str, Kind2: p.strKind, S: latin1(p.buf), Len: p.strLen})
				p.state = ground
			default:
				p.strLen++
				if len(p.buf) < strKeep {
					p.buf = append(p.buf, b)
				}
			}
		case strEsc:
			if b == '\\' {
				out = append(out, Token{Kind: Str, Kind2: p.strKind, S: latin1(p.buf), Len: p.strLen})
				p.state = ground
			} else {
				p.strLen += 2
				p.state = str
			}
		case ss3:
			out = append(out, Token{Kind: SS3, S: string(rune(b))})
			p.state = ground
		}
	}
	out = p.flushText(out)
	// On input, an ESC with nothing after it in the same read is the Esc key.
	if p.in && p.state == esc {
		out = append(out, Token{Kind: Esc, S: ""})
		p.state = ground
	}
	return out
}
