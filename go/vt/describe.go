package vt

import (
	"fmt"
	"strconv"
	"strings"
)

var decModes = map[int]string{
	1: "app cursor keys (DECCKM)", 3: "132 columns", 5: "reverse video", 6: "origin mode",
	7: "autowrap", 12: "cursor blink", 25: "cursor visible", 47: "alt screen (legacy)",
	1000: "mouse: clicks", 1002: "mouse: drag", 1003: "mouse: all motion", 1004: "focus in/out events",
	1005: "mouse: UTF-8 coords", 1006: "mouse: SGR coords", 1007: "alt-scroll", 1015: "mouse: urxvt coords",
	1047: "alt screen", 1048: "save cursor", 1049: "alt screen + save cursor",
	2004: "bracketed paste", 2026: "synchronized output", 2027: "grapheme clusters",
	2031: "colour-scheme updates", 9001: "win32 input mode",
}

var csiOutNames = map[string]string{
	"A": "cursor up", "B": "cursor down", "C": "cursor right", "D": "cursor left",
	"E": "cursor next line", "F": "cursor prev line", "G": "cursor to column", "H": "cursor to row;col",
	"f": "cursor to row;col", "J": "erase display", "K": "erase line", "L": "insert lines",
	"M": "delete lines", "P": "delete chars", "@": "insert chars", "X": "erase chars",
	"S": "scroll up", "T": "scroll down", "d": "cursor to row", "r": "set scroll region",
	"s": "save cursor", "c": "device attributes query", "n": "device status report",
	"t": "window op", "b": "repeat last char", "g": "tab clear", "Z": "back tab",
}

var edArgs = map[string]string{"": "below cursor", "0": "below cursor", "1": "above cursor", "2": "whole screen", "3": "scrollback"}
var elArgs = map[string]string{"": "to end", "0": "to end", "1": "to start", "2": "whole line"}

var sgrNames = map[int]string{
	0: "reset", 1: "bold", 2: "dim", 3: "italic", 4: "underline", 5: "blink", 7: "reverse",
	8: "hidden", 9: "strike", 21: "double underline", 22: "normal weight", 23: "no italic",
	24: "no underline", 25: "no blink", 27: "no reverse", 28: "visible", 29: "no strike",
	39: "default fg", 49: "default bg", 53: "overline", 55: "no overline", 59: "default underline colour",
}

var basic = []string{"black", "red", "green", "yellow", "blue", "magenta", "cyan", "white"}

var keyTilde = map[string]string{"1": "Home", "2": "Insert", "3": "Delete", "4": "End", "5": "PageUp", "6": "PageDown",
	"7": "Home", "8": "End", "11": "F1", "12": "F2", "13": "F3", "14": "F4", "15": "F5",
	"17": "F6", "18": "F7", "19": "F8", "20": "F9", "21": "F10", "23": "F11", "24": "F12",
	"200": "paste start", "201": "paste end"}

var arrows = map[string]string{"A": "Up", "B": "Down", "C": "Right", "D": "Left", "H": "Home", "F": "End",
	"P": "F1", "Q": "F2", "R": "F3", "S": "F4"}

func mods(n string) string {
	v, err := strconv.Atoi(strings.TrimSpace(n))
	if err != nil {
		return ""
	}
	m := v - 1
	var out []string
	for _, x := range []struct {
		bit  int
		name string
	}{{1, "Shift"}, {2, "Alt"}, {4, "Ctrl"}, {8, "Super"}} {
		if m&x.bit != 0 {
			out = append(out, x.name)
		}
	}
	return strings.Join(out, "+")
}

