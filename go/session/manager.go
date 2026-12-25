package session

import (
	"errors"
	"fmt"
	"reflect"
	"sync"
	"time"

	"github.com/drutaTushar/minirex/go/ports"
	"github.com/drutaTushar/minirex/go/vt"
	"github.com/drutaTushar/minirex/go/wire"
)

// Options configure a Manager. Zero values pick minirex's defaults.
type Options struct {
	HistoryMax      int    // raw output kept per session for the attach snapshot (512 KiB)
	ClientBufferMax int    // a client further behind than this is dropped (8 MiB)
	CastDir         string // where Spec.Record writes .cast files
	Logf            func(format string, args ...any)
}

// Spec says what session to start.
type Spec struct {
	Name       string
	Argv       []string
	Cwd        string
	Env        []string // the whole environment, KEY=VALUE
	Rows, Cols int
	Record     bool           // record input and output as an asciinema .cast file
	Meta       map[string]any // opaque JSON for clients (copilot: app, role, conversation)
}

// Manager owns a set of named sessions.
type Manager struct {
	opts     Options
	mu       sync.Mutex
	sessions map[string]*Session
	order    []string
	watchers []*Watcher
	nextID   int
}

func NewManager(o Options) *Manager {
	if o.HistoryMax <= 0 {
		o.HistoryMax = 512 * 1024
	}
	if o.ClientBufferMax <= 0 {
		o.ClientBufferMax = 8 * 1024 * 1024
	}
	if o.Logf == nil {
		o.Logf = func(string, ...any) {}
	}
	return &Manager{opts: o, sessions: map[string]*Session{}}
}

func (m *Manager) logf(format string, args ...any) { m.opts.Logf(format, args...) }

// ErrExists is returned by Start for a name already in use.
var ErrExists = errors.New("session exists")

// Start starts a session and returns it once its program runs.
func (m *Manager) Start(spec Spec) (*Session, error) {
	if len(spec.Argv) == 0 {
		return nil, errors.New("no command")
	}
	if spec.Rows <= 0 {
		spec.Rows = 24
	}
	if spec.Cols <= 0 {
		spec.Cols = 80
	}
	m.mu.Lock()
	if spec.Name == "" {
		spec.Name = fmt.Sprintf("s%d", len(m.sessions)+1)
	}
	if _, ok := m.sessions[spec.Name]; ok {
		m.mu.Unlock()
		return nil, fmt.Errorf("session %s exists: %w", spec.Name, ErrExists)
	}
	s := &Session{m: m, Name: spec.Name, Argv: spec.Argv, Cwd: spec.Cwd, Env: spec.Env, meta: spec.Meta,
		created: float64(time.Now().UnixNano()) / 1e9, rows: spec.Rows, cols: spec.Cols, altMark: -1,
		modes: vt.NewModeTracker(), exited: make(chan struct{}), finished: make(chan struct{}),
		input: make(chan []byte, 1024)}
	if spec.Record {
		c, err := newCast(m.opts.CastDir, spec.Name, s.created, spec.Rows, spec.Cols, spec.Env, spec.Argv)
		if err != nil {
			m.mu.Unlock()
			return nil, err
		}
		s.cast, s.castPath = c, c.path
	}
	if err := s.start(spec); err != nil {
		m.mu.Unlock()
		s.cast.close()
		return nil, err
	}
	m.sessions[s.Name] = s
	m.order = append(m.order, s.Name)
	info := s.Info()
	m.notifyLocked(wire.Obj{{K: "event", V: "new"}, {K: "session", V: info}})
	m.mu.Unlock()
	m.logf("session %s started: pid %d %v", s.Name, s.pid, pyList(s.Argv))
	return s, nil
}

func pyList(a []string) string {
	out := "["
	for i, s := range a {
		if i > 0 {
			out += ", "
		}
		out += vt.Repr(s)
	}
	return out + "]"
}

