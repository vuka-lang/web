package hostproto

import (
	"context"
	"encoding/json"

	"github.com/vuka-lang/ui/v2/live/host"
)

// CapForms is the "forms" cap: the host declares forms (state fields of
// kind form) and answers the choices call, which a form's field whose
// choices it gives (choices_call) makes (ui#165).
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
