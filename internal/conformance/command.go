package conformance

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"time"
)

// CommandHost runs a command per case: Argv with "{app}" replaced by the
// app's directory and "{addr}" by the address to serve on, which its
// environment also holds as VUKA_ADDR; VUKA_DEV=1 when the group runs
// in development. The command builds its language's app from
// {app}/app.json and serves it, its engine listening on the address; it
// is stopped with an interrupt (its process group's), then killed.
type CommandHost struct {
	Argv []string
	Dir  string   // its working directory ("" the runner's)
	Env  []string // added to the runner's environment
}

func (h CommandHost) Start(ctx context.Context, dir, addr string, dev bool) (Running, error) {
	args := make([]string, len(h.Argv))
	for i, a := range h.Argv {
		args[i] = strings.NewReplacer("{app}", dir, "{addr}", addr).Replace(a)
	}
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = h.Dir
	env := []string{}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "VUKA_DEV=") && !strings.HasPrefix(kv, "VUKA_ADDR=") {
			env = append(env, kv)
		}
	}
	env = append(env, h.Env...)
	env = append(env, "VUKA_ADDR="+addr, "VUKA_CONFORMANCE_APP="+dir)
	if dev {
		env = append(env, "VUKA_DEV=1")
	}
	cmd.Env = env
	out := &output{}
	cmd.Stdout, cmd.Stderr = out, out
	ownGroup(cmd)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	r := &command{cmd: cmd, out: out, done: make(chan struct{})}
	go func() { cmd.Wait(); close(r.done) }()
	return r, nil
}

type command struct {
	cmd  *exec.Cmd
	out  *output
	done chan struct{}
}

func (c *command) Exited() <-chan struct{} { return c.done }
func (c *command) Output() string          { return c.out.String() }

func (c *command) Stop() {
	select {
	case <-c.done:
		return
	default:
	}
	interrupt(c.cmd)
	select {
	case <-c.done:
	case <-time.After(10 * time.Second):
		kill(c.cmd)
		<-c.done
	}
}
