// Package cli is the whole `minirex` command, so that any Go program can offer it:
// os.Exit(cli.Main(os.Args[1:])). It behaves like the Python minirex: same commands,
// options, output and exit codes.
package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	minirex "github.com/drutaTushar/minirex"
	"github.com/drutaTushar/minirex/go/apps"
	"github.com/drutaTushar/minirex/go/client"
	"github.com/drutaTushar/minirex/go/codeview"
	"github.com/drutaTushar/minirex/go/copilot"
	"github.com/drutaTushar/minirex/go/daemon"
	"github.com/drutaTushar/minirex/go/home"
	"github.com/drutaTushar/minirex/go/preview"
	"github.com/drutaTushar/minirex/go/pty"
	"github.com/drutaTushar/minirex/go/vt"
	"github.com/drutaTushar/minirex/go/wire"
)

var localCommands = []string{"copilot", "app", "preview", "code", "assets"}

// fatal prints msg to stderr and exits with status 1, like Python's sys.exit("...").
func fatal(format string, a ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", a...)
	panic(exitError{1})
}

// Main runs the minirex command with the given arguments and returns its exit status.
func Main(argv []string) (code int) {
	defer func() {
		if r := recover(); r != nil {
			if e, ok := r.(exitError); ok {
				code = e.code
				return
			}
			panic(r)
		}
	}()
	if len(argv) > 0 && contains(localCommands, argv[0]) {
		return runLocal(argv[0], argv[1:])
	}
	return run(argv)
}

func runLocal(cmd string, argv []string) int {
	switch cmd {
	case "copilot":
		return copilot.Main(argv)
	case "app":
		return apps.Main(argv)
	case "preview":
		newParser("minirex preview", "Live-preview server for a file-based copilot app. Run it in the app's directory: "+
			"it serves viewer/ and the artifact files that app.json names, on $PORT (0 = any free port). In app.json: "+
			`"preview": ["minirex", "preview"].`).parse(argv)
		if st, err := os.Stat("app.json"); err != nil || st.IsDir() {
			fatal("minirex preview: no app.json here; run it in an app directory")
		}
		return preview.Main()
	case "code":
		p := newParser("minirex code", "Read-only code browser for a repository, in the browser (Monaco). It shows "+
			"what git doesn't ignore, the changes since the last commit, and searches with git grep. Copilot runs it "+
			"as the \"code\" tab of a code app (minirex app add REPO --code).")
		p.arg("dir", "the directory to browse (default: here)", true, false)
		o := p.option("--port", "int", "PORT", "port on 127.0.0.1 (default: $PORT, or 0 = any free port)")
		o.def = os.Getenv("PORT")
		a := p.parse(argv)
		dir := a.arg("dir")
		if dir == "" {
			dir = "."
		}
		return codeview.Main(dir, a.int("port"))
	case "assets":
		newParser("minirex assets", "Print the directory holding the files apps may copy or use: vite-copilot.mjs "+
			"(the Vite plugin), viewer-kit/kit.js. Example: cp \"$(minirex assets)/vite-copilot.mjs\" .").parse(argv)
		dir, err := writeAssets()
		if err != nil {
			fatal("minirex assets: %v", err)
		}
		fmt.Println(dir)
	}
	return 0
}

// writeAssets puts the embedded helper files in ~/.minirex/assets/<version>/.
func writeAssets() (string, error) {
	dir := filepath.Join(home.Dir(), "assets", wire.Version)
	err := fs.WalkDir(minirex.Assets, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, _ := fs.ReadFile(minirex.Assets, p)
		dst := filepath.Join(dir, p)
		if old, err := os.ReadFile(dst); err == nil && bytes.Equal(old, data) {
			return nil
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		return os.WriteFile(dst, data, 0o644)
	})
	return dir, err
}

type global struct {
	host, remoteCmd string
}

func (g *global) dial() (*client.Conn, error) {
	if g.host != "" {
		return client.DialSSH(g.host, g.remoteCmd)
	}
	return client.Dial()
}

