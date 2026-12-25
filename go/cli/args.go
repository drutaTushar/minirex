package cli

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// A small argparse: options and positionals may come in any order, as the Python minirex
// accepts them (`minirex new work -d --record`).

type opt struct {
	names   []string // "--cwd", "-d"
	dest    string
	kind    string // bool, string, int, list
	help    string
	metavar string
	choices []string
	def     string
}

type positional struct {
	name     string
	help     string
	optional bool
	many     bool
}

type argParser struct {
	prog, desc string
	opts       []*opt
	pos        []positional
}

type args struct {
	vals map[string]any
	pos  map[string][]string
}

func (a *args) bool(k string) bool { v, _ := a.vals[k].(bool); return v }
func (a *args) str(k string) string {
	v, _ := a.vals[k].(string)
	return v
}
func (a *args) int(k string) int       { v, _ := a.vals[k].(int); return v }
func (a *args) list(k string) []string { v, _ := a.vals[k].([]string); return v }
func (a *args) arg(k string) string {
	if v := a.pos[k]; len(v) > 0 {
		return v[0]
	}
	return ""
}

func newParser(prog, desc string) *argParser { return &argParser{prog: prog, desc: desc} }

func (p *argParser) flag(names, help string) *argParser {
	return p.add(&opt{names: strings.Split(names, ","), kind: "bool", help: help})
}

func (p *argParser) option(names, kind, metavar, help string) *opt {
	o := &opt{names: strings.Split(names, ","), kind: kind, help: help, metavar: metavar}
	p.add(o)
	return o
}

func (p *argParser) add(o *opt) *argParser {
	for _, n := range o.names {
		if strings.HasPrefix(n, "--") {
			o.dest = strings.ReplaceAll(n[2:], "-", "_")
			break
		}
	}
	if o.dest == "" {
		o.dest = strings.TrimLeft(o.names[0], "-")
	}
	p.opts = append(p.opts, o)
	return p
}

func (p *argParser) arg(name, help string, optional, many bool) *argParser {
	p.pos = append(p.pos, positional{name, help, optional, many})
	return p
}

func (p *argParser) usage() string {
	var b strings.Builder
	fmt.Fprintf(&b, "usage: %s [-h]", p.prog)
	for _, o := range p.opts {
		s := o.names[0]
		if o.kind != "bool" {
			s += " " + p.meta(o)
		}
		fmt.Fprintf(&b, " [%s]", s)
	}
	for _, a := range p.pos {
		n := a.name
		if a.many {
			n = "[" + n + " ...]"
		} else if a.optional {
			n = "[" + n + "]"
		}
		b.WriteString(" " + n)
	}
	return b.String()
}

func (p *argParser) meta(o *opt) string {
	if o.metavar != "" {
		return o.metavar
	}
	if len(o.choices) > 0 {
		return "{" + strings.Join(o.choices, ",") + "}"
	}
	return strings.ToUpper(o.dest)
}

func (p *argParser) help() string {
	var b strings.Builder
	b.WriteString(p.usage() + "\n")
	if p.desc != "" {
		b.WriteString("\n" + p.desc + "\n")
	}
	if len(p.pos) > 0 {
		b.WriteString("\npositional arguments:\n")
		for _, a := range p.pos {
			fmt.Fprintf(&b, "  %-22s %s\n", a.name, a.help)
		}
	}
	b.WriteString("\noptions:\n  -h, --help             show this help message and exit\n")
	for _, o := range p.opts {
		s := strings.Join(o.names, ", ")
		if o.kind != "bool" {
			s += " " + p.meta(o)
		}
		fmt.Fprintf(&b, "  %-22s %s\n", s, o.help)
	}
	return b.String()
}

// exitError carries an exit code out of parsing (help: 0, bad arguments: 2).
type exitError struct{ code int }

func (p *argParser) fail(msg string) {
	fmt.Fprintf(os.Stderr, "%s\n%s: error: %s\n", p.usage(), p.prog, msg)
	panic(exitError{2})
}

func (p *argParser) parse(argv []string) *args {
	a := &args{vals: map[string]any{}, pos: map[string][]string{}}
	for _, o := range p.opts {
		switch o.kind {
		case "bool":
			a.vals[o.dest] = false
		case "int":
			n, _ := strconv.Atoi(o.def)
			a.vals[o.dest] = n
		case "list":
			a.vals[o.dest] = []string(nil)
		default:
			a.vals[o.dest] = o.def
		}
	}
	find := func(name string) *opt {
		for _, o := range p.opts {
			for _, n := range o.names {
				if n == name {
					return o
				}
			}
		}
		return nil
	}
	var rest []string
	for i := 0; i < len(argv); i++ {
		s := argv[i]
		if s == "-h" || s == "--help" {
			fmt.Print(p.help())
			panic(exitError{0})
		}
		if len(s) > 1 && s[0] == '-' && !isNumber(s) {
			name, val, hasVal := strings.Cut(s, "=")
			o := find(name)
			if o == nil {
				p.fail("unrecognized arguments: " + s)
			}
			if o.kind == "bool" {
				a.vals[o.dest] = true
				continue
			}
			if !hasVal {
				if i+1 >= len(argv) {
					p.fail("argument " + strings.Join(o.names, "/") + ": expected one argument")
				}
				i++
				val = argv[i]
			}
			if len(o.choices) > 0 && !contains(o.choices, val) {
				p.fail(fmt.Sprintf("argument %s: invalid choice: '%s' (choose from %s)", strings.Join(o.names, "/"), val,
					"'"+strings.Join(o.choices, "', '")+"'"))
			}
			switch o.kind {
			case "int":
				n, err := strconv.Atoi(val)
				if err != nil {
					p.fail(fmt.Sprintf("argument %s: invalid int value: '%s'", strings.Join(o.names, "/"), val))
				}
				a.vals[o.dest] = n
			case "list":
				a.vals[o.dest] = append(a.list(o.dest), val)
			default:
				a.vals[o.dest] = val
			}
			continue
		}
		rest = append(rest, s)
	}
	for _, ps := range p.pos {
		switch {
		case ps.many:
			a.pos[ps.name] = rest
			rest = nil
		case len(rest) > 0:
			a.pos[ps.name] = rest[:1]
			rest = rest[1:]
		case !ps.optional:
			p.fail("the following arguments are required: " + ps.name)
		}
	}
	if len(rest) > 0 {
		p.fail("unrecognized arguments: " + strings.Join(rest, " "))
	}
	return a
}

func isNumber(s string) bool {
	_, err := strconv.ParseFloat(s, 64)
	return err == nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
