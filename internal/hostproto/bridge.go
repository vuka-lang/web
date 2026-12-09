package hostproto

import (
	"context"
	"encoding/json"

	"github.com/vuka-lang/ui/v2/live/host"
)

// Caps are the protocol's optional parts a host takes: what it lists in
// ready's "caps". Without them the engine keeps protocol v0's behaviour —
// a patch to another URL of a page's route mounts afresh, and a page's
// topics are those its mount listed — so a host predating them works as
// it did.
type Caps struct {
	// Update ("update"): the host answers the update call, and a patch to
	// another URL of an instance's route keeps it.
	Update bool
	// Resubscribe ("resubscribe"): results of event, info and update may
	// list the instance's topics ("subscribe"), replacing them.
	Resubscribe bool
	// Endpoints ("endpoints"): the host answers the request call, its
	// manifest's endpoints; without, the engine answers them 501.
	Endpoints bool
	// Guards ("guards"): the host answers the guard call, which a
	// manifest whose routes name guards needs.
	Guards bool
	// Layouts ("layouts"): the host's manifest may declare layouts and
	// routes' chains. The engine takes a manifest's layouts whatever the
	// caps; the cap tells a host whether the engine knows them.
	Layouts bool
	// Streams ("streams"): the manifest may declare stream fields, and
	// results may carry their operations (vuka-lang/ui#151). The engine
	// takes them whatever the caps; the cap tells a host the engine knows
	// them.
	Streams bool
	// Presence ("presence"): the manifest may declare presence lists,
	// results may track and untrack, and info may carry a presence diff
	// (vuka-lang/ui#152); as for streams, the cap tells a host the engine
	// knows them.
	Presence bool
	// Uploads ("uploads"): the host reads its upload fields' files with
	// the read_upload call, which a manifest declaring upload fields needs.
	Uploads bool
	// Errors ("errors"): the host's manifest may declare error pages. The
	// engine takes them whatever the caps; the cap tells a host whether
	// the engine knows them.
	Errors bool
	// Flash ("flash"): results of event, info, update, guard and request
	// may carry flash messages, which the engine shows as a Go page's
	// web.Flash; the cap tells a host whether the engine knows them.
	Flash bool
	// Session ("session"): calls carry the visitor (their "visitor"
	// param), and results of mount, event, update and request may write
	// the visitor's session (their "session"). Without, the engine sets
	// no session cookie.
	Session bool
	// Config ("config"): ready's reply carries the app's configuration,
	// its manifest's config sections resolved, and the host may call
	// config for one key (vuka-lang/python#34).
	Config bool
	// Context ("context"): the host answers the context call — its
	// manifest's template variables — which a manifest declaring any
	// needs. The engine's built-in variables need no host and no cap.
	Context bool
	// Bind ("bind"): the host answers the change call, which a manifest
	// whose components declare on_change needs (bind.go).
	Bind bool
	// Kit ("kit"): the host's templates may render the ui kit (kit
	// nodes). The engine takes them whatever the caps; the cap tells a
	// host whether the engine knows them.
	Kit bool
	// Push ("push"): results of event, info and update may carry pushes
	// — navigate, patch, js, events — and an event's a result
	// (host.Pushes), which the engine runs in the browser once the reply
	// is applied.
	Push bool
	// FormErrors ("form_errors"): an event's result may carry field
	// errors ("errors"), which the engine shows on the form that
	// submitted it until its next submit (vuka-lang/ui#164). Without,
	// a result's errors are dropped.
	FormErrors bool
	// Deferred ("deferred"): the host answers the load call, which a
	// manifest whose components defer groups needs (vuka-lang/web#185).
	Deferred bool
	// Crons ("crons"): the host answers the cron call, which a manifest
	// declaring crons needs (cron.go).
	Crons bool
	// Jobs ("jobs"): the host answers the job call, which a manifest
	// declaring jobs needs, and may call job_enqueue, job_get, job_cancel,
	// job_list and job_progress (job.go).
	Jobs bool
	// Identity ("identity"): the host answers load_user, its results'
	// session writes may sign the visitor in and out and report login
	// attempts, and calls' visitors carry the signed-in user
	// (vuka-lang/web#180, identity.go). It needs Session.
	Identity bool
	// Cache ("cache"): the host may call cache_purge, dropping the page
	// cache's entries by tag (vuka-lang/web#202), and keep its own values
	// in the engine's shared cache with cache_get, cache_set, cache_delete
	// and cache_release (vuka-lang/web#204). The engine keeps the caches a
	// manifest declares whatever the caps.
	Cache bool
	// Forms: the host answers the choices call (forms.go).
	Forms bool
	// Stream ("stream"): the engine's request calls carry "req", and their
	// results may begin a stream whose chunks the host sends with
	// body_chunk (stream.go).
	Stream bool
	// Can ("can"): the host answers the can call, which a template's
	// ctx.can(ability, record) makes (can.go).
	Can bool
	// Call ("call"): the host runs functions a template's expression names (call.go).
	Call bool
	// Signals ("signals"): calls carry the written values of the
	// component's synced signals (their "signals"), and results may write
	// them (their "signals"), as a Go method reads and writes a ui.State
	// (vuka-lang/ui, live/host/signalsync.go). Without, the host sees
	// none of them and its results' writes are dropped.
	Signals bool
	// Shared ("shared"): the manifest may declare shared components
	// (host.Component.Shared), whose one instance gets its info calls from
	// a broadcast to the component: the host's publish may name one
	// ("shared") instead of a topic.
	Shared bool
	// Raw ("raw"): the host answers request_raw, the manifest's raw
	// prefixes, and reads their bodies with read_body (stream.go).
	Raw bool
}

