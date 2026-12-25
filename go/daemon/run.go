package daemon

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/drutaTushar/minirex/go/home"
	"github.com/drutaTushar/minirex/go/pty"
	"github.com/drutaTushar/minirex/go/session"
	"github.com/drutaTushar/minirex/go/wire"
)

// Log writes a timestamped line to stderr, which is the daemon's log file.
func Log(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "%s %s\n", time.Now().Format("15:04:05"), fmt.Sprintf(format, args...))
}

// Run is the daemon process's main loop: it serves ~/.minirex/daemon.sock until SIGTERM or
// SIGINT, then hangs up every session. Call it only as a process's main work: it takes
// over SIGTERM and SIGINT.
func Run() error {
	pty.UnignoreSignals() // sessions start with default signal handling, whatever started us
	dir, sock := home.Dir(), home.Socket()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	os.Chmod(dir, 0o700)
	if _, err := os.Lstat(sock); err == nil {
		if Alive(sock) {
			fmt.Fprintln(os.Stderr, "minirex: daemon already running")
			return nil
		}
		os.Remove(sock)
	}
	m := session.NewManager(session.Options{CastDir: home.Casts(), Logf: Log})
	old := syscall.Umask(0o077)
	ln, err := net.Listen("unix", sock)
	syscall.Umask(old)
	if err != nil {
		return err
	}
	stop := make(chan struct{})
	go m.PollPorts(stop)
	Log("minirex daemon %s listening on %s (pid %d)", wire.Version, sock, os.Getpid())
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	sv := &Server{M: m, Logf: Log}
	go sv.Serve(ln)
	<-sig
	close(stop)
	ln.Close()
	m.HangupAll()
	os.Remove(sock)
	return nil
}

// Command is how Ensure starts a daemon: this same executable with `daemon --foreground`.
// A program that embeds go/daemon without go/cli replaces it, or routes those arguments
// to Run.
var Command = func() []string {
	exe, err := os.Executable()
	if err != nil {
		exe = os.Args[0]
	}
	return []string{exe, "daemon", "--foreground"}
}

// Ensure starts the daemon unless one answers already, and waits up to 5 s for it.
func Ensure() error {
	sock := home.Socket()
	if Alive(sock) {
		return nil
	}
	if err := os.MkdirAll(home.Dir(), 0o700); err != nil {
		return err
	}
	logf, err := os.OpenFile(home.Log(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer logf.Close()
	argv := Command()
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("minirex: cannot start the daemon: %v", err)
	}
	go cmd.Wait() // reap it if it exits while we run
	for i := 0; i < 100; i++ {
		if Alive(sock) {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("minirex: daemon did not start; see %s", home.Log())
}

// VersionTuple parses "0.4.0" or "0.4.0-go" into its numbers, for comparisons.
func VersionTuple(v string) []int {
	v, _, _ = strings.Cut(v, "-")
	var out []int
	for i, p := range strings.Split(v, ".") {
		if i == 3 {
			break
		}
		if n, err := strconv.Atoi(p); err == nil {
			out = append(out, n)
		}
	}
	return out
}

// Older reports whether version a is older than b.
func Older(a, b string) bool {
	x, y := VersionTuple(a), VersionTuple(b)
	for i := 0; i < len(x) && i < len(y); i++ {
		if x[i] != y[i] {
			return x[i] < y[i]
		}
	}
	return len(x) < len(y)
}
