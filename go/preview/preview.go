// Package preview is the live-preview server of file-based copilot apps: `minirex preview`,
// run in an app directory. It serves the app's ./viewer/ and a small JSON API over the
// artifact files that app.json names ("artifacts": {"dir": ..., "ext": [...]}):
//
//	GET  api/state            {"files": [{"name", "mtime", "size"}], ...}   viewers poll this
//	GET  api/file?name=X      raw file content
//	PUT  api/file?name=X      replace the file (the Excalidraw viewer saves your edits)
//	POST api/status           {"file", "ok", "error", "warnings", "info"} -> .preview/status.json,
//	                          which Claude reads to find out whether its last edit rendered
//	GET  files/<path>         any file under the artifacts directory, read-only
//	GET  kit/<file>           the shared viewer kit
//	GET  <anything else>      viewer/ first, then the artifacts directory
//
// PORT=0 lets the OS pick a free port; copilot finds it through minirex's port discovery.
// Viewers must use relative URLs: copilot serves this under /proxy/<port>/.
package preview

import (
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	minirex "github.com/drutaTushar/minirex"
)

const maxBody = 20 * 1024 * 1024

// Server serves one app directory.
type Server struct {
	AppDir, ArtDir, Viewer, Status string
	Conf                           map[string]any
	artRel                         string
	exts                           []string
}

// New reads appDir/app.json.
func New(appDir string) (*Server, error) {
	b, err := os.ReadFile(filepath.Join(appDir, "app.json"))
	if err != nil {
		return nil, err
	}
	var conf map[string]any
	if err := json.Unmarshal(b, &conf); err != nil {
		return nil, err
	}
	art, _ := conf["artifacts"].(map[string]any)
	rel, _ := art["dir"].(string)
	if rel == "" {
		rel = "."
	}
	var exts []string
	if l, ok := art["ext"].([]any); ok {
		for _, e := range l {
			exts = append(exts, fmt.Sprint(e))
		}
	}
	if len(exts) == 0 {
		exts = []string{""}
	}
	return &Server{AppDir: appDir, ArtDir: filepath.Join(appDir, rel), Viewer: filepath.Join(appDir, "viewer"),
		Status: filepath.Join(appDir, ".preview", "status.json"), Conf: conf, artRel: rel, exts: exts}, nil
}

// artifactPath allows only plain file names inside the artifacts directory, with an
// allowed extension.
func (s *Server) artifactPath(name string) string {
	if name == "" || name != filepath.Base(name) || strings.HasPrefix(name, ".") {
		return ""
	}
	for _, e := range s.exts {
		if strings.HasSuffix(name, e) {
			return filepath.Join(s.ArtDir, name)
		}
	}
	return ""
}

