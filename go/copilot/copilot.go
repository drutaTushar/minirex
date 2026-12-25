// Package copilot is minirex in the browser: Claude Code on the left (xterm.js), the
// artifact it is working on on the right.
//
//	browser ── HTTP / WebSocket ──► copilot ── unix socket ──► minirex daemon ── PTY ──► claude
//	                                   │                            │ (owns every process)
//	                                   └── /proxy/<port>/ ── TCP ──► the app's services
//
// Copilot is just another minirex client, with a browser instead of a terminal. It never
// parses the terminal stream: PTY bytes go to xterm.js untouched. It runs next to the
// daemon, so it dials the ports that the daemon's `watch` op reports and splices bytes.
//
// Each conversation is its own session started with `claude --session-id <uuid>`, so past
// conversations can be reopened from the web with `claude --resume <uuid>`.
package copilot

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/drutaTushar/minirex/go/apps"
	"github.com/drutaTushar/minirex/go/client"
	"github.com/drutaTushar/minirex/go/daemon"
	"github.com/drutaTushar/minirex/go/home"
	"github.com/drutaTushar/minirex/go/wire"
)

// Config is copilot's run-wide settings.
type Config struct {
	Apps  []string // --apps paths, replacing the configured list
	Agent []string // argv overriding every app's agent (tests use a fake one)
	Token string   // "" = no auth
}

var conf Config

// Error is a problem to show the user (in the browser, or as a 400).
type Error struct{ msg string }

func (e *Error) Error() string { return e.msg }

func errorf(format string, a ...any) error { return &Error{fmt.Sprintf(format, a...)} }

func logf(format string, a ...any) { daemon.Log("copilot: "+format, a...) }

func clamp(v any, lo, hi, def int) int {
	var n int
	switch x := v.(type) {
	case float64:
		n = int(x)
	case string:
		if _, err := fmt.Sscan(x, &n); err != nil {
			return def
		}
	default:
		return def
	}
	return max(lo, min(hi, n))
}

var uuidRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func isUUID(s string) bool { return uuidRe.MatchString(s) }

func newUUID() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case float64:
		return x != 0
	case string:
		return x != ""
	}
	return true
}

// ---------------------------------------------------------------------------------------
// Apps: re-read on every request, so `minirex app add` needs no restart.

func loadApps() (*apps.Set, []string, error) {
	srcs, err := apps.Sources(conf.Apps)
	if err != nil {
		return nil, nil, err
	}
	set, problems := apps.Load(srcs)
	return set, problems, nil
}

func getApp(name string) apps.App {
	set, _, err := loadApps()
	if err != nil {
		return nil
	}
	return set.Get(name)
}

// agentExtensions maps an agent to its flags for app.json "plugins" and "channels". The
// keys don't depend on the agent; each agent spells them its own way.
var agentExtensions = map[string]func(apps.App) ([]string, error){"claude": claudeExtensions}

func agentArgv(app apps.App) ([]string, error) {
	argv := conf.Agent
	if len(argv) == 0 {
		argv = app.Strings("agent")
	}
	if len(argv) == 0 {
		argv = []string{"claude"}
	}
	argv = append([]string(nil), argv...)
	if len(app.List("plugins")) > 0 || len(app.List("channels")) > 0 {
		kind := "claude"
		if a := app.Strings("agent"); len(a) > 0 {
			kind = filepath.Base(a[0])
		}
		ext, ok := agentExtensions[kind]
		if !ok {
			return nil, errorf(`%s: app.json "plugins" and "channels" need the claude agent, not '%s'`, app.Name(), kind)
		}
		flags, err := ext(app)
		if err != nil {
			return nil, err
		}
		argv = append(argv, flags...)
	}
	return argv, nil
}

var pluginName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

type plugin struct{ name, folder string }

