package conformance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/vuka-lang/ui/v2/live/host/conformance"
)

// client is a case's browser(s): cookie jars by name, live sockets by
// name.
type client struct {
	base    string
	jars    map[string]http.CookieJar
	sockets map[string]*socket
}

func newClient(base string) *client {
	return &client{base: base, jars: map[string]http.CookieJar{}, sockets: map[string]*socket{}}
}

func (c *client) close() {
	for _, s := range c.sockets {
		s.ws.CloseNow()
	}
}

func (c *client) http(browser string) *http.Client {
	if browser == "" {
		browser = "main"
	}
	j, ok := c.jars[browser]
	if !ok {
		j, _ = cookiejar.New(nil)
		c.jars[browser] = j
	}
	return &http.Client{
		Jar:           j,
		Timeout:       30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func timeout(s conformance.Step) time.Duration {
	if s.Timeout > 0 {
		return time.Duration(s.Timeout) * time.Millisecond
	}
	return 10 * time.Second
}

func (c *client) step(ctx context.Context, s conformance.Step) error {
	switch {
	case s.Get != "":
		return c.request(ctx, s, conformance.Request{Method: "GET", Path: s.Get, Headers: map[string]string{"Accept": "text/html"}})
	case s.Request != nil:
		return c.request(ctx, s, *s.Request)
	case s.Join != "":
		return c.join(ctx, s)
	case s.Event != "":
		sock := c.sockets[s.On]
		kind := s.Kind
		if kind == "" {
			kind = "click"
			if s.Form != nil {
				kind = "submit"
			}
		}
		target := s.Target
		if s.TargetIn != "" {
			re, err := regexp.Compile(s.TargetIn)
			if err != nil {
				return err
			}
			m := re.FindStringSubmatch(sock.html)
			if len(m) < 2 {
				return fmt.Errorf("no target %s in the page:\n  %s", s.TargetIn, clip(sock.html))
			}
			target = m[1]
		}
		if target == "" {
			target = sock.id + ":" + s.Event
		}
		m := map[string]any{"type": "event", "target": target, "event": kind}
		if s.Args != nil {
			m["args"] = s.Args
		}
		if s.Form != nil {
			m["form"] = s.Form
		}
		if s.Value != nil {
			m["value"] = *s.Value
		}
		return sock.call(ctx, m, s)
	case s.Navigate != "":
		m := map[string]any{"type": "navigate", "url": s.Navigate}
		if s.Patch {
			m["patch"] = true
		}
		return c.sockets[s.On].call(ctx, m, s)
	case s.Until != "":
		return c.sockets[s.On].until(ctx, s)
	case s.Send != nil:
		return c.sockets[s.On].send(s.Send)
	case s.Close != "":
		c.sockets[s.Close].ws.Close(websocket.StatusNormalClosure, "")
		delete(c.sockets, s.Close)
		return nil
	case s.Upload != nil:
		return c.upload(ctx, s)
	case s.Burst != nil:
		return c.sockets[s.Burst.On].burst(ctx, *s.Burst, timeout(s))
	case s.Wait > 0:
		select {
		case <-time.After(time.Duration(s.Wait) * time.Millisecond):
		case <-ctx.Done():
		}
		return ctx.Err()
	}
	return errors.New("a step doing nothing")
}

// request sends r and checks the answer: its status, headers and body.
func (c *client) request(ctx context.Context, s conformance.Step, r conformance.Request) error {
	var body io.Reader
	ctype := r.Type
	switch {
	case r.JSON != nil:
		b, _ := json.Marshal(r.JSON)
		body = bytes.NewReader(b)
		if ctype == "" {
			ctype = "application/json"
		}
	case r.Text != nil:
		body = strings.NewReader(*r.Text)
		if ctype == "" {
			ctype = "text/plain; charset=utf-8"
		}
	case r.Size > 0:
		body = bytes.NewReader(bytes.Repeat([]byte("x"), r.Size))
		if ctype == "" {
			ctype = "application/octet-stream"
		}
	}
	ctx, cancel := context.WithTimeout(ctx, timeout(s))
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, r.Method, c.base+r.Path, body)
	if err != nil {
		return err
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	if r.Method != "GET" && r.Method != "HEAD" {
		req.Header.Set("Origin", c.base)
	}
	for k, v := range r.Headers {
		req.Header.Set(k, v)
	}
	res, err := c.http(s.Browser).Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return checkHTTP(s.Expect, res, string(b))
}

func checkHTTP(e conformance.Expect, res *http.Response, body string) error {
	var errs []string
	if e.Status != 0 && res.StatusCode != e.Status {
		errs = append(errs, fmt.Sprintf("status: want %d, got %d", e.Status, res.StatusCode))
	}
	if e.Location != "" && res.Header.Get("Location") != e.Location {
		errs = append(errs, fmt.Sprintf("Location: want %q, got %q", e.Location, res.Header.Get("Location")))
	}
	for k, v := range e.Headers {
		got, ok := res.Header[http.CanonicalHeaderKey(k)]
		switch {
		case v == "-" && ok:
			errs = append(errs, fmt.Sprintf("%s: want none, got %q", k, got))
		case v == "*" && !ok:
			errs = append(errs, fmt.Sprintf("%s: want one, got none", k))
		case v != "*" && v != "-" && res.Header.Get(k) != v:
			errs = append(errs, fmt.Sprintf("%s: want %q, got %q", k, v, res.Header.Get(k)))
		}
	}
	if e.JSON != nil {
		var got any
		if err := json.Unmarshal([]byte(body), &got); err != nil {
			errs = append(errs, fmt.Sprintf("body: want JSON %s, got %q", js(e.JSON), clip(body)))
		} else if !reflect.DeepEqual(norm(e.JSON), got) {
			errs = append(errs, fmt.Sprintf("body:\n  want %s\n  got  %s", js(e.JSON), js(got)))
		}
	}
	errs = append(errs, checkText("body", body, e.Contains, e.Absent)...)
	if e.Length != nil && len(body) != *e.Length {
		errs = append(errs, fmt.Sprintf("body: want %d bytes, got %d", *e.Length, len(body)))
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "\n"))
	}
	return nil
}

