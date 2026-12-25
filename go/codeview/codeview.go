// Package codeview is a read-only code browser for a repository: `minirex code [DIR]`.
// Copilot runs it as the "code" tab of a code app. It serves web/code.html (Monaco, from a
// CDN) and a small JSON API. Everything is read-only, stays inside DIR, and skips what git
// ignores, so ignored files such as .env never show up.
//
//	GET api/meta                    {"name", "root", "git", "branch", "head"}
//	GET api/tree                    {"files": [path, ...], "truncated"}
//	GET api/changes?open=PATH       {"changes": [{"path", "status", "mtime"}], "open": {"mtime"}}
//	GET api/file?path=PATH          {"path", "size", "mtime", "text"}, or "binary"/"too_large"
//	GET api/head?path=PATH          the file as of HEAD; 404 if HEAD doesn't have it
//	GET api/search?q=TEXT[&case=1][&re=1]   {"results": [{"path", "line", "text"}], "truncated"}
//	GET raw/PATH                    an image's bytes
package codeview

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	minirex "github.com/drutaTushar/minirex"
)

const (
	maxText    = 2 * 1024 * 1024 // larger files aren't shown
	maxFiles   = 50000
	maxResults = 300
)

var skipDirs = map[string]bool{".git": true, "node_modules": true, ".venv": true, "venv": true, "__pycache__": true,
	".mypy_cache": true, ".pytest_cache": true, ".ruff_cache": true, ".tox": true, ".cache": true, ".next": true,
	"dist": true, "build": true, "target": true} // without git only

var images = map[string]bool{".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true, ".svg": true,
	".ico": true, ".bmp": true, ".avif": true}

// Repo is the browsed directory.
type Repo struct {
	Root, Name string
	IsGit      bool
	prefix     string // "sub/" when Root is inside a repository
}

type gitResult struct {
	out  []byte
	code int
}

func (r *Repo) git(timeout time.Duration, args ...string) *gitResult {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = r.Root
	out, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok && ctx.Err() == nil {
			return &gitResult{out, ee.ExitCode()}
		}
		return nil
	}
	return &gitResult{out, 0}
}

// realpath resolves symlinks in the part of p that exists, like os.path.realpath.
func realpath(p string) string {
	p = filepath.Clean(p)
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	dir, base := filepath.Split(p)
	if dir == "" || dir == p {
		return p
	}
	return filepath.Join(realpath(strings.TrimSuffix(dir, "/")), base)
}

// NewRepo opens root.
func NewRepo(root string) *Repo {
	abs, _ := filepath.Abs(root)
	r := &Repo{Root: realpath(abs)}
	r.Name = filepath.Base(r.Root)
	if g := r.git(20*time.Second, "rev-parse", "--show-prefix"); g != nil && g.code == 0 {
		r.IsGit = true
		r.prefix = strings.TrimSpace(string(g.out))
	}
	return r
}

// resolve turns a request's path into (absolute, clean relative) or "" if it isn't
// allowed: outside the root (also through a symlink), inside .git, or ignored by git.
func (r *Repo) resolve(rel string) (string, string) {
	if strings.ContainsAny(rel, "\x00\\") {
		return "", ""
	}
	var parts []string
	for _, p := range strings.Split(rel, "/") {
		if p == "" || p == "." {
			continue
		}
		if p == ".." || p == ".git" {
			return "", ""
		}
		parts = append(parts, p)
	}
	if len(parts) == 0 {
		return "", ""
	}
	clean := strings.Join(parts, "/")
	full := realpath(filepath.Join(append([]string{r.Root}, parts...)...))
	if !strings.HasPrefix(full, r.Root+string(os.PathSeparator)) {
		return "", ""
	}
	if r.IsGit {
		g := r.git(20*time.Second, "check-ignore", "-q", "--", clean)
		if g == nil || g.code == 0 { // 0: ignored
			return "", ""
		}
	}
	return full, clean
}

