// Package islandhook reaches, from the module's internal packages, the
// islands option package web keeps to itself: a host app's islands
// (internal/hostengine) are a directory its host keeps built by vuka
// islands, served as a Go app's built islands are.
package islandhook

// Dir is a web.Option making the app's islands the ones built into dir —
// its manifest.json and the chunks under i/, a Go app's built islands'
// layout. In development the directory is followed as vuka run's is: its
// manifest re-read when it changes, open pages told, chunks revalidated
// on every request; otherwise the manifest is read once when the app is
// built and the chunks served immutable, as a frontend's built islands
// are, a missing manifest or an island placed (each of placed) that it
// doesn't have failing the build. Package web sets it.
var Dir func(dir string, placed []string) any
