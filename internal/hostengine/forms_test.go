package hostengine

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/ui/v2/live/host/hosttest"
	"github.com/vuka-lang/web/v2/internal/chrome"
)

// Host forms (vuka-lang/ui#165) end to end, over the real socket and a
// real browser: a manifest's form field is a Go form the engine keeps —
// its checks, errors and merge rules a Go form's — its submit the host's
// event, its dependent choices the host's choices call, and its page
// takes the form posted without script.

// joinManifest is hosttest.JoinManifest with a Suggest button: an event
// writing values into the form (no load), as a Go handler assigning a
// form's fields does.
func joinManifest(extra string) string {
	m := hosttest.JoinManifest
	m = strings.Replace(m, `>Discard</button></main>"]`, `>Discard</button><button class=\"suggest\"", ">Suggest</button></main>"]`, 1)
	m = strings.Replace(m, `{"t": "send", "event": "discard", "on": "click", "args": []}`, `{"t": "send", "event": "discard", "on": "click", "args": []},
        {"t": "send", "event": "suggest", "on": "click", "args": []}`, 1)
	m = strings.Replace(m, `"events": ["save", "edit", "discard"]`, `"events": ["save", "edit", "discard", "suggest"]`, 1)
	if extra != "" {
		m = strings.Replace(m, `"name": "accounts",`, `"name": "accounts", `+extra+`,`, 1)
	}
	return m
}

func joinBehaviors() map[string]hosttest.Behavior {
	bs := hosttest.JoinBehaviors()
	bs["Join"].Events["suggest"] = func(st map[string]any, _ []any) (map[string]any, error) {
		f := st["signup"].(map[string]any)
		vals := f["values"].(map[string]any)
		vals["name"], vals["email"] = "Server", "server@example.com"
		return st, nil
	}
	return bs
}

func startJoin(t *testing.T, extra string, caps ...string) (string, *testHost) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "manifest.json")
	if err := os.WriteFile(p, []byte(joinManifest(extra)), 0o600); err != nil {
		t.Fatal(err)
	}
	h := newTestHostOf(t, joinBehaviors())
	base, _, _, ready := startEngineReady(t, h, Config{Manifest: p}, map[string]any{"caps": caps})
	if strings.Join(ready.Caps, ",") != strings.Join(caps, ",") {
		t.Fatalf("ready's caps %v", ready.Caps)
	}
	return base, h
}

var handlerRe = regexp.MustCompile(`data-vk-on-(submit|focusout|change)="([^"]+)"`)

// formHandlers are the targets of the form's submit, focusout and change.
func formHandlers(t *testing.T, html string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, m := range handlerRe.FindAllStringSubmatch(html, -1) {
		if _, ok := out[m[1]]; !ok {
			out[m[1]] = m[2]
		}
	}
	if len(out) != 3 {
		t.Fatalf("the form's handlers %v in %s", out, html)
	}
	return out
}

func formEvent(t *testing.T, ws *websocket.Conn, ref int, target, typ string, form map[string][]string) string {
	t.Helper()
	send(t, ws, map[string]any{"type": "event", "ref": ref, "target": target, "event": typ, "form": form})
	m := must(t, ws)
	if m.Ref != ref || m.Error != "" {
		t.Fatalf("%s: %+v", typ, m)
	}
	var b strings.Builder
	for _, u := range m.Updates {
		b.WriteString(u.HTML)
	}
	return b.String()
}

func filled(extra ...string) map[string][]string {
	v := map[string][]string{"name": {"Ann"}, "email": {"ann@example.com"}, "plan": {"free"}, "country": {"tz"}, "city": {"dar"}, "nickname": {""}, "agree": {"true"}}
	for i := 0; i+1 < len(extra); i += 2 {
		if extra[i+1] == "" {
			delete(v, extra[i])
			continue
		}
		v[extra[i]] = []string{extra[i+1]}
	}
	return v
}

func contains(t *testing.T, what, html string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(html, w) {
			t.Fatalf("%s: missing %s\nin %s", what, w, html)
		}
	}
}

