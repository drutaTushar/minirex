package apps

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/drutaTushar/minirex/go/home"
)

type exit struct{ code int }

func fatal(format string, a ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", a...)
	panic(exit{1})
}

func samePath(a, b string) bool { return realpath(home.Expand(a)) == realpath(home.Expand(b)) }

func inGit(path string) bool {
	cmd := exec.Command("git", "rev-parse", "--git-dir")
	cmd.Dir = path
	return cmd.Run() == nil
}

const usage = `usage: minirex app [-h] {ls,add,rm} ...

The apps copilot serves (%s).

commands:
  ls          list the apps copilot will serve
  add PATH [--name NAME] [--code]
              add an app directory, a directory of apps, or (--code) a repository: Claude works in
              it; the right pane shows a read-only code browser, and tkt's board if it has tkt
  rm TARGET   remove an app by name or path
`

// Main is `minirex app ls|add|rm`.
func Main(argv []string) (code int) {
	defer func() {
		if r := recover(); r != nil {
			if e, ok := r.(exit); ok {
				code = e.code
				return
			}
			panic(r)
		}
	}()
	if len(argv) == 0 || argv[0] == "-h" || argv[0] == "--help" {
		fmt.Printf(usage, home.AppsConfig())
		if len(argv) == 0 {
			return 2
		}
		return 0
	}
	switch argv[0] {
	case "ls":
		cmdLs()
	case "add":
		var path, name string
		codeApp := false
		rest := argv[1:]
		for i := 0; i < len(rest); i++ {
			switch s := rest[i]; {
			case s == "--code":
				codeApp = true
			case s == "--name" && i+1 < len(rest):
				i++
				name = rest[i]
			case strings.HasPrefix(s, "--name="):
				name = s[7:]
			case strings.HasPrefix(s, "-"):
				fatal("minirex app add: unrecognized argument %s", s)
			case path == "":
				path = s
			default:
				fatal("minirex app add: unrecognized argument %s", s)
			}
		}
		if path == "" {
			fatal("minirex app add: the following arguments are required: path")
		}
		cmdAdd(path, name, codeApp)
	case "rm":
		if len(argv) != 2 {
			fatal("minirex app rm: give one app name or path")
		}
		cmdRm(argv[1])
	default:
		fatal("minirex app: unknown command %s (ls, add, rm)", argv[0])
	}
	return 0
}

func configured() ([]Source, bool) {
	srcs, ok, err := ReadConfig()
	if err != nil {
		fatal("%v", err)
	}
	if !ok {
		return DefaultSources(), false
	}
	return srcs, true
}

func cmdLs() {
	srcs, ok := configured()
	set, problems := Load(srcs)
	where := home.AppsConfig()
	if !ok {
		where = "no config yet; add one with `minirex app add PATH`"
		if len(srcs) > 0 {
			where = "no config yet; the example apps of this checkout"
		}
	}
	fmt.Printf("apps (%s):\n", where)
	width := 4
	for _, n := range set.Order {
		width = max(width, len(n))
	}
	for _, name := range set.Order {
		app := set.Get(name)
		what := app.Str("title")
		if app.Str("kind") == "code" {
			what = "code"
			for _, x := range app.List("services") {
				if m, _ := x.(map[string]any); m["name"] == "tickets" {
					what += ", tickets"
				}
			}
		}
		fmt.Printf("  %-*s  %s\n  %-*s  %s\n", width, name, what, width, "", app.Dir())
	}
	if len(set.Order) == 0 {
		fmt.Println("  none")
	}
	for _, p := range problems {
		fmt.Fprintf(os.Stderr, "  ! %s\n", p)
	}
}

