// Package ports finds the TCP ports a process tree listens on, from Linux's /proc. A
// session "owns" every port that a process in its tree listens on: the app itself, or
// anything it started, such as a dev server Claude launched.
package ports

import (
	"bytes"
	"encoding/hex"
	"net"
	"os"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/drutaTushar/minirex/go/wire"
)

func procAddr(h string) string {
	raw, err := hex.DecodeString(h)
	if err != nil {
		return ""
	}
	// each 32-bit word is little-endian
	for i := 0; i+4 <= len(raw); i += 4 {
		raw[i], raw[i+1], raw[i+2], raw[i+3] = raw[i+3], raw[i+2], raw[i+1], raw[i]
	}
	return net.IP(raw).String()
}

func cmdline(pid int) string {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
	if err != nil {
		return ""
	}
	s := strings.TrimSpace(strings.ToValidUTF8(string(bytes.ReplaceAll(b, []byte{0}, []byte{' '})), "\uFFFD"))
	if utf8.RuneCountInString(s) > 200 {
		s = string([]rune(s)[:200])
	}
	return s
}

// Scan takes {session name: root pid} and returns {session name: its listening ports},
// sorted by port. It reads /proc and can take a while; call it off any lock.
func Scan(roots map[string]int) map[string][]wire.Port {
	out := map[string][]wire.Port{}
	if st, err := os.Stat("/proc/net"); err != nil || !st.IsDir() {
		return out
	}
	type addr struct {
		port int
		host string
	}
	listening := map[string]addr{} // socket inode -> address
	for _, name := range []string{"tcp", "tcp6"} {
		b, err := os.ReadFile("/proc/net/" + name)
		if err != nil {
			continue
		}
		lines := strings.Split(string(b), "\n")
		for _, line := range lines[1:] {
			p := strings.Fields(line)
			if len(p) > 9 && p[3] == "0A" { // 0A = TCP_LISTEN
				i := strings.LastIndexByte(p[1], ':')
				if i < 0 {
					continue
				}
				port, err := strconv.ParseInt(p[1][i+1:], 16, 32)
				if err != nil {
					continue
				}
				listening[p[9]] = addr{int(port), procAddr(p[1][:i])}
			}
		}
	}
	children := map[int][]int{}
	ents, _ := os.ReadDir("/proc")
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		st, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			continue
		}
		j := bytes.LastIndexByte(st, ')') // comm may contain spaces and parentheses
		if j < 0 || j+2 > len(st) {
			continue
		}
		f := strings.Fields(string(st[j+2:]))
		if len(f) < 2 {
			continue
		}
		ppid, err := strconv.Atoi(f[1])
		if err != nil {
			continue
		}
		children[ppid] = append(children[ppid], pid)
	}
	for name, root := range roots {
		found := map[int]wire.Port{}
		stack, seen := []int{root}, map[int]bool{}
		for len(stack) > 0 {
			pid := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if seen[pid] {
				continue
			}
			seen[pid] = true
			stack = append(stack, children[pid]...)
			dir := "/proc/" + strconv.Itoa(pid) + "/fd"
			fds, err := os.ReadDir(dir)
			if err != nil {
				continue
			}
			for _, fd := range fds {
				link, err := os.Readlink(dir + "/" + fd.Name())
				if err != nil || !strings.HasPrefix(link, "socket:[") {
					continue
				}
				a, ok := listening[link[8:len(link)-1]]
				if !ok {
					continue
				}
				if _, dup := found[a.port]; !dup {
					host := a.host
					switch host {
					case "0.0.0.0":
						host = "127.0.0.1"
					case "::":
						host = "::1"
					}
					found[a.port] = wire.Port{Port: a.port, Host: host, Pid: pid, Cmd: cmdline(pid)}
				}
			}
		}
		list := make([]wire.Port, 0, len(found))
		for _, p := range found {
			list = append(list, p)
		}
		sort.Slice(list, func(i, j int) bool { return list[i].Port < list[j].Port })
		out[name] = list
	}
	return out
}
