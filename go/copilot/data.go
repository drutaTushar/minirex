package copilot

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/drutaTushar/minirex/go/apps"
	"github.com/drutaTushar/minirex/go/client"
	"github.com/drutaTushar/minirex/go/wire"
)

func jsonUnmarshalImpl(b []byte, v any) error { return json.Unmarshal(b, v) }

func runSetup(dir string, argv []string, markerPath, cmdline string, notify func(string)) error {
	ctx, cancel := context.WithTimeout(context.Background(), 600*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = dir
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	if errors.Is(err, exec.ErrNotFound) {
		return errorf("setup needs `%s`, which isn't installed", argv[0])
	}
	if ctx.Err() != nil {
		return errorf("setup timed out: %s", cmdline)
	}
	if _, serr := os.Stat(markerPath); err != nil || serr != nil {
		lines := strings.Split(strings.TrimSpace(strings.ToValidUTF8(out.String(), "\uFFFD")), "\n")
		if len(lines) > 8 {
			lines = lines[len(lines)-8:]
		}
		return errorf("setup failed: %s\n%s", cmdline, strings.Join(lines, "\n"))
	}
	notify("Setup done.")
	return nil
}

// ensureServices starts the app's services that aren't running. One that exited starts
// again the next time the app is opened.
func ensureServices(app apps.App) error {
	services := appServices(app)
	if len(services) == 0 {
		return nil
	}
	sessions, err := appSessions(app.Name())
	if err != nil {
		return err
	}
	running := map[string]bool{}
	for _, s := range sessions {
		running[serviceOf(s)] = true
	}
	for i, svc := range services {
		if running[svc.name] {
			continue
		}
		// TKT_THEME: tkt's board in copilot's colours. An env var, not `--theme`: an
		// older bin/tkt refuses unknown flags, ignores env vars.
		resp, err := daemonCall(wire.Obj{{K: "op", V: "new"}, {K: "name", V: "cp-" + app.Name() + "-" + svc.name},
			{K: "argv", V: svc.argv}, {K: "cwd", V: app.Dir()},
			{K: "env", V: sessionEnv(map[string]string{"PORT": "0", "TKT_THEME": "dark"})},
			{K: "rows", V: 24}, {K: "cols", V: 100},
			{K: "meta", V: wire.Obj{{K: "copilot", V: 1}, {K: "app", V: app.Name()}, {K: "role", V: "service"},
				{K: "service", V: svc.name}, {K: "order", V: i}}}})
		if err != nil {
			return err
		}
		if resp.OK {
			logf("%s: started %s: %s", app.Name(), svc.name, strings.Join(svc.argv, " "))
		} else {
			logf("%s: %s didn't start: %s", app.Name(), svc.name, resp.Error)
		}
	}
	return nil
}

// ---------------------------------------------------------------------------------------
// Conversations: Claude Code's own transcripts, ~/.claude/projects/<cwd>/<uuid>.jsonl

func claudeHome() string {
	if d := os.Getenv("CLAUDE_CONFIG_DIR"); d != "" {
		return d
	}
	h, _ := os.UserHomeDir()
	return filepath.Join(h, ".claude")
}

var nonAlnum = regexp.MustCompile(`[^A-Za-z0-9]`)

func claudeProjectDir(path string) string {
	return filepath.Join(claudeHome(), "projects", nonAlnum.ReplaceAllString(path, "-"))
}

func promptText(content any) (string, bool) {
	if list, ok := content.([]any); ok {
		content = nil
		for _, b := range list {
			m, ok := b.(map[string]any)
			if !ok || m["type"] != "text" {
				continue
			}
			t, _ := m["text"].(string)
			if !strings.HasPrefix(strings.TrimLeft(t, " \t\r\n\f\v"), "<") {
				content = m["text"]
				break
			}
		}
	}
	s, ok := content.(string)
	if !ok {
		return "", false
	}
	text := strings.Join(strings.Fields(s), " ")
	if text == "" || strings.HasPrefix(text, "<") { // <command-name>, <local-command-stdout>, reminders...
		return "", false
	}
	if r := []rune(text); len(r) > 200 {
		text = string(r[:200])
	}
	return text, true
}

type transcript struct {
	title     any // string or nil
	hasPrompt bool
}

// readTranscript finds a transcript's title and first prompt, reading its head and tail.
func readTranscript(path string) (transcript, error) {
	f, err := os.Open(path)
	if err != nil {
		return transcript{}, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return transcript{}, err
	}
	size := st.Size()
	head := make([]byte, 256*1024)
	n, _ := f.Read(head)
	chunks := [][]byte{head[:n]}
	if size > int64(n) {
		off := max(int64(n), size-512*1024)
		tail := make([]byte, size-off)
		m, _ := f.ReadAt(tail, off)
		chunks = append(chunks, tail[:m])
	}
	var first *string
	titles := map[string]string{}
	var order []string
	setTitle := func(k, v string) {
		if _, ok := titles[k]; !ok {
			order = append(order, k)
		}
		titles[k] = v
	}
	for _, chunk := range chunks {
		sc := bufio.NewScanner(bytes.NewReader(chunk))
		sc.Buffer(make([]byte, 0, 64*1024), len(chunk)+1)
		for sc.Scan() {
			line := sc.Bytes()
			if !bytes.HasPrefix(line, []byte("{")) {
				continue
			}
			var rec map[string]any
			if json.Unmarshal(line, &rec) != nil { // a line cut at a chunk boundary
				continue
			}
			kind, _ := rec["type"].(string)
			switch {
			case kind == "user" && first == nil && !truthy(rec["isMeta"]) && !truthy(rec["isSidechain"]):
				msg, _ := rec["message"].(map[string]any)
				if t, ok := promptText(msg["content"]); ok { // else a later user line is tried
					first = &t
				}
			case kind == "summary":
				if s, ok := rec["summary"].(string); ok {
					setTitle("summary", s)
				}
			case strings.HasSuffix(kind, "title"): // custom-title (/rename, --name), ai-title
				keys := make([]string, 0, len(rec))
				for k := range rec {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				for _, k := range keys {
					if v, ok := rec[k].(string); ok && v != "" && strings.HasSuffix(strings.ToLower(k), "title") {
						setTitle(kind, v)
					}
				}
			}
		}
	}
	var title any
	for _, k := range []string{"custom-title", "ai-title", "summary"} {
		if v, ok := titles[k]; ok && v != "" {
			title = v
			break
		}
	}
	if title == nil {
		for _, k := range order {
			if k != "custom-title" && k != "ai-title" && k != "summary" {
				title = titles[k]
				break
			}
		}
	}
	if title == nil && first != nil {
		title = *first
	}
	return transcript{title, first != nil}, nil
}

type convCacheEntry struct {
	mtime int64
	size  int64
	t     transcript
}

var (
	convCacheMu sync.Mutex
	convCache   = map[string]convCacheEntry{}
)

// Conversation is one of an app's conversations.
type Conversation struct {
	ID      string  `json:"id"`
	Title   any     `json:"title"`
	Updated float64 `json:"updated"`
	Live    bool    `json:"live"`
	Clients int     `json:"clients"`
}

func listConversations(app apps.App) []Conversation {
	d := claudeProjectDir(app.Dir())
	ents, err := os.ReadDir(d)
	if err != nil {
		return nil
	}
	var out []Conversation
	for _, e := range ents {
		n := e.Name()
		if !strings.HasSuffix(n, ".jsonl") || !isUUID(strings.TrimSuffix(n, ".jsonl")) {
			continue
		}
		path := filepath.Join(d, n)
		st, err := os.Stat(path)
		if err != nil {
			continue
		}
		convCacheMu.Lock()
		c, ok := convCache[path]
		convCacheMu.Unlock()
		if !ok || c.mtime != st.ModTime().UnixNano() || c.size != st.Size() {
			t, err := readTranscript(path)
			if err != nil {
				continue
			}
			c = convCacheEntry{st.ModTime().UnixNano(), st.Size(), t}
			convCacheMu.Lock()
			convCache[path] = c
			convCacheMu.Unlock()
		}
		if c.t.hasPrompt { // nothing to resume in an empty conversation
			out = append(out, Conversation{ID: strings.TrimSuffix(n, ".jsonl"), Title: c.t.title,
				Updated: float64(st.ModTime().UnixNano()) / 1e9})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Updated > out[j].Updated })
	return out
}

func appSummary(app apps.App, live []wire.Info, limit int) map[string]any {
	convs := listConversations(app)
	running := map[string]wire.Info{}
	for _, s := range live {
		if isOurs(s, app.Name()) && metaStr(s, "role") == "agent" {
			running[metaStr(s, "conv")] = s
		}
	}
	for i := range convs {
		if s, ok := running[convs[i].ID]; ok {
			convs[i].Live, convs[i].Clients = true, s.Clients
			delete(running, convs[i].ID)
		}
	}
	for _, s := range live { // live but no saved messages yet; in the daemon's order
		if s2, ok := running[metaStr(s, "conv")]; ok && s2.Name == s.Name {
			convs = append(convs, Conversation{ID: metaStr(s, "conv"), Updated: s.Created, Live: true, Clients: s.Clients})
		}
	}
	sort.SliceStable(convs, func(i, j int) bool {
		if convs[i].Live != convs[j].Live {
			return convs[i].Live
		}
		return convs[i].Updated > convs[j].Updated
	})
	total := len(convs)
	if limit > 0 && len(convs) > limit {
		convs = convs[:limit]
	}
	if convs == nil {
		convs = []Conversation{}
	}
	title := app.Str("title")
	if title == "" {
		title = app.Name()
	}
	return map[string]any{"name": app.Name(), "title": title, "kind": app["kind"], "description": app.Str("description"),
		"preview": len(appServices(app)) > 0, "empty": app["empty"], "conversations": convs, "total": total}
}

// ---------------------------------------------------------------------------------------
// Fleet: a live view of copilot's sessions and their listening ports, fed by the daemon's
// `watch` stream. Browsers get pushed port changes; the proxy uses it as its allowlist.

// PortEntry is one port shown to the browser.
type PortEntry struct {
	Port    int     `json:"port"`
	Cmd     string  `json:"cmd"`
	Session string  `json:"session"`
	Role    any     `json:"role"`
	Name    *string `json:"name"`
	Order   float64 `json:"order"`
}

type fleet struct {
	mu        sync.Mutex
	sessions  map[string]wire.Info
	listeners map[string]map[int]func()
	nextID    int
}

var theFleet = &fleet{sessions: map[string]wire.Info{}, listeners: map[string]map[int]func(){}}

// exposed is the ports worth showing: everything a service session listens on, and
// whatever servers the agent *starts* (its child processes). Never the agent process's
// own sockets: Claude Code listens on localhost for its own purposes.
func exposed(s wire.Info) []wire.Port {
	var out []wire.Port
	for _, p := range s.Ports {
		if !(metaStr(s, "role") == "agent" && p.Pid == s.Pid) {
			out = append(out, p)
		}
	}
	return out
}

// ports: services first, in the app's order, labelled with their names; then the agent's servers.
func (f *fleet) ports(app string) []PortEntry {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []PortEntry{}
	for _, s := range f.sessions {
		if !isOurs(s, app) {
			continue
		}
		svc := serviceOf(s)
		for _, p := range exposed(s) {
			e := PortEntry{Port: p.Port, Cmd: p.Cmd, Session: s.Name, Role: meta(s)["role"]}
			if svc != "" {
				name := svc
				e.Name, e.Role = &name, "service"
			}
			e.Order, _ = meta(s)["order"].(float64)
			out = append(out, e)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if (a.Name == nil) != (b.Name == nil) {
			return a.Name != nil
		}
		if a.Order != b.Order {
			return a.Order < b.Order
		}
		return a.Port < b.Port
	})
	return out
}

func (f *fleet) target(port int) *wire.Port {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.sessions {
		if isOurs(s, "") {
			for _, p := range exposed(s) {
				if p.Port == port {
					return &p
				}
			}
		}
	}
	return nil
}

func (f *fleet) listen(app string, cb func()) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	if f.listeners[app] == nil {
		f.listeners[app] = map[int]func(){}
	}
	f.listeners[app][f.nextID] = cb
	return f.nextID
}

func (f *fleet) unlisten(app string, id int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.listeners[app], id)
}

