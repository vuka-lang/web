package web

import (
	"context"
	"reflect"
	"time"

	"github.com/vuka-lang/vuka/v2"
	"github.com/vuka-lang/web/v2/cron"
	"github.com/vuka-lang/web/v2/internal/cronhook"
)

// A cron whose run is another process's call (cronhook.Add): a host app's
// (internal/hostengine). It is a cron as App.Cron declares one — scheduled,
// locked, recorded and run by hand the same way — whose function gets the
// tick it runs for.

type cronTickKey struct{}

// cronTick is the tick a run is for: the schedule's, or the time a run by
// hand started.
type cronTick struct {
	at     time.Time
	manual bool
}

func init() {
	cronhook.Add = func(app any, name, spec, where string, call func(context.Context, time.Time, bool) error) {
		a := app.(*App)
		a.mutable("Cron")
		fn := func(ctx context.Context) error {
			t, _ := ctx.Value(cronTickKey{}).(cronTick)
			return call(ctx, t.at, t.manual)
		}
		s := &cronSpec{name: name, spec: spec, where: where, fn: reflect.ValueOf(fn), params: []vuka.Param{{Type: contextType}}}
		if _, err := cron.Parse(spec); err != nil {
			s.err = failure("E0411", "cron "+name+" ("+whereName(where)+")", where, err)
		}
		a.cronSpecs = append(a.cronSpecs, s)
	}
}

// withTick is ctx carrying the tick a run of a cron is for.
func withTick(ctx context.Context, at time.Time, manual bool, start time.Time) context.Context {
	if at.IsZero() {
		at = start
	}
	return context.WithValue(ctx, cronTickKey{}, cronTick{at: at, manual: manual})
}