// The caps' names in ready's "caps".
const (
	CapUpdate      = "update"
	CapResubscribe = "resubscribe"
	CapEndpoints   = "endpoints"
	CapGuards      = "guards"
	CapLayouts     = "layouts"
	CapStreams     = "streams"
	CapPresence    = "presence"
	CapUploads     = "uploads"
	CapErrors      = "errors"
	CapFlash       = "flash"
	CapSession     = "session"
	CapConfig      = "config"
	CapContext     = "context"
	CapKit         = "kit"
	CapPush        = "push"
	CapFormErrors  = "form_errors"
	CapDeferred    = "deferred"
	CapIdentity    = "identity"
	CapCache       = "cache"
	CapSignals     = "signals"
	CapShared      = "shared"
)

// ParseCaps is the caps a list names; names it doesn't know are left out
// (a newer host's, which this engine doesn't use).
func ParseCaps(names []string) Caps {
	var c Caps
	for _, n := range names {
		switch n {
		case CapUpdate:
			c.Update = true
		case CapResubscribe:
			c.Resubscribe = true
		case CapEndpoints:
			c.Endpoints = true
		case CapGuards:
			c.Guards = true
		case CapLayouts:
			c.Layouts = true
		case CapStreams:
			c.Streams = true
		case CapPresence:
			c.Presence = true
		case CapUploads:
			c.Uploads = true
		case CapErrors:
			c.Errors = true
		case CapFlash:
			c.Flash = true
		case CapSession:
			c.Session = true
		case CapConfig:
			c.Config = true
		case CapContext:
			c.Context = true
		case CapBind:
			c.Bind = true
		case CapKit:
			c.Kit = true
		case CapPush:
			c.Push = true
		case CapFormErrors:
			c.FormErrors = true
		case CapDeferred:
			c.Deferred = true
		case CapCrons:
			c.Crons = true
		case CapJobs:
			c.Jobs = true
		case CapIdentity:
			c.Identity = true
		case CapCache:
			c.Cache = true
		case CapSignals:
			c.Signals = true
		case CapShared:
			c.Shared = true
		case CapForms:
			c.Forms = true
		case CapCan:
			c.Can = true
		case CapCall:
			c.Call = true
		case CapStream:
			c.Stream = true
		case CapRaw:
			c.Raw = true
		}
	}
	return c
}

