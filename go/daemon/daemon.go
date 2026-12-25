// Package daemon serves a session.Manager over minirex's protocol (go/wire), and runs,
// finds, starts and stops the per-user daemon behind ~/.minirex/daemon.sock.
package daemon

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"

	"github.com/drutaTushar/minirex/go/home"
	"github.com/drutaTushar/minirex/go/session"
	"github.com/drutaTushar/minirex/go/vt"
	"github.com/drutaTushar/minirex/go/wire"
)

// Server answers protocol requests for one Manager.
type Server struct {
	M    *session.Manager
	Logf func(format string, args ...any)
}

// Serve accepts connections until the listener is closed.
func (sv *Server) Serve(ln net.Listener) error {
	for {
		conn, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		go sv.handle(conn)
	}
}

type reqMap map[string]any

func (r reqMap) str(k string) string {
	if s, ok := r[k].(string); ok {
		return s
	}
	return ""
}

func (r reqMap) int(k string, def int) int {
	switch v := r[k].(type) {
	case float64:
		return int(v)
	case string:
		var n int
		if _, err := fmt.Sscan(v, &n); err == nil {
			return n
		}
	}
	return def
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
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return true
}

func strList(v any) []string {
	list, _ := v.([]any)
	out := make([]string, 0, len(list))
	for _, x := range list {
		out = append(out, fmt.Sprint(x))
	}
	return out
}

func errResp(msg string) wire.Obj { return wire.Obj{{K: "ok", V: false}, {K: "error", V: msg}} }

func (sv *Server) handle(conn net.Conn) {
	defer conn.Close()
	r := bufio.NewReaderSize(conn, 64*1024)
	t, data, err := wire.Read(r)
	if err != nil || t != wire.REQ {
		return
	}
	var req reqMap
	if json.Unmarshal(data, &req) != nil || req == nil {
		return
	}
	send := func(v any) { conn.Write(wire.PackJSON(wire.RESP, v)) }
	op, _ := req["op"].(string)
	switch op {
	case "ping":
		send(wire.Obj{{K: "ok", V: true}, {K: "version", V: wire.Version}, {K: "pid", V: os.Getpid()}, {K: "impl", V: wire.Impl}})
	case "ls":
		sv.M.RefreshPorts()
		send(wire.Obj{{K: "ok", V: true}, {K: "sessions", V: sv.M.Infos()}})
	case "watch":
		w, infos := sv.M.Watch(func() { conn.Close() })
		defer w.Close()
		send(wire.Obj{{K: "ok", V: true}, {K: "sessions", V: infos}})
		go func() {
			for {
				m, ok := w.Next()
				if !ok {
					return
				}
				if _, err := conn.Write(wire.Pack(m.T, m.Data)); err != nil {
					conn.Close()
					return
				}
			}
		}()
		for { // nothing expected; returns when the client goes
			if _, _, err := wire.Read(r); err != nil {
				return
			}
		}
	case "kill":
		s := sv.M.Get(req.str("name"))
		if s == nil {
			send(errResp("no such session"))
			return
		}
		s.Kill()
		send(wire.Obj{{K: "ok", V: true}})
	case "new":
		sv.newSession(req, send)
	case "attach", "debug":
		s := sv.M.Get(req.str("name"))
		if s == nil {
			send(errResp("no such session"))
			return
		}
		mode := session.ReadWrite
		if op == "debug" {
			mode = session.Debug
		}
		sv.attached(conn, r, s, mode, req)
	default:
		name := "None"
		if v, ok := req["op"]; ok && v != nil {
			name = vt.Repr(fmt.Sprint(v))
		}
		send(errResp("unknown op " + name))
	}
}