// inside is false for a symlink that leads out of the root.
func (r *Repo) inside(rel string) bool {
	full := filepath.Join(r.Root, rel)
	st, err := os.Lstat(full)
	if err != nil || st.Mode()&os.ModeSymlink == 0 {
		return true
	}
	return strings.HasPrefix(realpath(full), r.Root+string(os.PathSeparator))
}

func isFile(p string) bool { st, err := os.Stat(p); return err == nil && st.Mode().IsRegular() }

func (r *Repo) meta() map[string]any {
	out := map[string]any{"name": r.Name, "root": r.Root, "git": r.IsGit, "branch": nil, "head": nil}
	if r.IsGit {
		if b := r.git(20*time.Second, "rev-parse", "--abbrev-ref", "HEAD"); b != nil && b.code == 0 {
			out["branch"] = strings.TrimSpace(string(b.out))
		}
		if h := r.git(20*time.Second, "rev-parse", "--short", "HEAD"); h != nil && h.code == 0 {
			out["head"] = strings.TrimSpace(string(h.out))
		}
	}
	return out
}

func (r *Repo) tree() map[string]any {
	files := []string{}
	if r.IsGit {
		g := r.git(60*time.Second, "ls-files", "-co", "--exclude-standard", "-z")
		set := map[string]bool{}
		if g != nil {
			for _, n := range strings.Split(strings.ToValidUTF8(string(g.out), "\uFFFD"), "\x00") {
				if n != "" {
					set[n] = true
				}
			}
		}
		names := make([]string, 0, len(set))
		for n := range set {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			if isFile(filepath.Join(r.Root, n)) && r.inside(n) {
				files = append(files, n)
			}
		}
	} else {
		filepath.WalkDir(r.Root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				if p != r.Root && skipDirs[d.Name()] {
					return filepath.SkipDir
				}
				return nil
			}
			rel, _ := filepath.Rel(r.Root, p)
			rel = filepath.ToSlash(rel)
			if isFile(p) && r.inside(rel) {
				files = append(files, rel)
			}
			if len(files) > maxFiles {
				return filepath.SkipAll
			}
			return nil
		})
	}
	truncated := len(files) > maxFiles
	if truncated {
		files = files[:maxFiles]
	}
	return map[string]any{"files": files, "truncated": truncated}
}

func mtimeMs(p string) any {
	st, err := os.Stat(p)
	if err != nil {
		return nil
	}
	return st.ModTime().UnixNano() / 1e6
}

func (r *Repo) changes(openPath string) map[string]any {
	out := []map[string]any{}
	if r.IsGit {
		g := r.git(20*time.Second, "status", "--porcelain=v1", "-z", "-uall", "--", ".")
		var fields []string
		if g != nil && g.code == 0 {
			fields = strings.Split(strings.ToValidUTF8(string(g.out), "\uFFFD"), "\x00")
		}
		for i := 0; i < len(fields); {
			f := fields[i]
			i++
			if len(f) < 4 {
				continue
			}
			xy, p := f[:2], f[3:]
			if strings.ContainsAny(xy, "RC") {
				i++ // -z puts the old name of a rename next
			}
			if !strings.HasPrefix(p, r.prefix) {
				continue
			}
			rel := p[len(r.prefix):]
			status := "M"
			switch {
			case xy == "??":
				status = "?"
			case strings.Contains(xy, "U"):
				status = "U"
			case strings.Contains(xy, "D"):
				status = "D"
			case strings.Contains(xy, "A"):
				status = "A"
			case strings.Contains(xy, "R"):
				status = "R"
			}
			out = append(out, map[string]any{"path": rel, "status": status, "mtime": mtimeMs(filepath.Join(r.Root, rel))})
		}
	}
	res := map[string]any{"changes": out}
	if openPath != "" {
		if full, clean := r.resolve(openPath); full != "" {
			res["open"] = map[string]any{"path": clean, "mtime": mtimeMs(full)}
		}
	}
	return res
}

