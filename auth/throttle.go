package auth

import (
	"time"

	"github.com/vuka-lang/web/v2/internal/loginthrottle"
)

// Throttle limits failed logins: after PerLogin failures for one login, or
// for the account a login finds, or PerIP from one address, within Window,
// further attempts are refused (429) until the oldest failure is Window
// old. Counts are per process.
type Throttle struct {
	PerLogin int
	PerIP    int
	Window   time.Duration
}

// ThrottleDefaults: 5 failures per login and 50 per address in 15 minutes.
var ThrottleDefaults = Throttle{PerLogin: 5, PerIP: 50, Window: 15 * time.Minute}

// throttler counts failed logins (internal/loginthrottle, which the host
// engine's identity shares).
type throttler = loginthrottle.Throttler

func newThrottler(cfg Throttle) *throttler {
	return loginthrottle.New(loginthrottle.Limits{PerLogin: cfg.PerLogin, PerIP: cfg.PerIP, Window: cfg.Window})
}

func loginKey(login string) string { return loginthrottle.LoginKey(login) }
