# vuka-engine

The host engine's serving binary: it runs live vuka pages whose behaviour
lives in another process — a *host*, written in Python (later PHP or any
language speaking the protocol). The engine owns everything that scales
with viewers: the HTTP first render, the live socket, sessions, render
trees, diffs and broadcast fan-out. The host owns `mount`, event handlers
and topic messages, as pure functions from state to new state.

The design and the protocol are specified in vuka-lang/vuka
[`docs/design/host-engine.md`](https://github.com/vuka-lang/vuka/blob/main/docs/design/host-engine.md)
("The component manifest", "Host protocol v0"). This page covers the
command.

A host SDK starts the engine; a developer never runs it by hand.

```sh
vuka-engine --host-sock /run/app/host.sock --manifest app.json --addr 127.0.0.1:8000 [--dev]
```

| flag | meaning |
|---|---|
| `--host-sock <path>` | the unix socket the host listens on (this or `--host-tcp`) |
| `--host-tcp <addr>` | the loopback TCP address the host listens on (`127.0.0.1:<port>`), for a platform whose host can't listen on a unix socket (Windows). The engine reads the run's token from `$VUKA_HOST_TOKEN` (required with this flag; never on the command line) and sends it as its first frame on every connection — the request `hello`, id 0, `{"token"}` — proceeding only on the host's empty reply. The host verifies it before sending `ready`, standing in for the socket file's permissions |
| `--manifest <path>` | the component manifest: routes, components (with their template IR), state fields, events, broadcast keys. Without it, `ready`'s params carry it |
| `--addr <addr>` | where to serve; default the app's `[server] addr` (see [The app's configuration](#the-apps-configuration)), else `:` + `$PORT`, else `:8080`. `127.0.0.1:0` picks a free port, which `ready`'s reply names |
| `--config <file>` | an override file of the app's configuration, as a Go app's `--config` (`VUKA_CONFIG` too); one dash or two, `--config=file` too |
| `--config-dump` | at `ready`, print the app's effective configuration (every key, its value, layer and source) on stdout and exit: status 0, or 1 with the errors on stderr |
| `--secure-cookie` | the visitor's session cookie (the `"session"` cap) is `Secure` on every response, not only HTTPS ones: for TLS ending at a proxy that doesn't send `X-Forwarded-Proto: https` |
| `--trusted-proxies <cidrs>` | the proxies in front of the engine, comma-separated CIDRs or addresses; default the app's `[server] trusted_proxies` (see [Production settings](#production-settings)) |
| `--compression <level>` | how hard responses are compressed, 1 (fastest) to 11 (smallest), or `off`; default the app's `[server] compression`, else 5 |
| `--max-body <bytes>` | the largest request body, negative for no limit; default the app's `[server] max_body`, else 32 MiB |
| `--health <path>` | the health endpoint's path, or `off`; default the app's `[server] health`, else `/healthz` (see [Health and metrics](#health-and-metrics)) |
| `--metrics <where>` | Prometheus metrics: a path of the app's port (`/metrics`), an address of their own (`:9100`), or `off`; default the app's `[server] metrics`, else off |
| `--no-security-headers` | send none of the security headers (a proxy in front sets them); default the app's `[server.headers]` |
| `--dev` | development (`VUKA_DEV=1` for the web app): internal errors in responses, the readable runtime, the toolbar, and each `err` frame the host answers with logged with its code and message |
| `--version` | print `vuka-engine <version>` — the version of the web module it was built from (a pseudo-version for a commit, `(devel)` when unknown) — and exit; `vuka version` reads it to warn when the engine and `vuka` drift apart |

## Lifecycle

1. The host listens on its socket — or, without unix sockets, on
   `127.0.0.1:0` — and spawns the engine.
2. The engine connects (retrying for up to 10s while the socket isn't
   there yet), authenticates with `hello` when the transport is TCP, and
   waits for `ready` (30s).
3. `ready`: the engine decodes the manifest, builds the app — each route a
   GET page rendering its component, served the way a Go page is: first
   render over HTTP, the live socket's joins, events and broadcasts — and
   listens on `--addr`. Its reply is `{"addr": "<host:port>", "caps": […]}`,
   the address it bound and the optional parts of the protocol it uses of
   those the host declared (see [Caps](#caps)). A manifest that doesn't decode, or an address it
   can't bind, is an `err` reply (`ready_failed`) and exit status 1.
4. While serving, the engine calls the host's `mount`, `event`, `info`,
   `update`, `guard` and `context` (with their caps) and `unmount` (`unmount` without
   waiting for its reply), and the host
   may send `publish` (`{"topic", "data"}`: a broadcast, delivered as
   `info` to every instance subscribed to the topic, which then
   re-renders) and `stop`.
5. `stop`: the engine stops taking requests, closes its live pages (each
   instance's `unmount` reaches the host), replies `{}`, closes the socket
   and exits with status 0. The host closing the socket, SIGINT or SIGTERM
   shut it down the same way. The shutdown has 10s: when they pass with
   work still draining, the engine logs one line naming it (requests in
   flight, connections by state, live sockets and streams, parked
   sessions, instances not unmounted yet, frames to the host not written
   yet), closes it, and still replies to `stop` and exits with status 0 —
   a degraded stop, not a failed one.

### The manifest's sources

The manifest comes from `--manifest`, from `ready`'s `{"manifest": …}`,
or both. With the file, the file is authoritative: a manifest in `ready`
must be the same JSON value, else `ready` fails. Without the file,
`ready`'s is used.

### Caps

`ready`'s params may carry `"caps"`, the optional parts of the protocol
the host takes; the engine ignores names it doesn't know, and its reply
lists those it uses. A host declaring none gets protocol v0's behaviour.

- `"update"`: a navigation to another URL of the route a page is on (a
  patch: other path parameters, another query) keeps the page's instance
  and calls `update` —
  `{"component", "session", "state", "url", "params"}` → `{"state"}` —
  with the state as the instance had it, its URL-bound fields bound
  again from the new URL (as for `mount`), and `params` the route's path
  parameters. A parameter that doesn't convert, or an `err` reply, fails
  the navigation, and the browser loads the URL. Without the cap the
  instance is unmounted and mounted afresh.
- `"resubscribe"`: the results of `event`, `info` and `update` may carry
  `"subscribe": ["topic", …]`, which replaces the instance's topics (an
  empty list leaves every one); absent, they stay. Without the cap the
  engine ignores it, and the topics are those `mount` listed.
- `"endpoints"`: the host answers `request`, one call per hit of an
  endpoint the manifest declares (see [Endpoints](#endpoints)). Without
  the cap the engine still routes the endpoints and answers them 501.
- `"guards"`: the host answers `guard`, which a manifest whose routes
  name guards (`"guards": ["signed_in", …]`) needs — without the cap,
  such a manifest fails `ready`. Before a guarded route's page renders —
  its request, its live join and every navigation to it — the engine
  asks each guard in order:
  `{"guard", "component", "route", "url", "params", "state"}` (`state`
  the fields the URL binds, as `mount` would get them; no session, as no
  instance exists yet) → `{"ok": true}`, `{"redirect": url}` (a 302, or
  a live navigation's redirect) or `{"error": {"code", "message"}}` (the
  error page: `not_found` 404, `unauthorized` 401, `bad_request` 400, any
  other code 403). An `err` reply is the page's error.
- `"layouts"`: the engine knows the manifest's `"layouts"` (templates
  compiled with `vuka ir -layout`, each with one slot) and routes'
  chains (`"layouts": ["site", "admin"]`, outermost first), rendering a
  page in its chain. The engine takes layouts whatever the caps; the cap
  in its reply tells the host it knows them.
- `"errors"`: the engine knows the manifest's `"errors"`, error pages
  (`[{"status": 404, "ir": <tree>}, {"ir": <tree>}]`, compiled like a
  page's template; one without a status answers every other status). A
  page's HTML error — a path no route serves, a guard's refusal, a URL
  parameter that doesn't convert, a failed mount — renders the page for
  its status in the engine's document, its tree reading `status`,
  `statusText` and `message` (a failure's own text only in `--dev`);
  without one, the built-in page. Taken whatever the caps.
- `"flash"`: results of `event`, `info`, `update`, `guard` and
  `request` may carry `"flash": [{"level", "text"}, …]`, messages for
  the visitor kept as a Go page's `web.Flash` keeps them — a signed
  cookie over HTTP (a guard's redirect, an endpoint's 303), the live
  connection's otherwise — and every page and layout reads them by the
  bare path `messages`, each shown once. Taken whatever the caps.
- `"session"`: the engine keeps a session per visitor and the calls
  carry the visitor (see [Sessions](#sessions)). Without the cap the
  engine sets no cookie and calls carry no `visitor`.
- `"context"`: the host answers `context`
  (`{"name", "visitor", "url", "params"}` → `{"values": {…}}`), the values
  of a template variable its manifest declares (`"context": [{"name",
  "fields", "personal"}]`), which every page, layout and template reads by
  name (`{site.title}`). The engine calls it when a render first reads the
  variable, once per request or live event, and keeps the value out of the
  page's state; on a live page the value holds until the page's URL
  changes or a result of `event`, `info` or `update` names the variable in
  `"refresh"`. A page reading a `personal` variable never shares a
  broadcast render. A manifest declaring variables without the cap is a
  `ready_failed`. The built-ins `request` (`path`, `query`, `params`),
  `csrfToken`, `messages` (the flash messages, see `"flash"`) and `page` (`title`, `component`, `route`) need no host call
  and no cap; a route's optional `"title"` is its page's.
- `"cache"`: the host may call `cache_purge` (see [The page
  cache](#the-page-cache)). The engine keeps the caches a manifest
  declares whatever the caps.

```json
→ {"id": 1, "method": "ready", "params": {"manifest": {…}, "caps": ["update", "resubscribe"]}}
← {"id": 1, "r": {"addr": "127.0.0.1:8000", "caps": ["update", "resubscribe"]}}
← {"id": 7, "method": "update", "params": {"component": "Feed", "session": "9f…", "state": {"room": "b", "items": […]}, "url": "/feed/b", "params": {"room": "b"}}}
→ {"id": 7, "r": {"state": {"room": "b", "items": []}, "subscribe": ["feed:b"]}}
```

```json
← {"id": 8, "method": "guard", "params": {"guard": "signed_in", "component": "Account", "route": "/accounts/{id}", "url": "/accounts/7", "params": {"id": "7"}, "state": {"id": 7}}}
→ {"id": 8, "r": {"redirect": "/login?next=%2Faccounts%2F7"}}
```

### The page cache

A route, or a GET endpoint, may declare
`"cache": {"ttl": 60, "tags": ["products"], "personal": false}` — `ttl`
in seconds (0.001 to 86400), `tags` optional, `personal` optional. The
engine then keeps what the host answered in its memory and answers later
hits from it with no host call, until the ttl passes or a purge names one
of the entry's tags. Nothing the manifest doesn't declare is cached.

- **A page** keeps its `mount` result, keyed by the route and the state its
  URL bound (its URL-bound fields: a query parameter the page binds no
  field from doesn't vary the key). Every load still renders, per request;
  only the host's answer is kept, so the live token, `csrfToken` and the
  visitor's flash `messages` are never cached into a page. The kept mount
  seeds the instance, so the live join of a cached page makes no host call
  either: the host first hears of the instance at its first `event`
  (`info`, `update`, `load`), with the state the engine holds, and is never
  sent the `unmount` of an instance it didn't mount. The page's `context`
  calls are kept by the variable's name and the page's URL (and the
  visitor, for a `personal` variable), its deferred `load` calls by the
  group and the state they load from, both with the route's ttl and tags;
  a result's `"refresh"` drops the kept values of the variables it names.
  `guard` calls are never kept: a guarded route asks its guards on every
  load.
- **A personal page** is kept per visitor: its cache says
  `"personal": true` (a mount that reads the visitor), or its page — its
  component's tree, its layouts', the templates they call — reads a
  `personal` variable of the host's. The visitor part of the key is a
  digest of the visitor's id, session values and user, so a session write
  is a new entry. The engine's own `csrfToken` and `messages` are read per
  request and never make a page personal.
- **An endpoint** keeps its response, keyed by the path and the query (and
  the visitor when `personal`); a request's headers don't vary the key. A
  kept response — and every 200 of a cached endpoint — is written as a
  static file is: its `ETag` (the host's, else a hash of the body),
  `Cache-Control: no-cache` unless the host set one, a 304 for a matching
  `If-None-Match`, and HEAD and ranges answered.
- **Never kept**: a result carrying anything beyond the state (and a
  mount's topics and stream operations) — flash, a session write, presence
  tracks, a push, field errors — or an endpoint's response other than a
  plain 200: another status, a `Vary` header, `Cache-Control` with
  `no-store` or `private`. The next hit calls the host again.
- **Purges**: `cache_purge` (`{"tags": ["products"]}` →
  `{"purged": 3}`; no tags drops every entry) under the `"cache"` cap; and a
  `publish` on a topic drops the entries tagged with that topic, before
  its broadcast is delivered.
- **Memory**: at most 10,000 entries per engine, the oldest dropped first
  past that; kept in the engine's memory alone, so a restart drops them
  and engines don't share them. `--dev` keeps none (as a Go app's
  development serves its frontend's files uncached): every load mounts,
  and the engine logs once that it keeps no page cache.

```json
→ {"id": 3, "method": "cache_purge", "params": {"tags": ["products"]}}
← {"id": 3, "r": {"purged": 2}}
```

### Engine-run reads

A component may declare `"reads"`: queries the engine runs against the
app's database on its own pool, filling the state before the page renders
(#203). The manifest's `"db": {"dir": "/srv/app"}` declares the database —
its config's `db` section, whose `url` (`sqlite:///app.db`,
`postgres://…`, `mysql://…`; `DB_URL` and every layer as for any setting)
the engine opens with its own drivers; `dir` is where a relative SQLite
path is read from. Reads without `"db"` refuse the manifest.

```json
"reads": [{"name": "orders", "sql": "select id, total from orders where status = :status order by id",
           "params": {"status": {"field": "status", "default": "open"}}, "into": "orders",
           "where": "pages/orders.vuka.html:5"}],
"mount": {"state": {"status": "open", "orders": []}, "subscribe": ["orders"]}
```

- `sql` is one `SELECT` (or `WITH … SELECT`), its parameters `:name`
  placeholders the engine always binds — never splices — from a URL-bound
  `field` (its `default` when the URL leaves it out), the `visitor`
  (`id`, `user.id`, `values.<key>`) or a `config` key. At `ready` every
  read is compiled by the database (prepared; SQLite's `EXPLAIN`): a wrong
  table or column fails `ready` with the driver's message and the read's
  `where`.
- `into` names the field (kind `any`) the rows fill: a list of row
  objects, or with `one` the first row's object or null. A read without
  `into` (and with `one`) fills the fields its columns name, converted to
  their kinds; no row is the page's 404.
- A component's reads run in one read-only transaction (a SQLite
  connection is also `query_only`) at mount — before the host's `mount`,
  which gets their rows — and again when a patch moves the instance to
  another URL of its route. A result's `"reread": ["orders"]` (an event,
  info, update or change that wrote what they read) runs the named reads
  over its state before the render.
- A component declaring `"mount"` is mounted by the engine alone, from
  its `state` (the host's defaults), the URL's fields and the reads, with
  its `subscribe` topics: no `mount` call, no `update` call for its
  patches, no `unmount`. Its first host call is its first event.
- With the page cache, a cached page keeps its mount, reads included,
  keyed as usual; reads binding the visitor make it personal. A publish
  on its tag (or `cache_purge`) is what makes the next load read again.

### Endpoints

The manifest's `"endpoints"`, `[{"method", "path", "params"}]`, are plain
request/response routes beside the pages: `method` one of GET, POST,
PUT, PATCH, DELETE (a GET answers HEAD too), `path` segments as a
route's, `params` a kind (`string`, `int`, `float`, `bool`) for path
parameters (string when not listed). A GET endpoint may not take a page
route's paths, nor two endpoints of one method each other's.

Each hit is one `request` call:

```json
← {"id": 9, "method": "request", "params": {"endpoint": "/api/items/{id}", "method": "GET",
     "url": "/api/items/7?q=a", "params": {"id": 7}, "query": {"q": ["a"]},
     "headers": {"accept": "application/json", "user-agent": "…"}}}
→ {"id": 9, "r": {"status": 200, "headers": {"Cache-Control": "no-store"},
     "body": {"kind": "json", "data": {"id": 7}}}}
```

- A path parameter that doesn't convert to its kind is a 404; the host
  isn't called.
- `headers` holds only Accept, Accept-Language, Content-Type, If-Match,
  If-Modified-Since, If-None-Match, If-Unmodified-Since, Referer,
  User-Agent and X-Requested-With, by lower-case name, several values
  joined by `", "`. Cookies, Authorization and proxy headers stay with
  the engine.
- `body` (absent when empty) is `{"kind": "json", "data": <value>}` for
  application/json and `*/*+json` (a body that isn't JSON is a 400),
  `{"kind": "text", "data": "…"}` for text/*, form-urlencoded, XML and
  JavaScript that is UTF-8, else `{"kind": "base64", "data": "…"}`.
- The result's `status` (default 200) is 200–599; its `headers` may be
  only Cache-Control, Content-Disposition, Content-Language,
  Content-Type, ETag, Expires, Last-Modified, Location (with 201 or 3xx),
  Retry-After and Vary; its `body` is as the request's, absent for none
  (and for 204 and 304). Content-Type defaults by the body's kind:
  application/json, text/plain; charset=utf-8, application/octet-stream.
  A result breaking these is refused: a 500, logged.
- Bodies are capped at 1 MiB (the decoded bytes) each way: a request
  over it is a 413 without a call, a response over it is refused. No
  streaming in this version.
- An `err` reply maps by its code: `bad_request` 400, `unauthenticated`
  401, `forbidden` 403, `not_found` 404, `conflict` 409, `invalid` 422
  (the message is the response's), `unknown_method` 501; any other code
  is a 500 whose message shows only under `--dev`.
- Endpoints are app routes: the cross-origin protection refuses a
  browser's cross-site POST, PUT, PATCH or DELETE (scripts and servers
  that send no Origin pass).

### The stylesheet

The manifest's `"css"`, when present, is the path of the app's stylesheet,
a file the host keeps built (the Python SDK with `vuka css`): absolute, or
relative to the engine's working directory. Every page links it as a Go
app's pages link theirs:

- Without `--dev` the engine reads it once, at `ready` (a missing file
  fails `ready`), and pages link `/_vuka/app.css?v=<tag>`, served
  immutable by that tag and revalidated by its ETag without it.
- With `--dev` the file is re-read when it changes, as `vuka run`'s is:
  pages inline it, and open pages swap it in when it changes, without a
  reload. A host rebuilding it needs no new manifest.

Without the key pages link no stylesheet. Files the stylesheet references
with `url()` are served from the static assets directory, below.

### Static assets

The manifest's `"assets"`, when present, is a directory of the host's
static files (the Python SDK's `public/`): absolute, or relative to the
engine's working directory; one that isn't a directory fails `ready`. Its
files are served at the root — `public/logo.svg` at `/logo.svg` — by the
mount a Go app's `app.Static` serves its files with, under the same rules:

- A file's ETag is a hash of its content. A name carrying a content hash
  (`logo.3f9a1c2b.png`, `index-BkL2x9aQ.js`) is cached for good
  (`public, max-age=31536000, immutable`); any other name is revalidated
  on each use (`public, max-age=0, must-revalidate`).
- The `.br` or `.gz` beside a file goes to a browser taking that encoding;
  else a compressible file is encoded once.
- A directory is its `index.html`, never a listing; a dotfile, or anything
  under a dot directory but `.well-known`, is a 404, as is a path no file
  is at. No path or symlink leads out of the directory.
- Page routes, endpoints and the engine's own paths (`/_vuka/…`) win over
  a file at the same path. A GET to a path only another method's endpoint
  takes (a `POST` one) is the mount's: a 404 when no file is there, not a
  405, as in a Go app with a static mount at the root.
- A file's response sets no session cookie (below), so it stays cacheable.
- Each request opens the file afresh, so a file the host changes or adds
  is served as it now is, with or without `--dev`; nothing is rebuilt and
  no new manifest is sent.

### Sessions

With the `"session"` cap the engine owns a server-side session per
visitor, as a Go app's auth module owns its sign-in session: the host
reads it in the calls' `"visitor"` and writes it through results'
`"session"`; it never sees or sets a cookie.

- The cookie, `vk_visitor`, holds 32 random bytes (base64url):
  `HttpOnly`, `SameSite=Lax`, `Path=/`, `Max-Age` 14 days, `Secure` on
  HTTPS (`r.TLS`, or `X-Forwarded-Proto: https`) or with
  `--secure-cookie`. The engine sets it on the first HTTP response a
  browser without one gets (a page, an endpoint; not a static file), and again when the
  session it names ended; a live page's socket has no response, and
  carries the cookie its page's response set. The CSRF protection knows
  it as a session cookie (`web.SessionCookies`), as auth's.
- `mount`, `event`, `info`, `update`, `guard` and `request` carry
  `"visitor": {"id", "values", "user"}`. `id` is the session's id —
  the SHA-256 of the cookie's value, hex, never the value itself —
  the same across the visitor's pages, tabs and requests until the
  session is cycled or ends, and distinct from an instance's
  `"session"`. `values` are the session's values (`{}` for none),
  read at each call. `user` is `null`: the engine signs no one in for
  host apps yet.
- The results of `mount`, `event`, `update` and `request` may carry
  `"session": {"set": {…}, "delete": […], "cycle": true}`: values set
  (JSON values) and deleted, applied once the call returns. `cycle`
  gives the session a new cookie and id, its values kept — what a
  sign-in does, so an id planted before it is worth nothing after — and
  closes the live pages of the old session (code 4001: they reload
  under the new one). A cycle sets a cookie, so it needs an HTTP
  response: a `request`'s, or a `mount`'s in a page's first render;
  from an `event`, an `update` or a live join's `mount` it is the
  call's error (`session_cycle_live`) and nothing of the write applies.
  `info` and `guard` results write no session (an `info` writing one is
  an error: a topic's message may reach many visitors).
- Sessions are in the engine's memory, as auth's default
  `MemorySessions`: lost when the engine exits, not shared between
  engines; one lasts 14 days from its first write.

```json
← {"id": 10, "method": "event", "params": {"component": "Cart", "session": "4c…", "state": {"count": 0},
     "event": "Add", "args": [], "visitor": {"id": "e3b0…", "values": {}, "user": null}}}
→ {"id": 10, "r": {"state": {"count": 1}, "session": {"set": {"count": 1}}}}
← {"id": 11, "method": "request", "params": {"endpoint": "/signin", "method": "POST", …,
     "visitor": {"id": "e3b0…", "values": {"count": 1}, "user": null}}}
→ {"id": 11, "r": {"status": 303, "headers": {"Location": "/"},
     "session": {"set": {"user_id": 7}, "cycle": true}}}
```

### The app's configuration

A host app reads `vuka.toml` and the environment as a Go app does
(`web/config`): the engine resolves every layer and hands the host the
values, so the precedence rules, the conversions and the errors are one
implementation. The manifest declares:

- `"config"`: the app's tables, `[{"section": "pay", "fields": {"retries":
  "int", "timeout": "duration", "smtp.host": "string"}, "defaults":
  {"retries": 3, "timeout": "30s"}, "from": "app.py:12"}]` — a Go app's
  `config.Section`, its struct spelled as fields. Kinds are `string`,
  `int`, `float`, `bool`, `duration`, `any`, a list of one (`[]int`) or a
  table of one (`map[string]int`); a dotted field is a sub-table's key.
  Defaults are written as a file writes them (a duration as `"30s"`);
  `from` is what errors and the dump name as the declaration.
- `"config_file"`: the project's `vuka.toml` (absolute, or relative to the
  engine's working directory) — the base layer, as a Go module's file is
  under `vuka run`. Nothing is read beside the engine's binary.

With either, or the `"config"` cap, the engine resolves at `ready`, before
serving: each key from its environment variable (`pay.retries` is
`PAY_RETRIES`), the env files a top-level `dotenv` names, the `--config`
file, the project file, then the default. A key of a declared table no
field takes, a value that doesn't convert, and a default that doesn't,
fail `ready` (`ready_failed`) with web/config's messages, each with its
file and line or variable, never the value. `[db]` in a host app's files
fails `ready` too — it is the Go build's — unless the manifest declares a
`db` section of its own: then the table is the host's database, and its
`url` is the one engine-run reads open. `server.addr`, when set, is where
the engine listens without `--addr`; `$PORT` wins over a file's value, not
over `SERVER_ADDR`.

With the `"config"` cap, `ready`'s reply carries the values, by section and
field (a sub-table's nested), a duration as a number of seconds, and the
host may call `config` for any key:

```json
← {"id": 1, "r": {"addr": "127.0.0.1:8000", "caps": ["config"],
     "config": {"pay": {"retries": 5, "timeout": 30, "smtp": {"host": "mail"}}}}}
→ {"id": 4, "method": "config", "params": {"key": "feature.beta", "kind": "bool"}}
← {"id": 4, "r": {"value": true, "layer": "env", "from": "FEATURE_BETA"}}
```

An unset key's result is `{}`; a value that doesn't convert is an `err`
reply, `bad_value`, naming where it was set.

### Production settings

What a Go app sets with `web.TrustedProxies`, `web.Headers` /
`web.NoSecurityHeaders`, `web.Compression` and `web.MaxRequestBody`, a host
app sets in `[server]` — its SDK declares the keys beside `addr` and the
engine reads them — or with the flags above, a flag over the table. Each is
that option of the app, so it behaves as a Go app's; unset, a Go app's
defaults apply.

```toml
[server]
trusted_proxies = ["10.0.0.0/8"]  # SERVER_TRUSTED_PROXIES="10.0.0.0/8,10.1.2.3"
compression     = 5               # 1–11, or "off"; SERVER_COMPRESSION
max_body        = 67108864        # bytes; negative: no limit; SERVER_MAX_BODY

[server.headers]                  # SERVER_HEADERS_CSP, …
enabled              = true       # false: none of them
content_type_options = "nosniff"
referrer_policy      = "strict-origin-when-cross-origin"
frame_options        = "DENY"     # or SAMEORIGIN; "-" leaves a header out
csp                  = "frame-ancestors 'none'"
hsts                 = "8760h"    # sent on HTTPS requests; negative leaves it out
hsts_subdomains      = false
```

- **`trusted_proxies`**: only from a peer it names does the engine read
  `X-Forwarded-For` (else `Forwarded`) for the client's address, and
  `X-Forwarded-Proto` for HTTPS. The client's address is what the login
  throttle (`"identity"`) and the live socket's per-address cap count by:
  behind a load balancer without it, every visitor is the balancer, and
  with it the address is the nearest hop the trusted proxies didn't add —
  one a client wrote itself is never believed. Per-visitor cache keys are
  the visitor's session, not the address.
- **`compression`**: brotli (gzip for browsers without it) at that level for
  what pages and endpoints write; `off` for an app behind a proxy that
  compresses, which sends fixed content (the runtime, stylesheets, island
  chunks) as it is too. Live sockets' messages are compressed as before.
- **`max_body`**: a request whose body is longer — a form, a push, an
  endpoint's — is a 413 before the host hears of it. An endpoint's body
  stays within its own cap (1 MiB, the protocol's) whatever `max_body`
  allows. Upload fields keep their own limits (`max_size`), as a Go app's
  do: `max_body` doesn't cut a file a field takes.
- **`headers`**: each key replaces that header's default; `"-"` (for
  `hsts`, a negative duration) leaves one out; `enabled = false` sends none,
  and with another key set fails `ready`.

A value that can't be served fails `ready` (`ready_failed`), naming the key
and where it was set: an entry of `trusted_proxies` that is neither a CIDR
nor an address, a `compression` outside 1–11, a `max_body` of 0, a frame
option other than `DENY` or `SAMEORIGIN`, a control character in a header,
or `enabled = false` beside another header key.

### Several replicas

Several engines, each with its host, may serve one app behind a load
balancer (#186). They share what a Go app's replicas share, through the
same seams (`web.WithRelay`, `web.LiveKey`, `web.CronLock`), on one Redis
the app's `[server]` names (the host declares the three keys beside `addr`):

| key | environment | what |
|---|---|---|
| `relay` | `SERVER_RELAY` | `redis://[user:password@]host[:port][/db]` (`rediss://` over TLS); every replica the same |
| `live_key` | `SERVER_LIVE_KEY` | the join tokens' key, at least 32 bytes, every replica the same: a page one engine rendered joins another (its route mounts afresh there) |
| `replicas` | `SERVER_REPLICAS` | how many engines serve the app; above 1 a relay is required |

Through the relay (the channel `vuka:<app>`):

- **publish**: each engine delivers to its own pages at once; the others
  get the message as JSON, drop their caches' entries tagged with the
  topic as the publishing engine did, then deliver it.
- **cache_purge** and the shared cache's **cache_delete** reach every
  engine's caches. Values are never copied: each engine keeps its own
  entries, and only invalidations travel (a `cache_set` stays on its
  engine).
- **presence**: an engine sends its members of a topic when they change
  (a burst in one message) and all of them every 10s; its lists hold
  every engine's members. An engine that stops says so, and one not heard
  from for 30s leaves with its members.
- **crons**: each tick is claimed with `SET vuka:<app>:cron:<name>:<tick>
  <holder> NX PX 3600000` — a lease of the store seam's on the relay —
  so one engine runs it.

What stays an engine's own: its live pages and their sockets (the load
balancer must keep a socket on the engine that accepted it — any balancer
does for a WebSocket; the event-stream fallback needs affinity), parked
pages awaiting their rejoin, uploads, both caches' values, and its host's
workers and processes — and, on the default memory store, the visitors'
sessions and sign-ins, tokens and the login throttle (route a visitor to
one engine — cookie or address affinity — or they sign in again on
another; a shared store below removes that). `ready` fails on
`replicas` above 1 without a relay, a relay without a `live_key`, a
`live_key` under 32 bytes, a URL that isn't `redis://` or `rediss://`,
and a relay that doesn't answer.

### The store

Where the engine keeps what outlives a request (#226): the visitors'
sessions and sign-ins, users' versions and revocations, opaque tokens,
the login throttle's counts and — without a relay — cron tick claims. The
app's `[server] store` (`SERVER_STORE`, `--store`; the host declares it
beside `relay`):

| `store` | where | restart | engines |
|---|---|---|---|
| `memory` (default) | the engine's memory | signs everyone out, ends tokens | each its own |
| `redis` | the relay's Redis, keys `vuka:<app>:…` | kept | shared |
| `db` | the table `vuka_store` of the app's `[db]` database (SQLite, PostgreSQL, MySQL; made when missing) | kept | shared |

`ready` fails on `redis` without a `relay` (and so a `live_key`), on `db`
without a `[db]` url, and on another value. On a shared store a sign-in,
a session's values, a token and the throttle's counts are every engine's
— a visitor needs no affinity, only its socket does — and a sign-out,
`refresh_user` or `revoke_user` on one engine reaches the next call on
every other (a live page elsewhere is refused at its next event, closed
at its next check). The page cache and the shared cache's values stay
each engine's memory. A store that can't be reached answers a request
needing the session 503, lets a login through unthrottled (logged), and
skips a cron tick (logged). The store holds hashes, never a cookie or a
token; a session's values are the app's data — protect the store as the
database. `internal/store` is the seam: get/set with a ttl,
compare-and-swap, delete, leases (acquire, renew, release), a watch on
the memory backend.

### Health and metrics

A load balancer's probe and a Prometheus scrape are the engine's to
answer: the host is never called for them, beyond the readiness check's
ping. The host's SDK declares the two keys beside `addr`.

```toml
[server]
health  = "/healthz"   # the default; false: none. SERVER_HEALTH
metrics = ":9100"      # off by default; "/metrics" (or true) on the app's port. SERVER_METRICS
```

- **Readiness**, `GET <health>`: the engine serving and its host
  answering. The engine sends `ping` over each connection to the host —
  every process's, not through the calls' queue, so a busy host isn't a
  down one — and counts those answering within 750ms; probes within a
  second of one share its answer. The JSON is what a Go app's `ormweb`
  health route answers: `{"status": "ok", "host": {"processes": 2,
  "answering": 2}}` (200), `"degraded"` when some processes don't answer
  (200), `"down"` when none does or the engine is stopping (503).
- **Liveness**, `GET <health>/live`: `{"status": "ok"}` while the engine
  serves; no host call.
- Both are answered before the app: no session cookie, no compression, no
  request log, `Cache-Control: no-store`, and not counted in the request
  metrics. A manifest route or endpoint at the path keeps it, and the
  engine logs that it serves no health endpoint.
- **Metrics** are the Prometheus text format (version 0.0.4). Off, nothing
  is recorded: neither the requests, the host's calls nor the caches are
  wrapped. On the app's port they are public like any page: prefer an
  address of their own, or a proxy rule keeping the path internal.
- Every counter is the engine's: a host serving from several processes is
  counted once, by the engine that schedules its calls.

| metric | type | labels |
|---|---|---|
| `vuka_http_requests_total` | counter | `route`, `method`, `code` |
| `vuka_http_request_duration_seconds` | histogram | `route`, `method` (live sockets and event streams not timed) |
| `vuka_http_requests_in_flight` | gauge | |
| `vuka_host_calls_total` | counter | `method` |
| `vuka_host_call_duration_seconds` | histogram | `method` (from the call to the reply, waiting for a process included) |
| `vuka_host_call_errors_total` | counter | `method`, `code` |
| `vuka_host_processes`, `vuka_host_processes_target`, `vuka_host_process_concurrency` | gauge | |
| `vuka_host_process_calls_in_flight` | gauge | `process` (its index) |
| `vuka_host_calls_waiting` | gauge | calls waiting for a process: every one at its concurrency |
| `vuka_host_calls_queued` | gauge | calls waiting behind their session's call in flight |
| `vuka_cache_requests_total` | counter | `cache` (`page`, `kv`), `result` (`hit`, `miss`) |
| `vuka_cache_entries` | gauge | `cache` |
| `vuka_live_connections` | gauge | `transport` (`websocket`, `sse`) |
| `vuka_live_joined`, `vuka_live_parked` | gauge | |
| `vuka_broadcasts_total`, `vuka_broadcast_deliveries_total` | counter | (deliveries: the connections the messages were handed to) |
| `vuka_cron_runs_total` | counter | `cron`, `outcome` (`ok`, `error`) |

Labels are bounded: `route` is the manifest route's or endpoint's path as
written (`/items/{id}`), `/_vuka/live`, `/_vuka/` (the engine's other
paths) or `other` (a static file, a path nothing serves) — never a
request's own path or query, which may carry an id or a token; `method` is
a standard method or `other`; a host's error `code` outside the
protocol's is `other`.

### Islands

The manifest's `"islands": {"dir": …}` names the directory the host keeps
its islands built in — `vuka islands` builds the component files of an
islands directory into it: `manifest.json` and the chunks under `i/`, a
Go app's built islands' layout — absolute, or relative to the engine's
working directory. A tree places an island with an island node; the
engine renders the host element the browser runtime mounts it in, as a
Go page's, and serves the directory as a Go app's islands:

- Without `--dev` the manifest is read once, at `ready` (a missing one,
  or one without an island a tree places, fails `ready`), and the chunks
  under `/_vuka/i/` are served immutable, their `.br`/`.gz` encodings
  taken.
- With `--dev` the directory is followed as `vuka run`'s is: a rebuilt
  manifest is re-read and open pages told, the chunks revalidated, and
  an island not built yet says so on the page. A host rebuilding its
  islands needs no new manifest.

A re-render changing an island's props patches them alone: the runtime
hands the mounted component its new props, never remounting it. A call
of a function prop sends its event with the call's first argument.

## The protocol, as implemented

Frames are a 4-byte big-endian length and one JSON object (at most
64 MiB). A request is `{"id", "method", "params"}`; its reply is
`{"id", "r"}` or `{"id", "err": {"code", "message"}}`. Each side numbers
its own requests, so a frame with `method` is the peer's request and one
without is a reply to one of the receiver's. Replies may arrive in any
order; a frame that breaks the framing closes the connection.

`ping` (`{}` → `{}`) is the engine's readiness check; a host answers it
at once, off the work of its calls. A host predating it answers
`unknown_method`, which counts as answering.

The engine's `err` codes for the host's requests: `not_ready` (`publish`,
`config`, `cache_purge` or `stop` before `ready` was answered), `already_ready`,
`stopping`, `bad_params`, `bad_value` (`config`), `ready_failed`,
`unknown_method`.
