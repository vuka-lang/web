package web

import "context"

// The store's side of renderers outside Go code — a host page's tree
// (ui/live/host) — which find it by ui.VarSourceOf and read through these
// rather than through Var, Flash and RefreshVars.

// VarValue is the template variable name, as Var reads it: recorded
// against the component rendering, so a live page renders it again when
// it changes.
func (st *varStore) VarValue(ctx context.Context, name string) (any, error) {
	return VarErr[any](ctx, name)
}

// Flash adds a message for the visitor, as the package's Flash does.
func (st *varStore) Flash(ctx context.Context, level, text string) error {
	return Flash(ctx, level, text)
}

// RefreshVars makes the processors giving names run again on their next
// read, as the package's RefreshVars does.
func (st *varStore) RefreshVars(ctx context.Context, names ...string) {
	RefreshVars(ctx, names...)
}
