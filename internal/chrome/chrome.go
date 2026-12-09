// Package chrome drives a headless Chrome over the DevTools protocol, for the
// tests of live pages: open pages, click, type, press keys and evaluate
// JavaScript. It is a small hand-written client over the WebSocket library
// the framework already uses.
package chrome

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/vuka-lang/web/v2/internal/testenv"
)

// Timeout bounds every call and wait.
var Timeout = 10 * time.Second

// StartTimeout bounds Chrome's start, until it has written its DevTools
// port: a first start on a busy machine (a CI runner running every
// package's tests at once) takes longer than a call does.
var StartTimeout = 60 * time.Second

// Find returns a Chrome or Chromium binary: $VUKA_CHROME, then the usual
// install locations and PATH names; "" when there is none.
func Find() string {
	if p := os.Getenv("VUKA_CHROME"); p != "" {
		return p
	}
	if runtime.GOOS == "darwin" {
		for _, p := range []string{"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome", "/Applications/Chromium.app/Contents/MacOS/Chromium"} {
			if _, err := os.Stat(p); err == nil {
				return p
			}
		}
	}
	for _, n := range []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser", "chrome"} {
		if p, err := exec.LookPath(n); err == nil {
			return p
		}
	}
	return ""
}

// Browser is a running headless Chrome.
type Browser struct {
	t    testing.TB
	cmd  *exec.Cmd
	dir  string
	ws   *websocket.Conn
	ctx  context.Context
	stop context.CancelFunc

	mu      sync.Mutex
	next    int
	pending map[int]chan message
	front   *Page // the tab in front
	done    bool  // closing: no more failures reported

	exited  chan struct{} // closed when Chrome's process has ended
	exitErr error         // how it ended
	stderr  tailBuffer    // the end of what it wrote to stderr
}

