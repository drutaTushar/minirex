package session

import (
	"errors"
	"fmt"
	"io"

	"github.com/drutaTushar/minirex/go/wire"
)

// Client is one attachment to a session. Its messages (OUT, and for debug clients TAPIN
// and INFO; EXIT at the end) wait in its own queue, which a writer drains with Next.
type Client struct {
	ID   string
	Mode Mode
	s    *Session
	q    *wire.Queue
	rows int
	cols int
}

// Attach adds a client. A read-write client's queue starts with the snapshot of the
// screen; a debug client's with the raw history if history is set. info is the session
// as it was just before the client joined, which is what the attach response carries.
// onDrop runs if the client falls further behind than Options.ClientBufferMax.
func (s *Session) Attach(mode Mode, rows, cols int, history bool, onDrop func()) (c *Client, info wire.Info) {
	m := s.m
	m.mu.Lock()
	m.nextID++
	id := fmt.Sprintf("c%d", m.nextID)
	m.mu.Unlock()

	s.mu.Lock()
	defer s.mu.Unlock()
	if rows <= 0 || cols <= 0 {
		rows, cols = s.rows, s.cols
	}
	c = &Client{ID: id, Mode: mode, s: s, q: wire.NewQueue(m.opts.ClientBufferMax, onDrop), rows: rows, cols: cols}
	info = s.infoLocked()
	if mode == ReadWrite {
		c.q.Push(wire.OUT, s.snapshotLocked())
		s.clients = append(s.clients, c)
		s.driver = c
		if rows != s.rows || cols != s.cols {
			s.resizeLocked(rows, cols) // the kernel sends SIGWINCH -> the app repaints
		} else {
			s.nudgeRedrawLocked()
		}
	} else {
		if history {
			c.q.Push(wire.OUT, append([]byte(nil), s.history...))
		}
		s.clients = append(s.clients, c)
	}
	s.notifyDebugLocked(wire.Obj{{K: "event", V: "attach"}, {K: "client", V: id}, {K: "mode", V: string(mode)},
		{K: "rows", V: rows}, {K: "cols", V: cols}})
	if s.ended { // finished already: tell the client at once
		c.q.Push(wire.EXIT, wire.JSON(wire.Obj{{K: "status", V: s.status}}))
		c.q.Finish()
	}
	return c, info
}

// Next waits for the client's next message; false once there are no more.
func (c *Client) Next() (wire.Msg, bool) { return c.q.Pop() }

// Input writes to the program, as typed by this client. The last read-write client to
// type becomes the driver, and its size wins.
func (c *Client) Input(data []byte) {
	if c.Mode != ReadWrite || len(data) == 0 {
		return
	}
	s := c.s
	s.mu.Lock()
	if s.master == nil {
		s.mu.Unlock()
		return
	}
	if c != s.driver {
		s.driver = c
		s.resizeLocked(c.rows, c.cols)
	}
	s.cast.record("i", data)
	for _, x := range s.clients {
		if x.Mode == Debug {
			x.q.Push(wire.TAPIN, data)
		}
	}
	s.mu.Unlock()
	select {
	case s.input <- data:
	case <-s.finished:
	}
}

// Resize records the client's terminal size; the driver's size is the PTY's.
func (c *Client) Resize(rows, cols int) {
	s := c.s
	s.mu.Lock()
	defer s.mu.Unlock()
	c.rows, c.cols = rows, cols
	if c == s.driver {
		s.resizeLocked(rows, cols)
	}
}

// Detach removes the client. If it was the driver, the next read-write client drives.
func (c *Client) Detach() {
	s := c.s
	s.mu.Lock()
	found := false
	for i, x := range s.clients {
		if x == c {
			s.clients = append(s.clients[:i:i], s.clients[i+1:]...)
			found = true
			break
		}
	}
	if found {
		if s.driver == c {
			s.driver = nil
			for _, x := range s.clients {
				if x.Mode == ReadWrite {
					s.driver = x
					break
				}
			}
			if s.driver != nil {
				s.resizeLocked(s.driver.rows, s.driver.cols)
			}
		}
		s.notifyDebugLocked(wire.Obj{{K: "event", V: "detach"}, {K: "client", V: c.ID}})
	}
	s.mu.Unlock()
	c.q.Close()
}

// Session returns the session the client is attached to.
func (c *Client) Session() *Session { return c.s }

// Attachment is a read-write client as an io.ReadWriteCloser, for programs that use
// sessions in-process: Read returns the snapshot and then the live output, and io.EOF
// once the program has exited; Write types into it.
type Attachment struct {
	c      *Client
	buf    []byte
	status *int
	done   bool
}

// ErrDropped is returned by Attachment.Read after the reader fell too far behind.
var ErrDropped = errors.New("session: client dropped for falling behind")

// Open attaches a read-write client of the given size and returns it as a stream.
func (s *Session) Open(rows, cols int) *Attachment {
	c, _ := s.Attach(ReadWrite, rows, cols, false, nil)
	return &Attachment{c: c}
}

func (a *Attachment) Read(p []byte) (int, error) {
	for len(a.buf) == 0 {
		if a.done {
			return 0, io.EOF
		}
		m, ok := a.c.Next()
		if !ok {
			a.done = true
			if a.c.q.Dropped() {
				return 0, ErrDropped
			}
			return 0, io.EOF
		}
		switch m.T {
		case wire.OUT:
			a.buf = m.Data
		case wire.EXIT:
			a.status = a.c.s.ExitStatus()
			a.done = true
		}
	}
	n := copy(p, a.buf)
	a.buf = a.buf[n:]
	return n, nil
}

func (a *Attachment) Write(p []byte) (int, error) {
	a.c.Input(append([]byte(nil), p...))
	return len(p), nil
}

// Resize sets this client's terminal size.
func (a *Attachment) Resize(rows, cols int) { a.c.Resize(rows, cols) }

// Close detaches; the session keeps running.
func (a *Attachment) Close() error {
	a.c.Detach()
	return nil
}

// ExitStatus is the program's exit status once Read has returned io.EOF for its exit.
func (a *Attachment) ExitStatus() *int { return a.status }
