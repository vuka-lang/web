package hostengine

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"

	"github.com/vuka-lang/web/v2"

	"github.com/vuka-lang/web/v2/internal/hostproto"
)

// spanCaller puts every call of the host on the request's toolbar Timeline
// (a development run's): mount, event, info, update, load, call, guard,
// unmount and the rest, each a "host" span named for the call, the
// component it is of and the bytes of state it carries, so a click's work
// shows from the engine to the host and back.
type spanCaller struct{ hostproto.Caller }

func (c spanCaller) Call(ctx context.Context, method string, params, result any) error {
	defer web.Span(ctx, "host", spanName(method, params))()
	return c.Caller.Call(ctx, method, params, result)
}

// spanName is method with the component and state bytes of the call's
// params, as far as they have them.
func spanName(method string, params any) string {
	v := reflect.ValueOf(params)
	for v.Kind() == reflect.Pointer && !v.IsNil() {
		v = v.Elem()
	}
	name := method
	if v.Kind() != reflect.Struct {
		return name
	}
	if f := v.FieldByName("Event"); f.IsValid() && f.Kind() == reflect.String && f.String() != "" {
		name += " " + f.String()
	}
	if f := v.FieldByName("Component"); f.IsValid() && f.Kind() == reflect.String && f.String() != "" {
		name += " " + f.String()
	}
	if f := v.FieldByName("State"); f.IsValid() && f.Kind() == reflect.Map && f.Len() > 0 {
		if b, err := json.Marshal(f.Interface()); err == nil {
			name += fmt.Sprintf(" (%d B)", len(b))
		}
	}
	return name
}
