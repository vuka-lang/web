package hostproto

import (
	"context"
	"encoding/json"

	"github.com/vuka-lang/ui/v2/live/host"
)

// CapForms is the "forms" cap: the host declares forms (state fields of
// kind form) and answers the choices call, which a form's field whose
// choices it gives (choices_call) makes (ui#165), and the clean call,
// which a form or a field the host checks (clean) makes.
const CapForms = "forms"

// Choices asks the host for a form's field's choices, given the form's
// values: the choices call, waiting for its reply.
func (b Bridge) Choices(ctx context.Context, req host.ChoicesRequest) (host.ChoicesResult, error) {
	var res host.ChoicesResult
	err := b.C.Call(ctx, "choices", req, &res)
	return res, err
}

// serveChoices answers choices when b is a host.ChoicesBridge; ok false
// when it isn't.
func serveChoices(ctx context.Context, b host.HostBridge, params json.RawMessage) (any, bool, error) {
	cb, ok := b.(host.ChoicesBridge)
	if !ok {
		return nil, false, nil
	}
	var req host.ChoicesRequest
	if err := unmarshal(params, &req); err != nil {
		return nil, true, err
	}
	r, err := cb.Choices(ctx, req)
	return r, true, err
}

// Clean asks the host to check a form: the clean call, waiting for its
// reply.
func (b Bridge) Clean(ctx context.Context, req host.CleanRequest) (host.CleanResult, error) {
	var res host.CleanResult
	err := b.C.Call(ctx, "clean", req, &res)
	return res, err
}

// serveClean answers clean when b is a host.CleanBridge; ok false when it
// isn't.
func serveClean(ctx context.Context, b host.HostBridge, params json.RawMessage) (any, bool, error) {
	cb, ok := b.(host.CleanBridge)
	if !ok {
		return nil, false, nil
	}
	var req host.CleanRequest
	if err := unmarshal(params, &req); err != nil {
		return nil, true, err
	}
	r, err := cb.Clean(ctx, req)
	return r, true, err
}
