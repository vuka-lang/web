package conformance

import (
	"context"
	"fmt"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/ui/v2/live/host/conformance"
)

// The jobs capability's host side (web#230): the job call runs a job's
// operations with its args bound by name, as an event's; the enqueue and
// cancel_job operations call the engine back (job_enqueue, job_cancel),
// and the job_state expression reads a job through job_get.

// job answers the engine's job call.
func (h *refHost) job(ctx context.Context, p params) (any, error) {
	name := str(p["name"])
	for _, j := range h.app.Jobs {
		if j.Name == name {
			e := h.env(ctx, p, nil, nil, "job")
			args, _ := p["args"].([]any)
			if len(args) > len(j.Params) {
				return nil, &host.Error{Code: "bad_args", Message: fmt.Sprintf("%s takes %d arguments, not %d", name, len(j.Params), len(args))}
			}
			for i, prm := range j.Params {
				var a any
				if i < len(args) {
					a = args[i]
				}
				v, err := convert(a, prm.Kind)
				if err != nil {
					return nil, &host.Error{Code: "bad_args", Message: fmt.Sprintf("%s(%s): %v", name, prm.Name, err)}
				}
				e.args[prm.Name] = v
			}
			if err := e.run(j.Do); err != nil {
				return nil, err
			}
			return map[string]any{}, nil
		}
	}
	return nil, &host.Error{Code: "unknown_job", Message: "no job " + name}
}

// enqueueOp is the enqueue operation: job_enqueue, the id kept in the
// store under "into" when it names a key.
func (e *env) enqueueOp(op conformance.Op) error {
	req := map[string]any{"name": str(op["enqueue"])}
	if raw, ok := op["args"]; ok {
		var args []any
		for _, a := range asList(raw) {
			v, err := e.eval(a)
			if err != nil {
				return err
			}
			args = append(args, v)
		}
		req["args"] = args
	}
	if d, ok := op["delay"].(float64); ok {
		req["delay"] = d
	}
	var res struct {
		ID string `json:"id"`
	}
	if err := e.h.engine().Call(e.ctx, "job_enqueue", req, &res); err != nil {
		return err
	}
	e.putStore(op["into"], res.ID)
	return nil
}

// cancelJobOp is the cancel_job operation: job_cancel of the id the
// expression gives.
func (e *env) cancelJobOp(op conformance.Op) error {
	id, err := e.eval(op["cancel_job"])
	if err != nil {
		return err
	}
	var res struct {
		Cancelled bool `json:"cancelled"`
	}
	if err := e.h.engine().Call(e.ctx, "job_cancel", map[string]any{"id": text(id)}, &res); err != nil {
		return err
	}
	e.putStore(op["into"], res.Cancelled)
	return nil
}

// putStore keeps v in the host store when into names a key.
func (e *env) putStore(into, v any) {
	if k := str(into); k != "" {
		e.h.mu.Lock()
		e.h.store[k] = v
		e.h.mu.Unlock()
	}
}

// jobState is the job_state expression: the state job_get answers for the
// id, null for none.
func (e *env) jobState(a any) (any, error) {
	id, err := e.eval(a)
	if err != nil {
		return nil, err
	}
	var res struct {
		Found bool           `json:"found"`
		Job   map[string]any `json:"job"`
	}
	if err := e.h.engine().Call(e.ctx, "job_get", map[string]any{"id": text(id)}, &res); err != nil {
		return nil, err
	}
	if !res.Found {
		return nil, nil
	}
	return res.Job["state"], nil
}