// appPlugins reads app.json "plugins": folders relative to the app directory, each a
// Claude Code plugin (.claude-plugin/plugin.json), named as its manifest names it.
func appPlugins(app apps.App) ([]plugin, error) {
	raw, ok := app["plugins"]
	if !ok || raw == nil {
		return nil, nil
	}
	list, ok := raw.([]any)
	if !ok {
		return nil, errorf(`%s: app.json "plugins" must be a list of folders`, app.Name())
	}
	var out []plugin
	for _, x := range list {
		rel, ok := x.(string)
		if !ok || strings.TrimSpace(rel) == "" {
			return nil, errorf(`%s: app.json "plugins" lists folders, not %v`, app.Name(), x)
		}
		folder := filepath.Join(app.Dir(), home.Expand(rel))
		if r, err := filepath.EvalSymlinks(folder); err == nil {
			folder = r
		}
		var manifest map[string]any
		b, err := os.ReadFile(filepath.Join(folder, ".claude-plugin", "plugin.json"))
		if err == nil {
			err = jsonUnmarshal(b, &manifest)
		}
		if err != nil {
			return nil, errorf("%s: plugin '%s' has no readable .claude-plugin/plugin.json", app.Name(), rel)
		}
		name := filepath.Base(folder)
		if n, ok := manifest["name"]; ok && truthy(n) {
			s, isStr := n.(string)
			if !isStr || !pluginName.MatchString(s) {
				return nil, errorf("%s: plugin '%s': bad name %v", app.Name(), rel, n)
			}
			name = s
		} else if !pluginName.MatchString(name) {
			return nil, errorf("%s: plugin '%s': bad name '%s'", app.Name(), rel, name)
		}
		out = append(out, plugin{name, folder})
	}
	return out, nil
}

