package clusterbootstrap

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"time"
)

// Resolved under local journal custody from the independently verified release,
// never from the requester. No command-line verb or external route selects it.
type InitialRecipe struct {
	Expected      InitialWorkload
	Image, Digest string
	Content       []byte
}

type InitialWorkloadExecutor struct {
	// Compare against the current sealed claim, native node identity, operation,
	// controller lease, setup eligibility and (for restricted roles) unlock.
	Resolve func(context.Context, InitialWorkload) (InitialRecipe, error)
	// Positive absence includes settlement of previous submissions. A match
	// requires an observed UID, the same owner and all owned release fields.
	Observe func(context.Context, InitialRecipe) (absent, match bool, err error)
	Command func(context.Context, string, []byte, string, ...string) ([]byte, error)
}

func (p InitialRecipe) Valid() bool {
	r := p.Expected
	if r.Validate() != nil || len(p.Content) > 1<<20 || fmt.Sprintf("sha256:%x", sha256.Sum256(p.Content)) != p.Digest {
		return false
	}
	type meta struct {
		Name, Namespace     string
		Labels, Annotations map[string]string
	}
	var dep struct {
		APIVersion, Kind string
		Metadata         meta
		Spec             struct {
			Replicas int
			Template struct {
				Metadata meta
				Spec     struct {
					Containers []struct {
						Image string
						Env   []struct{ Name, Value string }
					}
				}
			}
		}
	}
	if json.Unmarshal(p.Content, &dep) != nil || dep.APIVersion != "apps/v1" || dep.Kind != "Deployment" ||
		dep.Metadata.Namespace != "borealis" || dep.Metadata.Name != r.Deployment() || dep.Spec.Replicas != 1 {
		return false
	}
	for _, m := range []meta{dep.Metadata, dep.Spec.Template.Metadata} {
		if m.Labels["app.kubernetes.io/name"] != r.Role || m.Labels["borealis.io/engine-node"] != r.Node ||
			m.Labels["borealis.io/node-workload"] != "true" || m.Annotations["borealis.io/revision"] != r.Revision {
			return false
		}
	}
	containers := dep.Spec.Template.Spec.Containers
	if len(containers) != 1 || containers[0].Image != p.Image || !r.ValidImage(p.Image) {
		return false
	}
	if r.Role == "api-backend" {
		count := 0
		for _, env := range containers[0].Env {
			if env.Name == "BOREALIS_API_BACKGROUND_LOOPS" {
				if env.Value != "0" {
					return false
				}
				count++
			}
		}
		if count != 1 {
			return false
		}
	}
	return true
}

// Caller keeps the exclusive journal boundary for the synchronous child.
// Do not apply, patch, replace or infer success from kubectl exit status.
func (e InitialWorkloadExecutor) Create(ctx context.Context, r InitialWorkload, check func(context.Context) error) error {
	if r.Validate() != nil || e.Resolve == nil || e.Observe == nil || check == nil || ctx.Err() != nil || check(ctx) != nil {
		return ErrSessionAuthority
	}
	p, err := e.Resolve(ctx, r)
	if err != nil || p.Expected != r {
		return ErrSessionAuthority
	}
	p.Content = append([]byte(nil), p.Content...)
	if !p.Valid() {
		return ErrSessionAuthority
	}
	absent, match, err := e.Observe(ctx, p)
	if err != nil || absent == match {
		return ErrMutationUnknown
	}
	send := e.Command
	if send == nil {
		return ErrSessionAuthority
	}
	child, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if check(child) != nil || child.Err() != nil {
		return ErrSessionAuthority
	}
	if match {
		return nil
	}
	_, submitErr := send(child, "", p.Content, "k3s", "kubectl", "--namespace=borealis", "create", "-f", "-")
	if ctx.Err() != nil || check(ctx) != nil {
		return ErrMutationUnknown
	}
	absent, match, err = e.Observe(ctx, p)
	if err != nil || absent || !match || check(ctx) != nil {
		if submitErr != nil {
			return fmt.Errorf("%w: %s create not acknowledged", ErrMutationUnknown, r.Role)
		}
		return ErrMutationUnknown
	}
	return nil
}
