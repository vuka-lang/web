// Command vuka-conformance plays the host conformance corpus
// (github.com/vuka-lang/ui/v2/live/host/conformance) against a host SDK:
// for each case it writes the group's app to a directory, runs the host
// command on it, and plays the case over HTTP and the live socket
// against the engine the host started, reporting each case's pass or
// failure with what was expected beside what came.
//
//	vuka-conformance [flags] -- python tests/conformance/host.py {app}
//	vuka-conformance [flags] -ref        the reference host (a stub SDK in Go)
//	vuka-conformance host <app dir>      serve one app as the reference host
//	vuka-conformance list                the corpus: groups, cases, capabilities
//	vuka-conformance corpus <dir>        write the corpus (and FORMAT.md) to dir
//
// The host command gets "{app}" (the app's directory, whose app.json it
// builds its app from) and "{addr}" replaced, VUKA_ADDR set to the
// address its engine must serve on, and VUKA_DEV=1 for a group run in
// development. It exits 0 when every case passed, 1 when one failed.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/vuka-lang/ui/v2/live/host/conformance"
	runner "github.com/vuka-lang/web/v2/internal/conformance"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) > 0 && args[0] == "host" {
		return serveRef(args[1:])
	}
	if len(args) > 0 && args[0] == "list" {
		return list(args[1:])
	}
	if len(args) > 0 && args[0] == "corpus" {
		return dump(args[1:])
	}
	fs := flag.NewFlagSet("vuka-conformance", flag.ContinueOnError)
	corpus := fs.String("corpus", "", "a corpus `dir` (corpus/*.json) in place of the built-in one")
	filter := fs.String("run", "", "only the cases whose group/case name holds `text`, or a capability's")
	ref := fs.Bool("ref", false, "play against the reference host (no command)")
	engine := fs.String("engine", "", "with -ref: the engine's `binary` to spawn (default: the engine in process)")
	asJSON := fs.Bool("json", false, "print the report as JSON")
	start := fs.Duration("start-timeout", 60*time.Second, "how long a host may take to serve")
	keep := fs.String("keep", "", "write the apps under `dir` and keep them (default: a temporary directory)")
	verbose := fs.Bool("v", false, "print each case as it ends")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	groups, err := load(*corpus)
	if err != nil {
		fmt.Fprintln(os.Stderr, "vuka-conformance:", err)
		return 2
	}
	var h runner.Host
	switch {
	case *ref:
		h = runner.RefHost{Engine: *engine}
	case fs.NArg() > 0:
		h = runner.CommandHost{Argv: fs.Args()}
	default:
		fmt.Fprintln(os.Stderr, "vuka-conformance: give the host's command (with {app}), or -ref")
		fs.Usage()
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	opt := runner.Options{Filter: *filter, StartTimeout: *start, Dir: *keep}
	if *verbose && !*asJSON {
		opt.Log = os.Stderr
	}
	rep, err := runner.Run(ctx, groups, h, opt)
	if err != nil {
		fmt.Fprintln(os.Stderr, "vuka-conformance:", err)
		return 2
	}
	if *asJSON {
		b, _ := json.MarshalIndent(rep, "", "  ")
		fmt.Println(string(b))
	} else {
		fmt.Print(rep.Text())
	}
	if !rep.Passed() {
		return 1
	}
	return 0
}

func load(dir string) ([]*conformance.Group, error) {
	if dir != "" {
		return conformance.Load(os.DirFS(dir))
	}
	return conformance.Load(conformance.Corpus)
}

// serveRef serves one app as the reference host: the app's directory
// given, the address in VUKA_ADDR, development in VUKA_DEV.
func serveRef(args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: vuka-conformance host <app dir>")
		return 2
	}
	addr := os.Getenv("VUKA_ADDR")
	if addr == "" {
		addr = "127.0.0.1:8080"
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	r, err := runner.RefHost{}.Start(ctx, args[0], addr, os.Getenv("VUKA_DEV") == "1")
	if err != nil {
		fmt.Fprintln(os.Stderr, "vuka-conformance:", err)
		return 1
	}
	fmt.Printf("vuka-conformance: serving %s on http://%s\n", args[0], addr)
	select {
	case <-ctx.Done():
		r.Stop()
	case <-r.Exited():
	}
	return 0
}

func list(args []string) int {
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	corpus := fs.String("corpus", "", "a corpus `dir` in place of the built-in one")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	groups, err := load(*corpus)
	if err != nil {
		fmt.Fprintln(os.Stderr, "vuka-conformance:", err)
		return 2
	}
	for _, g := range groups {
		fmt.Printf("%s (%s)\n", g.Group, g.Capability)
		for _, c := range g.Cases {
			fmt.Printf("  %s\n", c.Name)
		}
		for _, t := range g.Todo {
			fmt.Printf("  TODO %s\n", t)
		}
	}
	counts := conformance.Count(groups)
	var parts []string
	total := 0
	for _, c := range conformance.Capabilities {
		if counts[c] > 0 {
			parts = append(parts, fmt.Sprintf("%s %d", c, counts[c]))
			total += counts[c]
		}
	}
	fmt.Printf("\n%d cases: %s\n", total, strings.Join(parts, ", "))
	return 0
}

// dump writes the built-in corpus to a directory: corpus/*.json and
// FORMAT.md, for an SDK's tests that read the groups themselves.
func dump(args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: vuka-conformance corpus <dir>")
		return 2
	}
	dir := filepath.Join(args[0], "corpus")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		fmt.Fprintln(os.Stderr, "vuka-conformance:", err)
		return 1
	}
	names, _ := fs.Glob(conformance.Corpus, "corpus/*.json")
	for _, n := range names {
		b, _ := fs.ReadFile(conformance.Corpus, n)
		if err := os.WriteFile(filepath.Join(dir, path.Base(n)), b, 0o644); err != nil {
			fmt.Fprintln(os.Stderr, "vuka-conformance:", err)
			return 1
		}
	}
	if err := os.WriteFile(filepath.Join(args[0], "FORMAT.md"), []byte(conformance.Format), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "vuka-conformance:", err)
		return 1
	}
	return 0
}
