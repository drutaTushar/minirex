package copilot

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	minirex "github.com/drutaTushar/minirex"
	"github.com/drutaTushar/minirex/go/client"
	"github.com/drutaTushar/minirex/go/home"
	"github.com/drutaTushar/minirex/go/wire"
)

const (
	cookieName      = "minirex_copilot"
	maxWSMessage    = 4 * 1024 * 1024
	maxBody         = 1024 * 1024
	maxHead         = 64 * 1024
	clientBufferMax = 8 * 1024 * 1024
	wsGUID          = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
)

// ---------------------------------------------------------------------------------------
// Minimal HTTP/1.1 (one request per connection) + WebSocket (RFC 6455)

type header struct{ k, v string }

type request struct {
	method, target, path, rawQuery string
	query                          map[string]string
	queryOrder                     []string
	items                          []header
	headers                        map[string]string // lower-cased names; the last one wins
	conn                           net.Conn
	r                              *bufio.Reader
}

// parseQuery is Python's parse_qs: blank values dropped, first value of a name kept.
func parseQuery(raw string) (map[string]string, []string) {
	out, order := map[string]string{}, []string(nil)
	for _, part := range strings.FieldsFunc(raw, func(r rune) bool { return r == '&' || r == ';' }) {
		k, v, _ := strings.Cut(part, "=")
		k, err1 := url.QueryUnescape(k)
		v, err2 := url.QueryUnescape(v)
		if err1 != nil || err2 != nil || v == "" {
			continue
		}
		if _, ok := out[k]; !ok {
			out[k] = v
			order = append(order, k)
		}
	}
	return out, order
}

func (q *request) respond(status int, body []byte, ctype string, extra ...header) {
	if ctype == "" {
		ctype = "text/plain; charset=utf-8"
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, "HTTP/1.1 %d %s\r\nContent-Type: %s\r\nContent-Length: %d\r\nCache-Control: no-store\r\n"+
		"Connection: close\r\nX-Content-Type-Options: nosniff\r\n", status, http.StatusText(status), ctype, len(body))
	for _, h := range extra {
		fmt.Fprintf(&b, "%s: %s\r\n", h.k, h.v)
	}
	b.WriteString("\r\n")
	b.Write(body)
	q.conn.Write(b.Bytes())
}

func (q *request) json(v any, status int) {
	b, _ := json.Marshal(v)
	q.respond(status, b, "application/json")
}

func (q *request) body() ([]byte, error) {
	n := clamp(q.headers["content-length"], 0, maxBody+1, 0)
	if n > maxBody {
		return nil, errorf("request body too large")
	}
	buf := make([]byte, n)
	_, err := io.ReadFull(q.r, buf)
	return buf, err
}

const (
	opCont, opText, opBinary, opClose, opPing, opPong = 0, 1, 2, 8, 9, 10
)

type websocket struct {
	conn net.Conn
	r    *bufio.Reader
	q    *wire.Queue // outgoing frames; a browser this far behind is dropped
	done chan struct{}
}

