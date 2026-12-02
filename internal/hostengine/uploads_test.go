package hostengine

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/ui/v2/live/host/hosttest"
	"github.com/vuka-lang/web/v2/internal/hostproto"
)

// startUploads runs the engine for the uploads test app, its host reading
// files over the socket with read_upload.
func startUploads(t *testing.T) (string, *testHost, *hostproto.Conn) {
	t.Helper()
	h := newTestHostOf(t, hosttest.UploadBehaviors())
	base, pc, _, res := startEngineReady(t, h, Config{}, map[string]any{"manifest": json.RawMessage(hosttest.UploadManifest), "caps": []string{"uploads"}})
	if !strings.Contains(js(res.Caps), `"uploads"`) {
		t.Fatalf("ready's caps: %v", res.Caps)
	}
	h.Fake.ReadUpload = func(req host.ReadUploadRequest) (host.ReadUploadResult, error) {
		var res host.ReadUploadResult
		err := pc.Call(context.Background(), "read_upload", req, &res)
		return res, err
	}
	return base, h, pc
}

var uploadTicketRe = regexp.MustCompile(`name="_vk_upload\.(\w+)" value="([^"]*)"`)

func uploadTickets(t *testing.T, html string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, m := range uploadTicketRe.FindAllStringSubmatch(html, -1) {
		out[m[1]] = m[2]
	}
	if out["avatar"] == "" || out["docs"] == "" {
		t.Fatalf("no tickets in %s", html)
	}
	return out
}

// uploadRaw sends a file as the browser runtime does: its bytes the body.
func uploadRaw(t *testing.T, base, ticket, name, ctype string, body io.Reader, length int64) (int, string) {
	t.Helper()
	req, _ := http.NewRequest("POST", base+"/_vuka/upload", body)
	req.ContentLength = length
	req.Header.Set("Vk-Upload", ticket)
	req.Header.Set("Vk-Upload-Name", url.QueryEscape(name))
	req.Header.Set("Content-Type", ctype)
	req.Header.Set("Origin", base)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

// uploadMultipart sends a file as a multipart form: the field's ticket,
// then the file.
func uploadMultipart(t *testing.T, base, field, ticket, name string, file []byte) (int, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if ticket != "" {
		mw.WriteField("_vk_upload."+field, ticket)
	}
	fw, _ := mw.CreateFormFile("_vk_file."+field, name)
	fw.Write(file)
	mw.Close()
	res, err := http.Post(base+"/_vuka/upload", mw.FormDataContentType(), &buf)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

// until reads the page's patches until one's HTML has want.
func until(t *testing.T, ws *websocket.Conn, want string) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		m, err := recv(ws, time.Until(deadline))
		if err != nil {
			t.Fatalf("no patch with %q: %v", want, err)
		}
		for _, u := range m.Updates {
			if strings.Contains(u.HTML, want) {
				return u.HTML
			}
		}
	}
}

// replyTo reads the page's messages until the reply to the event ref,
// and is its HTML.
func replyTo(t *testing.T, ws *websocket.Conn, ref int) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		m, err := recv(ws, time.Until(deadline))
		if err != nil {
			t.Fatalf("no reply to %d: %v", ref, err)
		}
		if m.Ref != ref {
			continue
		}
		if m.Error != "" {
			t.Fatalf("event %d: %s", ref, m.Error)
		}
		var b strings.Builder
		for _, u := range m.Updates {
			b.WriteString(u.HTML)
		}
		return b.String()
	}
}

func pngBytes(n int) []byte {
	b := make([]byte, n)
	copy(b, "\x89PNG\r\n\x1a\n")
	for i := 8; i < n; i++ {
		b[i] = byte(i * 7)
	}
	return b
}

func short(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:4])
}