func (sv *Server) newSession(req reqMap, send func(any)) {
	env := map[string]string{}
	var order []string
	for _, kv := range os.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		if _, ok := env[k]; !ok {
			order = append(order, k)
		}
		env[k] = v
	}
	del := func(k string) { delete(env, k) }
	set := func(k, v string) {
		if _, ok := env[k]; !ok {
			order = append(order, k)
		}
		env[k] = v
	}
	del("MINIREX_SESSION")
	for _, k := range strList(req["unset"]) { // e.g. markers of the shell that started the daemon
		del(k)
	}
	if e, ok := req["env"].(map[string]any); ok {
		for k, v := range e {
			set(k, fmt.Sprint(v))
		}
	}
	name := req.str("name")
	if name == "" {
		name = fmt.Sprintf("s%d", len(sv.M.Sessions())+1)
	}
	set("MINIREX_SESSION", name)
	var envList []string
	seen := map[string]bool{}
	for _, k := range order {
		if v, ok := env[k]; ok && !seen[k] {
			seen[k] = true
			envList = append(envList, k+"="+v)
		}
	}
	argv := strList(req["argv"])
	if len(argv) == 0 {
		sh := env["SHELL"]
		if sh == "" {
			sh = "/bin/sh"
		}
		argv = []string{sh}
	}
	cwd := req.str("cwd")
	if cwd == "" {
		cwd = home.Expand("~")
	}
	meta, _ := req["meta"].(map[string]any)
	if meta == nil {
		meta = map[string]any{}
	}
	s, err := sv.M.Start(session.Spec{Name: name, Argv: argv, Cwd: cwd, Env: envList,
		Rows: req.int("rows", 24), Cols: req.int("cols", 80), Record: truthy(req["record"]), Meta: meta})
	if err != nil {
		if errors.Is(err, session.ErrExists) {
			send(errResp("session " + name + " exists"))
		} else {
			send(errResp(err.Error()))
		}
		return
	}
	send(wire.Obj{{K: "ok", V: true}, {K: "session", V: s.Info()}})
}

func (sv *Server) attached(conn net.Conn, r io.Reader, s *session.Session, mode session.Mode, req reqMap) {
	info := s.Info()
	c, info := s.Attach(mode, req.int("rows", info.Rows), req.int("cols", info.Cols), truthy(req["history"]),
		func() { conn.Close() }) // slow client: drop it rather than stall the PTY
	defer c.Detach()
	conn.Write(wire.PackJSON(wire.RESP, wire.Obj{{K: "ok", V: true}, {K: "session", V: info}}))
	go func() { // after EXIT the connection stays open until the client closes it, as before
		for {
			m, ok := c.Next()
			if !ok {
				return
			}
			if _, err := conn.Write(wire.Pack(m.T, m.Data)); err != nil {
				conn.Close()
				return
			}
		}
	}()
	for {
		t, data, err := wire.Read(r)
		if err != nil {
			return
		}
		switch t {
		case wire.IN:
			if mode == session.ReadWrite {
				c.Input(data)
			}
		case wire.RESIZE:
			var sz reqMap
			if json.Unmarshal(data, &sz) == nil {
				rows, cols := sz.int("rows", 0), sz.int("cols", 0)
				if rows > 0 && cols > 0 {
					c.Resize(rows, cols)
				}
			}
		case wire.DETACH:
			return
		}
	}
}

// Alive reports whether a daemon answers on the socket.
func Alive(sock string) bool {
	c, err := net.Dial("unix", sock)
	if err != nil {
		return false
	}
	defer c.Close()
	c.Write(wire.PackJSON(wire.REQ, map[string]string{"op": "ping"}))
	var hdr [wire.HeaderSize]byte
	_, err = io.ReadFull(c, hdr[:])
	return err == nil
}

// Request sends one request over a fresh connection and returns the response.
func Request(sock string, req any) (map[string]any, error) {
	c, err := net.Dial("unix", sock)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	if _, err := c.Write(wire.PackJSON(wire.REQ, req)); err != nil {
		return nil, err
	}
	t, data, err := wire.Read(c)
	if err != nil {
		return nil, err
	}
	if t != wire.RESP {
		return nil, errors.New("protocol error")
	}
	var resp map[string]any
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, err
	}
	return resp, nil
}