// containedFile is a file under root by relative URL path: no dot-files, nothing outside.
func containedFile(root, rel string) string {
	var parts []string
	for _, p := range strings.Split(rel, "/") {
		if p == "" {
			continue
		}
		if strings.HasPrefix(p, ".") || strings.Contains(p, `\`) {
			return ""
		}
		parts = append(parts, p)
	}
	if len(parts) == 0 {
		return ""
	}
	r, err := filepath.EvalSymlinks(root)
	if err != nil {
		return ""
	}
	p, err := filepath.EvalSymlinks(filepath.Join(append([]string{r}, parts...)...))
	if err != nil || !strings.HasPrefix(p, r+string(os.PathSeparator)) {
		return ""
	}
	if st, err := os.Stat(p); err != nil || st.IsDir() {
		return ""
	}
	return p
}

func (s *Server) state() map[string]any {
	files := []map[string]any{}
	if ents, err := os.ReadDir(s.ArtDir); err == nil {
		names := make([]string, 0, len(ents))
		for _, e := range ents {
			names = append(names, e.Name())
		}
		sort.Strings(names)
		for _, n := range names {
			p := s.artifactPath(n)
			if p == "" {
				continue
			}
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				files = append(files, map[string]any{"name": n, "mtime": st.ModTime().UnixNano() / 1e6, "size": st.Size()})
			}
		}
	}
	title, _ := s.Conf["title"].(string)
	return map[string]any{"app": title, "dir": s.artRel, "ext": s.exts, "files": files}
}

func writeAtomic(p string, data []byte) error {
	tmp := fmt.Sprintf("%s.tmp%d", p, os.Getpid())
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

func sendJSON(w http.ResponseWriter, code int, v any) {
	b, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", fmt.Sprint(len(b)))
	w.WriteHeader(code)
	w.Write(b)
}

func sendFile(w http.ResponseWriter, p string) {
	b, err := os.ReadFile(p)
	if err != nil {
		sendJSON(w, 404, map[string]any{"error": "no such file"})
		return
	}
	ctype := mime.TypeByExtension(path.Ext(p))
	if ctype == "" {
		ctype = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Content-Length", fmt.Sprint(len(b)))
	w.WriteHeader(200)
	w.Write(b)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	route := r.URL.Path
	name := r.URL.Query().Get("name")
	switch r.Method {
	case http.MethodPut:
		if route != "/api/file" {
			sendJSON(w, 404, map[string]any{"error": "not found"})
			return
		}
		p := s.artifactPath(name)
		if p == "" {
			sendJSON(w, 400, map[string]any{"error": "bad file name"})
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
		if err != nil || len(body) > maxBody {
			sendJSON(w, 413, map[string]any{"error": "body too large"})
			return
		}
		os.MkdirAll(s.ArtDir, 0o755)
		if err := writeAtomic(p, body); err != nil {
			sendJSON(w, 500, map[string]any{"error": err.Error()})
			return
		}
		st, _ := os.Stat(p)
		sendJSON(w, 200, map[string]any{"ok": true, "mtime": st.ModTime().UnixNano() / 1e6, "size": st.Size()})
		return
	case http.MethodPost:
		if route != "/api/status" {
			sendJSON(w, 404, map[string]any{"error": "not found"})
			return
		}
		s.postStatus(w, r)
		return
	case http.MethodGet, http.MethodHead:
	default:
		w.WriteHeader(http.StatusNotImplemented)
		return
	}
	switch route {
	case "/api/state":
		sendJSON(w, 200, s.state())
		return
	case "/api/file":
		p := s.artifactPath(name)
		if st, err := os.Stat(p); p == "" || err != nil || st.IsDir() {
			sendJSON(w, 404, map[string]any{"error": "no such file"})
			return
		}
		b, _ := os.ReadFile(p)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Content-Length", fmt.Sprint(len(b)))
		w.WriteHeader(200)
		w.Write(b)
		return
	}
	if strings.HasPrefix(route, "/files/") {
		if p := containedFile(s.ArtDir, route[len("/files/"):]); p != "" {
			sendFile(w, p)
		} else {
			sendJSON(w, 404, map[string]any{"error": "no such file"})
		}
		return
	}
	if strings.HasPrefix(route, "/kit/") {
		rel := strings.TrimPrefix(route, "/kit/")
		if b := minirex.Asset("viewer-kit/" + rel); b != nil && !strings.Contains(rel, "..") && !strings.HasPrefix(rel, ".") {
			ctype := mime.TypeByExtension(path.Ext(rel))
			if ctype == "" {
				ctype = "application/octet-stream"
			}
			w.Header().Set("Content-Type", ctype)
			w.Header().Set("Content-Length", fmt.Sprint(len(b)))
			w.WriteHeader(200)
			w.Write(b)
		} else {
			sendJSON(w, 404, map[string]any{"error": "no such file"})
		}
		return
	}
	if _, err := os.Stat(filepath.Join(s.Viewer, filepath.FromSlash(path.Clean("/"+route)))); err != nil {
		if p := containedFile(s.ArtDir, route); p != "" {
			sendFile(w, p)
			return
		}
	}
	http.FileServer(http.Dir(s.Viewer)).ServeHTTP(w, r)
}

func (s *Server) postStatus(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil || len(body) > maxBody {
		sendJSON(w, 413, map[string]any{"error": "body too large"})
		return
	}
	if len(body) == 0 {
		body = []byte("{}")
	}
	var report map[string]any
	if err := json.Unmarshal(body, &report); err != nil {
		sendJSON(w, 400, map[string]any{"error": "bad JSON"})
		return
	}
	name, _ := report["file"].(string)
	if s.artifactPath(name) == "" {
		sendJSON(w, 400, map[string]any{"error": "bad file name"})
		return
	}
	status := map[string]any{}
	if b, err := os.ReadFile(s.Status); err == nil {
		json.Unmarshal(b, &status)
		if status == nil {
			status = map[string]any{}
		}
	}
	ok, _ := report["ok"].(bool)
	entry := map[string]any{"ok": ok, "error": report["error"], "checked": time.Now().Format("2006-01-02T15:04:05")}
	if ws, _ := report["warnings"].([]any); len(ws) > 0 {
		var out []string
		for i, x := range ws {
			if i == 20 {
				break
			}
			s := fmt.Sprint(x)
			if r := []rune(s); len(r) > 500 {
				s = string(r[:500])
			}
			out = append(out, s)
		}
		entry["warnings"] = out
	}
	if info, ok := report["info"].(map[string]any); ok {
		for k, v := range info {
			if _, taken := entry[k]; !taken {
				entry[k] = v
			}
		}
	}
	status[name] = entry
	os.MkdirAll(filepath.Dir(s.Status), 0o755)
	b, _ := json.MarshalIndent(status, "", "  ")
	writeAtomic(s.Status, append(b, '\n'))
	sendJSON(w, 200, map[string]any{"ok": true})
}

// Main runs `minirex preview` in the current directory, on $PORT (0 = any free port).
func Main() int {
	dir, _ := os.Getwd()
	s, err := New(dir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "minirex preview: %v\n", err)
		return 1
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "0"
	}
	ln, err := net.Listen("tcp", "127.0.0.1:"+port)
	if err != nil {
		fmt.Fprintf(os.Stderr, "minirex preview: %v\n", err)
		return 1
	}
	title, _ := s.Conf["title"].(string)
	if title == "" {
		title = dir
	}
	rel, _ := filepath.Rel(dir, s.ArtDir)
	fmt.Printf("preview: %s on http://127.0.0.1:%d/  (artifacts: %s/*%s)\n", title, ln.Addr().(*net.TCPAddr).Port, rel,
		strings.Join(s.exts, "|"))
	srv := &http.Server{Handler: s, ReadHeaderTimeout: 30 * time.Second}
	if err := srv.Serve(ln); err != nil {
		fmt.Fprintf(os.Stderr, "minirex preview: %v\n", err)
		return 1
	}
	return 0
}

var _ fs.FS
