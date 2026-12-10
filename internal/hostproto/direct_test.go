package hostproto

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/vuka-lang/ui/v2/live/host"
)

type ctxBridge struct {
	host.HostBridge
	vals map[string]any
	err  error
}

type ctxKey struct{}

func (b ctxBridge) Context(ctx context.Context, req host.ContextRequest) (host.ContextResult, error) {
	if b.err != nil {
		return host.ContextResult{}, b.err
	}
	vals := map[string]any{"for": req.Name, "tenant": ctx.Value(ctxKey{})}
	for k, v := range b.vals {
		vals[k] = v
	}
	return host.ContextResult{Values: vals}, nil
}

// A Direct context call is the bridge's Go method, with the caller's
// context values and no JSON in between; the variable's value is what a
// framed call's decode gives.
func TestDirectContext(t *testing.T) {
	type rec struct{ N int }
	b := ctxBridge{vals: map[string]any{"n": 3, "rec": rec{7}}}
	ctx := context.WithValue(context.Background(), ctxKey{}, "acme")
	var direct host.ContextResult
	if err := Direct(b).Call(ctx, "context", host.ContextRequest{Name: "me"}, &direct); err != nil {
		t.Fatal(err)
	}
	if direct.Values["tenant"] != "acme" || direct.Values["n"] != 3 {
		t.Fatalf("the direct result: %#v", direct.Values)
	}
	// the framed path: Serve's answer through JSON
	raw, _ := json.Marshal(host.ContextRequest{Name: "me"})
	res, err := Serve(b)(ctx, "context", raw)
	if err != nil {
		t.Fatal(err)
	}
	var framed host.ContextResult
	j, _ := json.Marshal(res)
	json.Unmarshal(j, &framed)
	v := &host.ContextVar{Name: "me"}
	dv, err := v.Value(direct)
	if err != nil {
		t.Fatal(err)
	}
	fv, err := v.Value(framed)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(dv, fv) {
		t.Fatalf("direct %#v\nframed %#v", dv, fv)
	}
	want := errors.New("no")
	if err := Direct(ctxBridge{err: want}).Call(ctx, "context", host.ContextRequest{Name: "me"}, &direct); !errors.Is(err, want) {
		t.Fatalf("the host's error: %v", err)
	}
}
