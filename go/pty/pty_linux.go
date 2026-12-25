// Package pty starts programs on a pseudo-terminal, and puts a real terminal into raw mode,
// with nothing but the standard library (Linux).
//
// It does what Python's pty.fork() does for minirex. Go can't run code between fork and
// exec, so everything the child needs is set up through exec.Cmd: a new session with the
// PTY slave as its controlling terminal, the window size (set on the master first), the
// working directory and the environment.
package pty

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

func ioctl(f *os.File, req, arg uintptr) error {
	rc, err := f.SyscallConn() // never f.Fd(): it would switch the fd to blocking mode
	if err != nil {
		return err
	}
	var e syscall.Errno
	if err := rc.Control(func(fd uintptr) { _, _, e = syscall.Syscall(syscall.SYS_IOCTL, fd, req, arg) }); err != nil {
		return err
	}
	if e != 0 {
		return e
	}
	return nil
}

// Open opens a new PTY pair: the master, non-blocking and in Go's poller, and the slave's
// device name.
func Open() (*os.File, string, error) {
	fd, err := syscall.Open("/dev/ptmx", syscall.O_RDWR|syscall.O_NOCTTY|syscall.O_CLOEXEC|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, "", err
	}
	m := os.NewFile(uintptr(fd), "/dev/ptmx")
	var unlock int32
	if err := ioctl(m, syscall.TIOCSPTLCK, uintptr(unsafe.Pointer(&unlock))); err != nil {
		m.Close()
		return nil, "", err
	}
	var n uint32
	if err := ioctl(m, syscall.TIOCGPTN, uintptr(unsafe.Pointer(&n))); err != nil {
		m.Close()
		return nil, "", err
	}
	return m, fmt.Sprintf("/dev/pts/%d", n), nil
}

// SetSize sets a terminal's size. On a PTY master this resizes the slave, and the kernel
// sends SIGWINCH to its foreground process group if the size changed.
func SetSize(f *os.File, rows, cols int) error {
	ws := [4]uint16{uint16(rows), uint16(cols), 0, 0}
	return ioctl(f, syscall.TIOCSWINSZ, uintptr(unsafe.Pointer(&ws)))
}

// GetSize returns a terminal's rows and columns, or 24x80 if it has none.
func GetSize(f *os.File) (rows, cols int) {
	var ws [4]uint16
	if err := ioctl(f, syscall.TIOCGWINSZ, uintptr(unsafe.Pointer(&ws))); err == nil && ws[0] > 0 && ws[1] > 0 {
		return int(ws[0]), int(ws[1])
	}
	return 24, 80
}

// ForegroundPgrp returns the terminal's foreground process group (tcgetpgrp).
func ForegroundPgrp(f *os.File) (int, error) {
	var pg int32
	err := ioctl(f, syscall.TIOCGPGRP, uintptr(unsafe.Pointer(&pg)))
	return int(pg), err
}

// Spec says what to run on a new PTY.
type Spec struct {
	Argv       []string
	Dir        string   // working directory; ignored if it doesn't exist, as minirex always did
	Env        []string // the whole environment, KEY=VALUE
	Rows, Cols int
}

// Start runs spec.Argv on a new PTY and returns the master and the started command.
// argv[0] is looked up on the PATH of spec.Env, like execvpe.
func Start(spec Spec) (*os.File, *exec.Cmd, error) {
	if len(spec.Argv) == 0 {
		return nil, nil, errors.New("no command")
	}
	path, err := lookPath(spec.Argv[0], spec.Env)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot run %s: %w", spec.Argv[0], err)
	}
	m, name, err := Open()
	if err != nil {
		return nil, nil, err
	}
	if spec.Rows > 0 && spec.Cols > 0 {
		SetSize(m, spec.Rows, spec.Cols)
	}
	s, err := os.OpenFile(name, os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		m.Close()
		return nil, nil, err
	}
	defer s.Close() // after Start only the child holds the slave, so its exit shows as EIO
	cmd := &exec.Cmd{Path: path, Args: spec.Argv, Env: spec.Env}
	if st, err := os.Stat(spec.Dir); err == nil && st.IsDir() {
		cmd.Dir = spec.Dir
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = s, s, s
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := cmd.Start(); err != nil {
		m.Close()
		return nil, nil, fmt.Errorf("cannot run %s: %w", spec.Argv[0], err)
	}
	return m, cmd, nil
}

func lookPath(file string, env []string) (string, error) {
	if strings.Contains(file, "/") {
		if err := executable(file); err != nil {
			return "", err
		}
		return file, nil
	}
	pathEnv, found := "", false
	for _, kv := range env {
		if strings.HasPrefix(kv, "PATH=") {
			pathEnv, found = kv[5:], true
		}
	}
	if !found {
		pathEnv = "/bin:/usr/bin" // os.defpath
	}
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			dir = "."
		}
		p := filepath.Join(dir, file)
		if executable(p) == nil {
			return p, nil
		}
	}
	return "", errors.New("no such file or directory")
}

func executable(p string) error {
	st, err := os.Stat(p)
	if err != nil {
		return err
	}
	if st.IsDir() || st.Mode()&0o111 == 0 {
		return errors.New("permission denied")
	}
	return nil
}

// ExitCode turns a finished command's status into Python's waitstatus_to_exitcode form:
// the exit code, or -N when signal N killed it.
func ExitCode(ps *os.ProcessState) int {
	if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return -int(ws.Signal())
	}
	return ps.ExitCode()
}

// UnignoreSignals makes programs started from here begin with default signal handling.
// Signals that were ignored when this process started (under nohup, or as a background
// job) stay ignored across exec, and a session that ignores SIGHUP can't be ended by
// `minirex kill`. Only signals ignored right now are touched: Go then handles them (and
// discards them, as before), and resets them to the default in every child it starts.
func UnignoreSignals() {
	sink := make(chan os.Signal, 8)
	any := false
	for _, sig := range []os.Signal{syscall.SIGHUP, syscall.SIGINT, syscall.SIGQUIT, syscall.SIGPIPE, syscall.SIGXFSZ,
		syscall.SIGTERM, syscall.SIGUSR1, syscall.SIGUSR2, syscall.SIGTSTP, syscall.SIGTTIN, syscall.SIGTTOU} {
		if signal.Ignored(sig) {
			signal.Notify(sink, sig)
			any = true
		}
	}
	if any {
		go func() {
			for range sink {
			}
		}()
	}
}
