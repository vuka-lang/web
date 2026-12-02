// Command vuka-engine serves a host process's live pages: the engine of
// vuka-lang/vuka docs/design/host-engine.md. A host SDK (Python first)
// starts it with its unix socket and its component manifest; the engine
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
	"syscall"

	"github.com/vuka-lang/web/v2/internal/hostengine"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	fs := flag.NewFlagSet("vuka-engine", flag.ContinueOnError)
	var cfg hostengine.Config
	fs.StringVar(&cfg.HostSock, "host-sock", "", "the `path` of the unix socket the host listens on (required)")
	fs.StringVar(&cfg.Manifest, "manifest", "", "the `path` of the host's component manifest; without it, ready's params carry it")
	fs.StringVar(&cfg.Addr, "addr", "", "the `address` to serve on (default \":\" + $PORT, else \":8080\")")
	fs.BoolVar(&cfg.Dev, "dev", false, "development: internal errors in responses, the host's err frames logged")
	fs.BoolVar(&cfg.SecureCookie, "secure-cookie", false, "the visitor's session cookie is Secure on every response, not only HTTPS ones (TLS ending at a proxy)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "vuka-engine: unexpected arguments %q\n", fs.Args())
		return 2
	}
	if cfg.HostSock == "" {
		fmt.Fprintln(os.Stderr, "vuka-engine: --host-sock is required")
		fs.Usage()
		return 2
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
