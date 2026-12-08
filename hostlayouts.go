package web

import (
	"context"
	"fmt"
)

// HostLayouts is what an embedding engine keys the instances of its live
// layouts by, as a Go app's layouts are (loadLayouts): names are the
// layouts of the route's chain, outermost first. On a navigation of a live
// connection the layouts of the page it leaves, from the outermost down to
// the first that differs, keep the navigation they were first rendered on —
// the connection then keeps their instances (Route.Keep) — and the ones
// after are keyed by this one. keys[i] is layout i's key; slot keys the
// page below (ui.Keyed), the connection's navigation it renders for, so the
// page's components mount afresh. The layouts rendered are recorded on the
// join for the next navigation.
func HostLayouts(ctx context.Context, names []string) (keys []any, slot any) {
	j, _ := ctx.Value(joinKey{}).(*join)
	var held []heldLayout
	gen := 0
	if j != nil && j.why == "navigate" {
		held, gen = j.held, j.nav
	}
	keep := make([]heldLayout, 0, len(names))
	keys = make([]any, len(names))
	k := 0 // the layout of held next in line, -1 past the first that differs
	for i, n := range names {
		g := gen
		if k >= 0 && k < len(held) && held[k].name == n {
			g = held[k].gen
			k++
		} else {
			k = -1
		}
		keep = append(keep, heldLayout{name: n, gen: g})
		keys[i] = fmt.Sprintf("%s#%d", n, g)
	}
	var key slotKey
	if j != nil {
		j.layouts = keep
		key.n = j.slot
	}
	return keys, key
}
