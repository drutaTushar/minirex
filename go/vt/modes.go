package vt

import (
	"fmt"
	"strconv"
	"strings"
)

// ReplayModes are the DEC private modes a new client gets turned back on before the replay.
var ReplayModes = []int{1049, 1047, 47, 1, 1000, 1002, 1003, 1006, 1004, 2004}

// ModeTracker watches the output stream for DEC private modes, the window title and kitty
// keyboard flags, so a new client can be put into the same terminal state (alt screen,
// mouse, bracketed paste...) before the replay, and a leaving one can undo them.
type ModeTracker struct {
	parser  *Parser
	modes   map[int]bool // absent: never set
	Title   string
	KittyKb int // depth of kitty keyboard-protocol flag pushes (CSI > n u)
}

func NewModeTracker() *ModeTracker {
	return &ModeTracker{parser: NewParser("out"), modes: map[int]bool{}}
}

// Feed reads the next output chunk. It returns +1 if the chunk switched to the alternate
// screen, -1 if it left it, else 0.
func (t *ModeTracker) Feed(data []byte) int {
	alt := 0
	for _, tok := range t.parser.Feed(data) {
		switch {
		case tok.Kind == CSI && tok.Prefix == "?" && (tok.Final == "h" || tok.Final == "l"):
			on := tok.Final == "h"
			for _, p := range strings.Split(tok.Params, ";") {
				if n, err := strconv.Atoi(p); err == nil && isDigits(p) {
					t.modes[n] = on
					if n == 47 || n == 1047 || n == 1049 {
						if on {
							alt = 1
						} else {
							alt = -1
						}
					}
				}
			}
		// The empty prefix matches too, as `"" in "><"` does in the Python minirex: a plain
		// CSI u (restore cursor) resets the count.
		case tok.Kind == CSI && tok.Final == "u" && (tok.Prefix == ">" || tok.Prefix == "<" || tok.Prefix == ""):
			if tok.Prefix == ">" {
				t.KittyKb++
			} else {
				t.KittyKb = 0
			}
		case tok.Kind == OSC:
			num, rest, _ := strings.Cut(tok.S, ";")
			if num == "0" || num == "2" {
				if r := []rune(rest); len(r) > 120 {
					rest = string(r[:120])
				}
				t.Title = rest
			}
		}
	}
	return alt
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// Mode reports whether mode n was set (on), reset (off), or never seen (set == false).
func (t *ModeTracker) Mode(n int) (on, set bool) {
	on, set = t.modes[n]
	return
}

// InAlt reports whether the app is on the alternate screen.
func (t *ModeTracker) InAlt() bool {
	return t.modes[47] || t.modes[1047] || t.modes[1049]
}

// Preamble turns on, in a fresh terminal, the modes the app has on.
func (t *ModeTracker) Preamble() []byte {
	var b strings.Builder
	for _, m := range ReplayModes {
		if t.modes[m] {
			fmt.Fprintf(&b, "\x1b[?%dh", m)
		}
	}
	if on, set := t.modes[25]; set && !on {
		b.WriteString("\x1b[?25l")
	}
	return []byte(b.String())
}

// ResetSequence is what a client sends its own terminal on detach: it undoes only what the
// app turned on.
func (t *ModeTracker) ResetSequence() []byte {
	var b strings.Builder
	b.WriteString("\x1b[0m")
	if t.InAlt() {
		b.WriteString("\x1b[?1049l")
	}
	for _, m := range []int{1000, 1002, 1003, 1006, 1004, 2004, 1} {
		if t.modes[m] {
			fmt.Fprintf(&b, "\x1b[?%dl", m)
		}
	}
	if on, set := t.modes[25]; set && !on {
		b.WriteString("\x1b[?25h")
	}
	if t.KittyKb > 0 {
		fmt.Fprintf(&b, "\x1b[<%du", t.KittyKb)
	}
	b.WriteString("\r\n")
	return []byte(b.String())
}