// List is the caps' names, in the protocol's order; never nil.
func (c Caps) List() []string {
	out := []string{}
	if c.Update {
		out = append(out, CapUpdate)
	}
	if c.Resubscribe {
		out = append(out, CapResubscribe)
	}
	if c.Endpoints {
		out = append(out, CapEndpoints)
	}
	if c.Guards {
		out = append(out, CapGuards)
	}
	if c.Layouts {
		out = append(out, CapLayouts)
	}
	if c.Streams {
		out = append(out, CapStreams)
	}
	if c.Presence {
		out = append(out, CapPresence)
	}
	if c.Uploads {
		out = append(out, CapUploads)
	}
	if c.Errors {
		out = append(out, CapErrors)
	}
	if c.Flash {
		out = append(out, CapFlash)
	}
	if c.Session {
		out = append(out, CapSession)
	}
	if c.Config {
		out = append(out, CapConfig)
	}
	if c.Context {
		out = append(out, CapContext)
	}
	if c.Bind {
		out = append(out, CapBind)
	}
	if c.Kit {
		out = append(out, CapKit)
	}
	if c.Push {
		out = append(out, CapPush)
	}
	if c.FormErrors {
		out = append(out, CapFormErrors)
	}
	if c.Deferred {
		out = append(out, CapDeferred)
	}
	if c.Crons {
		out = append(out, CapCrons)
	}
	if c.Jobs {
		out = append(out, CapJobs)
	}
	if c.Identity {
		out = append(out, CapIdentity)
	}
	if c.Cache {
		out = append(out, CapCache)
	}
	if c.Signals {
		out = append(out, CapSignals)
	}
	if c.Shared {
		out = append(out, CapShared)
	}
	if c.Forms {
		out = append(out, CapForms)
	}
	if c.Can {
		out = append(out, CapCan)
	}
	if c.Call {
		out = append(out, CapCall)
	}
	if c.Stream {
		out = append(out, CapStream)
	}
	if c.Raw {
		out = append(out, CapRaw)
	}
	return out
}

// Bridge is the engine's calls of its host over c: host components'
// mount, event, info and update as calls, each waiting for its reply, and
// unmount sent without waiting (the protocol makes it fire-and-forget,
// and a session calls it holding its lock). Caps are what the host
// declared: a result's "subscribe" is dropped from a host that didn't
// declare resubscribe. Whether update is called is the bridge's user's to
// decide, by passing a host.UpdateBridge or not (the engine passes one
// only for a host declaring update).
type Bridge struct {
	C    Caller // a *Conn, or a *Pool of them (pool.go)
	Caps Caps
}

var (
	_ host.UpdateBridge  = Bridge{}
	_ host.GuardBridge   = Bridge{}
	_ host.ContextBridge = Bridge{}
	_ host.CanBridge     = Bridge{}
	_ host.CallBridge    = Bridge{}
)

func (b Bridge) Mount(ctx context.Context, req host.MountRequest) (host.MountResult, error) {
	var res host.MountResult
	if !b.Caps.Signals {
		req.Signals = nil
	}
	err := b.C.Call(ctx, "mount", req, &res)
	if !b.Caps.Signals {
		res.Signals = nil
	}
	if !b.Caps.FormErrors {
		res.Errors, res.Old = nil, nil
	}
	return res, err
}

func (b Bridge) Event(ctx context.Context, req host.EventRequest) (host.StateResult, error) {
	if !b.Caps.Signals {
		req.Signals = nil
	}
	return b.state(ctx, "event", req)
}

func (b Bridge) Info(ctx context.Context, req host.InfoRequest) (host.StateResult, error) {
	if !b.Caps.Signals {
		req.Signals = nil
	}
	return b.state(ctx, "info", req)
}

func (b Bridge) Update(ctx context.Context, req host.UpdateRequest) (host.StateResult, error) {
	if !b.Caps.Signals {
		req.Signals = nil
	}
	return b.state(ctx, "update", req)
}

func (b Bridge) state(ctx context.Context, method string, req any) (host.StateResult, error) {
	var res host.StateResult
	err := b.C.Call(ctx, method, req, &res)
	if !b.Caps.Resubscribe {
		res.Subscribe = nil
	}
	if !b.Caps.Push {
		res.Pushes = host.Pushes{}
	}
	if !b.Caps.Signals {
		res.Signals = nil
	}
	if !b.Caps.FormErrors {
		res.Errors = nil
	}
	return res, err
}

// Guard asks the host's guard whether a page may mount: the guard call,
// waiting for its reply.
func (b Bridge) Guard(ctx context.Context, req host.GuardRequest) (host.GuardResult, error) {
	var res host.GuardResult
	err := b.C.Call(ctx, "guard", req, &res)
	return res, err
}

