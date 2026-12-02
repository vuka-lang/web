// Package stophook reaches, from the module's internal packages, the parts
// of an app's shutdown package web keeps to itself: a server it doesn't run
// (internal/hostengine's) closes the app's live connections when its
// Shutdown starts, as web.App.Run's server does — a live page served over
// the event-stream fallback is a request in flight, which Shutdown waits
// for — forces them closed when the shutdown's deadline passes, and names
// what was still open then. Package web sets the functions; app is a
// *web.App.
package stophook

// Live is what an app's live side holds open while it stops.
type Live struct {
	Sockets int // live connections over a WebSocket
	Streams int // live connections over the event-stream fallback
	Joined  int // of those, the ones joined to a page
	Parked  int // live sessions rendered and waiting for their join
	Parts   int // pages' deferred parts waiting for the runtime's request
	Dev     int // development socket connections
}

// Close starts closing app's live connections, parked sessions and
// development sockets, returning once they are closed: each connection is
// told the server is going away and given its close handshake.
var Close = func(app any) {}

// Force ends app's live connections now, without a close handshake: what
// is left of Close once the shutdown's deadline passed.
var Force = func(app any) {}

// Open is what app holds open now.
var Open = func(app any) Live { return Live{} }
