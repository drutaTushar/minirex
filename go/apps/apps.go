// Package apps is where copilot finds its apps: ~/.minirex/copilot.json lists sources,
// each one app directory (with an app.json), a directory of apps, or a code repository
// added with --code, which needs no app.json.
//
//	{"apps": [{"name": "orders", "path": "/home/me/orders/copilot"},
//	          {"path": "/home/me/minirex/apps"},
//	          {"name": "shop", "path": "/home/me/shop", "kind": "code"}]}
//
// The list is re-read on every request, so copilot picks up changes without a restart.
package apps

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"

	"github.com/drutaTushar/minirex/go/home"
)

// NamePattern is what an app's name must match.
var NamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,40}$`)

// App is an app's manifest (its app.json, or the built-in one of a code app) plus "name"
// and "dir".
type App map[string]any

func (a App) Name() string { s, _ := a["name"].(string); return s }
func (a App) Dir() string  { s, _ := a["dir"].(string); return s }
func (a App) Str(k string) string {
	s, _ := a[k].(string)
	return s
}

// List returns a list-valued key as []any (nil when missing or not a list).
func (a App) List(k string) []any {
	l, _ := a[k].([]any)
	return l
}

// Strings returns a list-valued key as strings.
func (a App) Strings(k string) []string {
	var out []string
	for _, x := range a.List(k) {
		out = append(out, fmt.Sprint(x))
	}
	return out
}

// Source is one entry of copilot.json, kept as written so rewriting the file keeps it.
type Source struct {
	Path, Name, Kind string
	raw              json.RawMessage
}

func (s Source) MarshalJSON() ([]byte, error) {
	if s.raw != nil {
		return s.raw, nil
	}
	var b bytes.Buffer
	b.WriteByte('{')
	if s.Name != "" {
		n, _ := json.Marshal(s.Name)
		b.WriteString(`"name":` + string(n) + ",")
	}
	p, _ := json.Marshal(s.Path)
	b.WriteString(`"path":` + string(p))
	if s.Kind != "" {
		k, _ := json.Marshal(s.Kind)
		b.WriteString(`,"kind":` + string(k))
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// checkout is the minirex git checkout this binary comes from, if any: the first
// directory up from the executable, else from this source file as it was compiled (a
// binary built in the checkout, without -trimpath), that has pyproject.toml, apps/ and
// minirex/core.py.
func checkout() string {
	isCheckout := func(d string) bool {
		return isFile(filepath.Join(d, "pyproject.toml")) && isDir(filepath.Join(d, "apps")) &&
			isFile(filepath.Join(d, "minirex", "core.py"))
	}
	var starts []string
	if exe, err := os.Executable(); err == nil {
		if r, err := filepath.EvalSymlinks(exe); err == nil {
			exe = r
		}
		starts = append(starts, filepath.Dir(exe))
	}
	if _, src, _, ok := runtime.Caller(0); ok && filepath.IsAbs(src) {
		starts = append(starts, filepath.Dir(src))
	}
	for _, start := range starts {
		for d := start; d != "/" && d != "."; d = filepath.Dir(d) {
			if isCheckout(d) {
				return d
			}
		}
	}
	return ""
}

func isFile(p string) bool { st, err := os.Stat(p); return err == nil && !st.IsDir() }
func isDir(p string) bool  { st, err := os.Stat(p); return err == nil && st.IsDir() }

// DefaultSources is what copilot serves with no config yet: a checkout's example apps.
func DefaultSources() []Source {
	if d := checkout(); d != "" {
		return []Source{{Path: filepath.Join(d, "apps")}}
	}
	return nil
}

// ReadConfig returns the configured sources; ok is false when there is no config file.
func ReadConfig() (srcs []Source, ok bool, err error) {
	path := home.AppsConfig()
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, true, fmt.Errorf("minirex: cannot read %s: %v", path, err)
	}
	var conf struct {
		Apps []json.RawMessage `json:"apps"`
	}
	if err := json.Unmarshal(b, &conf); err != nil {
		return nil, true, fmt.Errorf("minirex: cannot read %s: %v", path, err)
	}
	if conf.Apps == nil {
		return nil, true, fmt.Errorf(`minirex: %s must look like {"apps": [{"path": "..."}]}`, path)
	}
	for _, raw := range conf.Apps {
		var m map[string]any
		if json.Unmarshal(raw, &m) != nil || m == nil {
			continue
		}
		p, _ := m["path"].(string)
		if p == "" {
			continue
		}
		s := Source{Path: p, raw: append(json.RawMessage(nil), raw...)}
		s.Name, _ = m["name"].(string)
		s.Kind, _ = m["kind"].(string)
		srcs = append(srcs, s)
	}
	return srcs, true, nil
}

// Sources is copilot's list: its --apps paths if given, else the config, else the default.
func Sources(cliPaths []string) ([]Source, error) {
	if len(cliPaths) > 0 {
		var out []Source
		for _, p := range cliPaths {
			abs, _ := filepath.Abs(home.Expand(p))
			out = append(out, Source{Path: abs})
		}
		return out, nil
	}
	srcs, ok, err := ReadConfig()
	if err != nil {
		return nil, err
	}
	if !ok {
		return DefaultSources(), nil
	}
	return srcs, nil
}

// IsAppDir reports whether path holds an app.json.
func IsAppDir(path string) bool { return isFile(filepath.Join(path, "app.json")) }

// TktCommand is how to run tkt in a repository, or "": its bin/tkt, else a `tkt` on PATH
// if the repository has tickets.
func TktCommand(repo string) string {
	local := filepath.Join(repo, "bin", "tkt")
	if st, err := os.Stat(local); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
		return local
	}
	if isDir(filepath.Join(repo, ".tickets")) {
		if p, err := exec.LookPath("tkt"); err == nil {
			return p
		}
	}
	return ""
}

// CodeApp is the manifest of a code app: Claude in the repository; the code browser, and
// tickets when the repository has tkt.
func CodeApp(name, path string) App {
	services := []any{map[string]any{"name": "code", "run": []any{"minirex", "code"}}}
	tkt := TktCommand(path)
	desc := path + ": read the code on the right"
	if tkt != "" {
		services = append(services, map[string]any{"name": "tickets", "run": []any{tkt, "serve"}})
		desc += ", and the tickets"
	}
	return App{"title": name, "kind": "code", "description": desc + " while Claude works in the repository.",
		"services": services, "empty": "Starting the code browser…"}
}

func realpath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	if r, err := filepath.EvalSymlinks(abs); err == nil {
		return r
	}
	return abs
}

// Set is the loaded apps in order, by name.
type Set struct {
	Order  []string
	ByName map[string]App
}

func (s *Set) Get(name string) App { return s.ByName[name] }

// Load reads the apps of the given sources. The first app with a given name wins; the
// problems say what was skipped and why.
func Load(srcs []Source) (*Set, []string) {
	set := &Set{ByName: map[string]App{}}
	var problems []string
	add := func(name, path string, conf App) {
		if !NamePattern.MatchString(name) {
			problems = append(problems, fmt.Sprintf("%s: app name '%s' must match %s (use a name in the config)",
				path, name, NamePattern.String()))
			return
		}
		if conf == nil {
			b, err := os.ReadFile(filepath.Join(path, "app.json"))
			if err == nil {
				var v any
				if err = json.Unmarshal(b, &v); err == nil {
					m, ok := v.(map[string]any)
					if !ok {
						err = errors.New("app.json must be a JSON object")
					}
					conf = m
				}
			}
			if err != nil {
				problems = append(problems, fmt.Sprintf("%s: skipped: %v", path, err))
				return
			}
		}
		real := realpath(path)
		if old, ok := set.ByName[name]; ok {
			if old.Dir() != real {
				problems = append(problems, fmt.Sprintf("%s: skipped: the name '%s' is taken by %s", path, name, old.Dir()))
			}
			return
		}
		conf["name"], conf["dir"] = name, real
		set.ByName[name] = conf
		set.Order = append(set.Order, name)
	}
	for _, s := range srcs {
		path := home.Expand(s.Path)
		base := filepath.Base(filepath.Clean(path))
		switch {
		case s.Kind == "code":
			name := s.Name
			if name == "" {
				name = base
			}
			if isDir(path) {
				add(name, path, CodeApp(name, realpath(path)))
			} else {
				problems = append(problems, path+": not found")
			}
		case IsAppDir(path):
			name := s.Name
			if name == "" {
				name = base
			}
			add(name, path, nil)
		case isDir(path):
			ents, _ := os.ReadDir(path)
			names := make([]string, 0, len(ents))
			for _, e := range ents {
				names = append(names, e.Name())
			}
			sort.Strings(names)
			for _, n := range names {
				if IsAppDir(filepath.Join(path, n)) {
					add(n, filepath.Join(path, n), nil)
				}
			}
		default:
			problems = append(problems, path+": not found")
		}
	}
	return set, problems
}

func writeConfig(srcs []Source) error {
	if err := os.MkdirAll(home.Dir(), 0o700); err != nil {
		return err
	}
	if srcs == nil {
		srcs = []Source{}
	}
	compact, err := json.Marshal(map[string]any{"apps": srcs})
	if err != nil {
		return err
	}
	var b bytes.Buffer
	if err := json.Indent(&b, compact, "", "  "); err != nil {
		return err
	}
	b.WriteByte('\n')
	path := home.AppsConfig()
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b.Bytes(), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