// claudeExtensions is Claude Code's spelling: --plugin-dir loads a plugin for this session
// only (it is named <name>@inline), and a channel, not being on Anthropic's allowlist,
// needs the development flag (Claude asks the user to confirm it, in the terminal).
func claudeExtensions(app apps.App) ([]string, error) {
	plugins, err := appPlugins(app)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, p := range plugins {
		names = append(names, p.name)
	}
	var channels []string
	if raw, ok := app["channels"]; ok && raw != nil {
		list, ok := raw.([]any)
		if !ok {
			return nil, errorf(`%s: app.json "channels" must be a list of plugin names`, app.Name())
		}
		for _, c := range list {
			s, _ := c.(string)
			if !contains(names, s) {
				have := strings.Join(names, ", ")
				if have == "" {
					have = "none"
				}
				return nil, errorf("%s: channel '%v' isn't one of the app's plugins (%s)", app.Name(), c, have)
			}
			channels = append(channels, s)
		}
	}
	var flags []string
	for _, p := range plugins {
		flags = append(flags, "--plugin-dir", p.folder)
	}
	if len(channels) > 0 {
		flags = append(flags, "--dangerously-load-development-channels")
		for _, c := range channels {
			flags = append(flags, "plugin:"+c+"@inline")
		}
	}
	return flags, nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// serviceArgv: `minirex ...` runs this same minirex; `python3` the system's Python; a
// relative path such as bin/tkt is relative to the app directory.
func serviceArgv(app apps.App, argv []string) []string {
	argv = append([]string(nil), argv...)
	switch {
	case argv[0] == "minirex":
		if exe, err := os.Executable(); err == nil {
			argv[0] = exe
		}
	case argv[0] == "python" || argv[0] == "python3":
		if p, err := exec.LookPath("python3"); err == nil {
			argv[0] = p
		}
	case strings.Contains(argv[0], "/") && !filepath.IsAbs(argv[0]):
		argv[0] = filepath.Join(app.Dir(), argv[0])
	}
	return argv
}

type service struct {
	name string
	argv []string
}

// appServices is the app's services in tab order: app.json's "preview" (named preview),
// then its "services": [{"name": "tickets", "run": ["bin/tkt", "serve"], "if": "bin/tkt"}]
// ("if": only when that path exists in the app directory).
func appServices(app apps.App) []service {
	var specs []map[string]any
	if p, ok := app["preview"]; ok && truthy(p) {
		specs = append(specs, map[string]any{"name": "preview", "run": p})
	}
	for _, x := range app.List("services") {
		if m, ok := x.(map[string]any); ok {
			specs = append(specs, m)
		}
	}
	var out []service
	seen := map[string]bool{}
	for _, x := range specs {
		name, _ := x["name"].(string)
		run, ok := x["run"].([]any)
		if !apps.NamePattern.MatchString(name) || seen[name] || !ok || len(run) == 0 {
			continue
		}
		if cond, _ := x["if"].(string); cond != "" {
			if _, err := os.Stat(filepath.Join(app.Dir(), cond)); err != nil {
				continue
			}
		}
		seen[name] = true
		argv := make([]string, len(run))
		for i, a := range run {
			argv[i] = fmt.Sprint(a)
		}
		out = append(out, service{name, serviceArgv(app, argv)})
	}
	return out
}

func meta(s wire.Info) map[string]any {
	if s.Meta == nil {
		return map[string]any{}
	}
	return s.Meta
}

func metaStr(s wire.Info, k string) string {
	v, _ := meta(s)[k].(string)
	return v
}

// serviceOf is the service a session runs, or "" for an agent.
func serviceOf(s wire.Info) string {
	if v := metaStr(s, "service"); v != "" {
		return v
	}
	if metaStr(s, "role") == "preview" { // copilot 0.3 called its one service's role "preview"
		return "preview"
	}
	return ""
}

func isOurs(s wire.Info, app string) bool {
	return truthy(meta(s)["copilot"]) && (app == "" || metaStr(s, "app") == app)
}

// claudeSessionMarkers: a daemon started from inside a Claude Code session carries that
// session's identity, and a Claude launched with it thinks it is nested; strip them.
var claudeSessionMarkers = []string{
	"CLAUDECODE", "CLAUDE_PID", "CLAUDE_CODE_ENTRYPOINT", "CLAUDE_CODE_SESSION_ID", "CLAUDE_CODE_CHILD_SESSION",
	"CLAUDE_CODE_SESSION_ATTENDED", "CLAUDE_CODE_MESSAGING_SOCKET", "CLAUDE_CODE_MESSAGING_TOKEN",
	"CLAUDE_CODE_CHILD_NOTES_DIR", "CLAUDE_CODE_EXECPATH", "CLAUDE_CODE_STARTER_READS_FOLDER_SETTINGS",
}

func sessionEnv(extra map[string]string) map[string]string {
	lang := os.Getenv("LANG")
	if lang == "" {
		lang = "C.UTF-8"
	}
	env := map[string]string{"TERM": "xterm-256color", "COLORTERM": "truecolor", "MINIREX_COPILOT": "1", "LANG": lang}
	if v, ok := os.LookupEnv("LC_ALL"); ok {
		env["LC_ALL"] = v
	}
	for k, v := range extra {
		env[k] = v
	}
	return env
}

// ---------------------------------------------------------------------------------------
// Talking to the daemon

func daemonCall(req any) (client.Response, error) {
	var resp client.Response
	c, err := client.Dial()
	if err != nil {
		return resp, &Error{err.Error()}
	}
	defer c.Close()
	_, err = c.Request(req, &resp)
	return resp, err
}

func appSessions(app string) ([]wire.Info, error) {
	resp, err := daemonCall(map[string]any{"op": "ls"})
	if err != nil {
		return nil, err
	}
	var out []wire.Info
	for _, s := range resp.Sessions {
		if isOurs(s, app) {
			out = append(out, s)
		}
	}
	return out, nil
}

// ensureAgent finds or starts the agent session for an app and conversation, and returns
// the session's name and the conversation id. conv: "" (the app's latest live conversation,
// else a new one), "new", or a conversation uuid.
func ensureAgent(app apps.App, conv string, rows, cols int) (string, string, error) {
	sessions, err := appSessions(app.Name())
	if err != nil {
		return "", "", err
	}
	var live []wire.Info
	for _, s := range sessions {
		if metaStr(s, "role") == "agent" {
			live = append(live, s)
		}
	}
	if conv == "" || conv == "latest" {
		if len(live) > 0 {
			best := live[0]
			for _, s := range live[1:] {
				if s.Created > best.Created {
					best = s
				}
			}
			return best.Name, metaStr(best, "conv"), nil
		}
		conv = "new"
	}
	var extra []string
	if conv == "new" {
		conv = newUUID()
		extra = []string{"--session-id", conv}
	} else {
		if !isUUID(conv) { // never let a URL inject CLI flags
			return "", "", errorf("bad conversation id")
		}
		for _, s := range live {
			if metaStr(s, "conv") == conv {
				return s.Name, conv, nil
			}
		}
		found := false
		for _, c := range listConversations(app) {
			if c.ID == conv {
				found = true
			}
		}
		if !found {
			return "", "", errorf("this conversation has no saved messages to resume")
		}
		extra = []string{"--resume", conv}
	}
	name := fmt.Sprintf("cp-%s-%s", app.Name(), conv[:8])
	env := map[string]string{}
	if _, set := os.LookupEnv("TKT_ACTOR"); app.Str("kind") == "code" && !set {
		env["TKT_ACTOR"] = "claude-" + conv[:8] // tkt records who changed a ticket; one name per conversation
	}
	argv, err := agentArgv(app)
	if err != nil {
		return "", "", err
	}
	argv = append(argv, extra...)
	resp, err := daemonCall(wire.Obj{{K: "op", V: "new"}, {K: "name", V: name}, {K: "argv", V: argv},
		{K: "cwd", V: app.Dir()}, {K: "env", V: sessionEnv(env)}, {K: "unset", V: claudeSessionMarkers},
		{K: "rows", V: rows}, {K: "cols", V: cols},
		{K: "meta", V: wire.Obj{{K: "copilot", V: 1}, {K: "app", V: app.Name()}, {K: "role", V: "agent"}, {K: "conv", V: conv}}}})
	if err != nil {
		return "", "", err
	}
	if !resp.OK && !strings.Contains(resp.Error, "exists") {
		msg := resp.Error
		if msg == "" {
			msg = "could not start the session"
		}
		return "", "", &Error{msg}
	}
	logf("%s: started %s: %s", app.Name(), name, strings.Join(argv, " "))
	return name, conv, nil
}

var setupLocks sync.Map // app name -> *sync.Mutex

// ensureSetup runs app.json's first-run setup, e.g. {"unless": "node_modules", "run":
// ["npm", "install"]}: once, in the app directory, before the agent or services start.
func ensureSetup(app apps.App, notify func(string)) error {
	setup, _ := app["setup"].(map[string]any)
	run, _ := setup["run"].([]any)
	marker, _ := setup["unless"].(string)
	if len(run) == 0 || marker == "" {
		return nil
	}
	argv := make([]string, len(run))
	for i, a := range run {
		argv[i] = fmt.Sprint(a)
	}
	l, _ := setupLocks.LoadOrStore(app.Name(), &sync.Mutex{})
	mu := l.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	markerPath := filepath.Join(app.Dir(), marker)
	if _, err := os.Stat(markerPath); err == nil {
		return nil
	}
	cmdline := strings.Join(argv, " ")
	notify("First run: " + cmdline + " (this can take a minute)…")
	logf("%s: setup: %s", app.Name(), cmdline)
	return runSetup(app.Dir(), argv, markerPath, cmdline, notify)
}

func jsonUnmarshal(b []byte, v any) error { return jsonUnmarshalImpl(b, v) }

var _ = base64.StdEncoding