func acceptWS(q *request) (*websocket, error) {
	sum := sha1.Sum([]byte(q.headers["sec-websocket-key"] + wsGUID))
	_, err := q.conn.Write([]byte("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + base64.StdEncoding.EncodeToString(sum[:]) + "\r\n\r\n"))
	if err != nil {
		return nil, err
	}
	ws := &websocket{conn: q.conn, r: q.r, done: make(chan struct{})}
	ws.q = wire.NewQueue(clientBufferMax, func() {
		logf("browser too slow; dropping it (it reconnects and gets a fresh snapshot)")
		q.conn.Close()
	})
	go func() {
		defer close(ws.done)
		for {
			m, ok := ws.q.Pop()
			if !ok {
				return
			}
			if _, err := ws.conn.Write(m.Data); err != nil {
				ws.q.Close()
				return
			}
		}
	}()
	return ws, nil
}

func wsFrame(op byte, data []byte) []byte {
	n := len(data)
	var hdr []byte
	switch {
	case n < 126:
		hdr = []byte{0x80 | op, byte(n)}
	case n < 65536:
		hdr = []byte{0x80 | op, 126, byte(n >> 8), byte(n)}
	default:
		hdr = make([]byte, 10)
		hdr[0], hdr[1] = 0x80|op, 127
		binary.BigEndian.PutUint64(hdr[2:], uint64(n))
	}
	return append(hdr, data...)
}

func (ws *websocket) send(op byte, data []byte) { ws.q.Push(op, wsFrame(op, data)) }

func (ws *websocket) sendJSON(v any) {
	b, _ := json.Marshal(v)
	ws.send(opText, b)
}

// recv returns the next complete text or binary message; io.EOF once the peer closes.
func (ws *websocket) recv() (byte, []byte, error) {
	var op byte
	var buf []byte
	started := false
	for {
		var h [2]byte
		if _, err := io.ReadFull(ws.r, h[:]); err != nil {
			return 0, nil, err
		}
		n := uint64(h[1] & 0x7f)
		if n == 126 {
			var x [2]byte
			if _, err := io.ReadFull(ws.r, x[:]); err != nil {
				return 0, nil, err
			}
			n = uint64(binary.BigEndian.Uint16(x[:]))
		} else if n == 127 {
			var x [8]byte
			if _, err := io.ReadFull(ws.r, x[:]); err != nil {
				return 0, nil, err
			}
			n = binary.BigEndian.Uint64(x[:])
		}
		if n+uint64(len(buf)) > maxWSMessage {
			return 0, nil, errors.New("WebSocket message too large")
		}
		var mask [4]byte
		masked := h[1]&0x80 != 0
		if masked {
			if _, err := io.ReadFull(ws.r, mask[:]); err != nil {
				return 0, nil, err
			}
		}
		data := make([]byte, n)
		if _, err := io.ReadFull(ws.r, data); err != nil {
			return 0, nil, err
		}
		if masked {
			for i := range data {
				data[i] ^= mask[i%4]
			}
		}
		switch opcode := h[0] & 0x0f; opcode {
		case opClose:
			ws.close()
			return 0, nil, io.EOF
		case opPing:
			ws.send(opPong, data)
			continue
		case opPong:
			continue
		case opText, opBinary:
			op, buf, started = opcode, data, true
		case opCont:
			buf = append(buf, data...)
		}
		if h[0]&0x80 != 0 && started {
			return op, buf, nil
		}
	}
}

// close sends a close frame after what is queued, then ends the connection.
func (ws *websocket) close() {
	ws.q.Push(opClose, wsFrame(opClose, nil))
	ws.q.Finish()
}

// ---------------------------------------------------------------------------------------
// Auth: a token in the URL once, then an HttpOnly cookie. The copilot port can type into
// Claude, so nothing gets in without it, and WebSockets must come from our own pages.

// LoadToken reads ~/.minirex/copilot.token, creating it the first time.
func LoadToken() (string, error) {
	path := home.Token()
	if b, err := os.ReadFile(path); err == nil {
		if t := strings.TrimSpace(string(b)); t != "" {
			return t, nil
		}
	}
	if err := os.MkdirAll(home.Dir(), 0o700); err != nil {
		return "", err
	}
	var raw [18]byte
	rand.Read(raw[:])
	token := base64.RawURLEncoding.EncodeToString(raw[:])
	return token, os.WriteFile(path, []byte(token), 0o600)
}

func cookies(q *request) map[string]string {
	out := map[string]string{}
	for _, part := range strings.Split(q.headers["cookie"], ";") {
		k, v, _ := strings.Cut(strings.TrimSpace(part), "=")
		if k != "" {
			out[k] = v
		}
	}
	return out
}

func equal(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

// authorize: allowed, refused, or answered already (the token -> cookie redirect).
func authorize(q *request) (ok, answered bool) {
	if conf.Token == "" {
		return true, false
	}
	if given, has := q.query["token"]; has && equal(given, conf.Token) {
		var rest []string
		for _, k := range q.queryOrder {
			if k != "token" {
				rest = append(rest, url.QueryEscape(k)+"="+url.QueryEscape(q.query[k]))
			}
		}
		loc := q.path
		if len(rest) > 0 {
			loc += "?" + strings.Join(rest, "&")
		}
		q.respond(302, nil, "", header{"Location", loc},
			header{"Set-Cookie", cookieName + "=" + conf.Token + "; Path=/; HttpOnly; SameSite=Lax; Max-Age=2592000"})
		return false, true
	}
	return equal(cookies(q)[cookieName], conf.Token), false
}

func sameOrigin(q *request) bool {
	origin, ok := q.headers["origin"]
	if !ok {
		return true
	}
	u, err := url.Parse(origin)
	return err == nil && u.Host == q.headers["host"]
}

const unauthorized = `<!doctype html><meta charset=utf-8><title>copilot</title>
<body style="font:15px system-ui;max-width:560px;margin:80px auto;color:#1f2328">
<h2>Not signed in</h2><p>Open the link that <code>minirex copilot</code> printed when it started:
it carries an access token, which this browser then keeps in a cookie.</p>
<p>Lost it? It's also in <code>~/.minirex/copilot.token</code>: append
<code>?token=…</code> to this address.</p>`

// ---------------------------------------------------------------------------------------
// Routes

func handle(conn net.Conn) {
	defer conn.Close()
	r := bufio.NewReaderSize(conn, maxHead)
	conn.SetReadDeadline(time.Now().Add(30 * time.Second))
	var head bytes.Buffer
	for {
		line, err := r.ReadSlice('\n')
		head.Write(line)
		if err != nil || head.Len() > maxHead {
			return
		}
		if bytes.Equal(line, []byte("\r\n")) || bytes.Equal(line, []byte("\n")) {
			break
		}
	}
	conn.SetReadDeadline(time.Time{})
	lines := strings.Split(latin1(head.Bytes()), "\r\n")
	parts := strings.SplitN(lines[0], " ", 3)
	if len(parts) < 3 {
		return
	}
	q := &request{method: parts[0], target: parts[1], headers: map[string]string{}, conn: conn, r: r}
	q.path, q.rawQuery, _ = strings.Cut(q.target, "?")
	if i := strings.Index(q.rawQuery, "#"); i >= 0 {
		q.rawQuery = q.rawQuery[:i]
	}
	if u, err := url.Parse(q.target); err == nil && u.Path != "" && !strings.HasPrefix(q.path, "/") {
		q.path = u.Path // an absolute-form target
	}
	q.query, q.queryOrder = parseQuery(q.rawQuery)
	for _, ln := range lines[1:] {
		k, v, ok := strings.Cut(ln, ":")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		q.items = append(q.items, header{k, v})
		q.headers[strings.ToLower(k)] = v
	}
	defer func() {
		if r := recover(); r != nil {
			logf("request failed: %v", r)
		}
	}()
	if err := route(q); err != nil {
		var ce *Error
		if errors.As(err, &ce) {
			q.json(map[string]any{"error": ce.msg}, 400)
		} else if !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
			logf("request failed: %v", err)
		}
	}
}

func latin1(b []byte) string {
	r := make([]rune, len(b))
	for i, c := range b {
		r[i] = rune(c)
	}
	return string(r)
}

var (
	appPage  = regexp.MustCompile(`^/app/[a-z0-9_-]+/?$`)
	appAPI   = regexp.MustCompile(`^/api/apps/([a-z0-9_-]+)(/stop)?$`)
	proxyURL = regexp.MustCompile(`^/proxy/(\d{1,5})(/.*)?$`)
)

func route(q *request) error {
	p := q.path
	switch p {
	case "/favicon.ico":
		q.respond(204, nil, "")
		return nil
	case "/icon.svg": // public, like a favicon: the sign-in page has none
		q.respond(200, minirex.Asset("web/icon.svg"), "image/svg+xml")
		return nil
	}
	ok, answered := authorize(q)
	if answered {
		return nil
	}
	if !ok {
		q.respond(401, []byte(unauthorized), "text/html; charset=utf-8")
		return nil
	}
	if strings.HasPrefix(p, "/proxy/") {
		return proxy(q)
	}
	if p == "/ws/term" {
		return wsTerm(q)
	}
	if p == "/" || appPage.MatchString(p) {
		q.respond(200, minirex.Asset("web/copilot.html"), "text/html; charset=utf-8")
		return nil
	}
	if p == "/api/apps" && q.method == "GET" {
		set, _, err := loadApps()
		if err != nil {
			return &Error{err.Error()}
		}
		live, err := appSessions("")
		if err != nil {
			return err
		}
		out := []any{}
		for _, n := range set.Order {
			out = append(out, appSummary(set.Get(n), live, 6))
		}
		q.json(out, 200)
		return nil
	}
	if m := appAPI.FindStringSubmatch(p); m != nil {
		app := getApp(m[1])
		if app == nil {
			q.json(map[string]any{"error": "no such app"}, 404)
			return nil
		}
		if m[2] == "" && q.method == "GET" {
			live, err := appSessions(app.Name())
			if err != nil {
				return err
			}
			q.json(appSummary(app, live, 0), 200)
			return nil
		}
		if m[2] != "" && q.method == "POST" {
			body, err := q.body()
			if err != nil {
				return err
			}
			var req map[string]any
			if len(body) > 0 {
				if err := json.Unmarshal(body, &req); err != nil {
					return err
				}
			}
			conv, _ := req["conv"].(string)
			sessions, err := appSessions(app.Name())
			if err != nil {
				return err
			}
			for _, s := range sessions {
				if metaStr(s, "role") == "agent" && metaStr(s, "conv") == conv && req["conv"] != nil {
					daemonCall(map[string]any{"op": "kill", "name": s.Name})
					q.json(map[string]any{"ok": true}, 200)
					return nil
				}
			}
			q.json(map[string]any{"error": "that conversation isn't running"}, 404)
			return nil
		}
	}
	q.respond(404, []byte("not found"), "")
	return nil
}

// wsTerm is one browser terminal <-> one minirex attach. Binary frames carry raw PTY bytes
// both ways; text frames carry JSON control (hello/resize up; session/ports/exit/error down).
func wsTerm(q *request) error {
	if strings.ToLower(q.headers["upgrade"]) != "websocket" {
		q.respond(400, []byte("expected a WebSocket upgrade"), "")
		return nil
	}
	if !sameOrigin(q) {
		q.respond(403, []byte("cross-origin WebSocket refused"), "")
		return nil
	}
	app := getApp(q.query["app"])
	if app == nil {
		q.respond(404, []byte("no such app"), "")
		return nil
	}
	ws, err := acceptWS(q)
	if err != nil {
		return err
	}
	defer func() {
		ws.close()
		select { // let the close frame go out
		case <-ws.done:
		case <-time.After(5 * time.Second):
		}
	}()
	var d *client.Conn
	var name, conv string
	var rows, cols int
	fail := func(err error) error {
		msg := err.Error()
		if msg == "" {
			msg = fmt.Sprintf("%T", err)
		}
		ws.sendJSON(map[string]any{"type": "error", "error": msg})
		if d != nil {
			d.Close()
		}
		return nil
	}
	q.conn.SetReadDeadline(time.Now().Add(15 * time.Second))
	_, hello, err := ws.recv() // hello: the browser's terminal size
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err != nil {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return fail(errors.New("TimeoutError"))
		}
		return fail(err)
	}
	q.conn.SetReadDeadline(time.Time{})
	var h map[string]any
	if err := json.Unmarshal(hello, &h); err != nil {
		return fail(err)
	}
	rows, cols = clamp(h["rows"], 5, 500, 24), clamp(h["cols"], 10, 1000, 80)
	if err := ensureSetup(app, func(text string) { ws.sendJSON(map[string]any{"type": "status", "text": text}) }); err != nil {
		return fail(err)
	}
	if name, conv, err = ensureAgent(app, q.query["conv"], rows, cols); err != nil {
		return fail(err)
	}
	if err := ensureServices(app); err != nil {
		return fail(err)
	}
	if d, err = client.Dial(); err != nil {
		return fail(err)
	}
	var resp client.Response
	if _, err := d.Request(map[string]any{"op": "attach", "name": name, "rows": rows, "cols": cols}, &resp); err != nil {
		return fail(err)
	}
	if !resp.OK {
		if resp.Error == "" {
			resp.Error = "attach failed"
		}
		return fail(&Error{resp.Error})
	}
	defer d.Close()
	ws.sendJSON(map[string]any{"type": "session", "app": app.Name(), "conv": conv, "session": name})
	pushPorts := func() { ws.sendJSON(map[string]any{"type": "ports", "ports": theFleet.ports(app.Name())}) }
	id := theFleet.listen(app.Name(), pushPorts)
	defer theFleet.unlisten(app.Name(), id)
	pushPorts()

	done := make(chan struct{}, 2)
	go func() { // daemon -> browser
		defer func() { done <- struct{}{} }()
		for {
			t, data, err := d.Read()
			if err != nil {
				return
			}
			switch t {
			case wire.OUT:
				ws.send(opBinary, data)
			case wire.EXIT:
				var st struct {
					Status any `json:"status"`
				}
				json.Unmarshal(data, &st)
				ws.sendJSON(map[string]any{"type": "exit", "status": st.Status})
				return
			}
		}
	}()
	go func() { // browser -> daemon
		defer func() { done <- struct{}{} }()
		for {
			op, data, err := ws.recv()
			if err != nil {
				if !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) && !errors.Is(err, io.ErrUnexpectedEOF) {
					logf("terminal relay: %v", err)
				}
				return
			}
			if op == opBinary {
				d.Write(wire.IN, data)
				continue
			}
			var m map[string]any
			if json.Unmarshal(data, &m) != nil {
				logf("terminal relay: bad JSON from the browser")
				return
			}
			if m["type"] == "resize" {
				d.WriteJSON(wire.RESIZE, wire.Obj{{K: "rows", V: clamp(m["rows"], 5, 500, rows)},
					{K: "cols", V: clamp(m["cols"], 10, 1000, cols)}})
			}
		}
	}()
	<-done
	d.Write(wire.DETACH, nil)
	return nil
}