// Get returns the named session, or nil.
func (m *Manager) Get(name string) *Session {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sessions[name]
}

// Sessions lists the sessions in the order they started.
func (m *Manager) Sessions() []*Session {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*Session, 0, len(m.order))
	for _, n := range m.order {
		out = append(out, m.sessions[n])
	}
	return out
}

// Infos describes every session.
func (m *Manager) Infos() []wire.Info {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.infosLocked()
}

func (m *Manager) infosLocked() []wire.Info {
	out := make([]wire.Info, 0, len(m.order))
	for _, n := range m.order {
		out = append(out, m.sessions[n].Info())
	}
	return out
}

func (m *Manager) remove(s *Session) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sessions[s.Name] != s {
		return
	}
	delete(m.sessions, s.Name)
	for i, n := range m.order {
		if n == s.Name {
			m.order = append(m.order[:i:i], m.order[i+1:]...)
			break
		}
	}
}

func (m *Manager) notify(obj wire.Obj) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.notifyLocked(obj)
}

func (m *Manager) notifyLocked(obj wire.Obj) {
	if len(m.watchers) == 0 {
		return
	}
	b := wire.JSON(obj)
	for _, w := range m.watchers {
		w.q.Push(wire.INFO, b)
	}
}

// Watcher receives INFO events about every session: new, exit, and ports.
type Watcher struct {
	m *Manager
	q *wire.Queue
}

// Watch subscribes to session events after a fresh port scan, and returns the sessions
// as they are now; events that follow are relative to that list. onDrop runs if the
// watcher falls too far behind.
func (m *Manager) Watch(onDrop func()) (*Watcher, []wire.Info) {
	m.RefreshPorts()
	w := &Watcher{m: m, q: wire.NewQueue(m.opts.ClientBufferMax, onDrop)}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.watchers = append(m.watchers, w)
	return w, m.infosLocked()
}

// Next waits for the next event (an INFO message).
func (w *Watcher) Next() (wire.Msg, bool) { return w.q.Pop() }

// Close unsubscribes.
func (w *Watcher) Close() {
	w.m.mu.Lock()
	for i, x := range w.m.watchers {
		if x == w {
			w.m.watchers = append(w.m.watchers[:i:i], w.m.watchers[i+1:]...)
			break
		}
	}
	w.m.mu.Unlock()
	w.q.Close()
}

// Watched reports whether anyone watches.
func (m *Manager) Watched() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.watchers) > 0
}

// RefreshPorts rescans every session's listening ports and tells watchers what changed.
func (m *Manager) RefreshPorts() {
	roots := map[string]int{}
	m.mu.Lock()
	for name, s := range m.sessions {
		s.mu.Lock()
		if s.pid > 0 && s.master != nil {
			roots[name] = s.pid
		}
		s.mu.Unlock()
	}
	m.mu.Unlock()
	if len(roots) == 0 {
		return
	}
	found := ports.Scan(roots)
	m.mu.Lock()
	defer m.mu.Unlock()
	for name, ps := range found {
		s := m.sessions[name]
		if s == nil {
			continue
		}
		s.mu.Lock()
		old := s.ports
		if old == nil {
			old = []wire.Port{}
		}
		changed := !reflect.DeepEqual(old, ps)
		if changed {
			s.ports = ps
		}
		s.mu.Unlock()
		if changed {
			m.notifyLocked(wire.Obj{{K: "event", V: "ports"}, {K: "session", V: name}, {K: "ports", V: ps}})
		}
	}
}

// PollPorts rescans ports every second while anyone watches, until stop is closed.
func (m *Manager) PollPorts(stop <-chan struct{}) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			if m.Watched() {
				m.RefreshPorts()
			}
		}
	}
}

// HangupAll sends SIGHUP to every session.
func (m *Manager) HangupAll() {
	for _, s := range m.Sessions() {
		s.Kill()
	}
}
