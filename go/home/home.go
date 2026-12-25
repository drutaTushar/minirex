// Package home names the files minirex keeps per user: by default under ~/.minirex, or
// $MINIREX_DIR when it is set (tests use that to run an isolated daemon).
package home

import (
	"os"
	"path/filepath"
)

// Dir is the base directory: $MINIREX_DIR, else ~/.minirex.
func Dir() string {
	if d := os.Getenv("MINIREX_DIR"); d != "" {
		return d
	}
	h, err := os.UserHomeDir()
	if err != nil {
		h = "/"
	}
	return filepath.Join(h, ".minirex")
}

func Socket() string     { return filepath.Join(Dir(), "daemon.sock") }
func Log() string        { return filepath.Join(Dir(), "daemon.log") }
func Casts() string      { return filepath.Join(Dir(), "casts") }
func AppsConfig() string { return filepath.Join(Dir(), "copilot.json") }
func Token() string      { return filepath.Join(Dir(), "copilot.token") }

// Expand replaces a leading ~ with the home directory, like os.path.expanduser.
func Expand(p string) string {
	if p == "~" || len(p) > 1 && p[:2] == "~/" {
		if h, err := os.UserHomeDir(); err == nil {
			return h + p[1:]
		}
	}
	return p
}
