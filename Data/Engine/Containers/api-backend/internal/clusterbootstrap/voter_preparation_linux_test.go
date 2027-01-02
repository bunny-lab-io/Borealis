//go:build borealis_c2

package clusterbootstrap

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestVoterRequiresOriginalLocalAdmission(t *testing.T) {
	r := preparedAdmissionFixture(t)
	e := &r.Expected
	x := &e.Source
	b := developmentBinding{Schema: 2, Channel: "development", Platform: "linux-amd64", Repository: x.Repository, Source: x.SourceSHA, Tree: strings.Repeat("a", 40), Manifest: strings.Repeat("c", 64), Inventories: map[string]string{}}
	for _, f := range []string{"bootstrap", "image", "k3s", "host_package", "external"} {
		b.Inventories[f] = developmentHash([]byte(f))
	}
	descriptor, _ := json.Marshal(b)
	x.Release, x.Development, x.AllowQualification = "dev-"+developmentHash(descriptor), string(descriptor), false
	e.K3sVersion = K3sPins().Version
	r.Receipt = preparationReceiptFixture(*e, r.Receipt.Source)
	if _, err := r.Receipt.VoterPreparation(*e); err == nil {
		t.Fatal("unbound runtime manifest")
	}
	r.Receipt.RuntimeManifestSHA256 = strings.Repeat("a", 64)
	image, activate := r.Receipt.Steps[9], &r.Receipt.Steps[10]
	activate.InputSHA256 = identityActivationInput(image.InputSHA256, image.ResultSHA256, r.Receipt.RuntimeManifestSHA256)
	activate.ResultSHA256 = activate.InputSHA256
	j, err := r.Receipt.VoterPreparation(*e)
	if err != nil {
		t.Fatal("failed fixture", err, e.Validate(), x.Validate(), r.Receipt.Validate(*e, r.Receipt.Source))
	}
	path, state := preparedAdmissionJournalFixture(t, r)
	q, _ := voterFixture(time.Now())
	q.Installation, q.Revision, q.Release, q.Node, q.NodeUID, q.Address = e.Target.ClusterID, x.SourceSHA, x.Release, e.Target.Hostname, r.Receipt.Node.NodeUID, e.Target.Address
	q.Namespace = e.KubeSystemUID
	q.Peers = slices.Clone(e.PeerAddresses)
	slices.Sort(q.Peers)
	for _, mode := range []string{"settled", "unsettled", "other operation", "operation in flight", "wrong installation", "wrong namespace", "different name", "id", "different startup", "node replaced", "different image", "different approval", "wrong source", "expired", "replaced journal"} {
		t.Run(mode, func(t *testing.T) {
			z, joined := q, j
			z.Joined = &joined
			switch mode {
			case "unsettled":
				joined.Attempt++
			case "other operation":
				joined.Admission = q.Deployment
			case "operation in flight":
				z.Operation, z.Attempt = joined.Admission, joined.Attempt
			case "wrong namespace":
				z.Namespace = "40000000-0000-4000-8000-000000000021"
			case "wrong installation":
				z.Installation = "40000000-0000-4000-8000-000000000001"
			case "different name":
				joined.Name = z.Node + "-76543210"
			case "id":
				joined.ID++
			case "different startup":
				joined.Boot = q.Nonce
			case "node replaced":
				z.NodeUID = "50000000-0000-4000-8000-000000000001"
			case "different image":
				joined.Manifest = strings.Repeat("f", 64)
			case "different approval":
				joined.Digest = strings.Repeat("f", 64)
			case "wrong source":
				z.Revision = strings.Repeat("f", 40)
			case "expired":
				z.Expires = time.Now().UnixMilli() - 1
			}
			called := false
			err := z.WithVoterPreparation(t.Context(), path, func(owner SessionBinding, source Expected, check func(context.Context) error) error {
				called = true
				if owner != state.Owner || source != *x || check(t.Context()) != nil {
					t.Fatal("incorrect custody")
				}
				if mode == "replaced journal" {
					file := filepath.Join(path, mutationJournalName)
					raw, _ := json.Marshal(state)
					if os.Rename(file, file+".old") != nil || os.WriteFile(file, raw, 0600) != nil {
						t.Fatal("replacement fixture")
					}
				}
				return nil
			})
			if (err == nil) != (mode == "settled") || called != (mode == "settled" || mode == "replaced journal") {
				t.Fatal("admission", err, called, z.Valid(time.Now()))
			}
		})
	}
}