// changed calls the listeners of app ("" = every app), outside the lock.
func (f *fleet) changed(app string) {
	f.mu.Lock()
	var cbs []func()
	for a, ls := range f.listeners {
		if app == "" || a == app {
			for _, cb := range ls {
				cbs = append(cbs, cb)
			}
		}
	}
	f.mu.Unlock()
	for _, cb := range cbs {
		cb()
	}
}

func (f *fleet) run() {
	for {
		err := f.watch()
		logf("daemon watch lost (%v); retrying", err)
		f.mu.Lock()
		f.sessions = map[string]wire.Info{}
		f.mu.Unlock()
		f.changed("")
		time.Sleep(time.Second)
	}
}

func (f *fleet) watch() error {
	c, err := client.Dial()
	if err != nil {
		return err
	}
	defer c.Close()
	var resp client.Response
	if _, err := c.Request(map[string]any{"op": "watch"}, &resp); err != nil {
		return err
	}
	f.mu.Lock()
	f.sessions = map[string]wire.Info{}
	for _, s := range resp.Sessions {
		f.sessions[s.Name] = s
	}
	f.mu.Unlock()
	f.changed("")
	for {
		t, data, err := c.Read()
		if err != nil {
			return err
		}
		if t != wire.INFO {
			continue
		}
		var ev struct {
			Event   string          `json:"event"`
			Session json.RawMessage `json:"session"`
			Ports   []wire.Port     `json:"ports"`
		}
		if err := json.Unmarshal(data, &ev); err != nil {
			return err
		}
		var touched *wire.Info
		f.mu.Lock()
		switch ev.Event {
		case "new":
			var s wire.Info
			if json.Unmarshal(ev.Session, &s) == nil {
				f.sessions[s.Name] = s
				touched = &s
			}
		case "exit":
			var name string
			json.Unmarshal(ev.Session, &name)
			if s, ok := f.sessions[name]; ok {
				delete(f.sessions, name)
				touched = &s
			}
		case "ports":
			var name string
			json.Unmarshal(ev.Session, &name)
			if s, ok := f.sessions[name]; ok {
				s.Ports = ev.Ports
				f.sessions[name] = s
				touched = &s
			}
		}
		f.mu.Unlock()
		if touched != nil && isOurs(*touched, "") {
			f.changed(metaStr(*touched, "app"))
		}
	}
}