// ---------------------------------------------------------------------------------------
// /proxy/<port>/...: a byte splice to a port that one of copilot's sessions listens on.
// Only the request line and a few headers are touched; bodies, chunked encoding and
// WebSocket upgrades pass through untouched.
//
// The server sees a request as if the browser had come to it directly: Host is
// 127.0.0.1:<port>, and Origin (when the browser sends one) http://127.0.0.1:<port>. Local
// servers check those against DNS rebinding and cross-site requests (tkt, Vite, Jupyter...),
// and copilot's public name is never known in advance. Copilot does those checks itself
// first: a request needs its cookie, and one carrying a foreign Origin is refused. The
// original host goes along as X-Forwarded-Host, the path prefix as X-Forwarded-Prefix.

var hopHeaders = map[string]bool{"connection": true, "keep-alive": true, "proxy-connection": true, "te": true,
	"trailer": true, "upgrade": true}
var replacedHeaders = map[string]bool{"host": true, "origin": true, "x-forwarded-host": true, "x-forwarded-prefix": true}

func stripOurCookie(v string) string {
	var keep []string
	for _, c := range strings.Split(v, ";") {
		if t := strings.TrimSpace(c); t != "" && !strings.HasPrefix(t, cookieName+"=") {
			keep = append(keep, c)
		}
	}
	return strings.TrimSpace(strings.Join(keep, ";"))
}

