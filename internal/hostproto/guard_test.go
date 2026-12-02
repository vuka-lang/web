package hostproto

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/ui/v2/live/host/hosttest"
)

// guard over the socket: its params as the engine sends them, each of its
// results back as the host sent it; a host serving a bridge without guard
// answers it unknown_method. The guards and layouts caps parse and list.
func TestBridgeGuardAndCaps(t *testing.T) {
	if c := ParseCaps([]string{"layouts", "guards", "update"}); c != (Caps{Update: true, Guards: true, Layouts: true}) || !reflect.DeepEqual(c.List(), []string{"update", "guards", "layouts"}) {
		t.Fatalf("caps %+v %v", c, c.List())
	}
	g := hosttest.NewGuarded(hosttest.LayoutBehaviors(), hosttest.LayoutGuards())
	engineEnd, _ := pair(t, nil, Serve(g))
	ctx := context.Background()
	b := Bridge{C: engineEnd}
	for _, tc := range []struct {
		req  host.GuardRequest
		want host.GuardResult
	}{
		{host.GuardRequest{Guard: "signed_in", Component: "Account", Route: "/accounts/{id}", URL: "/accounts/7?user=ann", Params: map[string]string{"id": "7"}, State: map[string]any{"id": 7.0}}, host.GuardResult{OK: true}},
		{host.GuardRequest{Guard: "signed_in", Component: "Account", Route: "/accounts/{id}", URL: "/accounts/7", Params: map[string]string{"id": "7"}, State: map[string]any{"id": 7.0}}, host.GuardResult{Redirect: "/login?next=%2Faccounts%2F7"}},
		{host.GuardRequest{Guard: "owner", Component: "Account", Route: "/accounts/{id}", URL: "/accounts/8", Params: map[string]string{"id": "8"}, State: map[string]any{"id": 8.0}}, host.GuardResult{Error: &host.Error{Code: "forbidden", Message: "not your account"}}},
	} {
		res, err := b.Guard(ctx, tc.req)
		if err != nil || !reflect.DeepEqual(res, tc.want) {
			t.Errorf("%s %s: %+v %v", tc.req.Guard, tc.req.URL, res, err)
		}
	}
	c := g.CallsOf("guard")
	if len(c) != 3 || c[0].Event != "signed_in" || c[0].Component != "Account" || c[0].URL != "/accounts/7?user=ann" || !reflect.DeepEqual(c[0].Params, map[string]string{"id": "7"}) || c[0].State["id"] != 7.0 {
		t.Fatalf("guard calls: %+v", c)
	}
	var he *host.Error
	if _, err := b.Guard(ctx, host.GuardRequest{Guard: "nope"}); !errors.As(err, &he) || he.Code != "unknown_guard" {
		t.Fatalf("an unknown guard: %#v", err)
	}
	plain, _ := pair(t, nil, Serve(hosttest.NewFake(nil)))
	if _, err := (Bridge{C: plain}).Guard(ctx, host.GuardRequest{Guard: "x"}); !errors.As(err, &he) || he.Code != "unknown_method" {
		t.Fatalf("guard of a host without guards: %#v", err)
	}
}

// The streams and presence caps (vuka-lang/ui#151, #152) parse and list
// in the protocol's order.
func TestStreamsPresenceCaps(t *testing.T) {
	c := ParseCaps([]string{"presence", "streams", "update"})
	if c != (Caps{Update: true, Streams: true, Presence: true}) || !reflect.DeepEqual(c.List(), []string{"update", "streams", "presence"}) {
		t.Fatalf("%+v %v", c, c.List())
	}
}
