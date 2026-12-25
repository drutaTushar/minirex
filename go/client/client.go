// Package client talks to a minirex daemon, local (the unix socket) or remote (over
// `ssh -T host minirex bridge`), and attaches a real terminal to a session.
package client

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"

	"github.com/drutaTushar/minirex/go/daemon"
	"github.com/drutaTushar/minirex/go/home"
	"github.com/drutaTushar/minirex/go/wire"
)

// Conn is one connection to a daemon. Its frames can be written from several goroutines.
type Conn struct {
	r    *bufio.Reader
	w    io.Writer
	c    io.Closer
	proc *exec.Cmd
	mu   sync.Mutex
}

// Dial connects to the local daemon, starting it first if it isn't running.
func Dial() (*Conn, error) {
	if err := daemon.Ensure(); err != nil {
		return nil, err
	}
	return DialSocket(home.Socket())
}

// DialSocket connects to the daemon listening on sock.
func DialSocket(sock string) (*Conn, error) {
	c, err := net.Dial("unix", sock)
	if err != nil {
		return nil, err
	}
	return &Conn{r: bufio.NewReaderSize(c, 64*1024), w: c, c: c}, nil
}

// DialSSH connects to the daemon on host through `ssh -T host <remoteCmd> bridge`.
func DialSSH(host, remoteCmd string) (*Conn, error) {
	args := append([]string{"-T", "-o", "ServerAliveInterval=15", host}, strings.Fields(remoteCmd)...)
	cmd := exec.Command("ssh", append(args, "bridge")...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &Conn{r: bufio.NewReaderSize(stdout, 64*1024), w: stdin, c: stdin, proc: cmd}, nil
}

// Write sends one frame.
func (c *Conn) Write(t byte, data []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err := c.w.Write(wire.Pack(t, data))
	return err
}

// WriteJSON sends one frame with a JSON payload.
func (c *Conn) WriteJSON(t byte, v any) error { return c.Write(t, wire.JSON(v)) }

// Read reads one frame.
func (c *Conn) Read() (byte, []byte, error) { return wire.Read(c.r) }

// Request sends the connection's request and decodes its response into resp (a pointer;
// nil to skip). It returns the raw response too.
func (c *Conn) Request(req any, resp any) ([]byte, error) {
	if err := c.WriteJSON(wire.REQ, req); err != nil {
		return nil, err
	}
	t, data, err := c.Read()
	if err != nil {
		return nil, err
	}
	if t != wire.RESP {
		return nil, errors.New("protocol error")
	}
	if resp != nil {
		if err := json.Unmarshal(data, resp); err != nil {
			return data, err
		}
	}
	return data, nil
}

// Close closes the connection (and ends ssh, for a remote one).
func (c *Conn) Close() error {
	err := c.c.Close()
	if c.proc != nil {
		if c.proc.ProcessState == nil {
			c.proc.Process.Signal(syscall.SIGTERM)
		}
		go c.proc.Wait()
	}
	return err
}

// Call makes one request on a fresh local connection.
func Call(req any, resp any) error {
	c, err := Dial()
	if err != nil {
		return err
	}
	defer c.Close()
	_, err = c.Request(req, resp)
	return err
}

// Response is the common shape of daemon responses.
type Response struct {
	OK       bool        `json:"ok"`
	Error    string      `json:"error"`
	Version  string      `json:"version"`
	Pid      int         `json:"pid"`
	Session  *wire.Info  `json:"session"`
	Sessions []wire.Info `json:"sessions"`
}

// Bridge splices in and out (an ssh channel with no PTY) to the local daemon's socket.
func Bridge(in io.Reader, out io.Writer) error {
	if err := daemon.Ensure(); err != nil {
		return err
	}
	c, err := net.Dial("unix", home.Socket())
	if err != nil {
		return err
	}
	defer c.Close()
	go func() {
		io.Copy(c, in)
		if uc, ok := c.(*net.UnixConn); ok {
			uc.CloseWrite()
		}
	}()
	_, err = io.Copy(out, c)
	return err
}