// checkText checks that text holds each of contains and none of absent.
func checkText(what, text string, contains, absent []string) []string {
	var errs []string
	for _, want := range contains {
		if !strings.Contains(text, want) {
			errs = append(errs, fmt.Sprintf("%s: want it to hold %q, got:\n%s", what, want, nearest(text, want)))
		}
	}
	for _, not := range absent {
		if strings.Contains(text, not) {
			errs = append(errs, fmt.Sprintf("%s: want it without %q, got:\n%s", what, not, nearest(text, not)))
		}
	}
	return errs
}

// nearest is the part of text a missing want most likely is: around its
// longest prefix found, else text clipped.
func nearest(text, want string) string {
	for n := len(want); n >= 4; n-- {
		if i := strings.Index(text, want[:n]); i >= 0 {
			lo, hi := max(0, i-120), min(len(text), i+n+240)
			return "  …" + text[lo:hi] + "…"
		}
	}
	return "  " + clip(text)
}

func clip(s string) string {
	if len(s) > 1500 {
		return s[:1500] + "…"
	}
	return s
}

func js(v any) string { return plainJSON(v) }

// norm is v as JSON decodes it (numbers float64).
func norm(v any) any {
	b, _ := json.Marshal(v)
	var out any
	json.Unmarshal(b, &out)
	return out
}

var (
	tokenRe    = regexp.MustCompile(`data-vk-token="([^"]+)"`)
	instanceRe = regexp.MustCompile(`data-vk-id="(c\d+)"`)
)

// socket is a joined live page.
type socket struct {
	ws   *websocket.Conn
	id   string // the page's instance
	page string // the markup of its HTTP load
	html string // its join's render
	ref  int
	v2   bool     // joined with protocol v2: its replies are trees, checked as JSON text
	seen []string // the messages read, for a failure's report
}

