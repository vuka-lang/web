package hostengine

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/coder/websocket"
	"github.com/vuka-lang/ui/v2/live"
	"github.com/vuka-lang/ui/v2/live/host/hosttest"
)

// Field errors a host's handler returns (vuka-lang/ui#164), over the real
// socket: with the form_errors cap, a submit answered with errors shows
// them on the form's fields and in its summary, the page's state as it
// was; a corrected submit clears them. Without the cap they are dropped.

func formManifestFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "manifest.json")
	if err := os.WriteFile(p, []byte(hosttest.FormManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func submitForm(t *testing.T, ws *websocket.Conn, ref int, id, email string) live.ServerMessage {
	t.Helper()
	send(t, ws, map[string]any{"type": "event", "ref": ref, "target": id + ":Save", "event": "submit",
		"form": map[string][]string{"email": {email}, "name": {"Ann"}, "plan": {"free"}, "_vk_seq": {"3"}}})
	m := must(t, ws)
	if m.Ref != ref || m.Error != "" || len(m.Updates) != 1 {
		t.Fatalf("submit %q: %+v", email, m)
	}
	return m
}

func TestEngineFormErrors(t *testing.T) {
	h := newTestHostOf(t, hosttest.FormBehaviors())
	base, _, _, ready := startEngineReady(t, h, Config{Manifest: formManifestFile(t)}, map[string]any{"caps": []string{"form_errors"}})
	if !reflect.DeepEqual(ready.Caps, []string{"form_errors"}) {
		t.Fatalf("ready's caps %v", ready.Caps)
	}
	ws, html := join(t, base, "/register")
	id := instanceID(t, html)

	// a duplicate email: errors on the field and in the summary
	html = submitForm(t, ws, 2, id, "taken@example.com").Updates[0].HTML
	for _, w := range []string{
		`data-vk-on-submit="` + id + `:Save" data-vk-form="register-save">`,
		`<div class="vk-summary" id="register-save-summary" tabindex="-1" autofocus data-vk-summary>`,
		`<ul class="vk-summary__list"><li>Please fix the form</li><li><a href="#email">That email address is already registered</a></li></ul>`,
		`<p class="vk-field__error" id="email-error" data-vk-error="That email address is already registered"><span class="vk-sr-only">Error:</span> That email address is already registered</p><input type="email" name="email" id="email" class="input" aria-invalid="true" aria-describedby="email-error"/>`,
		`<p class="count">1</p>`, // the handler's attempt dropped: the state as it was
	} {
		if !strings.Contains(html, w) {
			t.Fatalf("after a duplicate, missing %s\nin %s", w, html)
		}
	}

	// corrected: the errors go, the handler's state is taken
	html = submitForm(t, ws, 3, id, "new@example.com").Updates[0].HTML
	if strings.Contains(html, "vk-summary") || strings.Contains(html, "vk-field__error") || strings.Contains(html, "data-vk-form") || strings.Contains(html, "aria-invalid") ||
		!strings.Contains(html, `<p class="count">2</p>`) {
		t.Fatalf("after a corrected submit\n%s", html)
	}
	if evs := h.CallsOf("event"); len(evs) != 2 || js(evs[0].Args) != `[{"email":"taken@example.com","name":"Ann","plan":"free"}]` {
		t.Fatalf("events %+v", evs)
	}
}

// A host that didn't declare form_errors: a result's errors are dropped,
// and the submit renders as a successful one.
func TestEngineFormErrorsNeedCap(t *testing.T) {
	h := newTestHostOf(t, hosttest.FormBehaviors())
	base, _, _, _ := startEngineReady(t, h, Config{Manifest: formManifestFile(t)}, map[string]any{})
	ws, html := join(t, base, "/register")
	send(t, ws, map[string]any{"type": "event", "ref": 2, "target": instanceID(t, html) + ":Save", "event": "submit",
		"form": map[string][]string{"email": {"taken@example.com"}}})
	// the state as it was and no errors: nothing changed, nothing to patch
	if m := must(t, ws); m.Ref != 2 || m.Error != "" || len(m.Updates) != 0 {
		t.Fatalf("a host without the cap: %+v", m)
	}
}
