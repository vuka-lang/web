// Package conformance plays the host conformance corpus
// (github.com/vuka-lang/ui/v2/live/host/conformance) against a host: for
// each case it writes the group's app to a directory, starts the host on
// it — the host builds its language's app from app.json and serves it
// through its engine — and plays the case's steps as a browser does,
// over HTTP and the live socket, checking each answer. A host is a
// command (CommandHost); refhost.go is the reference host, a stub SDK in
// Go that the corpus is checked against.
package conformance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/vuka-lang/ui/v2/live/host/conformance"
)

// Host starts the app of a directory: dir/app.json is the group's app
// (conformance.App); it serves it on addr, in development when dev.
type Host interface {
	Start(ctx context.Context, dir, addr string, dev bool) (Running, error)
}

// Running is a started host.
type Running interface {
	// Exited is closed when the host ended.
	Exited() <-chan struct{}
	// Stop ends it and waits.
	Stop()
	// Output is what it printed so far.
	Output() string
}

// Options tune a run.
type Options struct {
	// Filter, when set, keeps the groups and cases whose "group/case"
	// holds it (or the capability's name).
	Filter string
	// StartTimeout is how long a host may take to serve (60s when 0).
	StartTimeout time.Duration
	// Dir holds the apps' directories (a temporary one when "").
	Dir string
	// Log, when set, gets a line per case as it ends.
	Log io.Writer
}

// Report is a run's outcome.
type Report struct {
	Groups []GroupReport `json:"groups"`
}

// GroupReport is one group's cases.
type GroupReport struct {
	Group      string       `json:"group"`
	Capability string       `json:"capability"`
	Todo       []string     `json:"todo,omitempty"`
	Cases      []CaseReport `json:"cases"`
}

// CaseReport is one case's outcome: Failure says what went wrong, with
// what was expected beside what came.
type CaseReport struct {
	Name     string        `json:"name"`
	Pass     bool          `json:"pass"`
	Failure  string        `json:"failure,omitempty"`
	Duration time.Duration `json:"duration"`
}

// Passed is whether every case passed.
func (r *Report) Passed() bool {
	for _, g := range r.Groups {
		for _, c := range g.Cases {
			if !c.Pass {
				return false
			}
		}
	}
	return true
}

// Counts are the cases passed and run.
func (r *Report) Counts() (pass, total int) {
	for _, g := range r.Groups {
		for _, c := range g.Cases {
			total++
			if c.Pass {
				pass++
			}
		}
	}
	return pass, total
}

// Text is the report for a terminal: a line per case, the failures'
// details, the counts by capability.
func (r *Report) Text() string {
	var b strings.Builder
	byCap := map[string][2]int{}
	var caps []string
	for _, g := range r.Groups {
		for _, c := range g.Cases {
			mark := "PASS"
			if !c.Pass {
				mark = "FAIL"
			}
			fmt.Fprintf(&b, "%s  %s/%s (%s)\n", mark, g.Group, c.Name, c.Duration.Round(time.Millisecond))
			if !c.Pass {
				b.WriteString(indent(c.Failure, "      "))
			}
			n, ok := byCap[g.Capability]
			if !ok {
				caps = append(caps, g.Capability)
			}
			n[1]++
			if c.Pass {
				n[0]++
			}
			byCap[g.Capability] = n
		}
		for _, t := range g.Todo {
			fmt.Fprintf(&b, "TODO  %s: %s\n", g.Group, t)
		}
	}
	b.WriteString("\n")
	for _, c := range caps {
		fmt.Fprintf(&b, "%-12s %d/%d\n", c, byCap[c][0], byCap[c][1])
	}
	pass, total := r.Counts()
	fmt.Fprintf(&b, "%d/%d cases passed\n", pass, total)
	return b.String()
}

func indent(s, pre string) string {
	s = strings.TrimRight(s, "\n")
	return pre + strings.ReplaceAll(s, "\n", "\n"+pre) + "\n"
}