// tailBuffer keeps the last 4KB written to it.
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if n := len(t.buf) - 4096; n > 0 {
		t.buf = t.buf[n:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(string(t.buf))
}

type message struct {
	ID        int             `json:"id,omitempty"`
	Method    string          `json:"method,omitempty"`
	Params    any             `json:"params,omitempty"`
	SessionID string          `json:"sessionId,omitempty"`
	Result    json.RawMessage `json:"result,omitempty"`
	Error     *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// Launch starts Chrome for the test, closed when it ends; it skips the test
// when there is no Chrome (fails it under CI).
func Launch(t testing.TB) *Browser {
	t.Helper()
	bin := Find()
	if bin == "" {
		testenv.Needs(t, "no Chrome found (set VUKA_CHROME)")
	}
	dir, err := os.MkdirTemp("", "vuka-chrome-")
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"--headless=new", "--disable-gpu", "--no-first-run", "--no-default-browser-check",
		"--disable-extensions", "--disable-background-networking", "--remote-debugging-port=0",
		"--user-data-dir=" + dir, "about:blank"}
	if runtime.GOOS == "linux" && os.Geteuid() == 0 {
		args = append(args, "--no-sandbox")
	}
	ctx, stop := context.WithCancel(context.Background())
	b := &Browser{t: t, cmd: exec.Command(bin, args...), dir: dir, ctx: ctx, stop: stop, pending: map[int]chan message{}, exited: make(chan struct{})}
	b.cmd.Stderr = &b.stderr
	if err := b.cmd.Start(); err != nil {
		os.RemoveAll(dir)
		testenv.Needs(t, "starting Chrome (%s): %v", bin, err)
	}
	go func() { b.exitErr = b.cmd.Wait(); close(b.exited) }()
	t.Cleanup(b.close)
	addr, err := b.devtools()
	if err != nil {
		t.Fatal(err)
	}
	dctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	if b.ws, _, err = websocket.Dial(dctx, addr, nil); err != nil {
		t.Fatal(err)
	}
	b.ws.SetReadLimit(64 << 20)
	go b.read()
	return b
}

// devtools waits for Chrome to write its DevTools port and path, up to
// StartTimeout; a Chrome that ends first fails at once, with what it said.
func (b *Browser) devtools() (string, error) {
	end := time.Now().Add(StartTimeout)
	for {
		if addr := devtoolsAddr(b.dir); addr != "" {
			return addr, nil
		}
		select {
		case <-b.exited:
			return "", fmt.Errorf("chrome ended before it wrote its DevTools port (%v): %s", b.exitErr, b.stderr.String())
		case <-time.After(50 * time.Millisecond):
		}
		if time.Now().After(end) {
			return "", fmt.Errorf("chrome: no DevTools port after %v (%s): %s", StartTimeout, b.cmd.Path, b.stderr.String())
		}
	}
}

// devtoolsAddr is the DevTools address Chrome wrote into dir, "" before it
// has.
func devtoolsAddr(dir string) string {
	f, err := os.Open(filepath.Join(dir, "DevToolsActivePort"))
	if err != nil {
		return ""
	}
	defer f.Close()
	var lines []string
	for sc := bufio.NewScanner(f); sc.Scan(); {
		lines = append(lines, strings.TrimSpace(sc.Text()))
	}
	if len(lines) >= 2 && lines[1] != "" {
		return "ws://127.0.0.1:" + lines[0] + lines[1]
	}
	return ""
}

func (b *Browser) read() {
	for {
		_, data, err := b.ws.Read(b.ctx)
		if err != nil {
			b.mu.Lock()
			for id, ch := range b.pending {
				close(ch)
				delete(b.pending, id)
			}
			b.mu.Unlock()
			return
		}
		var m message
		if json.Unmarshal(data, &m) == nil && m.Method == "Runtime.bindingCalled" {
			b.bindingCalled(m.Params)
			continue
		}
		if json.Unmarshal(data, &m) == nil && m.ID != 0 {
			b.mu.Lock()
			if ch := b.pending[m.ID]; ch != nil {
				delete(b.pending, m.ID)
				ch <- m
			}
			b.mu.Unlock()
		}
	}
}

func (b *Browser) call(session, method string, params, out any) error {
	return b.callWithin(Timeout, session, method, params, out)
}

func (b *Browser) callWithin(d time.Duration, session, method string, params, out any) error {
	b.mu.Lock()
	b.next++
	id, ch := b.next, make(chan message, 1)
	b.pending[id] = ch
	b.mu.Unlock()
	data, _ := json.Marshal(message{ID: id, Method: method, Params: params, SessionID: session})
	ctx, cancel := context.WithTimeout(b.ctx, d)
	defer cancel()
	if err := b.ws.Write(ctx, websocket.MessageText, data); err != nil {
		return err
	}
	select {
	case m, ok := <-ch:
		switch {
		case !ok:
			return errors.New("chrome: closed")
		case m.Error != nil:
			return fmt.Errorf("%s: %s", method, m.Error.Message)
		case out != nil:
			return json.Unmarshal(m.Result, out)
		}
		return nil
	case <-ctx.Done():
		b.mu.Lock()
		delete(b.pending, id)
		b.mu.Unlock()
		return fmt.Errorf("%s: %w", method, ctx.Err())
	}
}

// bindingCalled fails the test on a page's report that its frame-scoped
// morph differs from the whole one (live.js's verify mode).
func (b *Browser) bindingCalled(params any) {
	p, _ := params.(map[string]any)
	if p == nil || p["name"] != verifyBinding {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.done {
		b.t.Errorf("chrome: live.js verify: %v", p["payload"])
	}
}

// verifyBinding is the function live.js's verify mode calls with what a
// frame-scoped morph got wrong; VUKA_MORPH_VERIFY=0 turns the mode off.
const verifyBinding = "__vkVerifyFail"

const verifyMode = `window.__vkVerify = true`

func (b *Browser) close() {
	b.mu.Lock()
	b.done = true
	b.mu.Unlock()
	if b.ws != nil {
		b.call("", "Browser.close", nil, nil)
		b.ws.CloseNow()
	}
	b.stop()
	select {
	case <-b.exited:
	case <-time.After(3 * time.Second):
		b.cmd.Process.Kill()
		<-b.exited
	}
	os.RemoveAll(b.dir)
}

// Page is a tab.
type Page struct {
	b       *Browser
	session string
	target  string
}

// Open opens url in a new tab and waits for the page to be live.
func (b *Browser) Open(url string) *Page {
	b.t.Helper()
	return b.open(url, `document.documentElement.dataset.vkState === "connected"`)
}

// Visit opens url in a new tab and waits for it to load and its runtime to
// run: a page that never connects (one with only JS commands).
func (b *Browser) Visit(url string) *Page {
	b.t.Helper()
	return b.open(url, `document.readyState === "complete" && window.vuka`)
}

// Load opens url in a new tab and waits for it to load: a page without
// Vuka's runtime (a login form, a single-page app).
func (b *Browser) Load(url string) *Page {
	b.t.Helper()
	return b.open(url, `document.readyState === "complete"`)
}

// Start opens url in a new tab, scripts run first in each document it
// loads, and returns once ready is true: what a page shows while it is
// still loading.
func (b *Browser) Start(url, ready string, scripts ...string) *Page {
	b.t.Helper()
	return b.open(url, ready, scripts...)
}

func (b *Browser) open(url, ready string, scripts ...string) *Page {
	b.t.Helper()
	var target struct {
		TargetID string `json:"targetId"`
	}
	var attached struct {
		SessionID string `json:"sessionId"`
	}
	if err := b.call("", "Target.createTarget", map[string]any{"url": "about:blank"}, &target); err != nil {
		b.t.Fatal(err)
	}
	if err := b.call("", "Target.attachToTarget", map[string]any{"targetId": target.TargetID, "flatten": true}, &attached); err != nil {
		b.t.Fatal(err)
	}
	p := &Page{b, attached.SessionID, target.TargetID}
	p.must("Page.enable", nil, nil)
	p.must("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": wireCounter}, nil)
	if os.Getenv("VUKA_MORPH_VERIFY") != "0" {
		p.must("Runtime.enable", nil, nil)
		p.must("Runtime.addBinding", map[string]any{"name": verifyBinding}, nil)
		p.must("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": verifyMode}, nil)
	}
	for _, s := range scripts {
		p.must("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": s}, nil)
	}
	p.must("Page.navigate", map[string]any{"url": url}, nil)
	p.Wait(ready)
	return p
}

