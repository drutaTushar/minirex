package client

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"sync"
	"syscall"

	"github.com/drutaTushar/minirex/go/pty"
	"github.com/drutaTushar/minirex/go/vt"
	"github.com/drutaTushar/minirex/go/wire"
)

// DetachKeys end an attach: Ctrl-], plain and as the kitty keyboard protocol sends it.
var DetachKeys = [][]byte{{0x1d}, []byte("\x1b[93;5u")}

// Dialer opens a new connection to the daemon.
type Dialer func() (*Conn, error)

// AttachTerminal attaches this process's terminal (stdin and stdout) to the named session
// until the user detaches, the session exits or the connection drops, and returns which
// of those happened. With newReq set, it first sends that `new` request (adding the
// terminal's size). The terminal is in raw mode meanwhile, and is reset afterwards to undo
// whatever modes the session's program turned on.
func AttachTerminal(dial Dialer, name string, newReq map[string]any) (string, error) {
	in, out := os.Stdin, os.Stdout
	if !pty.IsTerminal(in) || !pty.IsTerminal(out) {
		return "", errors.New("minirex: attach needs a terminal")
	}
	rows, cols := pty.GetSize(out)
	if newReq != nil {
		newReq["rows"], newReq["cols"] = rows, cols
		c, err := dial()
		if err != nil {
			return "", err
		}
		var resp Response
		_, err = c.Request(newReq, &resp)
		c.Close()
		if err != nil {
			return "", err
		}
		if !resp.OK {
			return "", errors.New("minirex: " + orDefault(resp.Error, "error"))
		}
	}
	c, err := dial()
	if err != nil {
		return "", err
	}
	defer c.Close()
	var resp Response
	if _, err := c.Request(map[string]any{"op": "attach", "name": name, "rows": rows, "cols": cols}, &resp); err != nil {
		return "", err
	}
	if !resp.OK {
		return "", errors.New("minirex: " + orDefault(resp.Error, "error"))
	}

	restore, err := pty.MakeRaw(in) // no echo, no line editing, no ^C->SIGINT: every byte goes to the app
	if err != nil {
		return "", err
	}
	var mu sync.Mutex // guards seen and writes to out
	seen := vt.NewModeTracker()
	stopped := false
	done := make(chan string, 4)

	go func() {
		buf := make([]byte, 65536)
		for {
			n, err := in.Read(buf)
			if n == 0 || err != nil {
				done <- "detached"
				return
			}
			data := buf[:n]
			for _, key := range DetachKeys {
				if i := bytes.Index(data, key); i >= 0 {
					if i > 0 {
						c.Write(wire.IN, append([]byte(nil), data[:i]...))
					}
					c.Write(wire.DETACH, nil)
					done <- "detached"
					return
				}
			}
			c.Write(wire.IN, append([]byte(nil), data...))
		}
	}()

	winch := make(chan os.Signal, 1)
	signal.Notify(winch, syscall.SIGWINCH)
	defer signal.Stop(winch)
	go func() {
		for range winch {
			r, cl := pty.GetSize(out)
			c.WriteJSON(wire.RESIZE, wire.Obj{{K: "rows", V: r}, {K: "cols", V: cl}})
		}
	}()

	go func() {
		for {
			t, data, err := c.Read()
			if err != nil {
				done <- "connection lost"
				return
			}
			switch t {
			case wire.OUT:
				mu.Lock()
				if !stopped {
					seen.Feed(data)
					out.Write(data)
				}
				mu.Unlock()
			case wire.EXIT:
				var st struct{ Status *int }
				json.Unmarshal(data, &st)
				status := "None"
				if st.Status != nil {
					status = fmt.Sprint(*st.Status)
				}
				done <- "session exited (status " + status + ")"
				return
			}
		}
	}()

	reason := <-done
	mu.Lock()
	stopped = true
	restore()
	out.Write(seen.ResetSequence())
	mu.Unlock()
	return reason, nil
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}