func TestEngineHostForm(t *testing.T) {
	base, h := startJoin(t, "", "form_errors", "forms")
	ws, html := join(t, base, "/join")
	on := formHandlers(t, html)
	contains(t, "the page", html, `<form class="vk-form" method="post" id="signup" novalidate data-vk-form="signup"`, `<label class="vk-field__label" for="signup-name">Full name</label>`)

	// a used field left wrong: its error, no host call
	got := formEvent(t, ws, 2, on["focusout"], "focusout", map[string][]string{"email": {"bad"}, "_vk_used": {"email"}})
	contains(t, "focusout", got, "Enter an email address in the correct format, like name@example.com")
	// a country: the city's choices are the host's, asked with the values
	got = formEvent(t, ws, 3, on["change"], "change", map[string][]string{"country": {"ke"}, "_vk_used": {"country"}})
	contains(t, "a country", got, `<option value="nairobi">Nairobi</option>`)
	if cs := h.CallsOf("choices"); len(cs) == 0 || cs[len(cs)-1].Event != "signup.city" {
		t.Fatalf("choices calls %+v", cs)
	}
	// an unticked checkbox: false, required, the host not called
	got = formEvent(t, ws, 4, on["submit"], "submit", filled("agree", ""))
	contains(t, "unticked", got, "There is a problem", "Accept the terms to continue")
	if n := len(h.CallsOf("event")); n != 0 {
		t.Fatalf("an invalid submit called the host %d times", n)
	}
	// the host's field error, the state as it was
	got = formEvent(t, ws, 5, on["submit"], "submit", filled("email", "taken@example.com"))
	contains(t, "taken", got, `<a href="#signup-email">That email address is already registered</a>`)
	// a success: the host's state taken, the form emptied
	got = formEvent(t, ws, 6, on["submit"], "submit", filled())
	contains(t, "success", got, `<p class="count">1</p>`)
	if strings.Contains(got, `value="ann@example.com"`) || strings.Contains(got, "vk-summary__list") {
		t.Fatalf("after a success\n%s", got)
	}
	evs := h.CallsOf("event")
	if len(evs) != 2 || js(evs[1].Args) != `[{"agree":true,"city":"dar","country":"tz","email":"ann@example.com","name":"Ann","nickname":null,"plan":"free"}]` {
		t.Fatalf("events %s", js(evs))
	}
}

// A manifest asking the host for choices, from a host without the forms
// cap, fails ready; one without choices_call needs no cap.
func TestEngineHostFormNeedsCap(t *testing.T) {
	p := filepath.Join(t.TempDir(), "manifest.json")
	os.WriteFile(p, []byte(joinManifest("")), 0o600)
	h := newTestHostOf(t, joinBehaviors())
	cfg := Config{HostSock: h.sock, Addr: "127.0.0.1:0", Manifest: p, Log: log.New(io.Discard, "", 0)}
	done := make(chan error, 1)
	go func() { done <- Run(context.Background(), cfg) }()
	pc := <-h.conn
	err := pc.Call(context.Background(), "ready", map[string]any{"caps": []string{"form_errors"}}, nil)
	var he *host.Error
	if !errors.As(err, &he) || he.Code != "ready_failed" || !strings.Contains(he.Message, `component Join has a form field asking the host for its choices, and the host didn't declare the "forms" cap`) {
		t.Fatalf("got %v", err)
	}
	<-done
}

// Without script the form posts to its page: 422 with its errors and the
// summary, the title starting "Error: "; 303 back once the host's submit
// succeeded. The app's catalogue words the messages in the visitor's
// language.
func TestEngineHostFormPost(t *testing.T) {
	base, h := startJoin(t, `"forms": {"messages": {"sw": {"form.problem": "Kuna tatizo", "validate.required": "Weka {label}"}}}`, "form_errors", "forms")
	_, page := get(t, base+"/join")
	hidden := map[string]string{}
	for _, m := range regexp.MustCompile(`<input type="hidden" name="(_vk_[a-z]+)" value="([^"]*)">`).FindAllStringSubmatch(page, -1) {
		hidden[m[1]] = m[2]
	}
	post := func(vals map[string][]string, lang string) (int, string, string) {
		t.Helper()
		form := url.Values{}
		for k, v := range hidden {
			form.Set(k, v)
		}
		for k, v := range vals {
			form[k] = v
		}
		req, _ := http.NewRequest("POST", base+"/join", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if lang != "" {
			req.Header.Set("Accept-Language", lang)
		}
		c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		res, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, res.Header.Get("Location"), string(b)
	}
	code, _, body := post(filled("name", "", "agree", ""), "")
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("an invalid post: %d\n%s", code, body)
	}
	contains(t, "an invalid post", body, "<title>Error: ", "There is a problem", "Enter full name", "Accept the terms to continue", `value="ann@example.com"`)
	if n := len(h.CallsOf("event")); n != 0 {
		t.Fatalf("an invalid post called the host %d times", n)
	}
	code, _, body = post(filled("name", ""), "sw")
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("a post in Swahili: %d", code)
	}
	contains(t, "the catalogue", body, "Kuna tatizo", "Weka full name")
	code, loc, body := post(filled(), "")
	if code != http.StatusSeeOther || loc != "/join" {
		t.Fatalf("a valid post: %d %q\n%s", code, loc, body)
	}
	if evs := h.CallsOf("event"); len(evs) != 1 || evs[0].Event != "save" {
		t.Fatalf("events %s", js(evs))
	}
}

