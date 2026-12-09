// Package engine is the host engine as a library: the serving side of
// vuka's host protocol (vuka-lang/vuka docs/design/host-engine.md),
// constructed in process from a manifest and a host, handing back an
// http.Handler to mount on any Go server — no vuka-engine binary, no
// socket, no child process.
//
// The host is ui's host.HostBridge — one Go method per engine→host call —
// plus whichever of its optional interfaces it implements
// (host.UpdateBridge, host.GuardBridge, host.ContextBridge, …), each
// detected and declared as its protocol cap. By default the engine calls
// the host directly, Go call to Go call; Config.Frames instead runs the
// same host over host protocol v0 frames on an in-memory pipe — the
// framed path, byte for byte, which is what the conformance suite runs
// the corpus over.
//
// What a socketed host writes to vuka.toml's [server] table arrives here
// as Config fields, with embedded defaults: the memory store, no relay,
// one replica.
package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"slices"
	"time"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/web/v2/internal/hostengine"
	"github.com/vuka-lang/web/v2/internal/hostproto"
)

// Config is what New builds the engine from.
type Config struct {
	// Manifest is the app's manifest, the JSON a host's ready call
	// carries: routes, components with their IR, layouts, state, events.
	Manifest []byte

	// Host answers the engine's calls. Its optional interfaces are
	// detected: a host.UpdateBridge gets the update call (a navigation
	// within a route keeps the instance), a host.GuardBridge the guard
	// call, a host.ContextBridge the context call, a host.CanBridge the can call, a host.ChangeBridge
	// the change call, a host.LoadBridge the load call, a
	// host.RequestBridge the request call, a host.UserLoader load_user.
	//
	// Without Frames, requests are the host's to read, not to keep or
	// write, and results pass to the engine — the contract frames give
	// for free.
	Host host.HostBridge

	// Caps declares the protocol's parts beyond the detected interfaces
	// that the host understands — "layouts", "errors", "flash", "push",
	// "session", "streams", "uploads", "form_errors", "kit", … — the
	// strings of ready's caps.
	Caps []string

	// Dev is development: the host's error frames logged, errors shown in
	// responses.
	Dev bool

	// SecureCookie marks the visitor's cookie Secure on every response,
	// for TLS ending at a proxy that doesn't say so.
	SecureCookie bool

	// Store is where sessions, sign-ins, throttle and cron claims live:
	// "" or "memory" (the default), "redis" (needs Relay), or "db".
	Store string
	// DB is the program's own database handle, for the "db" store: the
	// store's table lives in it, so the engine opens no connection (and
	// links no driver) of its own. DBDialect is its dialect: sqlite,
	// postgres (pgsql) or mysql (mariadb). The engine never closes it.
	DB        *sql.DB
	DBDialect string
	// Sessions is the program's own session, in place of the engine's
	// visitor cookie; nil keeps the cookie.
	Sessions Sessions
	// HTTPEvents has a live page's events go as POSTs on the page's own URL —
	// through the program's router, middleware and error handling — with the
	// event's reply and every push coming down the page's event stream. The
	// program routes POSTs on its page URLs to Handler; the request's
	// context (its session, its sign-in) is the event's.
	HTTPEvents bool
	// HibernateAfter puts a live page that sends and receives nothing for this
	// long to sleep: its components' JSON state is kept and the session let
	// go, and the host is asked nothing until the page's next event, broadcast
	// or navigation wakes it. 0 keeps every page awake.
	HibernateAfter time.Duration
	// Relay is the Redis URL that fans broadcasts out across replicas;
	// empty runs one replica, in memory.
	Relay string

	Log             *log.Logger   // nil: stderr
	ShutdownTimeout time.Duration // how long Close drains; 10s when 0

	// Frames runs the host over host protocol v0 frames on an in-memory
	// pipe instead of direct calls: the full framed path, for parity
	// checks. Serving is the same either way.
	Frames bool
}

