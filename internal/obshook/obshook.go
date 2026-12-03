// Package obshook reaches, from the module's internal packages, counters
// package web keeps to itself for an app's metrics: internal/hostengine's
// Prometheus endpoint reads its app's broadcasts through it. Package web
// sets the function; app is a *web.App.
package obshook

// Broadcasts is what an app's live side delivered since it started.
type Broadcasts struct {
	Published uint64 // messages delivered to this app's pages: published here, or reaching it over the relay
	Delivered uint64 // the connections those messages were handed to: their fan-out, summed
}

// Broadcast is app's broadcasts so far.
var Broadcast = func(app any) Broadcasts { return Broadcasts{} }