func (g *global) mustDial() *client.Conn {
	c, err := g.dial()
	if err != nil {
		fatal("%s", strings.TrimPrefix(err.Error(), ""))
	}
	return c
}

func (g *global) request(req any) client.Response {
	c := g.mustDial()
	defer c.Close()
	var resp client.Response
	if _, err := c.Request(req, &resp); err != nil {
		fatal("minirex: %v", err)
	}
	return resp
}

const usage = `usage: minirex [-h] [--version] [--host HOST] [--remote-cmd REMOTE_CMD]
               {daemon,bridge,ls,watch,kill,attach,new,debug,copilot,app,preview,code,assets,decode} ...

Tiny Rex-style terminal session daemon, and copilot.

commands:
  daemon       start the daemon (or --stop / --restart it)
  bridge       stdin/stdout <-> daemon socket (used over ssh)
  ls           list sessions
  watch        stream session and listening-port events as JSON lines
  kill         SIGHUP a session's process group
  attach       attach to a session; Ctrl-] detaches
  new          create a session (default: $SHELL) and attach
  debug        watch a session's raw byte streams, annotated
  copilot      Claude Code in the browser, next to a live preview (minirex copilot -h)
  app          the apps copilot serves: ls, add PATH [--code], rm NAME
  preview      live-preview server for a file-based app; run it in the app directory
  code         read-only code browser for a repository (minirex code [DIR])
  assets       print where the helper files live (vite-copilot.mjs, viewer-kit/)
  decode       annotate raw bytes from a file, stdin or a .cast recording

options:
  -h, --help   show this help message and exit
  --version    show program's version number and exit
  --host HOST  run against the daemon on USER@HOST over ssh
  --remote-cmd REMOTE_CMD
               how to run minirex on the remote host (default: minirex)
`