// The browser side of the merge-rule table, in a real browser, as for a
// Go form: the server's values reach the fields; the answer to a focused
// field's own change that renders another value (trimmed) leaves what
// was typed until the field is left; a load (gen) makes every field take
// the server's value, the focused one too; a submit past a rule never
// reaches the host; an unticked box is false; a success empties the form.
func TestEngineHostFormBrowser(t *testing.T) {
	base, h := startJoin(t, "", "form_errors", "forms")
	b := chrome.Launch(t)
	p := b.Open(base + "/join")

	val := func(sel string) string {
		t.Helper()
		var s string
		if err := p.Eval(`document.querySelector(`+jsq(sel)+`).value`, &s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	// the server writes name and email (an event's result): the fields
	// take its values
	p.Eval(`document.querySelector(".suggest").dispatchEvent(new MouseEvent("click", {bubbles: true})); true`, nil)
	p.Wait(`document.querySelector("#signup-name").value === "Server" && document.querySelector("#signup-email").value === "server@example.com"`)
	p.WaitText(".dirty", "true")
	// the answer to a field's own change renders another value (trimmed):
	// the focused field keeps what was typed, and takes the server's on blur
	p.Type("#signup-nickname", " annie ")
	time.Sleep(700 * time.Millisecond) // the change sent and answered
	if v := val("#signup-nickname"); v != " annie " {
		t.Fatalf("the focused field took its answer's value: %q", v)
	}
	p.Click("#signup-name")
	p.Wait(`document.querySelector("#signup-nickname").value === "annie"`)

	// a load: every field takes the server's value, the focused one too
	p.Click("#signup-name")
	p.Eval(`document.querySelector(".edit").dispatchEvent(new MouseEvent("click", {bubbles: true})); true`, nil)
	p.Wait(`document.querySelector("#signup-name").value === "Ann" && document.querySelector("#signup-agree").checked`)
	p.WaitText(".dirty", "false")

	// unticking the box: a submit is stopped by its rule, the host not called
	p.Click("#signup-agree")
	p.Click(".vk-btn--submit")
	p.Wait(`document.body.textContent.includes("Accept the terms to continue")`)
	if n := len(savesOf(h)); n != 0 {
		t.Fatalf("a submit past a rule reached the host %d times", n)
	}
	// ticked again: the submit runs, the form empties
	p.Click("#signup-agree")
	p.Click(".vk-btn--submit")
	p.WaitText(".count", "1")
	p.Wait(`document.querySelector("#signup-name").value === "" && !document.querySelector("#signup-agree").checked`)
	ev := savesOf(h)
	if len(ev) != 1 {
		t.Fatalf("saves %s", js(ev))
	}
	vals := ev[0].Args[0].(map[string]any)
	if vals["name"] != "Ann" || vals["agree"] != true || vals["city"] != "nairobi" {
		t.Fatalf("the submitted values %s", js(vals))
	}
}

func jsq(s string) string { b, _ := json.Marshal(s); return string(b) }

// savesOf are the host's save events.
func savesOf(h *testHost) []hosttest.Call {
	var out []hosttest.Call
	for _, c := range h.CallsOf("event") {
		if c.Event == "save" {
			out = append(out, c)
		}
	}
	return out
}