func rewriteLocation(v string, port int) string {
	if u, err := url.Parse(v); err == nil && u.Scheme != "" {
		h := u.Hostname()
		if (h == "127.0.0.1" || h == "localhost" || h == "::1") && u.Port() == strconv.Itoa(port) {
			path := u.EscapedPath()
			if path == "" {
				path = "/"
			}
			v = path
			if u.RawQuery != "" {
				v += "?" + u.RawQuery
			}
			if u.Fragment != "" {
				v += "#" + u.EscapedFragment()
			}
		}
	}
	if strings.HasPrefix(v, "/") && !strings.HasPrefix(v, "//") {
		return fmt.Sprintf("/proxy/%d%s", port, v)
	}
	return v
}

var frameAncestorsNone = regexp.MustCompile(`(?i)(frame-ancestors\s+)'none'`)

// responseHead: Location points back into /proxy/<port>/. A page that refuses to be framed
// at all (X-Frame-Options: DENY, CSP frame-ancestors 'none', as tkt's does) may still be
// framed by its own origin, which behind the proxy is copilot's: that is how the right
// pane shows it. Other sites still can't frame it.
func responseHead(head string, port int) []byte {
	lines := strings.Split(head, "\r\n")
	f := strings.Split(lines[0], " ")
	switching := len(f) > 1 && f[1] == "101"
	out := []string{lines[0]}
	for _, line := range lines[1:] {
		if line == "" {
			continue
		}
		k, v, _ := strings.Cut(line, ":")
		kl, v := strings.ToLower(strings.TrimSpace(k)), strings.TrimSpace(v)
		if !switching && (kl == "connection" || kl == "keep-alive") {
			continue
		}
		switch {
		case kl == "location":
			line = k + ": " + rewriteLocation(v, port)
		case kl == "x-frame-options" && strings.ToLower(v) == "deny":
			line = k + ": SAMEORIGIN"
		case kl == "content-security-policy":
			line = k + ": " + frameAncestorsNone.ReplaceAllString(v, "${1}'self'")
		}
		out = append(out, line)
	}
	if !switching {
		out = append(out, "Connection: close")
	}
	return latin1Bytes(strings.Join(out, "\r\n") + "\r\n\r\n")
}

