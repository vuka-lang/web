package hostengine

import (
	"context"
	"fmt"
	"net/url"
	"strconv"

	"github.com/vuka-lang/ui/v2"
	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/web/v2"
)

// Template variables (#181): the manifest's "context" declares the host's,
// each a web context processor (web.VarFunc) whose run is the host's
// context call, and the built-ins — request, csrfToken, page, ctx — are the
// engine's own, with no host call. web runs a processor when a render
// first reads its variable, at most once per request or live event, and
// keeps the value out of the page's state; a host's processor records the
// page's URL as its input (web.RecordInput), so on a live page it runs
// again when the page moves to another URL, or when a result's "refresh"
// names it (web.RefreshVars), and otherwise keeps its value across
// events. A manifest declaring variables needs the host's "context" cap.

// contextProcessors are the processors of the app's variables: the
// built-ins, and the manifest's, each asking b.
func contextProcessors(m *host.Manifest, ha *host.App, b host.HostBridge) []any {
	procs := []any{
		web.VarFunc("request", func(ctx context.Context) (any, error) {
			u := pageURL(ctx)
			query := map[string]any{}
			for k, vs := range u.Query() {
				if len(vs) > 0 {
					query[k] = vs[0]
				}
			}
			params := map[string]any{}
			if _, ps, ok := ha.RouteOf(u.Path); ok {
				for k, v := range ps {
					params[k] = v
				}
			}
			return map[string]any{"path": u.Path, "query": query, "params": params}, nil
		}),
		web.VarFunc("csrfToken", func(ctx context.Context) (any, error) {
			v, err := web.CSRFContext(ctx)
			return v.CSRFToken, err
		}),
		web.VarFunc(host.CtxName, ctxVar),
		web.VarFunc("page", func(ctx context.Context) (any, error) {
			u := pageURL(ctx)
			r, _, ok := ha.RouteOf(u.Path)
			if !ok {
				return map[string]any{"title": m.Name, "component": nil, "route": nil}, nil
			}
			return map[string]any{"title": pageTitle(ctx, b, m, ha.Component(r.Component), r), "component": r.Component, "route": r.Path}, nil
		}),
	}
	for _, v := range m.Context {
		procs = append(procs, web.VarFunc(v.Name, func(ctx context.Context) (any, error) {
			if v.Personal {
				visitorInput(ctx)
			}
			u := pageURL(ctx)
			_, params, _ := ha.RouteOf(u.Path)
			if params == nil {
				params = map[string]string{}
			}
			res, err := contextCall(ctx, b, host.ContextRequest{Name: v.Name, URL: u.RequestURI(), Params: params})
			if err != nil {
				return nil, err
			}
			return v.Value(res)
		}))
	}
	return procs
}

// ctxVar is the built-in ctx (#217): the signed-in visitor as the call
// the render is for resolved it (identity.go) — the user's record and
// perms, host.CtxValue — with no host call; anonymous without the
// identity cap. Its inputs are the visitor and the user's permission
// version, so a session's cycle, and a refresh_user on a live page, run
// it again; a sign-in or sign-out closes the session's live pages anyway.
func ctxVar(ctx context.Context) (any, error) {
	visitorInput(ctx)
	vc := visitorOf(ctx)
	if vc != nil && vc.v != nil && vc.v.ext != nil {
		ext := vc.v.ext
		u := ext.User(ctx)
		web.RecordInput(ctx, web.Input{Key: "user", Personal: true, Now: func(ctx context.Context) string {
			if cur := ext.User(ctx); cur != nil {
				return cur.ID
			}
			return ""
		}})
		if u == nil {
			return host.CtxValue(nil), nil
		}
		return host.CtxValue(&host.User{ID: u.ID, Perms: u.Perms, Record: u.Record}), nil
	}
	if vc == nil || vc.v == nil || vc.v.ident == nil {
		return host.CtxValue(nil), nil
	}
	id := vc.v.ident
	web.RecordInput(ctx, web.Input{Key: "user", Personal: true, Now: func(ctx context.Context) string {
		vc := visitorOf(ctx)
		if vc == nil {
			return ""
		}
		uid := vc.ident.signedInAs()
		return uid + "@" + strconv.FormatUint(id.version(uid), 10)
	}})
	u, err := id.current(ctx, vc)
	if err != nil {
		return nil, err
	}
	return host.CtxValue(u), nil
}

// visitorInput records the visitor (the "session" cap's, visitor.go) as
// an input of the processor ctx runs: a personal variable is the
// visitor's own, so a session's cycle runs it again.
func visitorInput(ctx context.Context) {
	web.RecordInput(ctx, web.Input{Key: "visitor", Personal: true, Now: func(ctx context.Context) string {
		if vc := visitorOf(ctx); vc != nil {
			return vc.current()
		}
		return ""
	}})
}

// pageURL is the URL of the page ctx renders, recorded as an input of
// the processor ctx runs: on a live page, a processor reading it runs
// again when the page moves to another URL.
func pageURL(ctx context.Context) *url.URL {
	web.RecordInput(ctx, web.Input{Key: "url", Now: func(ctx context.Context) string {
		if u := ui.PageURL(ctx); u != nil {
			return u.RequestURI()
		}
		return ""
	}})
	if u := ui.PageURL(ctx); u != nil {
		return u
	}
	return &url.URL{Path: "/"}
}

// titleOf is the title of a route's page: its own, else the app's name.
func titleOf(m *host.Manifest, r host.Route) string {
	if r.Title != "" {
		return r.Title
	}
	return m.Name
}

// declaresContext reports whether m declares variables of the host's.
func declaresContext(m *host.Manifest) error {
	if len(m.Context) == 0 {
		return nil
	}
	return fmt.Errorf("the manifest declares template variables (context: %s, …), and the host didn't declare the %q cap: a host answering the context call lists it in ready's caps", m.Context[0].Name, "context")
}

// contextCall is b's context call: b must be a host.ContextBridge, as the
// bridges wrapping another are when it is.
func contextCall(ctx context.Context, b host.HostBridge, req host.ContextRequest) (host.ContextResult, error) {
	cb, ok := b.(host.ContextBridge)
	if !ok {
		return host.ContextResult{}, &host.Error{Code: "unknown_method", Message: "the host takes no context"}
	}
	return cb.Context(ctx, req)
}

func (b v0) Context(ctx context.Context, req host.ContextRequest) (host.ContextResult, error) {
	return contextCall(ctx, b.HostBridge, req)
}

func (t *tracker) Context(ctx context.Context, req host.ContextRequest) (host.ContextResult, error) {
	return contextCall(ctx, t.HostBridge, req)
}

func (l logged) Context(ctx context.Context, req host.ContextRequest) (host.ContextResult, error) {
	r, err := contextCall(ctx, l.HostBridge, req)
	if err != nil {
		err = l.note("context "+req.Name+" of", req.URL, err)
	}
	return r, err
}
