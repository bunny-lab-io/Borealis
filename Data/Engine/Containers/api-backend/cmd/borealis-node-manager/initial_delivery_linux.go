package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"context"
	"encoding/json"
	"errors"
	"time"
)

// Private native composition only. The installed manager has no adapter and
// must reject this verb. Own keeps the existing claim lock through readback.
// Recheck sees the controller Pod identity, actual lease, pending membership,
// release, veto and current selected role immediately before the effect.
type initialDeliveryAuthority struct {
	own      func(context.Context, clusterbootstrap.InitialDelivery, func(func(context.Context) error) error) error
	executor clusterbootstrap.InitialWorkloadExecutor
}

func (m *manager) acceptInitialDelivery(ctx context.Context, raw []byte, request actionRequest) (map[string]any, error) {
	payload, _ := request.Params["payload"].(string)
	d, err := clusterbootstrap.DecodeInitialDelivery(payload, time.Now())
	encoded, marshalErr := json.Marshal(request)
	a := m.initial
	if a == nil || a.own == nil || err != nil || marshalErr != nil || request.Verb != clusterbootstrap.InitialWorkloadVerb || len(request.Params) != 1 ||
		string(raw) != string(encoded) || m.nodeName != d.Workload.Node || ctx.Err() != nil {
		return nil, clusterbootstrap.ErrSessionAuthority
	}
	ctx, done := context.WithDeadline(ctx, time.UnixMilli(d.Expires))
	defer done()
	called := false
	err = a.own(ctx, d, func(check func(context.Context) error) error {
		if called || check == nil {
			return clusterbootstrap.ErrSessionAuthority
		}
		called = true
		return a.executor.Create(ctx, d.Workload, func(call context.Context) error {
			if ctx.Err() != nil || !d.Valid(time.Now()) || check(call) != nil {
				return clusterbootstrap.ErrSessionAuthority
			}
			return call.Err()
		})
	})
	if err != nil || !called || ctx.Err() != nil {
		if called || errors.Is(err, clusterbootstrap.ErrMutationUnknown) {
			return nil, clusterbootstrap.ErrMutationUnknown
		}
		return nil, clusterbootstrap.ErrSessionAuthority
	}
	return map[string]any{"nonce": d.Nonce, "deployment": d.Workload.Deployment()}, nil
}