func run(argv []string) int {
	var childArgv []string
	if i := indexOf(argv, "--"); i >= 0 { // everything after -- is the app's command line
		argv, childArgv = argv[:i], argv[i+1:]
	}
	g := &global{remoteCmd: os.Getenv("MINIREX_REMOTE")}
	if g.remoteCmd == "" {
		g.remoteCmd = "minirex"
	}
	i := 0
	for ; i < len(argv); i++ {
		s := argv[i]
		switch {
		case s == "-h" || s == "--help":
			fmt.Print(usage)
			return 0
		case s == "--version":
			fmt.Println("minirex " + wire.Version)
			return 0
		case s == "--host" || s == "--remote-cmd":
			if i+1 >= len(argv) {
				fmt.Fprintf(os.Stderr, "%sminirex: error: argument %s: expected one argument\n", usage, s)
				return 2
			}
			i++
			if s == "--host" {
				g.host = argv[i]
			} else {
				g.remoteCmd = argv[i]
			}
			continue
		case strings.HasPrefix(s, "--host="):
			g.host = s[7:]
			continue
		case strings.HasPrefix(s, "--remote-cmd="):
			g.remoteCmd = s[13:]
			continue
		}
		break
	}
	if i >= len(argv) {
		fmt.Fprintf(os.Stderr, "%sminirex: error: the following arguments are required: cmd\n", usage)
		return 2
	}
	cmd, rest := argv[i], argv[i+1:]
	if contains(localCommands, cmd) {
		fatal("minirex: `%s` runs on this machine; put it first, without --host", cmd)
	}
	switch cmd {
	case "daemon":
		p := newParser("minirex daemon", "start the daemon (or --stop / --restart it)")
		p.flag("--foreground", "")
		p.flag("--stop", "stop the daemon; its sessions end")
		p.flag("--restart", "stop it and start this version")
		p.flag("--force", "stop even if sessions are running")
		a := p.parse(rest)
		return cmdDaemon(a)
	case "bridge":
		newParser("minirex bridge", "stdin/stdout <-> daemon socket (used over ssh)").parse(rest)
		if err := client.Bridge(os.Stdin, os.Stdout); err != nil {
			fatal("%v", err)
		}
		return 0
	case "ls":
		newParser("minirex ls", "list sessions").parse(rest)
		return cmdLs(g)
	case "watch":
		newParser("minirex watch", "stream session and listening-port events as JSON lines").parse(rest)
		return cmdWatch(g)
	case "kill":
		a := newParser("minirex kill", "SIGHUP a session's process group").arg("name", "", false, false).parse(rest)
		resp := g.request(map[string]any{"op": "kill", "name": a.arg("name")})
		if !resp.OK {
			fatal("minirex: %s", orDefault(resp.Error, "error"))
		}
		return 0
	case "attach":
		a := newParser("minirex attach", "attach to a session; Ctrl-] detaches").arg("name", "", false, false).parse(rest)
		return attach(g, a.arg("name"), nil)
	case "new":
		p := newParser("minirex new", "create a session (default: $SHELL) and attach")
		p.arg("name", "", false, false)
		p.flag("-d,--detached", "create without attaching")
		p.option("--cwd", "string", "CWD", "")
		p.option("-e,--env", "list", "KEY=VALUE", "")
		p.flag("--record", "record input and output to an asciinema .cast file")
		p.arg("argv", "command to run, after --  (default: $SHELL)", true, true)
		a := p.parse(rest)
		return cmdNew(g, a, append(a.pos["argv"], childArgv...))
	case "debug":
		p := newParser("minirex debug", "watch a session's raw byte streams, annotated")
		p.arg("name", "", false, false)
		p.flag("--history", "first dump the output history the daemon holds")
		o := p.option("--format", "string", "", "")
		o.choices, o.def = []string{"pretty", "raw", "hex"}, "pretty"
		p.flag("--output-only", "")
		p.flag("--input-only", "")
		p.flag("--no-color", "")
		return cmdDebug(g, p.parse(rest))
	case "decode":
		p := newParser("minirex decode", "annotate raw bytes from a file, stdin or a .cast recording")
		p.arg("file", "", true, false)
		o := p.option("--format", "string", "", "")
		o.choices, o.def = []string{"pretty", "raw", "hex"}, "pretty"
		p.flag("--no-color", "")
		return cmdDecode(p.parse(rest))
	}
	fmt.Fprintf(os.Stderr, "%sminirex: error: argument cmd: invalid choice: '%s'\n", usage, cmd)
	return 2
}

