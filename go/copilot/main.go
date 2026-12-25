package copilot

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/drutaTushar/minirex/go/apps"
	"github.com/drutaTushar/minirex/go/daemon"
	"github.com/drutaTushar/minirex/go/home"
)

// daemonMinVersion is the oldest daemon copilot works with.
var daemonMinVersion = []int{0, 2}

// Serve runs copilot on ln with cfg until ln is closed. The daemon must be running
// (daemon.Ensure starts it).
func Serve(ln net.Listener, cfg Config) error {
	conf = cfg
	go theFleet.run()
	for {
		c, err := ln.Accept()
		if err != nil {
			return err
		}
		go handle(c)
	}
}

const usage = `usage: minirex copilot [-h] [--bind BIND] [--port PORT] [--apps DIR] [--agent AGENT] [--no-auth]

minirex copilot: Claude on the left, the artifact it is building on the right.

options:
  -h, --help     show this help message and exit
  --bind BIND    address to listen on (default: 127.0.0.1)
  --port PORT
  --apps DIR     an app directory, or a directory of apps; repeatable. Replaces the list kept by
                 ` + "`minirex app`" + ` for this run
  --agent AGENT  run this instead of each app's agent (default: claude); for testing
  --no-auth      no access token; only if nothing else on the network can reach the port
`

// Main is `minirex copilot`.
func Main(argv []string) int {
	bind, port := "127.0.0.1", 7777
	var cfg Config
	noAuth := false
	for i := 0; i < len(argv); i++ {
		s := argv[i]
		name, val, hasVal := strings.Cut(s, "=")
		needs := map[string]bool{"--bind": true, "--port": true, "--apps": true, "--agent": true}
		if needs[name] && !hasVal {
			if i+1 >= len(argv) {
				fmt.Fprintf(os.Stderr, "%sminirex copilot: error: argument %s: expected one argument\n", usage, name)
				return 2
			}
			i++
			val = argv[i]
		}
		switch name {
		case "-h", "--help":
			fmt.Print(usage)
			return 0
		case "--bind":
			bind = val
		case "--port":
			n, err := strconv.Atoi(val)
			if err != nil {
				fmt.Fprintf(os.Stderr, "%sminirex copilot: error: argument --port: invalid int value: '%s'\n", usage, val)
				return 2
			}
			port = n
		case "--apps":
			abs, _ := filepath.Abs(home.Expand(val))
			if r, err := filepath.EvalSymlinks(abs); err == nil {
				abs = r
			}
			cfg.Apps = append(cfg.Apps, abs)
		case "--agent":
			a, err := ShellSplit(val)
			if err != nil {
				fmt.Fprintf(os.Stderr, "minirex copilot: --agent: %v\n", err)
				return 2
			}
			cfg.Agent = a
		case "--no-auth":
			noAuth = true
		default:
			fmt.Fprintf(os.Stderr, "%sminirex copilot: error: unrecognized arguments: %s\n", usage, s)
			return 2
		}
	}
	if !noAuth {
		t, err := LoadToken()
		if err != nil {
			fmt.Fprintf(os.Stderr, "copilot: %v\n", err)
			return 1
		}
		cfg.Token = t
	}
	if err := daemon.Ensure(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	ping, err := daemon.Request(home.Socket(), map[string]string{"op": "ping"})
	if err != nil {
		fmt.Fprintf(os.Stderr, "copilot: %v\n", err)
		return 1
	}
	version := fmt.Sprint(ping["version"])
	if v := daemon.VersionTuple(version); lessThan(v, daemonMinVersion) {
		pid := ping["pid"]
		if p, ok := pid.(float64); ok {
			pid = int(p)
		}
		fmt.Fprintf(os.Stderr, "copilot: the running minirex daemon (pid %v) is version %s; copilot needs %d.%d or newer.\n"+
			"  Its sessions end when it stops. Check them with `minirex ls`, then:\n"+
			"  minirex daemon --restart --force\n", pid, version, daemonMinVersion[0], daemonMinVersion[1])
		return 1
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(bind, strconv.Itoa(port)))
	if err != nil {
		var se *os.SyscallError
		msg := err.Error()
		if errors.As(err, &se) {
			msg = se.Err.Error()
		}
		fmt.Fprintf(os.Stderr, "copilot: cannot listen on %s:%d: %s\n", bind, port, msg)
		return 1
	}
	host := bind
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	srcs, err := apps.Sources(cfg.Apps)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	set, problems := apps.Load(srcs)
	where := "--apps"
	if len(cfg.Apps) == 0 {
		where = "the example apps (no config yet)"
		if _, ok, _ := apps.ReadConfig(); ok {
			where = home.AppsConfig()
		}
	}
	names := strings.Join(set.Order, ", ")
	if names == "" {
		names = "none; add one with `minirex app add PATH`"
	}
	fmt.Printf("copilot: %d apps from %s: %s\n", len(set.Order), where, names)
	for _, p := range problems {
		fmt.Printf("copilot: ! %s\n", p)
	}
	tok := ""
	if cfg.Token != "" {
		tok = "?token=" + cfg.Token
	}
	fmt.Printf("copilot: open http://%s:%d/%s\n", host, port, tok)
	if err := Serve(ln, cfg); err != nil {
		fmt.Fprintf(os.Stderr, "copilot: %v\n", err)
		return 1
	}
	return 0
}

func lessThan(a, b []int) bool {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return len(a) < len(b)
}

// ShellSplit splits a command line as a POSIX shell would (Python's shlex.split).
func ShellSplit(s string) ([]string, error) {
	var out []string
	var cur strings.Builder
	inWord := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\'':
			j := strings.IndexByte(s[i+1:], '\'')
			if j < 0 {
				return nil, errors.New("No closing quotation")
			}
			cur.WriteString(s[i+1 : i+1+j])
			i += j + 1
			inWord = true
		case c == '"':
			i++
			for ; i < len(s) && s[i] != '"'; i++ {
				if s[i] == '\\' && i+1 < len(s) && strings.IndexByte("\\\"$`\n", s[i+1]) >= 0 {
					i++
				}
				cur.WriteByte(s[i])
			}
			if i >= len(s) {
				return nil, errors.New("No closing quotation")
			}
			inWord = true
		case c == '\\':
			if i+1 >= len(s) {
				return nil, errors.New("No escaped character")
			}
			i++
			cur.WriteByte(s[i])
			inWord = true
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			if inWord {
				out = append(out, cur.String())
				cur.Reset()
				inWord = false
			}
		default:
			cur.WriteByte(c)
			inWord = true
		}
	}
	if inWord {
		out = append(out, cur.String())
	}
	return out, nil
}