// wireCounter counts the payload bytes of the page's WebSocket messages.
const wireCounter = `(() => {
	const W = window.WebSocket, n = window.__wire = { in: 0, out: 0, msgs: 0, sockets: [] };
	const size = (d) => typeof d === "string" ? new TextEncoder().encode(d).length : d.byteLength || d.size || 0;
	window.WebSocket = class extends W {
		constructor(...a) { super(...a); n.sockets.push(this); this.addEventListener("message", (e) => { n.in += size(e.data); n.msgs++; }); }
		send(d) { n.out += size(d); super.send(d); }
	};
})()`

// Drop closes the page's WebSockets from the page's side, as a lost
// connection does.
func (p *Page) Drop() {
	p.b.t.Helper()
	if err := p.Eval(`window.__wire.sockets.forEach((s) => s.close(4000, "dropped"))`, nil); err != nil {
		p.b.t.Fatal(err)
	}
}

// Wire is what the page's WebSockets carried so far: payload bytes received
// and sent (before any compression), and messages received.
type Wire struct{ In, Out, Msgs int }

// Wire reads the page's WebSocket counters.
func (p *Page) Wire() Wire {
	p.b.t.Helper()
	var w Wire
	if err := p.Eval(`({in: __wire.in, out: __wire.out, msgs: __wire.msgs})`, &w); err != nil {
		p.b.t.Fatal(err)
	}
	return w
}

func (p *Page) must(method string, params, out any) {
	p.b.t.Helper()
	if err := p.b.call(p.session, method, params, out); err != nil {
		p.b.t.Fatal(err)
	}
}

// Eval evaluates a JavaScript expression (awaiting a promise) and decodes its
// value into out, when not nil.
func (p *Page) Eval(js string, out any) error { return p.eval(Timeout, js, out) }

func (p *Page) eval(d time.Duration, js string, out any) error {
	var r struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		Exception *struct {
			Text      string `json:"text"`
			Exception struct {
				Description string `json:"description"`
			} `json:"exception"`
		} `json:"exceptionDetails"`
	}
	if err := p.b.callWithin(d, p.session, "Runtime.evaluate", map[string]any{"expression": js, "returnByValue": true, "awaitPromise": true}, &r); err != nil {
		return err
	}
	if r.Exception != nil {
		return fmt.Errorf("%s: %s %s", js, r.Exception.Text, r.Exception.Exception.Description)
	}
	if out != nil && len(r.Result.Value) > 0 {
		return json.Unmarshal(r.Result.Value, out)
	}
	return nil
}

// Wait waits for a JavaScript expression to be true.
func (p *Page) Wait(js string) {
	p.b.t.Helper()
	var last error
	for end := time.Now().Add(Timeout); time.Now().Before(end); time.Sleep(25 * time.Millisecond) {
		var ok bool
		if last = p.eval(time.Second, "!!("+js+")", &ok); last == nil && ok {
			return
		}
	}
	var html string
	p.Eval("document.body.outerHTML", &html)
	p.b.t.Fatalf("chrome: waiting for %s: %v\n%s", js, last, html)
}

