package pty

import (
	"os"
	"syscall"
	"unsafe"
)

// IsTerminal reports whether f is a terminal.
func IsTerminal(f *os.File) bool {
	var t syscall.Termios
	return ioctl(f, syscall.TCGETS, uintptr(unsafe.Pointer(&t))) == nil
}

// MakeRaw puts the terminal f into raw mode, as Python's tty.setraw does: no echo, no line
// editing, no ^C -> SIGINT, so every byte goes to the application. It returns a function
// that restores the previous mode.
func MakeRaw(f *os.File) (restore func(), err error) {
	var saved syscall.Termios
	if err := ioctl(f, syscall.TCGETS, uintptr(unsafe.Pointer(&saved))); err != nil {
		return nil, err
	}
	t := saved
	t.Iflag &^= syscall.IGNBRK | syscall.BRKINT | syscall.PARMRK | syscall.ISTRIP | syscall.INLCR | syscall.IGNCR |
		syscall.ICRNL | syscall.IXON
	t.Oflag &^= syscall.OPOST
	t.Lflag &^= syscall.ECHO | syscall.ECHONL | syscall.ICANON | syscall.ISIG | syscall.IEXTEN
	t.Cflag &^= syscall.CSIZE | syscall.PARENB
	t.Cflag |= syscall.CS8
	t.Cc[syscall.VMIN] = 1
	t.Cc[syscall.VTIME] = 0
	if err := ioctl(f, tcsetsf, uintptr(unsafe.Pointer(&t))); err != nil {
		return nil, err
	}
	return func() { ioctl(f, tcsetsf, uintptr(unsafe.Pointer(&saved))) }, nil
}

// TCSETSF (set after draining output and flushing input, Python's TCSAFLUSH) is TCSETS + 2
// on every Linux architecture; the syscall package doesn't name it.
const tcsetsf = syscall.TCSETS + 2
