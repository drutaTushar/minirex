// Package session is minirex's terminal multiplexer as a library: programs run on PTYs,
// and any number of clients attach to each, see a snapshot of its screen and then the
// live output, and type into it. Nothing here parses the screen beyond the modes a new
// client needs; output goes to every client as raw bytes.
//
// A Manager can live inside any Go program (sessions then end with it), or behind the
// daemon (go/daemon), which serves it over minirex's unix-socket protocol.
//
// Locking: Manager.mu, then Session.mu, never the other way round. Nothing waits on a
// socket while holding either: every client has its own bounded queue (wire.Queue).
package session

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/drutaTushar/minirex/go/pty"
	"github.com/drutaTushar/minirex/go/vt"
	"github.com/drutaTushar/minirex/go/wire"
)

// Mode is how a client is attached.
type Mode string

const (
	ReadWrite Mode = "rw"    // a terminal: sees the snapshot, types, and its size can drive the PTY
	Debug     Mode = "debug" // read-only: sees output, a copy of all input, and notices
)

// Session is one program on a PTY.
type Session struct {
	m       *Manager
	Name    string
	Argv    []string
	Cwd     string
	Env     []string
	created float64

	mu       sync.Mutex
	meta     map[string]any
	rows     int
	cols     int
	clients  []*Client
	driver   *Client
	history  []byte
	altMark  int // where the alternate screen began in history, or -1
	modes    *vt.ModeTracker
	ports    []wire.Port
	status   *int
	pid      int
	master   *os.File // nil once the PTY is closed
	cmd      *exec.Cmd
	cast     *cast
	castPath string
	ended    bool          // finish has told the clients
	exited   chan struct{} // closed when the process has been reaped
	finished chan struct{} // closed when the session is gone
	input    chan []byte
}

func (s *Session) start(spec Spec) error {
	m, cmd, err := pty.Start(pty.Spec{Argv: s.Argv, Dir: s.Cwd, Env: s.Env, Rows: s.rows, Cols: s.cols})
	if err != nil {
		return err
	}
	s.master, s.cmd, s.pid = m, cmd, cmd.Process.Pid
	go func() {
		cmd.Wait()
		code := pty.ExitCode(cmd.ProcessState)
		s.mu.Lock()
		s.status = &code
		s.mu.Unlock()
		close(s.exited)
	}()
	go s.readLoop(m)
	go s.writeLoop(m)
	return nil
}

func (s *Session) readLoop(m *os.File) {
	buf := make([]byte, 65536)
	for {
		n, err := m.Read(buf)
		if n > 0 {
			s.output(append([]byte(nil), buf[:n]...))
		}
		if err != nil { // EIO: the slave side was closed (the app exited)
			break
		}
	}
	s.mu.Lock()
	s.master = nil
	s.mu.Unlock()
	m.Close()
	select {
	case <-s.exited:
	case <-time.After(10 * time.Second): // something still holds the process; give up waiting
	}
	s.finish()
}

func (s *Session) writeLoop(m *os.File) {
	for {
		select {
		case data := <-s.input:
			for len(data) > 0 {
				n, err := m.Write(data)
				if err != nil {
					data = nil
					break
				}
				data = data[n:]
			}
		case <-s.finished:
			return
		}
	}
}

func (s *Session) output(data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	start := len(s.history)
	alt := s.modes.Feed(data)
	s.history = append(s.history, data...)
	if alt > 0 {
		s.altMark = start
	} else if alt < 0 {
		s.altMark = -1
	}
	if max := s.m.opts.HistoryMax; len(s.history) > max {
		cut := len(s.history) - max/2
		if nl := indexByteFrom(s.history, '\n', cut); nl >= 0 {
			cut = nl + 1
		}
		s.history = append([]byte(nil), s.history[cut:]...)
		if s.altMark < cut {
			s.altMark = -1
		} else {
			s.altMark -= cut
		}
	}
	s.cast.record("o", data)
	for _, c := range s.clients {
		c.q.Push(wire.OUT, data) // tee the raw bytes, unparsed, to every client
	}
}

func indexByteFrom(b []byte, c byte, from int) int {
	for i := from; i < len(b); i++ {
		if b[i] == c {
			return i
		}
	}
	return -1
}

func (s *Session) finish() {
	s.mu.Lock()
	status := s.status
	exit := wire.JSON(wire.Obj{{K: "status", V: status}})
	for _, c := range s.clients {
		c.q.Push(wire.EXIT, exit)
		c.q.Finish()
	}
	s.cast.close()
	s.cast = nil
	s.ended = true
	s.mu.Unlock()
	close(s.finished)
	s.m.remove(s)
	s.m.notify(wire.Obj{{K: "event", V: "exit"}, {K: "session", V: s.Name}, {K: "status", V: status}})
	if status != nil {
		s.m.logf("session %s exited (%d)", s.Name, *status)
	} else {
		s.m.logf("session %s exited (None)", s.Name)
	}
}

// Done is closed when the session has ended and every client has been told.
func (s *Session) Done() <-chan struct{} { return s.finished }

// ExitStatus is the program's exit code (-N for signal N), once it has exited.
func (s *Session) ExitStatus() *int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status
}

