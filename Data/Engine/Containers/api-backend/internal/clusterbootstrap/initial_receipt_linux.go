package clusterbootstrap

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
)

// InspectInitialReceipt has no access to the writer. The recorded intent is
// independently bound to slot one. Observation cannot create or claim it.
func InspectInitialReceipt(ctx context.Context, path string) (InitialReceipt, error) {
	var p InitialReceipt
	err := withInitialReceipt(ctx, path, false, InitialIntent{}, func(j *InitialJournal, r InitialReceipt) error {
		p = r
		return j.Check(ctx)
	})
	if err != nil {
		return InitialReceipt{}, err
	}
	return p, nil
}

// WithInitialReceipt requires the caller's independently verified intent.
func WithInitialReceipt(ctx context.Context, path string, create bool, expected InitialIntent, fn func(*InitialJournal, InitialReceipt) error) error {
	if !expected.Valid() || fn == nil {
		return ErrSessionAuthority
	}
	return withInitialReceipt(ctx, path, create, expected, fn)
}

func withInitialReceipt(ctx context.Context, path string, create bool, expected InitialIntent, fn func(*InitialJournal, InitialReceipt) error) error {
	return WithInitialJournal(ctx, path, create, func(j *InitialJournal, sequence int) error {
		var p InitialReceipt
		if sequence == 0 && !create {
			return ErrMutationJournal
		}
		if sequence > 0 {
			raw, err := j.Record(sequence)
			if err != nil || json.Unmarshal(raw, &p) != nil || p.Sequence != sequence {
				return ErrMutationJournal
			}
			if expected == (InitialIntent{}) {
				expected = p.Identity.Intent
			}
			if !p.Valid(expected) {
				return ErrMutationJournal
			}
			canonical, err := json.Marshal(p)
			if err != nil || !bytes.Equal(raw, canonical) {
				return ErrMutationJournal
			}
			// Check only the trust anchors, not every historical effect. The
			// handoff freezes all bootstrap bindings before the claim.
			for _, a := range []BootstrapAction{InitialPersist, BootstrapSeal, InitialClaim} {
				slot := slices.Index(initialOrder, a) + 1
				if slot >= sequence {
					break
				}
				anchor := p
				anchor.Sequence = slot
				if a == InitialPersist {
					anchor = InitialReceipt{Version: 1, Sequence: 1, Origin: p.Origin,
						Identity: InitialIdentity{Intent: expected}, Binding: BootstrapDecision{Seed: expected.Seed}}
				}
				want, err := json.Marshal(anchor)
				have, readErr := j.Record(slot)
				if err != nil || readErr != nil || !bytes.Equal(want, have) {
					return ErrMutationJournal
				}
			}
		}
		return fn(j, p)
	})
}