// Context asks the host for a template variable's values: the context
// call, waiting for its reply.
func (b Bridge) Context(ctx context.Context, req host.ContextRequest) (host.ContextResult, error) {
	var res host.ContextResult
	err := b.C.Call(ctx, "context", req, &res)
	return res, err
}

// Unmount sends unmount without waiting (Conn.NotifyAsync) and returns
// at once.
func (b Bridge) Unmount(_ context.Context, req host.UnmountRequest) error {
	b.C.NotifyAsync("unmount", req)
	return nil
}

// Serve is the host's side of b's calls: a Handler answering mount,
// event, info and unmount by calling b, update when b is a
// host.UpdateBridge, guard when it is a host.GuardBridge, and context when it is a host.ContextBridge — what a host written in Go (tests, an in-process
// host) serves over a Conn.
func Serve(b host.HostBridge) Handler {
	return func(ctx context.Context, method string, params json.RawMessage) (any, error) {
		switch method {
		case "ping": // the health endpoint's readiness check (observe.go): answered at once
			return struct{}{}, nil
		case "mount":
			var req host.MountRequest
			if err := unmarshal(params, &req); err != nil {
				return nil, err
			}
			return b.Mount(ctx, req)
		case "event":
			var req host.EventRequest
			if err := unmarshal(params, &req); err != nil {
				return nil, err
			}
			return b.Event(ctx, req)
		case "info":
			var req host.InfoRequest
			if err := unmarshal(params, &req); err != nil {
				return nil, err
			}
			return b.Info(ctx, req)
		case "update":
			ub, ok := b.(host.UpdateBridge)
			if !ok {
				break
			}
			var req host.UpdateRequest
			if err := unmarshal(params, &req); err != nil {
				return nil, err
			}
			return ub.Update(ctx, req)
		case "request":
			rb, ok := b.(host.RequestBridge)
			if !ok {
				break
			}
			var req host.Request
			if err := unmarshal(params, &req); err != nil {
				return nil, err
			}
			return rb.Request(ctx, req)
		case "guard":
			gb, ok := b.(host.GuardBridge)
			if !ok {
				break
			}
			var req host.GuardRequest
			if err := unmarshal(params, &req); err != nil {
				return nil, err
			}
			return gb.Guard(ctx, req)
		case "context":
			cb, ok := b.(host.ContextBridge)
			if !ok {
				break
			}
			var req host.ContextRequest
			if err := unmarshal(params, &req); err != nil {
				return nil, err
			}
			return cb.Context(ctx, req)
		case "change":
			if r, ok, err := serveChange(ctx, b, params); ok { // bind.go
				return r, err
			}
		case "load_user":
			if r, ok, err := serveLoadUser(ctx, b, params); ok { // identity.go
				return r, err
			}
		case "load":
			lb, ok := b.(host.LoadBridge)
			if !ok {
				break
			}
			var req host.LoadRequest
			if err := unmarshal(params, &req); err != nil {
				return nil, err
			}
			return lb.Load(ctx, req)
		case "cron":
			if r, ok, err := serveCron(ctx, b, params); ok { // cron.go
				return r, err
			}
		case "job":
			if r, ok, err := serveJob(ctx, b, params); ok { // job.go
				return r, err
			}
		case "choices":
			if r, ok, err := serveChoices(ctx, b, params); ok { // forms.go
				return r, err
			}
		case "clean":
			if r, ok, err := serveClean(ctx, b, params); ok { // forms.go
				return r, err
			}
		case "call":
			if r, ok, err := serveCall(ctx, b, params); ok { // call.go
				return r, err
			}
		case "can":
			if r, ok, err := serveCan(ctx, b, params); ok { // can.go
				return r, err
			}
		case "request_raw":
			if r, ok, err := serveRaw(ctx, b, params); ok { // stream.go
				return r, err
			}
		case "unmount":
			var req host.UnmountRequest
			if err := unmarshal(params, &req); err != nil {
				return nil, err
			}
			return nil, b.Unmount(ctx, req)
		}
		return nil, &host.Error{Code: "unknown_method", Message: "no method " + method}
	}
}

func unmarshal(params json.RawMessage, v any) error {
	if err := json.Unmarshal(params, v); err != nil {
		return &host.Error{Code: "bad_params", Message: err.Error()}
	}
	return nil
}
