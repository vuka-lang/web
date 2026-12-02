// Package csshook reaches, from the module's internal packages, the app
// stylesheet option package web keeps to itself: a host app's stylesheet
// (internal/hostengine) is a file its host keeps built, linked and served
// as a Go app's.
package csshook

// File is a web.Option making the app's stylesheet the file at path: in
// development re-read when it changes and swapped on open pages, as the
// one vuka run keeps built; otherwise read once when the app is built and
// linked by its content's tag, served immutable, as the one vuka build
// embeds. A file missing then fails the build. Package web sets it.
var File func(path string) any