func atoi0(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

// DescribeSGR names the attributes of an SGR sequence's parameters.
func DescribeSGR(params string) string {
	ps := []string{"0"}
	if params != "" {
		ps = strings.Split(params, ";")
	}
	var out []string
	for i := 0; i < len(ps); {
		p := ps[i]
		head := strings.Split(p, ":")[0]
		if head == "" {
			head = "0"
		}
		n, err := strconv.Atoi(head)
		if err != nil {
			out = append(out, p)
			i++
			continue
		}
		if n == 38 || n == 48 || n == 58 {
			which := map[int]string{38: "fg", 48: "bg", 58: "underline colour"}[n]
			switch {
			case strings.Contains(p, ":"):
				sub := strings.Split(p, ":")
				if len(sub) >= 5 && sub[1] == "2" {
					rgb := sub[len(sub)-3:]
					out = append(out, fmt.Sprintf("%s #%02x%02x%02x", which, atoi0(rgb[0]), atoi0(rgb[1]), atoi0(rgb[2])))
				} else if len(sub) >= 3 && sub[1] == "5" {
					out = append(out, fmt.Sprintf("%s colour %s", which, sub[2]))
				} else {
					out = append(out, p)
				}
				i++
			case i+1 < len(ps) && ps[i+1] == "2" && i+4 < len(ps):
				out = append(out, fmt.Sprintf("%s #%02x%02x%02x", which, atoi0(ps[i+2]), atoi0(ps[i+3]), atoi0(ps[i+4])))
				i += 5
			case i+1 < len(ps) && ps[i+1] == "5" && i+2 < len(ps):
				out = append(out, fmt.Sprintf("%s colour %s", which, ps[i+2]))
				i += 3
			default:
				out = append(out, p)
				i++
			}
			continue
		}
		switch {
		case n >= 30 && n <= 37:
			out = append(out, "fg "+basic[n-30])
		case n >= 40 && n <= 47:
			out = append(out, "bg "+basic[n-40])
		case n >= 90 && n <= 97:
			out = append(out, "fg bright "+basic[n-90])
		case n >= 100 && n <= 107:
			out = append(out, "bg bright "+basic[n-100])
		case n == 4 && strings.Contains(p, ":"):
			names := map[string]string{"4:0": "no underline", "4:1": "underline", "4:2": "double underline",
				"4:3": "curly underline", "4:4": "dotted underline", "4:5": "dashed underline"}
			if s, ok := names[p]; ok {
				out = append(out, s)
			} else {
				out = append(out, p)
			}
		default:
			if s, ok := sgrNames[n]; ok {
				out = append(out, s)
			} else {
				out = append(out, strconv.Itoa(n))
			}
		}
		i++
	}
	return strings.Join(out, ", ")
}

// DescribeOSC names an OSC sequence by its body.
func DescribeOSC(body string) string {
	num, rest, _ := strings.Cut(body, ";")
	short := rest
	if r := []rune(rest); len(r) > 60 {
		short = string(r[:57]) + "..."
	}
	names := map[string]string{
		"0": "set icon+window title", "1": "set icon title", "2": "set window title",
		"4": "palette colour", "7": "current directory", "8": "hyperlink",
		"9": "notification / progress", "10": "foreground colour", "11": "background colour",
		"12": "cursor colour", "52": "clipboard", "99": "notification (kitty)",
		"104": "reset palette", "110": "reset fg", "111": "reset bg", "112": "reset cursor colour",
		"133": "shell prompt mark", "633": "shell integration (VS Code)", "777": "notification (rxvt)",
		"1337": "iTerm2 extension",
	}
	name, ok := names[num]
	if !ok {
		name = "OSC " + num
	}
	if rest == "?" {
		return name + ": query"
	}
	if num == "8" {
		if strings.HasSuffix(rest, ";") || rest == ";" {
			return "hyperlink end"
		}
		parts := strings.SplitN(rest, ";", 2)
		target := []rune(parts[len(parts)-1])
		if len(target) > 60 {
			target = target[:60]
		}
		return "hyperlink -> " + string(target)
	}
	if num == "52" {
		parts := strings.Split(rest, ";")
		if last := parts[len(parts)-1]; last != "?" && last != "" {
			return "clipboard write (base64)"
		}
		return "clipboard query"
	}
	if rest != "" {
		return fmt.Sprintf("%s: \"%s\"", name, short)
	}
	return name
}

func with(mod, name string) string {
	if mod != "" {
		return mod + "+" + name
	}
	return name
}

func trunc(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// Describe returns a label for a token and its kind, which picks its colour in the debug
// view: text, c0, key, csi, sgr, mode, osc, query or reply.
func Describe(tok Token, direction string) (string, string) {
	in := direction == "in"
	switch tok.Kind {
	case Text:
		return tok.S, "text"
	case C0:
		b := tok.B
		if in {
			special := map[byte]string{0x0D: "Enter", 0x09: "Tab", 0x7F: "Backspace", 0x08: "Ctrl-H/Backspace",
				0x03: "Ctrl-C", 0x04: "Ctrl-D", 0x1A: "Ctrl-Z", 0x0A: "Ctrl-J/LF", 0x00: "Ctrl-Space"}
			if s, ok := special[b]; ok {
				return s, "key"
			}
			return "Ctrl-" + string(rune(b+0x40)), "key"
		}
		names := map[byte]string{0x0D: "CR", 0x0A: "LF", 0x08: "BS", 0x07: "BEL", 0x09: "TAB", 0x00: "NUL",
			0x0E: "SO", 0x0F: "SI", 0x7F: "DEL", 0x0B: "VT", 0x0C: "FF"}
		if s, ok := names[b]; ok {
			return s, "c0"
		}
		return "^" + string(rune(b+0x40)), "c0"
	case CSI:
		prefix, params, inter, final := tok.Prefix, tok.Params, tok.Inter, tok.Final
		seq := "CSI " + prefix + params + inter + final
		if in {
			ps := strings.Split(params, ";")
			first := ps[0]
			mod := ""
			if len(ps) > 1 {
				mod = mods(ps[1])
			}
			if prefix == "<" && (final == "M" || final == "m") && len(ps) == 3 {
				btn := 0
				if isDigits(ps[0]) {
					btn = atoi0(ps[0])
				}
				what := "release"
				switch {
				case btn&64 != 0:
					what = "wheel"
				case btn&32 != 0:
					what = "drag"
				case final == "M":
					what = "press"
				}
				return fmt.Sprintf("%s | mouse %s b%d at col %s row %s", seq, what, btn&3, ps[1], ps[2]), "key"
			}
			if a, ok := arrows[final]; ok && prefix == "" {
				return seq + " | " + with(mod, a), "key"
			}
			if k, ok := keyTilde[first]; ok && final == "~" {
				return seq + " | " + with(mod, k), "key"
			}
			if final == "u" && prefix == "" {
				code := strings.Split(first, ":")[0]
				ch := "code " + code
				if isDigits(code) && atoi0(code) >= 32 {
					ch = string(rune(atoi0(code)))
				}
				if s, ok := map[string]string{"13": "Enter", "27": "Esc", "9": "Tab", "127": "Backspace"}[code]; ok {
					ch = s
				}
				return seq + " | kitty key " + with(mod, ch), "key"
			}
			if (final == "I" || final == "O") && params == "" {
				if final == "I" {
					return seq + " | focus in", "key"
				}
				return seq + " | focus out", "key"
			}
			switch {
			case final == "R":
				return seq + " | reply: cursor at row;col " + params, "reply"
			case final == "c":
				return seq + " | reply: device attributes", "reply"
			case final == "y" && inter == "$":
				return seq + " | reply: mode " + params + " status", "reply"
			case final == "u" && prefix == "?":
				return seq + " | reply: kitty keyboard flags " + params, "reply"
			case final == "n":
				return seq + " | reply: status", "reply"
			}
			return seq, "csi"
		}
		if prefix == "?" && (final == "h" || final == "l") {
			on := final == "h"
			var parts []string
			for _, p := range strings.Split(params, ";") {
				if isDigits(p) {
					name, ok := decModes[atoi0(p)]
					if !ok {
						name = "mode " + p
					}
					sign := "-"
					if on {
						sign = "+"
					}
					parts = append(parts, sign+name)
				}
			}
			verb := "reset"
			if on {
				verb = "set"
			}
			return seq + " | " + verb + " " + strings.Join(parts, ", "), "mode"
		}
		switch {
		case prefix == "?" && final == "p" && inter == "$":
			return seq + " | query mode " + params, "query"
		case final == "m" && prefix == "":
			return seq + " | " + DescribeSGR(params), "sgr"
		case final == "J":
			a, ok := edArgs[params]
			if !ok {
				a = params
			}
			return seq + " | erase " + a, "csi"
		case final == "K":
			a, ok := elArgs[params]
			if !ok {
				a = params
			}
			return seq + " | erase line " + a, "csi"
		case final == "u":
			switch prefix {
			case ">":
				return seq + " | push kitty keyboard flags " + params, "mode"
			case "<":
				return seq + " | pop kitty keyboard flags", "mode"
			case "?":
				return seq + " | query kitty keyboard flags", "query"
			case "=":
				return seq + " | set kitty keyboard flags", "mode"
			}
			return seq + " | restore cursor", "csi"
		case final == "q" && inter == " ":
			return seq + " | cursor shape " + params, "csi"
		case final == "q" && prefix == ">":
			return seq + " | query terminal version (XTVERSION)", "query"
		case final == "c":
			sec := ""
			if prefix == ">" {
				sec = "secondary "
			}
			return seq + " | " + sec + "device attributes query", "query"
		case final == "n" && params == "6":
			return seq + " | query cursor position", "query"
		case final == "t" && (strings.HasPrefix(params, "14") || strings.HasPrefix(params, "16") || strings.HasPrefix(params, "18")):
			return seq + " | query window size", "query"
		}
		if name, ok := csiOutNames[final]; ok {
			return strings.TrimRight(seq+" | "+name+" "+params, " "), "csi"
		}
		return seq, "csi"
	case OSC:
		more := ""
		if len([]rune(tok.S)) > 40 {
			more = "..."
		}
		return "OSC " + trunc(tok.S, 40) + more + " | " + DescribeOSC(tok.S), "osc"
	case SS3:
		kind := "csi"
		if in {
			kind = "key"
		}
		if name, ok := arrows[tok.S]; ok && name != "" {
			return "SS3 " + tok.S + " | " + name + " (app mode)", kind
		}
		return "SS3 " + tok.S, kind
	case Str:
		what := map[string]string{"P": "DCS", "_": "APC", "^": "PM", "X": "SOS"}[tok.Kind2]
		body := tok.S
		note := ""
		switch {
		case tok.Kind2 == "_" && strings.HasPrefix(body, "G"):
			note = " | kitty graphics"
		case tok.Kind2 == "P" && strings.HasPrefix(body, "+q"):
			note = " | XTGETTCAP query"
		case tok.Kind2 == "P" && strings.HasPrefix(body, ">|"):
			note = " | reply: terminal version " + body[2:]
		case tok.Kind2 == "P" && (strings.HasPrefix(body, "1+r") || strings.HasPrefix(body, "0+r")):
			note = " | reply: termcap"
		}
		return fmt.Sprintf("%s (%d bytes) %s%s", what, tok.Len, Repr(trunc(body, 50)), note), "osc"
	case Esc:
		s := tok.S
		if s == "" && in {
			return "Esc", "key"
		}
		names := map[string]string{"7": "save cursor", "8": "restore cursor", "=": "keypad app mode", ">": "keypad normal mode",
			"c": "full reset (RIS)", "M": "reverse index", "D": "index", "E": "next line",
			"(B": "charset ASCII", "(0": "charset line-drawing", "\\": "string terminator"}
		if in && len([]rune(s)) == 1 && !strings.Contains("[]O", s) {
			return "ESC " + s + " | Alt+" + s, "key"
		}
		if n, ok := names[s]; ok {
			return "ESC " + s + " | " + n, "csi"
		}
		return "ESC " + s, "csi"
	}
	return fmt.Sprintf("%v", tok), "csi"
}
