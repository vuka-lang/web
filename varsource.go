package web

import "context"

// The store's side of renderers outside Go code — a host page's tree
// (ui/live/host) — which find it by ui.VarSourceOf and read through these
// rather than through Var and RefreshVars.

// VarValue is the template variable name, as Var reads it: recorded
// against the component rendering, so a live page renders it again when
// it changes.
func (st *varStore) VarValue(ctx context.Context, name string) (any, error) {
	return VarErr[any](ctx, name)
}

// RefreshVars makes the processors giving names run again on their next
// read, as the package's RefreshVars does.
func (st *varStore) RefreshVars(ctx context.Context, names ...string) {
	RefreshVars(ctx, names...)
}
