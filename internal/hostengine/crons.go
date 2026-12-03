package hostengine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/web/v2"
	"github.com/vuka-lang/web/v2/cron"
	"github.com/vuka-lang/web/v2/internal/cronhook"
	"github.com/vuka-lang/web/v2/internal/hostproto"
)

// Crons (vuka-lang/web#187): the manifest's crons are Go crons of the
// engine's app (web.App.Cron) — Go's scheduler, which never overlaps a
// cron's runs and runs a missed tick at the next one, its CronLock (the
// one process's: replicas ride the replica backend, web#186), its logs,
// the toolbar's Crons panel with its Run now, and RunCron — whose run is
// the host's cron call, which the host declares it answers with ready's
// "crons" cap. The call's err frame is the run's failure, logged and
// shown as a Go cron's; the schedule goes on.

// checkCrons refuses a manifest declaring crons from a host that didn't
// declare the cap, and a spec Go's cron parser doesn't take, with its
// message.
func checkCrons(m *host.Manifest, caps hostproto.Caps) error {
	if len(m.Crons) > 0 && !caps.Crons {
		return fmt.Errorf("the manifest declares crons (%s), and the host didn't declare the %q cap: a host answering the cron call lists it in ready's caps", m.Crons[0].Name, hostproto.CapCrons)
	}
	for i, c := range m.Crons {
		if _, err := cron.Parse(c.Spec); err != nil {
			return fmt.Errorf("the manifest's crons[%d] (%s): %v", i, c.Name, err)
		}
	}
	return nil
}

// registerCrons adds the manifest's crons to app, each run calling b's
// cron. A manifest without crons leaves the app none: NoCrons then, as
// before.
func registerCrons(app *web.App, m *host.Manifest, b host.HostBridge) {
	if len(m.Crons) > 0 && testCronApp != nil {
		testCronApp(app)
	}
	for _, c := range m.Crons {
		where := c.Where
		if where == "" {
			where = "host " + m.Name
		}
		name := c.Name
		cronhook.Add(app, name, c.Spec, where, func(ctx context.Context, tick time.Time, manual bool) error {
			return cronCall(ctx, b, hostproto.NewCronRequest(name, tick, manual))
		})
	}
}

// cronOptions are the app's options for m's crons: NoCrons without any.
func cronOptions(m *host.Manifest) []web.Option {
	if len(m.Crons) == 0 {
		return []web.Option{web.NoCrons()}
	}
	if testCronClock != nil {
		return []web.Option{web.CronClock(testCronClock)}
	}
	return nil
}

// testCronClock, set by a test, schedules the crons by a virtual clock
// (crontest.Clock) instead of the system's.
var testCronClock cron.Clock

// testCronApp, set by a test, gets the app scheduling crons: for
// crontest.Wait between moves of the clock.
var testCronApp func(*web.App)

// cronCall is b's cron call: b must be a hostproto.CronBridge, as the
// bridges wrapping another are when it is.
func cronCall(ctx context.Context, b host.HostBridge, req hostproto.CronRequest) error {
	cb, ok := b.(hostproto.CronBridge)
	if !ok {
		return &host.Error{Code: "unknown_method", Message: "the host takes no cron"}
	}
	return cb.Cron(ctx, req)
}

func (b v0) Cron(ctx context.Context, req hostproto.CronRequest) error {
	return cronCall(ctx, b.HostBridge, req)
}

func (t *tracker) Cron(ctx context.Context, req hostproto.CronRequest) error {
	return cronCall(ctx, t.HostBridge, req)
}

// Cron passes the call on: a failed run is logged by the scheduler, as a
// Go cron's, so development verbosity adds no line of its own.
func (l logged) Cron(ctx context.Context, req hostproto.CronRequest) error {
	return cronCall(ctx, l.HostBridge, req)
}

// Cron passes a cron call through a host declaring "session": a cron
// runs for no visitor.
func (b visitorBridge) Cron(ctx context.Context, req hostproto.CronRequest) error {
	return cronCall(ctx, b.HostBridge, req)
}

// runCronParams are run_cron's params: the host asking the engine to run
// one of its crons now.
type runCronParams struct {
	Name *string `json:"name"`
}

// runCron answers the host's run_cron: the cron run now through the app's
// RunCron — the cron call made, waited for, and its failure the reply's —
// as a Go test runs a cron (crontest.Run), deterministic where waiting
// for a tick isn't.
func runCron(ctx context.Context, app *web.App, m *host.Manifest, p runCronParams) (any, error) {
	if p.Name == nil || *p.Name == "" {
		return nil, &host.Error{Code: "bad_params", Message: "run_cron: no name"}
	}
	var names []string
	for _, c := range m.Crons {
		names = append(names, c.Name)
	}
	if !slices.Contains(names, *p.Name) {
		have := "the manifest declares none"
		if len(names) > 0 {
			have = "the manifest's are " + strings.Join(names, ", ")
		}
		return nil, &host.Error{Code: "unknown_cron", Message: fmt.Sprintf("run_cron: no cron named %q; %s", *p.Name, have)}
	}
	err := app.RunCron(ctx, *p.Name)
	switch {
	case err == nil:
		return struct{}{}, nil
	case errors.Is(err, web.ErrCronRunning):
		return nil, &host.Error{Code: "cron_running", Message: err.Error()}
	}
	var he *host.Error
	if errors.As(err, &he) {
		return nil, &host.Error{Code: "cron_failed", Message: he.Message}
	}
	return nil, &host.Error{Code: "cron_failed", Message: err.Error()}
}