func (c *client) join(ctx context.Context, s conformance.Step) error {
	hc := c.http(s.Browser)
	ctx2, cancel := context.WithTimeout(ctx, timeout(s))
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx2, "GET", c.base+s.Join, nil)
	req.Header.Set("Accept", "text/html")
	res, err := hc.Do(req)
	if err != nil {
		return err
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	page := string(b)
	tok := tokenRe.FindStringSubmatch(page)
	if res.StatusCode != 200 || tok == nil {
		return fmt.Errorf("GET %s: %d, not a live page:\n  %s", s.Join, res.StatusCode, clip(page))
	}
	u, _ := url.Parse(c.base + "/_vuka/live?t=" + url.QueryEscape(tok[1]))
	h := http.Header{"Origin": {c.base}}
	for _, ck := range hc.Jar.Cookies(u) {
		h.Add("Cookie", ck.Name+"="+ck.Value)
	}
	u.Scheme = "ws"
	ws, _, err := websocket.Dial(ctx2, u.String(), &websocket.DialOptions{HTTPHeader: h})
	if err != nil {
		return fmt.Errorf("the live socket: %v", err)
	}
	ws.SetReadLimit(64 << 20)
	sock := &socket{ws: ws, page: page, ref: 1, v2: s.V2}
	if m := instanceRe.FindStringSubmatch(page); m != nil {
		sock.id = m[1]
	}
	c.sockets[s.As] = sock
	join := map[string]any{"type": "join", "ref": 1}
	if s.V2 {
		join["v"], join["ext"] = 2, []string{"stream"}
	}
	if err := sock.send(join); err != nil {
		return err
	}
	m, raw, err := sock.reply(ctx, 1, timeout(s))
	if err != nil {
		return err
	}
	if m.Type != "render" {
		return fmt.Errorf("join: want a render, got %s", raw)
	}
	sock.html = m.markup()
	if s.V2 {
		sock.html = page
	}
	if sock.id == "" {
		if mm := instanceRe.FindStringSubmatch(sock.html); mm != nil {
			sock.id = mm[1]
		}
	}
	if errs := checkText("the join's render", sock.html, s.Contains, s.Absent); len(errs) > 0 {
		return errors.New(strings.Join(errs, "\n"))
	}
	return nil
}

// message is a server message, the fields a case reads.
type message struct {
	Type    string `json:"type"`
	Ref     int    `json:"ref"`
	HTML    string `json:"html"`
	Updates []struct {
		HTML string `json:"html"`
	} `json:"updates"`
	Error  string          `json:"error"`
	Result json.RawMessage `json:"result"`
	URL    string          `json:"url"`
}

// markup is the markup the message carries.
func (m *message) markup() string {
	var b strings.Builder
	b.WriteString(m.HTML)
	for _, u := range m.Updates {
		b.WriteString(u.HTML)
	}
	return b.String()
}

func (s *socket) send(m map[string]any) error {
	b, _ := json.Marshal(m)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return s.ws.Write(ctx, websocket.MessageText, b)
}

func (s *socket) read(ctx context.Context, wait time.Duration) (*message, string, error) {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	_, b, err := s.ws.Read(ctx)
	if err != nil {
		return nil, "", err
	}
	s.seen = append(s.seen, clip(string(b)))
	var m message
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, "", fmt.Errorf("a message that isn't JSON: %q", b)
	}
	return &m, string(b), nil
}

// reply reads until the reply to ref (broadcasts skipped).
func (s *socket) reply(ctx context.Context, ref int, wait time.Duration) (*message, string, error) {
	deadline := time.Now().Add(wait)
	for {
		m, raw, err := s.read(ctx, time.Until(deadline))
		if err != nil {
			return nil, "", fmt.Errorf("no reply to ref %d: %v%s", ref, err, s.lately())
		}
		if m.Ref == ref {
			return m, raw, nil
		}
	}
}

func (s *socket) lately() string {
	if len(s.seen) == 0 {
		return " (no message came)"
	}
	n := s.seen
	if len(n) > 5 {
		n = n[len(n)-5:]
	}
	return "\n  the last messages:\n  " + strings.Join(n, "\n  ")
}

// call sends m with the next ref and checks its reply against s's
// expectations.
func (s *socket) call(ctx context.Context, m map[string]any, st conformance.Step) error {
	s.ref++
	m["ref"] = s.ref
	if err := s.send(m); err != nil {
		return err
	}
	r, raw, err := s.reply(ctx, s.ref, timeout(st))
	if err != nil {
		return err
	}
	return checkReply(st.Expect, r, raw, s.v2)
}