// Text is the text of the first element matching a CSS selector.
func (p *Page) Text(sel string) string {
	p.b.t.Helper()
	var s string
	if err := p.Eval(fmt.Sprintf(`(document.querySelector(%q) || {}).textContent || ""`, sel), &s); err != nil {
		p.b.t.Fatal(err)
	}
	return s
}

// WaitText waits for the element matching sel to have the text want.
func (p *Page) WaitText(sel, want string) {
	p.b.t.Helper()
	p.Wait(fmt.Sprintf(`(document.querySelector(%q) || {}).textContent === %q`, sel, want))
}

// Click clicks the middle of the element matching sel with the mouse.
func (p *Page) Click(sel string) {
	p.b.t.Helper()
	p.ClickElement(fmt.Sprintf(`document.querySelector(%q)`, sel))
}

// ClickElement clicks the element a JavaScript expression gives, in its
// middle. One partly outside the viewport is clicked as a person does: the
// pointer moves onto its visible part first, and the click waits for it to
// stop moving, so one that slides in on hover (the toolbar's handle) is
// clicked where it lands.
func (p *Page) ClickElement(expr string) {
	p.b.t.Helper()
	p.Wait(expr)
	p.front()
	// The centre of the element's part in the viewport, its box as a key.
	js := fmt.Sprintf(`(() => { const el = %s; el.scrollIntoView({block: "center"});
		const r = el.getBoundingClientRect();
		const x0 = Math.max(r.left, 0), x1 = Math.min(r.right, innerWidth), y0 = Math.max(r.top, 0), y1 = Math.min(r.bottom, innerHeight);
		return {X: (x0 + x1) / 2, Y: (y0 + y1) / 2, Box: [r.left, r.top, r.width, r.height].join(","),
			Out: r.left < 0 || r.top < 0 || r.right > innerWidth || r.bottom > innerHeight}; })()`, expr)
	var at struct {
		X, Y float64
		Box  string
		Out  bool
	}
	if err := p.Eval(js, &at); err != nil {
		p.b.t.Fatal(err)
	}
	for end := time.Now().Add(Timeout); at.Out; {
		p.must("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": at.X, "y": at.Y}, nil)
		time.Sleep(50 * time.Millisecond)
		prev := at.Box
		if err := p.Eval(js, &at); err != nil {
			p.b.t.Fatal(err)
		}
		if at.Box == prev || time.Now().After(end) {
			break
		}
	}
	for _, typ := range []string{"mouseMoved", "mousePressed", "mouseReleased"} {
		p.must("Input.dispatchMouseEvent", map[string]any{"type": typ, "x": at.X, "y": at.Y, "button": "left", "clickCount": 1}, nil)
	}
}

// Hover moves the pointer onto the middle of the element sel names.
func (p *Page) Hover(sel string) {
	p.b.t.Helper()
	p.HoverElement(fmt.Sprintf(`document.querySelector(%q)`, sel))
}

// HoverElement moves the pointer onto the middle of the element a
// JavaScript expression gives.
func (p *Page) HoverElement(expr string) {
	p.b.t.Helper()
	p.Wait(expr)
	p.front()
	var at struct{ X, Y float64 }
	if err := p.Eval(fmt.Sprintf(`(() => { const el = %s; el.scrollIntoView({block: "center"});
		const r = el.getBoundingClientRect(); return {X: r.left + r.width / 2, Y: r.top + r.height / 2}; })()`, expr), &at); err != nil {
		p.b.t.Fatal(err)
	}
	p.must("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": at.X, "y": at.Y}, nil)
}

// Screenshot saves a PNG of the page's viewport at path.
func (p *Page) Screenshot(path string) {
	p.b.t.Helper()
	p.front()
	var shot struct {
		Data string `json:"data"`
	}
	p.must("Page.captureScreenshot", map[string]any{"format": "png"}, &shot)
	b, err := base64.StdEncoding.DecodeString(shot.Data)
	if err == nil {
		err = os.WriteFile(path, b, 0o644)
	}
	if err != nil {
		p.b.t.Fatal(err)
	}
}

// Viewport sets the page's size in CSS pixels, and whether it prefers a
// dark color scheme.
func (p *Page) Viewport(width, height int, dark bool) {
	p.b.t.Helper()
	p.must("Emulation.setDeviceMetricsOverride", map[string]any{"width": width, "height": height, "deviceScaleFactor": 1, "mobile": false}, nil)
	scheme := "light"
	if dark {
		scheme = "dark"
	}
	p.must("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": scheme}}}, nil)
}