// Sessions is a program's own session in place of the engine's visitor
// cookie (vk_visitor): the engine sets no cookie and keeps no session of
// its own, and identifies a visitor by the program's session. The ctx of
// each method carries the request the program's middleware ran on.
//
//   - ID is the session's id on that request, "" for none; the engine
//     hashes it before a page or host sees it.
//   - Token is the session's CSRF token; the runtime sends it back as
//     X-CSRF-TOKEN with every POST (unless the page has a csrf-token meta
//     tag or an XSRF-TOKEN cookie, which it prefers).
//   - User is who the request is signed in as: the program owns the
//     sign-in, so the engine reads it from there.
//   - Values and Put are the values a host's session writes keep: the
//     program's session is where they live. Put may refuse where the
//     session can no longer be written.
//
// With Sessions, a host's sign_in, sign_out, login and cycle are refused:
// the program signs its users in, and the engine reads who a request is
// from the request itself.
type Sessions interface {
	ID(ctx context.Context) string
	Token(ctx context.Context) string
	Values(ctx context.Context) map[string]any
	Put(ctx context.Context, set map[string]any, del []string) error
	User(ctx context.Context) *SessionUser
}

// SessionUser is the program's signed-in user as the engine reads it, for
// {ctx.user} and ctx.can: its id, the perms ctx.can matches (wildcards
// allowed) and the record whose fields a template reads.
type SessionUser = hostengine.SessionUser

// Engine is a running embedded engine.
type Engine struct {
	a        *hostengine.Attached
	hostConn *hostproto.Conn // Frames: the host's end
}

// New builds and starts the engine: the manifest's routes served as live
// pages, bridged to cfg.Host. The engine runs until Close, or until ctx
// ends; ctx also bounds the construction.
func New(ctx context.Context, cfg Config) (*Engine, error) {
	if len(cfg.Manifest) == 0 {
		return nil, errors.New("engine: no manifest")
	}
	if cfg.Host == nil {
		return nil, errors.New("engine: no host")
	}
	caps := capsOf(cfg.Host, cfg.Caps)
	hcfg := hostengine.Config{
		Dev:             cfg.Dev,
		SecureCookie:    cfg.SecureCookie,
		Store:           cfg.Store,
		DB:              cfg.DB,
		DBDialect:       cfg.DBDialect,
		Sessions:        sessionsOf(cfg.Sessions),
		HTTPEvents:      cfg.HTTPEvents,
		HibernateAfter:  cfg.HibernateAfter,
		Relay:           cfg.Relay,
		Log:             cfg.Log,
		ShutdownTimeout: cfg.ShutdownTimeout,
	}
	if !cfg.Frames {
		a, err := hostengine.Attach(ctx, hcfg, hostengine.InProcess{
			Bridge:   cfg.Host,
			Manifest: json.RawMessage(cfg.Manifest),
			Caps:     hostproto.ParseCaps(caps),
		})
		if err != nil {
			return nil, err
		}
		return &Engine{a: a}, nil
	}
	hostEnd, engineEnd := net.Pipe()
	conn := hostproto.New(hostEnd, hostproto.Serve(cfg.Host))
	ready := make(chan error, 1)
	go func() {
		ready <- conn.Call(ctx, "ready", map[string]any{"manifest": json.RawMessage(cfg.Manifest), "caps": caps}, nil)
	}()
	a, err := hostengine.Attach(ctx, hcfg, hostengine.InProcess{RWC: engineEnd})
	if err != nil {
		conn.Close()
		return nil, err
	}
	if err := <-ready; err != nil {
		a.Close(ctx)
		conn.Close()
		return nil, err
	}
	return &Engine{a: a, hostConn: conn}, nil
}

