package hostengine

import (
	"context"
	"fmt"
	"net/http"

	"github.com/vuka-lang/ui/v2"
	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/web/v2"
	"github.com/vuka-lang/web/v2/internal/hostproto"
)

// Host forms (vuka-lang/ui#165): a state field of kind form is a Go form
// the engine keeps, renders with <ui.Form for={…}> and submits to the
// host's event — over the live socket, and posted to its page without
// one, as a Go page's form is. A field whose choices the host gives
// (choices_call) asks for them with the choices call, which the host
// declares it answers with ready's "forms" cap. The manifest's "forms"
// is the app's forms config — ui.Configure's switches and its message
// catalogue by language — which every request renders and checks with.

// checkFormsCap fails a manifest with a field asking the host for its
// choices, from a host that didn't declare the forms cap.
func checkFormsCap(m *host.Manifest, caps hostproto.Caps) error {
	if caps.Forms {
		return nil
	}
	for _, c := range m.Components {
		if c.NeedsChoicesCall() {
			return fmt.Errorf("the manifest's component %s has a form field asking the host for its choices, and the host didn't declare the %q cap: a host answering the choices call lists it in ready's caps", c.Name, hostproto.CapForms)
		}
		if c.NeedsCleanCall() {
			return fmt.Errorf("the manifest's component %s has a form the host checks (clean), and the host didn't declare the %q cap: a host answering the clean call lists it in ready's caps", c.Name, hostproto.CapForms)
		}
	}
	return nil
}

// formsConfig is the app's forms config on every request (ui.WithConfig):
// none for a manifest without one.
func formsConfig(m *host.Manifest) []web.Option {
	if m.Forms == nil {
		return nil
	}
	cfg := m.UIConfig()
	return []web.Option{web.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(ui.WithConfig(r.Context(), cfg)))
		})
	})}
}

// cleanCall is b's clean call: b must be a host.CleanBridge, as the bridges
// wrapping another are when it is.
func cleanCall(ctx context.Context, b host.HostBridge, req host.CleanRequest) (host.CleanResult, error) {
	cb, ok := b.(host.CleanBridge)
	if !ok {
		return host.CleanResult{}, &host.Error{Code: "unknown_method", Message: "the host takes no clean"}
	}
	return cb.Clean(ctx, req)
}

func (b v0) Clean(ctx context.Context, req host.CleanRequest) (host.CleanResult, error) {
	return cleanCall(ctx, b.HostBridge, req)
}

func (t *tracker) Clean(ctx context.Context, req host.CleanRequest) (host.CleanResult, error) {
	return cleanCall(ctx, t.HostBridge, req)
}

func (l logged) Clean(ctx context.Context, req host.CleanRequest) (host.CleanResult, error) {
	r, err := cleanCall(ctx, l.HostBridge, req)
	return r, l.note("clean", req.Component, err)
}

func (b visitorBridge) Clean(ctx context.Context, req host.CleanRequest) (host.CleanResult, error) {
	return cleanCall(ctx, b.HostBridge, req)
}

func (b limitedBridge) Clean(ctx context.Context, req host.CleanRequest) (host.CleanResult, error) {
	return cleanCall(ctx, b.HostBridge, req)
}

// choices is b's choices call: b must be a host.ChoicesBridge, as the
// bridges wrapping another are when it is.
func choices(ctx context.Context, b host.HostBridge, req host.ChoicesRequest) (host.ChoicesResult, error) {
	cb, ok := b.(host.ChoicesBridge)
	if !ok {
		return host.ChoicesResult{}, &host.Error{Code: "unknown_method", Message: "the host takes no choices"}
	}
	return cb.Choices(ctx, req)
}

func (b v0) Choices(ctx context.Context, req host.ChoicesRequest) (host.ChoicesResult, error) {
	return choices(ctx, b.HostBridge, req)
}

func (t *tracker) Choices(ctx context.Context, req host.ChoicesRequest) (host.ChoicesResult, error) {
	return choices(ctx, t.HostBridge, req)
}

func (l logged) Choices(ctx context.Context, req host.ChoicesRequest) (host.ChoicesResult, error) {
	r, err := choices(ctx, l.HostBridge, req)
	return r, l.note("choices", req.Component, err)
}

func (b visitorBridge) Choices(ctx context.Context, req host.ChoicesRequest) (host.ChoicesResult, error) {
	return choices(ctx, b.HostBridge, req)
}
