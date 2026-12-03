package conformance

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/vuka-lang/ui/v2/live/host/conformance"
)

// TestMain doubles as a reference host process: with
// VUKA_CONFORMANCE_REFHOST set, the test binary serves the app of its
// argument as `vuka-conformance host` does, for TestCommandHost.
func TestMain(m *testing.M) {
	if dir := os.Getenv("VUKA_CONFORMANCE_REFHOST"); dir != "" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		r, err := RefHost{}.Start(ctx, dir, os.Getenv("VUKA_ADDR"), os.Getenv("VUKA_DEV") == "1")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		select {
		case <-ctx.Done():
			r.Stop()
		case <-r.Exited():
		}
		stop()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func corpus(t *testing.T) []*conformance.Group {
	t.Helper()
	groups, err := conformance.Load(conformance.Corpus)
	if err != nil {
		t.Fatal(err)
	}
	return groups
}

func group(t *testing.T, name string) *conformance.Group {
	t.Helper()
	for _, g := range corpus(t) {
		if g.Group == name {
			return g
		}
	}
	t.Fatalf("no group %s", name)
	return nil
}

// TestReferenceHost plays the whole corpus against the reference host:
// a failing case is a corpus bug, a reference host bug, or an engine
// regression.
func TestReferenceHost(t *testing.T) {
	rep, err := Run(context.Background(), corpus(t), RefHost{}, Options{Filter: os.Getenv("VUKA_CONFORMANCE_RUN")})
	if err != nil {
		t.Fatal(err)
	}
	t.Log("\n" + rep.Text())
	if !rep.Passed() {
		t.Fail()
	}
}

// A host whose events ignore their handlers fails the counter's events
// case, and the report says where: the step, what its reply had to hold,
// and the markup it held.
func TestBrokenHostFails(t *testing.T) {
	broken := RefHost{tamper: func(method string, p map[string]any, res any) any {
		if method == "event" {
			return map[string]any{"state": p["state"]} // the handler's work dropped
		}
		return res
	}}
	rep, err := Run(context.Background(), []*conformance.Group{group(t, "counter")}, broken, Options{Filter: "counter/events"})
	if err != nil {
		t.Fatal(err)
	}
	t.Log("the report of a broken host:\n" + rep.Text())
	if rep.Passed() {
		t.Fatal("a host dropping its handlers' work passed")
	}
	c := rep.Groups[0].Cases[0]
	for _, want := range []string{
		`step 2 {"event":"add","on":"a","args":[1]`,
		`the reply's markup: want it to hold "<p class=\"count\">1</p>"`,
		"the reply carries no markup: {\"type\":\"patch\",\"ref\":2}",
		"--- the host's output:",
	} {
		if !strings.Contains(c.Failure, want) {
			t.Errorf("the failure doesn't say %q:\n%s", want, c.Failure)
		}
	}
	if !strings.Contains(rep.Text(), "FAIL  counter/events") || !strings.Contains(rep.Text(), "0/1 cases passed") {
		t.Errorf("the report:\n%s", rep.Text())
	}
}

// A host whose mount forgets a URL field's default renders the wrong
// button: the HTTP check shows the body around the nearest match.
func TestBrokenMountFails(t *testing.T) {
	broken := RefHost{tamper: func(method string, p map[string]any, res any) any {
		if r, ok := res.(map[string]any); ok && method == "mount" {
			st := r["state"].(map[string]any)
			if _, bound := p["state"].(map[string]any)["step"]; !bound {
				st["step"] = 0.0
			}
		}
		return res
	}}
	rep, err := Run(context.Background(), []*conformance.Group{group(t, "counter")}, broken, Options{Filter: "counter/first render"})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Passed() {
		t.Fatal("a host forgetting a default passed")
	}
	f := rep.Groups[0].Cases[0].Failure
	if !strings.Contains(f, `step 2`) || !strings.Contains(f, `want it to hold "+5</button>"`) || !strings.Contains(f, "+0</button>") {
		t.Errorf("the failure:\n%s", f)
	}
}

// A host command that exits without serving fails its cases with its
// output.
func TestHostThatNeverServes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a host command here is a shell script")
	}
	h := CommandHost{Argv: []string{"sh", "-c", "echo cannot build {app}; exit 3"}}
	rep, err := Run(context.Background(), []*conformance.Group{group(t, "counter")}, h, Options{Filter: "counter/events"})
	if err != nil {
		t.Fatal(err)
	}
	f := rep.Groups[0].Cases[0].Failure
	if rep.Passed() || !strings.Contains(f, "the host exited before serving") || !strings.Contains(f, "cannot build ") {
		t.Fatalf("the failure:\n%s", f)
	}
}

// A host is a command: the test binary as the reference host, started
// per case with the app's directory and VUKA_ADDR, stopped by an
// interrupt.
func TestCommandHost(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a host command here is a shell script")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	h := CommandHost{Argv: []string{"sh", "-c", `VUKA_CONFORMANCE_REFHOST="$1" exec "$0"`, exe, "{app}"}}
	rep, err := Run(context.Background(), []*conformance.Group{group(t, "counter"), group(t, "development")}, h, Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Log("\n" + rep.Text())
	if !rep.Passed() {
		t.Fail()
	}
}

func TestReportJSON(t *testing.T) {
	rep := &Report{Groups: []GroupReport{{Group: "g", Capability: "pages", Cases: []CaseReport{{Name: "a", Pass: true}, {Name: "b", Failure: "status: want 200, got 500"}}}}}
	b, _ := json.Marshal(rep)
	if !strings.Contains(string(b), `"failure":"status: want 200, got 500"`) {
		t.Fatal(string(b))
	}
	if pass, total := rep.Counts(); pass != 1 || total != 2 || rep.Passed() {
		t.Fatalf("%d/%d", pass, total)
	}
	text := rep.Text()
	for _, want := range []string{"PASS  g/a", "FAIL  g/b", "      status: want 200, got 500", "pages        1/2", "1/2 cases passed"} {
		if !strings.Contains(text, want) {
			t.Errorf("no %q in:\n%s", want, text)
		}
	}
}

func TestCheckText(t *testing.T) {
	errs := checkText("body", `<main><p class="count">2</p></main>`, []string{`<p class="count">1</p>`, "<main>"}, []string{"</main>"})
	if len(errs) != 2 || !strings.Contains(errs[0], `…<main><p class="count">2</p></main>…`) || !strings.Contains(errs[1], `want it without "</main>"`) {
		t.Fatalf("%q", errs)
	}
}
