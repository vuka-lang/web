// Package cronhook reaches, from the module's internal packages, the
// app's crons as package web keeps them: a host app's crons
// (internal/hostengine) are Go crons — the app's scheduler, its lock, the
// toolbar's Crons panel and RunCron — whose run is a call of the host.
package cronhook

import (
	"context"
	"time"
)

// Add schedules call as a cron of app (a *web.App not built yet), as
// App.Cron does: named name, by spec, shown as declared at where ("Func
// at file:line", as the toolbar and the build's errors show a Go cron's).
// call gets the tick the schedule runs it for, or — run by hand (RunCron,
// the toolbar) — the time the run started, manual then. Package web sets
// it.
var Add func(app any, name, spec, where string, call func(ctx context.Context, tick time.Time, manual bool) error)
