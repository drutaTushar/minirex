package vt

import (
	"strings"
	"testing"
)

func TestModeTrackerAltScreen(t *testing.T) {
	m := NewModeTracker()
	if d := m.Feed([]byte("hello \x1b[?1049h")); d != 1 || !m.InAlt() {
		t.Fatalf("entering the alt screen: delta %d, in alt %v", d, m.InAlt())
	}
	// A sequence split across two reads still counts.
	m.Feed([]byte("\x1b[?10"))
	if d := m.Feed([]byte("49l")); d != -1 || m.InAlt() {
		t.Fatalf("leaving the alt screen across a split: delta %d, in alt %v", d, m.InAlt())
	}
	m.Feed([]byte("\x1b[?2004h\x1b[?1000h"))
	if on, set := m.Mode(2004); !on || !set {
		t.Fatalf("bracketed paste not tracked")
	}
	pre := string(m.Preamble())
	if !strings.Contains(pre, "\x1b[?2004h") || !strings.Contains(pre, "\x1b[?1000h") {
		t.Fatalf("preamble %q lacks the modes turned on", pre)
	}
	if reset := string(m.ResetSequence()); !strings.Contains(reset, "\x1b[?2004l") {
		t.Fatalf("reset %q doesn't turn bracketed paste off", reset)
	}
}

func TestTitle(t *testing.T) {
	m := NewModeTracker()
	m.Feed([]byte("\x1b]2;my title\x07"))
	if m.Title != "my title" {
		t.Fatalf("title %q", m.Title)
	}
}

func TestRepr(t *testing.T) {
	for in, want := range map[string]string{
		"hello-42": "'hello-42'",
		"it's":     `"it's"`,
		"a\x1bb\n": `'a\x1bb\n'`,
		`both'"`:   `'both\'"'`,
	} {
		if got := Repr(in); got != want {
			t.Errorf("Repr(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestParserTokens(t *testing.T) {
	p := NewParser("out")
	toks := p.Feed([]byte("ab\x1b[31mc\x1b]0;t\x07"))
	var kinds []string
	for _, tk := range toks {
		kinds = append(kinds, tk.Kind)
	}
	got := strings.Join(kinds, ",")
	if !strings.Contains(got, "csi") || !strings.Contains(got, "osc") {
		t.Fatalf("tokens %s", got)
	}
	// Incomplete UTF-8 waits for the rest.
	p2 := NewParser("out")
	first := p2.Feed([]byte{0xe2, 0x82})
	rest := p2.Feed([]byte{0xac})
	text := ""
	for _, tk := range append(first, rest...) {
		text += tk.S
	}
	if !strings.Contains(text, "€") {
		t.Fatalf("split UTF-8 decoded as %q", text)
	}
}

func TestDescribeSGR(t *testing.T) {
	if d := DescribeSGR("1;31"); !strings.Contains(d, "bold") {
		t.Fatalf("DescribeSGR(1;31) = %q", d)
	}
}