func checkReply(e conformance.Expect, m *message, raw string, v2 bool) error {
	var errs []string
	switch {
	case e.Error == "" && m.Error != "":
		errs = append(errs, fmt.Sprintf("want no error, got %q", m.Error))
	case e.Error == "*" && m.Error == "":
		errs = append(errs, fmt.Sprintf("want an error, got %s", clip(raw)))
	case e.Error != "" && e.Error != "*" && !strings.Contains(m.Error, e.Error):
		errs = append(errs, fmt.Sprintf("error: want it to hold %q, got %q", e.Error, m.Error))
	}
	if e.Redirect != "" && (m.Type != "redirect" || m.URL != e.Redirect) {
		errs = append(errs, fmt.Sprintf("want a redirect to %q, got %s", e.Redirect, clip(raw)))
	}
	if e.Result != nil {
		var got any
		json.Unmarshal(m.Result, &got)
		if !reflect.DeepEqual(norm(e.Result), got) {
			errs = append(errs, fmt.Sprintf("result:\n  want %s\n  got  %s", js(e.Result), string(m.Result)))
		}
	}
	if v2 {
		errs = append(errs, checkText("the reply", raw, e.Contains, e.Absent)...)
	} else if errs2 := checkText("the reply's markup", m.markup(), e.Contains, e.Absent); len(errs2) > 0 {
		if m.markup() == "" {
			errs2 = append(errs2, "the reply carries no markup: "+clip(raw))
		}
		errs = append(errs, errs2...)
	}
	errs = append(errs, checkText("the reply", raw, e.Raw, nil)...)
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "\n"))
	}
	return nil
}

// until reads messages until one meets st: its markup holds st.Until
// and meets st's other expectations. Messages that don't are skipped, so
// the step waits for the page to show something, whatever came first.
func (s *socket) until(ctx context.Context, st conformance.Step) error {
	deadline := time.Now().Add(timeout(st))
	e := st.Expect
	e.Contains = append([]string{st.Until}, e.Contains...)
	for {
		m, raw, err := s.read(ctx, time.Until(deadline))
		if err != nil {
			return fmt.Errorf("no message holding %q (and the step's other expectations): %v%s", st.Until, err, s.lately())
		}
		if checkReply(e, m, raw, s.v2) == nil {
			return nil
		}
	}
}

// burst sends b.Count events at once and reads their replies, in order.
func (s *socket) burst(ctx context.Context, b conformance.Burst, wait time.Duration) error {
	first := s.ref + 1
	for i := 0; i < b.Count; i++ {
		s.ref++
		m := map[string]any{"type": "event", "ref": s.ref, "target": s.id + ":" + b.Event, "event": "click"}
		if b.Args != nil {
			m["args"] = b.Args
		}
		if err := s.send(m); err != nil {
			return err
		}
	}
	deadline := time.Now().Add(wait)
	next := first
	for next <= s.ref {
		m, raw, err := s.read(ctx, time.Until(deadline))
		if err != nil {
			return fmt.Errorf("reply %d of %d: %v%s", next-first+1, b.Count, err, s.lately())
		}
		if m.Ref == 0 {
			continue
		}
		if m.Ref != next {
			return fmt.Errorf("replies out of order: want ref %d, got %s", next, clip(raw))
		}
		want := strings.ReplaceAll(b.Each, "{n}", strconv.Itoa(b.From+next-first))
		if m.Error != "" || !strings.Contains(m.markup(), want) {
			return fmt.Errorf("reply to event %d: want %q, got %s", next-first+1, want, clip(raw))
		}
		next++
	}
	return nil
}

var ticketRe = regexp.MustCompile(`name="_vk_upload\.([A-Za-z0-9_]+)"[^>]*value="([^"]+)"`)

// upload sends a file to a socket's page's upload field, as the browser
// runtime does: the field's ticket and the file's name in headers, the
// file the body.
func (c *client) upload(ctx context.Context, st conformance.Step) error {
	u := st.Upload
	sock := c.sockets[u.On]
	ticket := ""
	for _, html := range []string{sock.html, sock.page} {
		for _, m := range ticketRe.FindAllStringSubmatch(html, -1) {
			if m[1] == u.Field && ticket == "" {
				ticket = m[2]
			}
		}
	}
	if ticket == "" {
		return fmt.Errorf("no ticket for the upload field %s in the page:\n  %s", u.Field, clip(sock.html))
	}
	ctx, cancel := context.WithTimeout(ctx, timeout(st))
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "POST", c.base+"/_vuka/upload", strings.NewReader(u.Data))
	req.Header.Set("Vk-Upload", strings.ReplaceAll(ticket, "&#43;", "+"))
	req.Header.Set("Vk-Upload-Name", u.Name)
	req.Header.Set("Origin", c.base)
	if u.Type != "" {
		req.Header.Set("Content-Type", u.Type)
	}
	res, err := c.http(st.Browser).Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return checkHTTP(st.Expect, res, string(b))
}
