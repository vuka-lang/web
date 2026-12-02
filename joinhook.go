package web

import (
	"context"

	"github.com/vuka-lang/ui/v2"
	"github.com/vuka-lang/web/v2/internal/joinhook"
)

func init() {
	joinhook.TakesPatch = func(ctx context.Context, comp ui.Stateful, msg any) {
		j, ok := ctx.Value(joinKey{}).(*join)
		if !ok || comp == nil {
			return
		}
		if j.updates == nil {
			j.updates = map[ui.Stateful]any{}
		}
		j.updates[comp] = msg
	}
}