func indexOf(list []string, s string) int {
	for i, x := range list {
		if x == s {
			return i
		}
	}
	return -1
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

func cmdDaemon(a *args) int {
	if a.bool("foreground") {
		if err := daemon.Run(); err != nil {
			fatal("minirex: %v", err)
		}
		return 0
	}
	if a.bool("stop") || a.bool("restart") {
		stopDaemon(a.bool("force"))
		if a.bool("stop") {
			return 0
		}
	}
	if err := daemon.Ensure(); err != nil {
		fatal("%v", err)
	}
	info, _ := daemon.Request(home.Socket(), map[string]string{"op": "ping"})
	version, pid := "?", any("?")
	if info != nil {
		if v, ok := info["version"].(string); ok {
			version = v
		}
		if p, ok := info["pid"].(float64); ok {
			pid = int(p)
		}
	}
	fmt.Printf("minirex daemon %s running (pid %v, %s)\n", version, pid, home.Socket())
	if impl, _ := info["impl"].(string); info != nil && impl != wire.Impl {
		if impl == "" {
			impl = "python"
		}
		fmt.Printf("  it is the %s minirex daemon, not this one (%s); `minirex daemon --restart` replaces it "+
			"(its sessions end)\n", impl, wire.Impl)
	} else if version != "?" && daemon.Older(version, wire.Version) {
		fmt.Printf("  it is older than this minirex (%s); `minirex daemon --restart` upgrades it (its sessions end)\n",
			wire.Version)
	}
	return 0
}

func stopDaemon(force bool) {
	sock := home.Socket()
	info, err := daemon.Request(sock, map[string]string{"op": "ping"})
	if err != nil || info == nil {
		fmt.Println("minirex: no daemon running")
		return
	}
	version, _ := info["version"].(string)
	if version == "" {
		version = "?"
	}
	ls, _ := daemon.Request(sock, map[string]string{"op": "ls"})
	var names []string
	if ls != nil {
		list, _ := ls["sessions"].([]any)
		for _, s := range list {
			m, _ := s.(map[string]any)
			n, _ := m["name"].(string)
			if n == "" {
				n = "?"
			}
			names = append(names, n)
		}
	}
	p, ok := info["pid"].(float64)
	if len(names) > 0 && !force {
		fatal("minirex: the daemon (%s, pid %v) has %d running session(s): %s\n"+
			"  Stopping it ends them all (copilot conversations can be resumed afterwards).\n"+
			"  Run again with --force to go ahead.", version, int(p), len(names), strings.Join(names, ", "))
	}
	if !ok {
		fatal("minirex: the daemon (%s) doesn't report its pid; stop it yourself", version)
	}
	syscall.Kill(int(p), syscall.SIGTERM)
	stopped := false
	for i := 0; i < 100; i++ {
		if !daemon.Alive(sock) {
			stopped = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !stopped {
		fatal("minirex: daemon pid %d is still running", int(p))
	}
	ended := ""
	if len(names) > 0 {
		ended = fmt.Sprintf(", ending %d session(s)", len(names))
	}
	fmt.Printf("stopped the minirex daemon %s (pid %d)%s\n", version, int(p), ended)
}

func cmdLs(g *global) int {
	resp := g.request(map[string]any{"op": "ls"})
	if len(resp.Sessions) == 0 {
		fmt.Println("no sessions")
	}
	for _, s := range resp.Sessions {
		title := ""
		if s.Title != "" {
			title = fmt.Sprintf(`  "%s"`, s.Title)
		}
		ports := ""
		if len(s.Ports) > 0 {
			ps := make([]string, len(s.Ports))
			for i, p := range s.Ports {
				ps[i] = fmt.Sprint(p.Port)
			}
			ports = "  ports " + strings.Join(ps, ",")
		}
		fmt.Printf("%-12s pid %-7d %dx%-4d %d attached, %d watching  %s%s%s\n", s.Name, s.Pid, s.Cols, s.Rows,
			s.Clients, s.Watchers, strings.Join(s.Cmd, " "), title, ports)
	}
	return 0
}

func cmdWatch(g *global) int {
	c := g.mustDial()
	defer c.Close()
	var resp struct {
		Sessions json.RawMessage `json:"sessions"`
	}
	if _, err := c.Request(map[string]any{"op": "watch"}, &resp); err != nil {
		fatal("minirex: %v", err)
	}
	if len(resp.Sessions) == 0 {
		resp.Sessions = []byte("[]")
	}
	fmt.Printf("{\"event\": \"sessions\", \"sessions\": %s}\n", resp.Sessions)
	for {
		t, data, err := c.Read()
		if err != nil {
			return 0
		}
		if t == wire.INFO {
			fmt.Println(string(data))
		}
	}
}

func attach(g *global, name string, newReq map[string]any) int {
	reason, err := client.AttachTerminal(g.dial, name, newReq)
	if err != nil {
		fatal("%v", err)
	}
	fmt.Printf("[minirex: %s: %s]\n", reason, name)
	return 0
}

func cmdNew(g *global, a *args, argv []string) int {
	env := map[string]string{}
	for _, k := range []string{"TERM", "COLORTERM", "LANG", "LC_ALL", "TERM_PROGRAM"} {
		if v, ok := os.LookupEnv(k); ok {
			env[k] = v
		}
	}
	for _, kv := range a.list("env") {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			fatal("minirex: -e wants KEY=VALUE, not %q", kv)
		}
		env[k] = v
	}
	var cwd any = a.str("cwd")
	if a.str("cwd") == "" {
		if g.host != "" {
			cwd = nil
		} else {
			cwd, _ = os.Getwd()
		}
	}
	var av any
	if len(argv) > 0 {
		av = argv
	}
	name := a.arg("name")
	req := map[string]any{"op": "new", "name": name, "argv": av, "env": env, "cwd": cwd, "record": a.bool("record")}
	if a.bool("detached") {
		req["rows"], req["cols"] = pty.GetSize(os.Stdout)
		resp := g.request(req)
		if !resp.OK {
			fatal("minirex: %s", orDefault(resp.Error, "error"))
		}
		pid := 0
		if resp.Session != nil {
			pid = resp.Session.Pid
		}
		fmt.Printf("created %s (pid %d)\n", name, pid)
		return 0
	}
	return attach(g, name, req)
}

func cmdDebug(g *global, a *args) int {
	c := g.mustDial()
	defer c.Close()
	name := a.arg("name")
	var resp client.Response
	if _, err := c.Request(map[string]any{"op": "debug", "name": name, "history": a.bool("history")}, &resp); err != nil {
		fatal("minirex: %v", err)
	}
	if !resp.OK {
		fatal("minirex: %s", orDefault(resp.Error, "error"))
	}
	color := !a.bool("no_color") && pty.IsTerminal(os.Stdout)
	pr := vt.NewPrinter(os.Stdout, color, a.str("format"))
	info := resp.Session
	if info == nil {
		info = &wire.Info{}
	}
	fmt.Println(pr.Paint("info", fmt.Sprintf("-- watching %s: %s  %dx%d  (Ctrl-C to stop; this view is read-only)",
		name, strings.Join(info.Cmd, " "), info.Cols, info.Rows)))
	for {
		t, data, err := c.Read()
		if err != nil {
			return 0
		}
		switch {
		case t == wire.OUT && !a.bool("input_only"):
			pr.Event("out", data)
		case t == wire.TAPIN && !a.bool("output_only"):
			pr.Event("in", data)
		case t == wire.INFO:
			pr.Info(string(data))
		case t == wire.EXIT:
			var st struct{ Status any }
			json.Unmarshal(data, &st)
			pr.Info(string(wire.JSON(wire.Obj{{K: "event", V: "exit"}, {K: "status", V: st.Status}})))
			return 0
		}
	}
}

func cmdDecode(a *args) int {
	pr := vt.NewPrinter(os.Stdout, !a.bool("no_color") && pty.IsTerminal(os.Stdout), a.str("format"))
	var raw []byte
	var err error
	if f := a.arg("file"); f != "" && f != "-" {
		raw, err = os.ReadFile(f)
	} else {
		raw, err = io.ReadAll(os.Stdin)
	}
	if err != nil {
		fatal("minirex: %v", err)
	}
	first, _, _ := bytes.Cut(raw, []byte("\n"))
	if bytes.HasPrefix(first, []byte("{")) && bytes.Contains(first, []byte(`"version"`)) { // asciinema v2 recording
		lines := bytes.Split(raw, []byte("\n"))
		for _, line := range lines[1:] {
			if len(bytes.TrimSpace(line)) == 0 {
				continue
			}
			var ev []any
			if err := json.Unmarshal(line, &ev); err != nil || len(ev) < 3 {
				fatal("minirex: bad recording line: %s", line)
			}
			kind, _ := ev[1].(string)
			text, _ := ev[2].(string)
			switch kind {
			case "o":
				pr.Event("out", []byte(text))
			case "i":
				pr.Event("in", []byte(text))
			case "r":
				pr.Info(string(wire.JSON(wire.Obj{{K: "t", V: ev[0]}, {K: "event", V: "resize"}, {K: "size", V: text}})))
			}
		}
		return 0
	}
	pr.Event("out", raw)
	return 0
}
