package vt

import (
	"fmt"
	"io"
	"strings"
	"time"
)

var colors = map[string]string{"text": "", "c0": "33", "key": "32", "csi": "36", "sgr": "34", "mode": "35;1",
	"osc": "35", "query": "31;1", "reply": "32;1", "info": "90"}

// Printer writes minirex's annotated view of byte streams: `minirex debug` and `decode`.
type Printer struct {
	W       io.Writer
	Color   bool
	Format  string // pretty, raw or hex
	parsers map[string]*Parser
}

func NewPrinter(w io.Writer, color bool, format string) *Printer {
	return &Printer{W: w, Color: color, Format: format,
		parsers: map[string]*Parser{"out": NewParser("out"), "in": NewParser("in")}}
}

func (p *Printer) Paint(kind, s string) string {
	if code := colors[kind]; p.Color && code != "" {
		return "\x1b[" + code + "m" + s + "\x1b[0m"
	}
	return s
}

func (p *Printer) header(direction string, n int) string {
	now := time.Now()
	stamp := now.Format("15:04:05") + fmt.Sprintf(".%03d", now.Nanosecond()/1e6)
	arrow := "-> input to app"
	if direction == "out" {
		arrow = "<- app output"
	}
	return p.Paint("info", fmt.Sprintf("%s %s (%d bytes)", stamp, arrow, n))
}

// Event prints one chunk of output ("out") or input ("in").
func (p *Printer) Event(direction string, data []byte) {
	lines := []string{p.header(direction, len(data))}
	switch p.Format {
	case "hex":
		for i := 0; i < len(data); i += 16 {
			chunk := data[i:min(i+16, len(data))]
			hx := make([]string, len(chunk))
			asc := make([]byte, len(chunk))
			for j, b := range chunk {
				hx[j] = fmt.Sprintf("%02x", b)
				if b >= 32 && b < 127 {
					asc[j] = b
				} else {
					asc[j] = '.'
				}
			}
			lines = append(lines, fmt.Sprintf("  %06x  %-47s  %s", i, strings.Join(hx, " "), asc))
		}
	case "raw":
		lines = append(lines, "  "+BytesRepr(data))
	default:
		for _, tok := range p.parsers[direction].Feed(data) {
			label, kind := Describe(tok, direction)
			if kind == "text" {
				lines = append(lines, "  "+p.Paint("text", Repr(strings.ReplaceAll(label, "\x1b", `\e`))))
			} else {
				lines = append(lines, "  "+p.Paint(kind, label))
			}
		}
	}
	fmt.Fprintln(p.W, strings.Join(lines, "\n"))
}

// Info prints a notice; js is its JSON.
func (p *Printer) Info(js string) {
	fmt.Fprintln(p.W, p.Paint("info", "-- "+js))
}