func textOrKind(data []byte) map[string]any {
	if len(data) > maxText {
		return map[string]any{"too_large": true}
	}
	head := data
	if len(head) > 8192 {
		head = head[:8192]
	}
	if bytes.IndexByte(head, 0) >= 0 {
		return map[string]any{"binary": true}
	}
	return map[string]any{"text": strings.ToValidUTF8(string(data), "\uFFFD")}
}

func (r *Repo) file(rel string) map[string]any {
	full, clean := r.resolve(rel)
	if full == "" || !isFile(full) {
		return nil
	}
	st, err := os.Stat(full)
	if err != nil {
		return nil
	}
	out := map[string]any{"path": clean, "size": st.Size(), "mtime": st.ModTime().UnixNano() / 1e6,
		"image": images[strings.ToLower(filepath.Ext(clean))]}
	if st.Size() > maxText {
		out["too_large"] = true
	} else {
		f, err := os.Open(full)
		if err != nil {
			return nil
		}
		buf := make([]byte, maxText+1)
		n, _ := f.Read(buf)
		f.Close()
		for k, v := range textOrKind(buf[:n]) {
			out[k] = v
		}
	}
	return out
}

func (r *Repo) head(rel string) map[string]any {
	if !r.IsGit {
		return nil
	}
	full, clean := r.resolve(rel)
	if full == "" {
		return nil
	}
	g := r.git(20*time.Second, "show", "HEAD:./"+clean)
	if g == nil || g.code != 0 {
		return nil
	}
	out := map[string]any{"path": clean}
	for k, v := range textOrKind(g.out) {
		out[k] = v
	}
	return out
}

func (r *Repo) search(q string, caseSens, regex bool) map[string]any {
	if q == "" {
		return map[string]any{"results": []any{}, "truncated": false}
	}
	scope := "--no-index"
	if r.IsGit {
		scope = "--untracked"
	}
	args := []string{"grep", scope, "-n", "-z", "-I", "--no-color"}
	if !caseSens {
		args = append(args, "-i")
	}
	if regex {
		args = append(args, "-E")
	} else {
		args = append(args, "-F")
	}
	args = append(args, "-e", q, "--", ".")
	if !r.IsGit { // what the tree leaves out
		var dirs []string
		for d := range skipDirs {
			dirs = append(dirs, d)
		}
		sort.Strings(dirs)
		for _, d := range dirs {
			args = append(args, ":(exclude,glob)**/"+d+"/**")
		}
	}
	cmd := exec.Command("git", args...)
	cmd.Dir = r.Root
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		return map[string]any{"error": "search needs git"}
	}
	results := []map[string]any{}
	truncated, killed := false, false
	br := bufio.NewReaderSize(stdout, 64*1024)
	for {
		raw, err := br.ReadBytes('\n')
		if len(raw) > 0 {
			raw = bytes.TrimRight(raw, "\n")
			path, rest, _ := bytes.Cut(raw, []byte{0})
			line, text, _ := bytes.Cut(rest, []byte{0})
			p := strings.ToValidUTF8(string(path), "\uFFFD")
			p = strings.TrimPrefix(p, "./")
			n, lerr := strconv.Atoi(string(line))
			if lerr == nil && r.inside(p) {
				if len(results) >= maxResults {
					truncated = true
					break
				}
				t := []rune(strings.ToValidUTF8(string(text), "\uFFFD"))
				if len(t) > 400 {
					t = t[:400]
				}
				results = append(results, map[string]any{"path": p, "line": n, "text": string(t)})
			}
		}
		if err != nil {
			break
		}
	}
	if truncated {
		killed = true
	}
	cmd.Process.Kill()
	cmd.Wait()
	code := cmd.ProcessState.ExitCode()
	if len(results) == 0 && !killed && code != 0 && code != 1 && code != -1 {
		if e := strings.TrimSpace(stderr.String()); e != "" {
			lines := strings.Split(e, "\n")
			last := lines[len(lines)-1]
			if len(last) > 300 {
				last = last[:300]
			}
			return map[string]any{"error": last}
		}
	}
	return map[string]any{"results": results, "truncated": truncated}
}

