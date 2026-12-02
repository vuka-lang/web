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
| `--host-sock <path>` | the unix socket the host listens on (required) |
| `--manifest <path>` | the component manifest: routes, components (with their template IR), state fields, events, broadcast keys. Without it, `ready`'s params carry it |
| `--addr <addr>` | where to serve; default `:` + `$PORT`, else `:8080`. `127.0.0.1:0` picks a free port, which `ready`'s reply names |
| `--dev` | development (`VUKA_DEV=1` for the web app): internal errors in responses, the readable runtime, the toolbar, and each `err` frame the host answers with logged with its code and message |

## Lifecycle

1. The host listens on its socket and spawns the engine.
2. The engine connects (retrying for up to 10s while the socket isn't
   there yet) and waits for `ready` (30s).
3. `ready`: the engine decodes the manifest, builds the app — each route a
   GET page rendering its component, served the way a Go page is: first
   render over HTTP, the live socket's joins, events and broadcasts — and
   listens on `--addr`. Its reply is `{"addr": "<host:port>"}`, the
   address it bound. A manifest that doesn't decode, or an address it
   can't bind, is an `err` reply (`ready_failed`) and exit status 1.
4. While serving, the engine calls the host's `mount`, `event`, `info`
   and `unmount` (`unmount` without waiting for its reply), and the host
   may send `publish` (`{"topic", "data"}`: a broadcast, delivered as
   `info` to every instance subscribed to the topic, which then
   re-renders) and `stop`.
5. `stop`: the engine stops taking requests, closes its live pages (each
   instance's `unmount` reaches the host), replies `{}`, closes the socket
   and exits with status 0. The host closing the socket, SIGINT or SIGTERM
   shut it down the same way.

### The manifest's sources

The manifest comes from `--manifest`, from `ready`'s `{"manifest": …}`,
or both. With the file, the file is authoritative: a manifest in `ready`
must be the same JSON value, else `ready` fails. Without the file,
`ready`'s is used.

## The protocol, as implemented

Frames are a 4-byte big-endian length and one JSON object (at most
64 MiB). A request is `{"id", "method", "params"}`; its reply is
`{"id", "r"}` or `{"id", "err": {"code", "message"}}`. Each side numbers
its own requests, so a frame with `method` is the peer's request and one
without is a reply to one of the receiver's. Replies may arrive in any
order; a frame that breaks the framing closes the connection.

The engine's `err` codes for the host's requests: `not_ready` (`publish`
or `stop` before `ready` was answered), `already_ready`, `stopping`,
`bad_params`, `ready_failed`, `unknown_method`.