func cmdAdd(arg, name string, codeApp bool) {
	path, _ := filepath.Abs(home.Expand(arg))
	srcs, _ := configured() // adding keeps what copilot shows today
	for _, s := range srcs {
		if samePath(s.Path, path) {
			fatal("minirex: %s is already in the list", path)
		}
	}
	single := codeApp || IsAppDir(path)
	var entry Source
	switch {
	case single:
		if !isDir(path) {
			fatal("minirex: %s is not a directory", path)
		}
		if name == "" {
			name = filepath.Base(path)
		}
		if !NamePattern.MatchString(name) {
			hint := strings.Trim(regexp.MustCompile(`[^a-z0-9_-]+`).ReplaceAllString(strings.ToLower(name), "-"), "-_")
			if len(hint) > 41 {
				hint = hint[:41]
			}
			if hint == "" {
				hint = "NAME"
			}
			fatal("minirex: '%s' isn't a valid app name (%s); pass --name, e.g. --name %s", name, NamePattern.String(), hint)
		}
		entry = Source{Name: name, Path: path}
		if codeApp {
			entry.Kind = "code"
		}
	case isDir(path):
		if name != "" {
			fatal("minirex: %s has no app.json; it is added as a directory of apps, so --name doesn't apply", path)
		}
		ents, _ := os.ReadDir(path)
		found := false
		for _, e := range ents {
			if IsAppDir(filepath.Join(path, e.Name())) {
				found = true
			}
		}
		if !found {
			fatal("minirex: %s has no app.json, and no subdirectory with one", path)
		}
		entry = Source{Path: path}
	default:
		fatal("minirex: %s is not a directory", path)
	}
	existing, oldProblems := Load(srcs)
	added, problems := Load(append(append([]Source(nil), srcs...), entry))
	var fresh []string
	for _, p := range problems {
		if !contains(oldProblems, p) {
			fresh = append(fresh, p)
		}
	}
	var newNames []string
	for _, n := range added.Order {
		if existing.Get(n) == nil {
			newNames = append(newNames, n)
		}
	}
	if len(fresh) > 0 && (single || len(newNames) == 0) {
		hint := ""
		for _, p := range fresh {
			if strings.Contains(p, "is taken by") {
				hint = "\n  pass --name to pick another name"
			}
		}
		fatal("minirex: %s%s", strings.Join(fresh, "\n  "), hint)
	}
	for _, p := range fresh { // a directory of apps: add the good ones
		fmt.Fprintf(os.Stderr, "  ! %s\n", p)
	}
	if err := writeConfig(append(srcs, entry)); err != nil {
		fatal("minirex: %v", err)
	}
	if len(newNames) > 0 {
		fmt.Printf("added %s (%s)\n", strings.Join(newNames, ", "), path)
	} else {
		fmt.Printf("added %s\n", path)
	}
	if codeApp {
		app := added.Get(entry.Name)
		var tabs []string
		for _, x := range app.List("services") {
			if m, _ := x.(map[string]any); m != nil {
				tabs = append(tabs, fmt.Sprint(m["name"]))
			}
		}
		note := ""
		if !inGit(path) {
			note = "\n  (not a git repository: no changes, diff or ignore rules in the code browser)"
		}
		fmt.Printf("  a code app: Claude runs in %s; the right pane shows %s%s\n", path, strings.Join(tabs, ", "), note)
	}
	fmt.Println("copilot shows it on the next page load; no restart needed")
}

func cmdRm(target string) {
	srcs, ok, err := ReadConfig()
	if err != nil {
		fatal("%v", err)
	}
	if !ok {
		fatal("minirex: no config yet (%s); nothing to remove", home.AppsConfig())
	}
	var keep []Source
	for _, s := range srcs {
		hit := s.Name == target || samePath(s.Path, target) ||
			(s.Name == "" && IsAppDir(s.Path) && filepath.Base(filepath.Clean(s.Path)) == target)
		if !hit {
			keep = append(keep, s)
		}
	}
	if len(keep) == len(srcs) {
		set, _ := Load(srcs)
		if app := set.Get(target); app != nil {
			fatal("minirex: %s comes from a directory of apps; remove that directory (`minirex app rm %s`)",
				target, filepath.Dir(app.Dir()))
		}
		fatal("minirex: %s isn't in the list (see `minirex app ls`)", target)
	}
	if err := writeConfig(keep); err != nil {
		fatal("minirex: %v", err)
	}
	fmt.Printf("removed %s\n", target)
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
