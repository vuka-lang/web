package hostengine

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"strings"

	"github.com/vuka-lang/ui/v2"
	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/web/v2"
	"github.com/vuka-lang/web/v2/internal/uploadhook"
)

// Uploads (vuka-lang/vuka docs/design/host-engine.md, "Uploads"): the
// engine answers its pages' upload fields at the app's upload route, where
// the browser runtime sends a chosen file as it sends a Go form's — the
// file the body, the field's ticket in the Vk-Upload header, its name in
// Vk-Upload-Name — or as multipart: the ticket a part named
// _vk_upload.<field>, then the file a part named _vk_file.<field>. The
// file is stored by the app's host.Uploads, which refuses what the field
// doesn't take before the host hears of it, and the page is told as it
// changes (a message on host.UploadTopic). The answer is the runtime's:
// {"ref", "name", "size"}, or {"error": rule} with the refusal's status.
// The host reads a stored file with read_upload during an event.

// serveUploads makes ups answer app's upload route, telling each page of
// its uploads changing over app's broadcasts.
func serveUploads(app *web.App, ups *host.Uploads) {
	ups.Notify(func(session string) {
		app.Broadcast(context.Background(), host.UploadTopic(session), nil)
	})
	uploadhook.Set(app, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up, err := receive(r, ups)
		if err != nil {
			var ue *ui.UploadError
			if !errors.As(err, &ue) {
				ue = &ui.UploadError{Rule: "failed", Status: http.StatusBadRequest, Err: err}
			}
			if ue.Status >= 500 {
				slog.ErrorContext(r.Context(), "storing an upload", "err", err)
			}
			writeUploadJSON(w, ue.Status, map[string]string{"error": ue.Rule})
			return
		}
		writeUploadJSON(w, http.StatusOK, up)
	}))
}

func writeUploadJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// uploadField is a component's upload field, "Component.field"; false
// when the manifest declares none.
func uploadField(m *host.Manifest) (string, bool) {
	for _, c := range m.Components {
		for name, f := range c.State {
			if f.Kind == host.KindUpload {
				return c.Name + "." + name, true
			}
		}
	}
	return "", false
}

// maxTicket bounds a multipart ticket part: a ticket is short.
const maxTicket = 4 << 10

func receive(r *http.Request, ups *host.Uploads) (ui.Uploaded, error) {
	mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mt != "multipart/form-data" {
		name, err := url.QueryUnescape(r.Header.Get(web.UploadNameHeader))
		if err != nil {
			name = ""
		}
		return ups.Receive(r.Header.Get(web.UploadHeader), name, r.Header.Get("Content-Type"), r.ContentLength, r.Body)
	}
	mr, err := r.MultipartReader()
	if err != nil {
		return ui.Uploaded{}, err
	}
	tickets := map[string]string{}
	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			return ui.Uploaded{}, errors.New("the form has no file part (_vk_file.<field>)")
		}
		if err != nil {
			return ui.Uploaded{}, err
		}
		name := p.FormName()
		if field, ok := strings.CutPrefix(name, ui.FileTicketField+"."); ok {
			b, err := io.ReadAll(io.LimitReader(p, maxTicket))
			if err != nil {
				return ui.Uploaded{}, err
			}
			tickets[field] = string(b)
			continue
		}
		if field, ok := strings.CutPrefix(name, ui.FileField+"."); ok {
			t, ok := tickets[field]
			if !ok {
				return ui.Uploaded{}, errors.New("the file part " + name + " comes before its ticket, " + ui.FileTicketField + "." + field)
			}
			return ups.Receive(t, p.FileName(), p.Header.Get("Content-Type"), -1, p)
		}
	}
}
