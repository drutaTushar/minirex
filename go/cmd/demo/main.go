// Command demo uses the minirex packages as a library, inside one process with no daemon.
// It starts a shell in a PTY, attaches this terminal to it (Ctrl-] detaches), and at the
// same time tees the session's output to a second, read-only reader that counts bytes.
//
//	go run ./go/cmd/demo            # a shell
//	go run ./go/cmd/demo -- htop    # any program
package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/drutaTushar/minirex/go/pty"
	"github.com/drutaTushar/minirex/go/session"
	"github.com/drutaTushar/minirex/go/vt"
	"github.com/drutaTushar/minirex/go/wire"
)

func main() {
	argv := []string{os.Getenv("SHELL")}
	if len(os.Args) > 2 && os.Args[1] == "--" {
		argv = os.Args[2:]
	}
	if argv[0] == "" {
		argv[0] = "/bin/sh"
	}
	if !pty.IsTerminal(os.Stdin) {
		fmt.Fprintln(os.Stderr, "demo: run it in a terminal")
		os.Exit(1)
	}
	pty.UnignoreSignals() // children start with default signal handling
	m := session.NewManager(session.Options{})
	rows, cols := pty.GetSize(os.Stdout)
	cwd, _ := os.Getwd()
	s, err := m.Start(session.Spec{Name: "demo", Argv: argv, Cwd: cwd, Env: os.Environ(), Rows: rows, Cols: cols})
	if err != nil {
		fmt.Fprintln(os.Stderr, "demo:", err)
		os.Exit(1)
	}

	// A second client: what copilot's browser or `minirex debug` would be.
	var seen int
	tap, _ := s.Attach(session.Debug, 0, 0, false, nil)
	go func() {
		for msg, ok := tap.Next(); ok; msg, ok = tap.Next() {
			if msg.T == wire.OUT {
				seen += len(msg.Data)
			}
		}
	}()

	// This terminal, through the io.ReadWriteCloser that sessions offer.
	a := s.Open(rows, cols)
	restore, err := pty.MakeRaw(os.Stdin)
	if err != nil {
		fmt.Fprintln(os.Stderr, "demo:", err)
		os.Exit(1)
	}
	modes := vt.NewModeTracker()
	winch := make(chan os.Signal, 1)
	signal.Notify(winch, syscall.SIGWINCH)
	go func() {
		for range winch {
			a.Resize(pty.GetSize(os.Stdout))
		}
	}()
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := os.Stdin.Read(buf)
			if err != nil {
				return
			}
			if i := bytes.IndexByte(buf[:n], 0x1d); i >= 0 { // Ctrl-]
				a.Write(buf[:i])
				a.Close()
				return
			}
			a.Write(buf[:n])
		}
	}()
	buf := make([]byte, 65536)
	for {
		n, err := a.Read(buf)
		if n > 0 {
			modes.Feed(buf[:n])
			os.Stdout.Write(buf[:n])
		}
		if err != nil {
			if err != io.EOF {
				break
			}
			break
		}
	}
	restore()
	os.Stdout.Write(modes.ResetSequence())
	status := "still running; ended it"
	if st := a.ExitStatus(); st != nil {
		status = fmt.Sprintf("exited with status %d", *st)
	} else {
		s.Kill()
		<-s.Done()
	}
	tap.Detach()
	fmt.Printf("[demo: %s %s; the second reader saw %d bytes]\n", argv[0], status, seen)
}
