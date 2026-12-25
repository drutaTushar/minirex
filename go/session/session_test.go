package session

import (
	"bytes"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/drutaTushar/minirex/go/wire"
)

func newManager(t *testing.T) *Manager {
	t.Helper()
	return NewManager(Options{CastDir: t.TempDir(), Logf: func(string, ...any) {}})
}

// readUntil reads from a until want shows up, or fails after the timeout.
func readUntil(t *testing.T, a io.Reader, want string, timeout time.Duration) string {
	t.Helper()
	var got bytes.Buffer
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 4096)
		for !strings.Contains(got.String(), want) {
			n, err := a.Read(buf)
			got.Write(buf[:n])
			if err != nil {
				return
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for %q; got %q", want, got.String())
	}
	if !strings.Contains(got.String(), want) {
		t.Fatalf("no %q in %q", want, got.String())
	}
	return got.String()
}

func TestSessionLifecycle(t *testing.T) {
	m := newManager(t)
	s, err := m.Start(Spec{Name: "t", Argv: []string{"sh", "-c", "stty size; read x; echo got-$x; exit 3"},
		Env: os.Environ(), Rows: 30, Cols: 100, Meta: map[string]any{"role": "test"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Start(Spec{Name: "t", Argv: []string{"true"}}); err == nil {
		t.Fatal("a second session with the same name started")
	}
	a := s.Open(30, 100)
	readUntil(t, a, "30 100", 5*time.Second)
	a.Write([]byte("hello\r"))
	readUntil(t, a, "got-hello", 5*time.Second)
	select {
	case <-s.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("session didn't end")
	}
	if st := s.ExitStatus(); st == nil || *st != 3 {
		t.Fatalf("exit status %v", st)
	}
	if m.Get("t") != nil {
		t.Fatal("ended session still listed")
	}
}

func TestSnapshotAndTap(t *testing.T) {
	m := newManager(t)
	s, err := m.Start(Spec{Name: "snap", Argv: []string{"sh", "-c", "echo before-attach; sleep 30"}, Env: os.Environ(),
		Rows: 24, Cols: 80})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Kill()
	deadline := time.Now().Add(5 * time.Second)
	for !bytes.Contains(s.History(), []byte("before-attach")) {
		if time.Now().After(deadline) {
			t.Fatalf("history %q", s.History())
		}
		time.Sleep(20 * time.Millisecond)
	}
	// A late reader gets the screen so far as its snapshot.
	a := s.Open(24, 80)
	defer a.Close()
	readUntil(t, a, "before-attach", 5*time.Second)
	// A debug client sees what the rw client types.
	tap, info := s.Attach(Debug, 0, 0, false, nil)
	defer tap.Detach()
	if info.Name != "snap" {
		t.Fatalf("info %+v", info)
	}
	a.Write([]byte("typed"))
	deadline = time.Now().Add(5 * time.Second)
	for {
		msg, ok := tap.Next()
		if !ok || time.Now().After(deadline) {
			t.Fatal("the tap saw no input")
		}
		if msg.T == wire.TAPIN && bytes.Contains(msg.Data, []byte("typed")) {
			break
		}
	}
}

func TestWatchEvents(t *testing.T) {
	m := newManager(t)
	w, infos := m.Watch(nil)
	defer w.Close()
	if len(infos) != 0 {
		t.Fatalf("infos %v", infos)
	}
	s, err := m.Start(Spec{Name: "w", Argv: []string{"true"}, Env: os.Environ(), Rows: 24, Cols: 80})
	if err != nil {
		t.Fatal(err)
	}
	var events []string
	deadline := time.After(10 * time.Second)
	for len(events) < 2 {
		got := make(chan wire.Msg, 1)
		go func() {
			if msg, ok := w.Next(); ok {
				got <- msg
			}
		}()
		select {
		case msg := <-got:
			events = append(events, string(msg.Data))
		case <-deadline:
			t.Fatalf("events so far: %v", events)
		}
	}
	<-s.Done()
	if !strings.Contains(events[0], `"event": "new"`) || !strings.Contains(events[1], `"event": "exit"`) {
		t.Fatalf("events %v", events)
	}
}