// Pid is the program's process id: the leader of its session and process group.
func (s *Session) Pid() int { return s.pid }

// Kill sends SIGHUP to the session's process group, as a terminal hanging up would.
func (s *Session) Kill() error {
	pgid, err := syscall.Getpgid(s.pid)
	if err != nil {
		return err
	}
	return syscall.Kill(-pgid, syscall.SIGHUP)
}

// Meta is the opaque JSON a client attached to the session when it started it.
func (s *Session) Meta() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.meta
}

// Info describes the session.
func (s *Session) Info() wire.Info {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.infoLocked()
}

func (s *Session) infoLocked() wire.Info {
	rw, dbg := 0, 0
	for _, c := range s.clients {
		if c.Mode == ReadWrite {
			rw++
		} else {
			dbg++
		}
	}
	var castPath *string
	if s.castPath != "" {
		p := s.castPath
		castPath = &p
	}
	ports := s.ports
	if ports == nil {
		ports = []wire.Port{}
	}
	meta := s.meta
	if meta == nil {
		meta = map[string]any{}
	}
	return wire.Info{Name: s.Name, Pid: s.pid, Cmd: s.Argv, Rows: s.rows, Cols: s.cols, Clients: rw, Watchers: dbg,
		Title: s.modes.Title, AltScreen: s.modes.InAlt(), Created: s.created, Cast: castPath, Cwd: s.Cwd,
		Meta: meta, Ports: ports}
}

// resizeLocked sets the PTY size; the kernel sends SIGWINCH if it changed.
func (s *Session) resizeLocked(rows, cols int) {
	if s.master == nil || (rows == s.rows && cols == s.cols) {
		return
	}
	s.rows, s.cols = rows, cols
	pty.SetSize(s.master, rows, cols)
	s.cast.event("r", fmt.Sprintf("%dx%d", cols, rows))
	s.notifyDebugLocked(wire.Obj{{K: "event", V: "resize"}, {K: "rows", V: rows}, {K: "cols", V: cols}})
}

// nudgeRedrawLocked asks the app to repaint: SIGWINCH to the PTY's foreground process group.
func (s *Session) nudgeRedrawLocked() {
	if s.master == nil {
		return
	}
	if pg, err := pty.ForegroundPgrp(s.master); err == nil && pg > 0 {
		if syscall.Kill(-pg, syscall.SIGWINCH) == nil {
			return
		}
	}
	syscall.Kill(s.pid, syscall.SIGWINCH)
}

func (s *Session) notifyDebugLocked(obj wire.Obj) {
	b := wire.JSON(obj)
	for _, c := range s.clients {
		if c.Mode == Debug {
			c.q.Push(wire.INFO, b)
		}
	}
}

// snapshotLocked is what brings a fresh terminal close to the app's current screen.
func (s *Session) snapshotLocked() []byte {
	out := []byte("\x1b[0m\x1b[H\x1b[2J")
	out = append(out, s.modes.Preamble()...)
	if s.modes.InAlt() && s.altMark >= 0 {
		out = append(out, s.history[s.altMark:]...)
	} else {
		out = append(out, s.history...)
	}
	return out
}

// History is the raw output the session keeps (up to Options.HistoryMax bytes).
func (s *Session) History() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]byte(nil), s.history...)
}

// cast records a session as an asciinema v2 file.
type cast struct {
	f       *os.File
	path    string
	created float64
	pend    map[string][]byte // incomplete UTF-8 per direction
}

func newCast(dir, name string, created float64, rows, cols int, env []string, argv []string) (*cast, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, fmt.Sprintf("%s-%d.cast", name, int64(created)))
	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	term := ""
	for _, kv := range env {
		if strings.HasPrefix(kv, "TERM=") {
			term = kv[5:]
		}
	}
	hdr := wire.Obj{{K: "version", V: 2}, {K: "width", V: cols}, {K: "height", V: rows},
		{K: "timestamp", V: int64(created)}, {K: "env", V: wire.Obj{{K: "TERM", V: term}}},
		{K: "command", V: strings.Join(argv, " ")}}
	f.Write(append(wire.JSON(hdr), '\n'))
	return &cast{f: f, path: path, created: created, pend: map[string][]byte{}}, nil
}

func (c *cast) record(kind string, data []byte) {
	if c == nil {
		return
	}
	b := append(c.pend[kind], data...)
	cut := len(b)
	for i := len(b) - 1; i >= 0 && i >= len(b)-3; i-- {
		if utf8.RuneStart(b[i]) {
			if !utf8.FullRune(b[i:]) {
				cut = i
			}
			break
		}
	}
	c.pend[kind] = append([]byte(nil), b[cut:]...)
	c.event(kind, strings.ToValidUTF8(string(b[:cut]), "\uFFFD"))
}

func (c *cast) event(kind, text string) {
	if c == nil || text == "" {
		return
	}
	t := float64(time.Now().UnixNano())/1e9 - c.created
	t = float64(int64(t*1e6+0.5)) / 1e6
	line := wire.JSON([]any{json.Number(strconv.FormatFloat(t, 'f', -1, 64)), kind, text})
	c.f.Write(append(line, '\n'))
}

func (c *cast) close() {
	if c != nil {
		c.f.Close()
	}
}