// Run plays the groups' cases against h.
func Run(ctx context.Context, groups []*conformance.Group, h Host, opt Options) (*Report, error) {
	dir := opt.Dir
	if dir == "" {
		d, err := os.MkdirTemp("", "vkconf")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(d)
		dir = d
	}
	rep := &Report{}
	for _, g := range groups {
		gr := GroupReport{Group: g.Group, Capability: g.Capability, Todo: g.Todo}
		for _, c := range g.Cases {
			if opt.Filter != "" && !strings.Contains(g.Group+"/"+c.Name, opt.Filter) && g.Capability != opt.Filter {
				continue
			}
			start := time.Now()
			err := runCase(ctx, g, c, h, filepath.Join(dir, safeName(g.Group+"-"+c.Name)), opt)
			cr := CaseReport{Name: c.Name, Pass: err == nil, Duration: time.Since(start)}
			if err != nil {
				cr.Failure = err.Error()
			}
			if opt.Log != nil {
				mark := "PASS"
				if err != nil {
					mark = "FAIL"
				}
				fmt.Fprintf(opt.Log, "%s  %s/%s\n", mark, g.Group, c.Name)
				if err != nil {
					io.WriteString(opt.Log, indent(cr.Failure, "      "))
				}
			}
			gr.Cases = append(gr.Cases, cr)
			if ctx.Err() != nil {
				return rep, ctx.Err()
			}
		}
		if len(gr.Cases) > 0 {
			rep.Groups = append(rep.Groups, gr)
		}
	}
	return rep, nil
}

func safeName(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, s)
}

// WriteApp writes g's app to dir/app.json, and its files beside it.
func WriteApp(g *conformance.Group, dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(g.App, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "app.json"), b, 0o644)
}

func runCase(ctx context.Context, g *conformance.Group, c conformance.Case, h Host, dir string, opt Options) (err error) {
	if err := WriteApp(g, dir); err != nil {
		return err
	}
	addr, err := freeAddr()
	if err != nil {
		return err
	}
	run, err := h.Start(ctx, dir, addr, g.Dev)
	if err != nil {
		return fmt.Errorf("the host didn't start: %v", err)
	}
	defer func() {
		run.Stop()
		if err != nil {
			if out := strings.TrimSpace(run.Output()); out != "" {
				err = fmt.Errorf("%w\n--- the host's output:\n%s", err, tail(out, 40))
			}
		}
	}()
	wait := opt.StartTimeout
	if wait == 0 {
		wait = 60 * time.Second
	}
	if err := waitServing(ctx, addr, run, wait); err != nil {
		return err
	}
	cl := newClient("http://" + addr)
	defer cl.close()
	for i, s := range c.Steps {
		if err := cl.step(ctx, s); err != nil {
			return fmt.Errorf("step %d %s:\n%v", i+1, plainJSON(s), err)
		}
	}
	return nil
}

// plainJSON is v's JSON with its markup unescaped, as a report shows it.
func plainJSON(v any) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.Encode(v)
	return strings.TrimSpace(b.String())
}

func tail(s string, n int) string {
	lines := strings.Split(s, "\n")
	if len(lines) > n {
		lines = append([]string{"…"}, lines[len(lines)-n:]...)
	}
	return strings.Join(lines, "\n")
}

// freeAddr is a loopback address no one listens on (yet).
func freeAddr() (string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	defer ln.Close()
	return ln.Addr().String(), nil
}

// waitServing waits for addr to take connections: the engine listens
// once the host's ready is answered.
func waitServing(ctx context.Context, addr string, run Running, wait time.Duration) error {
	deadline := time.Now().Add(wait)
	for {
		c, err := net.DialTimeout("tcp", addr, time.Second)
		if err == nil {
			c.Close()
			return nil
		}
		select {
		case <-run.Exited():
			return errors.New("the host exited before serving")
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the host wasn't serving on %s after %s", addr, wait)
		}
	}
}

// output is a host's output, kept as it comes.
type output struct {
	mu sync.Mutex
	b  []byte
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	o.b = append(o.b, p...)
	o.mu.Unlock()
	return len(p), nil
}

func (o *output) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return string(o.b)
}