func latin1Bytes(s string) []byte {
	out := make([]byte, 0, len(s))
	for _, r := range s {
		out = append(out, byte(r))
	}
	return out
}

func proxy(q *request) error {
	m := proxyURL.FindStringSubmatch(q.path)
	if m == nil {
		q.respond(404, []byte("not found"), "")
		return nil
	}
	port, _ := strconv.Atoi(m[1])
	query := ""
	if q.rawQuery != "" {
		query = "?" + q.rawQuery
	}
	if m[2] == "" { // relative URLs need the trailing slash
		q.respond(302, nil, "", header{"Location", fmt.Sprintf("/proxy/%d/%s", port, query)})
		return nil
	}
	target := theFleet.target(port)
	if target == nil {
		q.respond(404, []byte(fmt.Sprintf("port %d isn't served by any copilot app session", port)), "")
		return nil
	}
	if !sameOrigin(q) {
		q.respond(403, []byte("cross-origin request refused"), "")
		return nil
	}
	_, hasUpgrade := q.headers["upgrade"]
	upgrade := strings.Contains(strings.ToLower(q.headers["connection"]), "upgrade") && hasUpgrade
	host := fmt.Sprintf("%s:%d", target.Host, port)
	if strings.Contains(target.Host, ":") {
		host = fmt.Sprintf("[%s]:%d", target.Host, port)
	}
	lines := []string{fmt.Sprintf("%s %s%s HTTP/1.1", q.method, m[2], query), "Host: " + host}
	for _, h := range q.items {
		kl := strings.ToLower(h.k)
		if hopHeaders[kl] || replacedHeaders[kl] {
			continue
		}
		v := h.v
		if kl == "cookie" {
			if v = stripOurCookie(v); v == "" { // the app never sees copilot's token
				continue
			}
		}
		lines = append(lines, h.k+": "+v)
	}
	if _, ok := q.headers["origin"]; ok {
		lines = append(lines, "Origin: http://"+host)
	}
	if upgrade {
		lines = append(lines, "Upgrade: "+q.headers["upgrade"], "Connection: Upgrade")
	} else {
		lines = append(lines, "Connection: close")
	}
	if h, ok := q.headers["host"]; ok {
		lines = append(lines, "X-Forwarded-Host: "+h)
	}
	lines = append(lines, fmt.Sprintf("X-Forwarded-Prefix: /proxy/%d", port))
	up, err := net.DialTimeout("tcp", net.JoinHostPort(target.Host, strconv.Itoa(port)), 5*time.Second)
	if err != nil {
		q.respond(502, []byte(fmt.Sprintf("nothing answering on port %d", port)), "")
		return nil
	}
	defer up.Close()
	if _, err := up.Write(latin1Bytes(strings.Join(lines, "\r\n") + "\r\n\r\n")); err != nil {
		q.respond(502, []byte(fmt.Sprintf("bad response from port %d", port)), "")
		return nil
	}
	go func() { // the request body, or WebSocket frames
		io.Copy(up, q.r)
		if tc, ok := up.(*net.TCPConn); ok {
			tc.CloseWrite()
		}
	}()
	ur := bufio.NewReaderSize(up, maxHead)
	up.SetReadDeadline(time.Now().Add(120 * time.Second))
	var head bytes.Buffer
	for {
		line, err := ur.ReadSlice('\n')
		head.Write(line)
		if err != nil || head.Len() > maxHead {
			q.respond(502, []byte(fmt.Sprintf("bad response from port %d", port)), "")
			return nil
		}
		if bytes.HasSuffix(head.Bytes(), []byte("\r\n\r\n")) {
			break
		}
	}
	up.SetReadDeadline(time.Time{})
	h := strings.TrimSuffix(latin1(head.Bytes()), "\r\n\r\n")
	if _, err := q.conn.Write(responseHead(h, port)); err != nil {
		return nil
	}
	io.Copy(q.conn, ur)
	if tc, ok := q.conn.(*net.TCPConn); ok {
		tc.CloseWrite()
	}
	return nil
}

var _ sync.Mutex
