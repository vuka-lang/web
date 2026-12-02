// Package uploadhook reaches, from the module's internal packages, the
// app's upload route that package web keeps to itself: a host engine
// (internal/hostengine) answers the uploads of its pages' upload fields
// there, where the browser runtime sends a chosen file, instead of
// ui.File's. Package web sets Set; app is a *web.App.
package uploadhook

import "net/http"

// Set makes h answer app's upload route (POST /_vuka/upload), behind the
// app's own protections, before app serves.
var Set = func(app any, h http.Handler) {}
