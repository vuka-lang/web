// Command vuka-engine serves a host process's live pages: the engine of
// vuka-lang/vuka docs/design/host-engine.md. A host SDK (Python first)
// starts it with its unix socket (or, on Windows, its loopback TCP
// address and a per-run token) and its component manifest; the engine
// connects, waits for the host's ready, serves the manifest's routes on
// --addr, calls the host for mount, events, topic messages and unmount,
// and exits when the host sends stop or closes the socket.
//
//	vuka-engine --host-sock /tmp/app.sock --manifest app.json --addr 127.0.0.1:8000 [--dev]
//
// See README.md beside it.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"

	_ "github.com/vuka-lang/web/v2/engine/sqlite"
	"github.com/vuka-lang/web/v2/internal/hostengine"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	fs := flag.NewFlagSet("vuka-engine", flag.ContinueOnError)
	var cfg hostengine.Config
	fs.StringVar(&cfg.HostSock, "host-sock", "", "the `path` of the unix socket the host listens on (this or --host-tcp)")
	fs.StringVar(&cfg.HostTCP, "host-tcp", "", "the loopback TCP `address` the host listens on, where its platform has no unix sockets (Windows); the engine authenticates with $VUKA_HOST_TOKEN")
	fs.StringVar(&cfg.Manifest, "manifest", "", "the `path` of the host's component manifest; without it, ready's params carry it")
	fs.StringVar(&cfg.Addr, "addr", "", "the `address` to serve on (default \":\" + $PORT, else \":8080\")")
	fs.BoolVar(&cfg.Dev, "dev", false, "development: internal errors in responses, the host's err frames logged")
	fs.BoolVar(&cfg.SecureCookie, "secure-cookie", false, "the visitor's session cookie is Secure on every response, not only HTTPS ones (TLS ending at a proxy)")
	fs.Func("trusted-proxies", "the `proxies` in front of the engine, comma-separated CIDRs or addresses, whose X-Forwarded-For and X-Forwarded-Proto it believes (default the app's [server] trusted_proxies)", func(s string) error {
		cfg.TrustedProxies = append(cfg.TrustedProxies, strings.Split(s, ",")...)
		return nil
	})
	fs.StringVar(&cfg.Compression, "compression", "", "how hard responses are compressed: a `level` from 1 (fastest) to 11 (smallest), or off (default the app's [server] compression, else 5)")
	fs.Int64Var(&cfg.MaxBody, "max-body", 0, "the largest request body, in `bytes`; negative for no limit (default the app's [server] max_body, else 32 MiB)")
	fs.StringVar(&cfg.Store, "store", "", "where sessions, sign-ins, tokens, the login throttle and cron claims are kept: `memory`, redis (the relay's) or db (the app's [db]); default the app's [server] store, else memory")
	fs.BoolVar(&cfg.NoSecurityHeaders, "no-security-headers", false, "send no security headers (a proxy in front sets them); default the app's [server.headers]")
	fs.StringVar(&cfg.CallTimeout, "call-timeout", "", "how long one host call may run, a `duration` (\"30s\") or off; past it the call fails and a process that stopped answering is replaced (default the app's [server] call_timeout, else 60s)")
	fs.StringVar(&cfg.Health, "health", "", "the `path` of the health endpoint, or off (default the app's [server] health, else /healthz)")
	fs.StringVar(&cfg.Metrics, "metrics", "", "where Prometheus metrics are served: a `path` of the app's port, an address of their own (\":9100\"), or off (default the app's [server] metrics, else off)")
	fs.StringVar(&cfg.RateLimit, "ratelimit", "", "the app-wide rate limit per client: `rate`[+burst][/window] (600, 600+50, 600+50/1m), or off (default the app's [server.ratelimit], else none)")
	fs.DurationVar(&cfg.HibernateAfter, "hibernate-after", 0, "put a live page that sends and receives nothing for this `duration` to sleep: its state is kept as JSON, the session let go, and the host asked nothing until the page's next event or broadcast (default off)")
	showVersion := fs.Bool("version", false, "print the engine's version (the web module's it was built from) and exit")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *showVersion {
		bi, _ := debug.ReadBuildInfo()
		fmt.Println("vuka-engine", engineVersion(bi))
		return 0
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "vuka-engine: unexpected arguments %q\n", fs.Args())
		return 2
	}
	if cfg.HostSock == "" && cfg.HostTCP == "" {
		fmt.Fprintln(os.Stderr, "vuka-engine: --host-sock or --host-tcp is required")
		fs.Usage()
		return 2
	}
	if cfg.HostSock != "" && cfg.HostTCP != "" {
		fmt.Fprintln(os.Stderr, "vuka-engine: --host-sock and --host-tcp: one or the other, not both")
		return 2
	}
	if cfg.HostTCP != "" {
		cfg.HostToken = os.Getenv("VUKA_HOST_TOKEN")
		os.Unsetenv("VUKA_HOST_TOKEN") // the run's secret: read once, kept out of anything that prints the environment
		if cfg.HostToken == "" {
			fmt.Fprintln(os.Stderr, "vuka-engine: --host-tcp needs the host's token in $VUKA_HOST_TOKEN")
			return 2
		}
	}
	if cfg.Dev {
		os.Setenv("VUKA_DEV", "1") // the web app's development behaviours
	}
	cfg.Log = log.New(os.Stderr, "vuka-engine: ", log.LstdFlags)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := hostengine.Run(ctx, cfg); err != nil {
		cfg.Log.Print(err)
		return 1
	}
	return 0
}

// webModule is the module the engine is part of; its version is the
// engine's, the one vuka version compares with its own set.
const webModule = "github.com/vuka-lang/web/v2"

// engineVersion is the version of the web module bi was built from: the
// main module's (go install …/cmd/vuka-engine@v), else the dependency's
// (built in another module, as a host SDK's wheel or vuka upgrade -self
// main builds it); "(devel)" when unknown.
func engineVersion(bi *debug.BuildInfo) string {
	if bi == nil {
		return "(devel)"
	}
	if bi.Main.Path != webModule {
		for _, d := range bi.Deps {
			if d.Path == webModule {
				if d.Replace != nil && d.Replace.Version != "" {
					return d.Replace.Version
				}
				return d.Version
			}
		}
	}
	if bi.Main.Version == "" {
		return "(devel)"
	}
	return bi.Main.Version
}