// capsOf is the caps the host declares: the detected interfaces plus the
// configured extras, deduplicated.
func capsOf(h host.HostBridge, extra []string) []string {
	var caps []string
	add := func(name string, ok bool) {
		if ok {
			caps = append(caps, name)
		}
	}
	_, ok := h.(host.UpdateBridge)
	add(hostproto.CapUpdate, ok)
	_, ok = h.(host.GuardBridge)
	add(hostproto.CapGuards, ok)
	_, ok = h.(host.ContextBridge)
	add(hostproto.CapContext, ok)
	_, ok = h.(host.ChangeBridge)
	add(hostproto.CapBind, ok)
	_, ok = h.(host.LoadBridge)
	add(hostproto.CapDeferred, ok)
	_, ok = h.(host.RequestBridge)
	add(hostproto.CapEndpoints, ok)
	_, ok = h.(host.UserLoader)
	add(hostproto.CapIdentity, ok)
	_, ok = h.(host.CanBridge)
	add(hostproto.CapCan, ok)
	_, ok = h.(host.CallBridge)
	add(hostproto.CapCall, ok)
	for _, c := range extra {
		if !slices.Contains(caps, c) {
			caps = append(caps, c)
		}
	}
	return caps
}

// Handler is the app: its pages, the live socket, the runtime's scripts,
// uploads and assets. Mount it at the root, or under a prefix with
// http.StripPrefix — the engine resolves the mount per request, so links,
// redirects and the socket follow the prefix.
func (e *Engine) Handler() http.Handler { return e.a.Handler() }

// Config is the app's configuration resolved at start, for a host with
// the config cap; nil without it.
func (e *Engine) Config() map[string]any { return e.a.Config() }

// Publish broadcasts data on a topic: what a page subscribed to the topic
// receives as its info call.
func (e *Engine) Publish(ctx context.Context, topic string, data any) error {
	return e.Call(ctx, "publish", map[string]any{"topic": topic, "data": data}, nil)
}

// BroadcastShared delivers data to the shared component of the manifest
// that name names: its one instance's info call, then one render and one
// frame for every page showing it (host.Component.Shared).
func (e *Engine) BroadcastShared(ctx context.Context, component string, data any) error {
	return e.Call(ctx, "publish", map[string]any{"shared": component, "data": data}, nil)
}

// ReadUpload reads a window of an upload field's file, by the ref an
// event's upload entry carries.
func (e *Engine) ReadUpload(ctx context.Context, req host.ReadUploadRequest) (host.ReadUploadResult, error) {
	var res host.ReadUploadResult
	err := e.Call(ctx, "read_upload", req, &res)
	return res, err
}

// OpenUpload reads the file of an upload entry an event in flight was
// given, as ReadUpload does, but as a reader on the file itself: no copy
// of windows through the call. The rules are ReadUpload's, and so is the
// consumption: a file opened in an event that succeeds is removed.
func (e *Engine) OpenUpload(ref string) (io.ReadCloser, error) { return e.a.OpenUpload(ref) }

// Call is the host→engine side of host protocol v0, by method — publish,
// read_upload, the cache_*, job_* and token calls, run_cron — for what
// the typed methods don't cover. params and result round-trip JSON, as a
// frame carries them.
func (e *Engine) Call(ctx context.Context, method string, params, result any) error {
	if e.hostConn != nil {
		return e.hostConn.Call(ctx, method, params, result)
	}
	return e.a.Call(ctx, method, params, result)
}

// Done is closed once the engine has shut down — Close, or ctx given to
// New ending.
func (e *Engine) Done() <-chan struct{} { return e.a.Done() }

// Close stops the engine gracefully: requests drain, live pages close and
// unmount, the store closes (Config.ShutdownTimeout bounds it). It
// returns once the shutdown is done or ctx ends; the shutdown runs on
// regardless.
func (e *Engine) Close(ctx context.Context) error {
	err := e.a.Close(ctx)
	if e.hostConn != nil {
		e.hostConn.Close()
	}
	return err
}

// sessionsOf is s as the hostengine's interface (a nil stays nil).
func sessionsOf(s Sessions) hostengine.Sessions {
	if s == nil {
		return nil
	}
	return s
}

// CloseLive closes the live pages match selects: they load again, as a
// reload would. match runs once per joined page, on the caller's
// goroutine, with the context of the page's join.
func (e *Engine) CloseLive(match func(ctx context.Context) bool) int { return e.a.CloseLive(match) }

// CloseSession closes the live pages of the program's session id (a
// Sessions' ID): what a sign-out calls so no stale tab keeps running.
func (e *Engine) CloseSession(id string) int { return e.a.CloseSession(id) }