// Uploads end to end over real sockets: files sent to the engine's upload
// route, raw as the runtime sends them and multipart; their progress in
// the page's renders; refusals by the field's rules before the host hears
// anything; the host reading them over the protocol in an event, bytes
// intact; a file consumed once.
func TestEngineUploads(t *testing.T) {
	base, h, pc := startUploads(t)
	ws, html := join(t, base, "/upload")
	id := instanceID(t, html)
	tk := uploadTickets(t, html)

	// the runtime's upload, its progress shown as it streams
	avatar := pngBytes(2000)
	pr, pw := io.Pipe()
	answered := make(chan string, 1)
	go func() {
		code, body := uploadRaw(t, base, tk["avatar"], "me.png", "image/png", pr, int64(len(avatar)))
		answered <- js(code) + " " + body
	}()
	pw.Write(avatar[:1000])
	if got := until(t, ws, `<li>me.png 50%</li>`); !strings.Contains(got, `<progress class="vk-file__progress" max="100" value="50"></progress>`) {
		t.Fatalf("the bar mid-upload: %s", got)
	}
	pw.Write(avatar[1000:])
	pw.Close()
	if a := <-answered; !strings.HasPrefix(a, `200 {"ref":"up_`) || !strings.Contains(a, `"name":"me.png","size":2000}`) {
		t.Fatalf("the upload's answer: %s", a)
	}
	until(t, ws, `<li>me.png 100% done</li>`)

	// a binary file, multipart
	doc := make([]byte, 50_000)
	rand.Read(doc)
	if code, body := uploadMultipart(t, base, "docs", tk["docs"], "data.bin", doc); code != 200 || !strings.Contains(body, `"size":50000`) {
		t.Fatalf("multipart: %d %s", code, body)
	}
	until(t, ws, `<ul class="docs"><li>data.bin</li></ul>`)

	// refused by the engine, the host hearing nothing
	for _, tc := range []struct {
		name string
		do   func() (int, string)
		code int
		rule string
	}{
		{"not an image", func() (int, string) {
			return uploadRaw(t, base, tk["avatar"], "notes.txt", "text/plain", strings.NewReader("words"), 5)
		}, 415, "accept"},
		{"too large, by its length", func() (int, string) {
			return uploadRaw(t, base, tk["avatar"], "big.png", "image/png", bytes.NewReader(pngBytes(5000)), 5000)
		}, 413, "max"},
		{"too large, streamed", func() (int, string) {
			return uploadMultipart(t, base, "avatar", tk["avatar"], "big.png", pngBytes(5000))
		}, 413, "max"},
		{"no ticket", func() (int, string) { return uploadMultipart(t, base, "docs", "", "x.bin", []byte("x")) }, 400, "failed"},
		{"a forged ticket", func() (int, string) {
			return uploadRaw(t, base, tk["docs"]+"x", "x.bin", "", strings.NewReader("x"), 1)
		}, 400, "failed"},
	} {
		if code, body := tc.do(); code != tc.code || body != `{"error":"`+tc.rule+`"}`+"\n" {
			t.Errorf("%s: %d %s", tc.name, code, body)
		}
	}
	until(t, ws, `<p class="err">max</p>`)
	if code, _ := uploadMultipart(t, base, "docs", tk["docs"], "two.bin", []byte{0, 1, 2}); code != 200 {
		t.Fatalf("a second doc: %d", code)
	}
	if code, body := uploadMultipart(t, base, "docs", tk["docs"], "three.bin", []byte{3}); code != 409 || !strings.Contains(body, `"entries"`) {
		t.Fatalf("a third doc: %d %s", code, body)
	}
	if evs := h.CallsOf("event"); len(evs) != 0 {
		t.Fatalf("the host heard %d events", len(evs))
	}

	// the submit: the host reads every file over the socket, in chunks of
	// 1000 bytes, and keeps its digest
	send(t, ws, map[string]any{"type": "event", "ref": 2, "target": id + ":Save", "event": "submit", "form": map[string][]string{"avatar": {""}}})
	got := replyTo(t, ws, 2)
	want := `<ul class="saved"><li>avatar/me.png:2000:` + short(avatar) + `</li><li>docs/data.bin:50000:` + short(doc) + `</li><li>docs/two.bin:3:` + short([]byte{0, 1, 2}) + `</li></ul>`
	if !strings.Contains(got, want) || !strings.Contains(got, `<ul class="avatar"></ul>`) || !strings.Contains(got, `<ul class="docs"></ul>`) {
		t.Fatalf("after Save\nwant %s\nin   %s", want, got)
	}
	save := h.CallsOf("event")[0]
	if len(save.Uploads["avatar"]) != 1 || len(save.Uploads["docs"]) != 2 || save.Uploads["avatar"][0].Type != "image/png" || js(save.Args) != `[{}]` {
		t.Fatalf("Save's call: %+v", save)
	}

	// consumed once: a read again is refused, a second submit has none
	err := pc.Call(context.Background(), "read_upload", host.ReadUploadRequest{Ref: save.Uploads["docs"][0].Ref}, nil)
	var he *host.Error
	if !errors.As(err, &he) || he.Code != "gone" {
		t.Fatalf("a consumed file read again: %v", err)
	}
	send(t, ws, map[string]any{"type": "event", "ref": 3, "target": id + ":Note", "event": "click"})
	replyTo(t, ws, 3)
	if note := h.CallsOf("event")[1]; note.Uploads != nil {
		t.Fatalf("Note was given %+v", note.Uploads)
	}
}

// A manifest with upload fields needs a host declaring the uploads cap.
func TestEngineUploadsNeedCap(t *testing.T) {
	h := newTestHostOf(t, hosttest.UploadBehaviors())
	cfg := Config{HostSock: h.sock, Addr: "127.0.0.1:0", Log: log.New(io.Discard, "", 0)}
	done := make(chan error, 1)
	go func() { done <- Run(context.Background(), cfg) }()
	pc := <-h.conn
	err := pc.Call(context.Background(), "ready", map[string]any{"manifest": json.RawMessage(hosttest.UploadManifest)}, nil)
	if err == nil || !strings.Contains(err.Error(), `upload field, and the host didn't declare the "uploads" cap`) {
		t.Fatalf("ready without the cap: %v", err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the engine didn't exit")
	}
}