// Type focuses the element matching sel and types text into it.
func (p *Page) Type(sel, text string) {
	p.b.t.Helper()
	p.Click(sel)
	for _, r := range text {
		p.must("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "text": string(r)}, nil)
		p.must("Input.dispatchKeyEvent", map[string]any{"type": "keyUp"}, nil)
	}
}

// front brings the page's tab to the front: input to a background tab waits
// for a frame it doesn't get.
func (p *Page) front() {
	if p.b.front != p {
		p.b.front = p
		if err := p.b.call("", "Target.activateTarget", map[string]any{"targetId": p.target}, nil); err != nil {
			p.b.t.Fatal(err)
		}
	}
}

// Press presses a key: "Enter", "Escape", …
func (p *Page) Press(key string) {
	p.b.t.Helper()
	p.front()
	down := map[string]any{"type": "keyDown", "key": key, "code": key}
	up := map[string]any{"type": "keyUp", "key": key, "code": key}
	switch key {
	case "Enter":
		down["text"], down["windowsVirtualKeyCode"] = "\r", 13
	case "Escape":
		down["windowsVirtualKeyCode"], up["windowsVirtualKeyCode"] = 27, 27
	}
	p.must("Input.dispatchKeyEvent", down, nil)
	p.must("Input.dispatchKeyEvent", up, nil)
}

// Keys types text into the element with the focus, a key press a
// character, as a person types: the page sees each keydown first.
func (p *Page) Keys(text string) {
	p.b.t.Helper()
	p.front()
	for _, r := range text {
		k := string(r)
		p.must("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": k, "text": k, "unmodifiedText": k}, nil)
		p.must("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": k}, nil)
	}
}

// Key presses key with modifiers held — "ctrl", "shift", "alt", "meta" —
// in the element with the focus: Key("Enter", "meta"), Key("p", "ctrl",
// "shift"), Key(" ", "ctrl").
func (p *Page) Key(key string, mods ...string) {
	p.b.t.Helper()
	p.front()
	m := 0
	for _, x := range mods {
		m |= map[string]int{"alt": 1, "ctrl": 2, "meta": 4, "shift": 8}[x]
	}
	code, vk := key, 0
	switch {
	case key == " ":
		code, vk = "Space", 32
	case key == "Enter":
		vk = 13
	case key == "Escape":
		vk = 27
	case key == "Tab":
		vk = 9
	case key == "Backspace":
		vk = 8
	case key == "ArrowDown":
		vk = 40
	case key == "ArrowUp":
		vk = 38
	case len(key) == 1 && key[0] >= 'a' && key[0] <= 'z':
		code, vk = "Key"+strings.ToUpper(key), int(key[0]-'a'+'A')
	case len(key) == 1 && key[0] >= 'A' && key[0] <= 'Z':
		code, vk = "Key"+key, int(key[0])
	}
	down := map[string]any{"type": "rawKeyDown", "key": key, "code": code, "windowsVirtualKeyCode": vk, "modifiers": m}
	if m&^8 == 0 && (len(key) == 1 || key == "Enter") {
		text := key
		if key == "Enter" {
			text = "\r"
		}
		down["type"], down["text"] = "keyDown", text
	}
	p.must("Input.dispatchKeyEvent", down, nil)
	p.must("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": key, "code": code, "windowsVirtualKeyCode": vk, "modifiers": m}, nil)
}

// MouseAt moves the pointer to x, y of the viewport.
func (p *Page) MouseAt(x, y float64) {
	p.b.t.Helper()
	p.front()
	p.must("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": x, "y": y}, nil)
}

// Front brings the page's tab to the front, where it renders frames:
// what its IntersectionObservers and animation frames wait for.
func (p *Page) Front() {
	p.b.t.Helper()
	p.front()
}

// Compose starts or updates an input method's composition of text in the
// element with the focus (compositionstart, compositionupdate, input
// events), the caret at its end; Commit ends it.
func (p *Page) Compose(text string) error {
	p.front()
	n := len([]rune(text))
	return p.b.call(p.session, "Input.imeSetComposition", map[string]any{"text": text, "selectionStart": n, "selectionEnd": n}, nil)
}

// Commit ends a composition, inserting text (compositionend).
func (p *Page) Commit(text string) {
	p.b.t.Helper()
	p.front()
	p.must("Input.insertText", map[string]any{"text": text}, nil)
}
