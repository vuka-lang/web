package hostproto

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/vuka-lang/ui/v2/live/host"
)

// echoCaller records the params it was called with and answers every call
// with a result writing a signal.
type echoCaller struct{ params []map[string]any }

func (c *echoCaller) Call(_ context.Context, _ string, params, result any) error {
	b, _ := json.Marshal(params)
	var m map[string]any
	json.Unmarshal(b, &m)
	c.params = append(c.params, m)
	return json.Unmarshal([]byte(`{"state":{},"signals":{"open":true}}`), result)
}

func (*echoCaller) NotifyAsync(string, any) {}

// A host that didn't declare "signals" sees none, and its results' writes
// are dropped: the engine keeps its replicas to itself.
func TestSignalsCapGatesTheirCarriage(t *testing.T) {
	for _, declared := range []bool{false, true} {
		c := &echoCaller{}
		b := Bridge{C: c, Caps: Caps{Signals: declared}}
		sigs := map[string]any{"open": false}
		var res []host.StateResult
		for _, call := range []func() (host.StateResult, error){
			func() (host.StateResult, error) {
				return b.Event(context.Background(), host.EventRequest{Signals: sigs})
			},
			func() (host.StateResult, error) { return b.Info(context.Background(), host.InfoRequest{Signals: sigs}) },
			func() (host.StateResult, error) {
				return b.Update(context.Background(), host.UpdateRequest{Signals: sigs})
			},
			func() (host.StateResult, error) {
				return b.Change(context.Background(), host.ChangeRequest{Signals: sigs})
			},
			func() (host.StateResult, error) { return b.Load(context.Background(), host.LoadRequest{Signals: sigs}) },
		} {
			r, err := call()
			if err != nil {
				t.Fatal(err)
			}
			res = append(res, r)
		}
		m, err := b.Mount(context.Background(), host.MountRequest{Signals: sigs})
		if err != nil {
			t.Fatal(err)
		}
		for i, p := range c.params {
			if _, sent := p["signals"]; sent != declared {
				t.Errorf("declared=%v: call %d carried signals: %v", declared, i, sent)
			}
		}
		for i, r := range res[:4] {
			if (r.Signals != nil) != declared {
				t.Errorf("declared=%v: result %d's writes kept: %v", declared, i, r.Signals)
			}
		}
		if res[4].Signals != nil {
			t.Errorf("a load changes the group's fields alone: %v", res[4].Signals)
		}
		if (m.Signals != nil) != declared {
			t.Errorf("declared=%v: the mount's writes: %v", declared, m.Signals)
		}
	}
}

func TestSignalsCapParses(t *testing.T) {
	c := ParseCaps([]string{"push", "signals"})
	if !c.Signals || !c.Push {
		t.Fatalf("%+v", c)
	}
	found := false
	for _, n := range c.List() {
		found = found || n == "signals"
	}
	if !found {
		t.Fatalf("the list lacks signals: %v", c.List())
	}
}
