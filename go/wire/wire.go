// Package wire is minirex's protocol between the daemon and its clients, byte for byte the
// one the Python minirex speaks, so either side can be Python or Go.
//
//	[type: 1 byte][length: 4 bytes, big-endian][payload]
//
// The first frame of every connection is a JSON request (REQ) with an "op".
package wire

import (
	"encoding/binary"
	"errors"
	"io"
)

// Version is reported by the daemon's ping and `minirex --version`. It follows the Python
// minirex's VERSION (minirex/core.py): the two speak the same protocol, so either client
// works with either daemon. Impl, in the ping reply, tells them apart.
const Version = "0.4.0"

// Impl is this implementation's name in the daemon's ping reply.
const Impl = "go"

const (
	REQ    byte = 1 // c->s  JSON request, always the first frame
	RESP   byte = 2 // s->c  JSON response
	IN     byte = 3 // c->s  raw input bytes (keystrokes, paste, terminal replies)
	OUT    byte = 4 // s->c  raw output bytes from the application PTY
	RESIZE byte = 5 // c->s  JSON {"rows":..,"cols":..}
	EXIT   byte = 6 // s->c  JSON {"status":..}
	TAPIN  byte = 7 // s->c  (debug clients only) input bytes written to the PTY by anyone
	DETACH byte = 8 // c->s  empty
	INFO   byte = 9 // s->c  JSON notices for debug clients (resize, attach, detach) and watch clients (new, exit, ports)
)

const (
	HeaderSize = 5
	MaxFrame   = 16 * 1024 * 1024
)

var ErrTooLarge = errors.New("frame too large")

// Pack encodes one frame.
func Pack(t byte, data []byte) []byte {
	b := make([]byte, HeaderSize+len(data))
	b[0] = t
	binary.BigEndian.PutUint32(b[1:5], uint32(len(data)))
	copy(b[HeaderSize:], data)
	return b
}

// PackJSON encodes a frame whose payload is v as JSON, in Python's json.dumps style.
func PackJSON(t byte, v any) []byte {
	return Pack(t, JSON(v))
}

// Read reads one frame.
func Read(r io.Reader) (byte, []byte, error) {
	var hdr [HeaderSize]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(hdr[1:])
	if n > MaxFrame {
		return 0, nil, ErrTooLarge
	}
	data := make([]byte, n)
	if _, err := io.ReadFull(r, data); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return 0, nil, err
	}
	return hdr[0], data, nil
}

// Port is one listening TCP port in a session's process tree.
type Port struct {
	Port int    `json:"port"`
	Host string `json:"host"`
	Pid  int    `json:"pid"`
	Cmd  string `json:"cmd"`
}

// Info describes a session, as `ls`, `watch` and the `new` and `attach` responses carry it.
// The field order is the Python daemon's.
type Info struct {
	Name      string         `json:"name"`
	Pid       int            `json:"pid"`
	Cmd       []string       `json:"cmd"`
	Rows      int            `json:"rows"`
	Cols      int            `json:"cols"`
	Clients   int            `json:"clients"`
	Watchers  int            `json:"watchers"`
	Title     string         `json:"title"`
	AltScreen bool           `json:"alt_screen"`
	Created   float64        `json:"created"`
	Cast      *string        `json:"cast"`
	Cwd       string         `json:"cwd"`
	Meta      map[string]any `json:"meta"`
	Ports     []Port         `json:"ports"`
}