func send(w http.ResponseWriter, code int, body []byte, ctype string, extra map[string]string) {
	h := w.Header()
	h.Set("Content-Type", ctype)
	h.Set("Content-Length", strconv.Itoa(len(body)))
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	for k, v := range extra {
		h.Set(k, v)
	}
	w.WriteHeader(code)
	w.Write(body)
}

func sendJSON(w http.ResponseWriter, code int, v any) {
	b, _ := json.Marshal(v)
	send(w, code, b, "application/json", nil)
}

func (r *Repo) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		sendJSON(w, 405, map[string]any{"error": "read-only"})
		return
	}
	route := req.URL.EscapedPath()
	q := req.URL.Query()
	switch {
	case route == "/" || route == "/index.html":
		send(w, 200, minirex.Asset("web/code.html"), "text/html; charset=utf-8", nil)
	case route == "/icon.svg":
		send(w, 200, minirex.Asset("web/icon.svg"), "image/svg+xml", nil)
	case route == "/api/meta":
		sendJSON(w, 200, r.meta())
	case route == "/api/tree":
		sendJSON(w, 200, r.tree())
	case route == "/api/changes":
		sendJSON(w, 200, r.changes(q.Get("open")))
	case route == "/api/file":
		if out := r.file(q.Get("path")); out != nil {
			sendJSON(w, 200, out)
		} else {
			sendJSON(w, 404, map[string]any{"error": "no such file"})
		}
	case route == "/api/head":
		if out := r.head(q.Get("path")); out != nil {
			sendJSON(w, 200, out)
		} else {
			sendJSON(w, 404, map[string]any{"error": "not in HEAD"})
		}
	case route == "/api/search":
		sendJSON(w, 200, r.search(q.Get("q"), q.Get("case") == "1", q.Get("re") == "1"))
	case strings.HasPrefix(route, "/raw/"):
		rel, _ := url.PathUnescape(route[5:])
		full, _ := r.resolve(rel)
		if full == "" || !images[strings.ToLower(filepath.Ext(full))] || !isFile(full) {
			sendJSON(w, 404, map[string]any{"error": "not an image"})
			return
		}
		f, err := os.Open(full)
		if err != nil {
			sendJSON(w, 404, map[string]any{"error": "not an image"})
			return
		}
		buf := make([]byte, maxText*10)
		n, _ := f.Read(buf)
		f.Close()
		ctype := mime.TypeByExtension(filepath.Ext(full))
		if ctype == "" {
			ctype = "application/octet-stream"
		}
		// An SVG opened on its own is a document: keep any script in it from running.
		send(w, 200, buf[:n], ctype, map[string]string{
			"Content-Security-Policy": "default-src 'none'; style-src 'unsafe-inline'; sandbox"})
	default:
		sendJSON(w, 404, map[string]any{"error": "not found"})
	}
}

// Main serves root on 127.0.0.1:port (0 = any free port).
func Main(root string, port int) int {
	if st, err := os.Stat(root); err != nil || !st.IsDir() {
		fmt.Fprintf(os.Stderr, "minirex code: %s is not a directory\n", root)
		return 1
	}
	r := NewRepo(root)
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		fmt.Fprintf(os.Stderr, "minirex code: %v\n", err)
		return 1
	}
	note := ""
	if !r.IsGit {
		note = " (not a git repository)"
	}
	fmt.Printf("code: %s%s on http://127.0.0.1:%d/\n", r.Root, note, ln.Addr().(*net.TCPAddr).Port)
	srv := &http.Server{Handler: r, ReadHeaderTimeout: 30 * time.Second}
	if err := srv.Serve(ln); err != nil {
		fmt.Fprintf(os.Stderr, "minirex code: %v\n", err)
		return 1
	}
	return 0
}
