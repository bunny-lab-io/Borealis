package clusterbootstrap

import (
	"context"
	"slices"
	"time"
)

func voterDigest(owner SessionBinding, source Expected, namespace string, peers []string, steps [11]PreparationStepReceipt) string {
	addresses := slices.Clone(peers)
	slices.Sort(addresses)
	return preparationReceiptDigest(struct {
		KubeSystemUID string
		Addresses     []string
		Target        SessionBinding
		Release       Expected
		Steps         [11]PreparationStepReceipt
	}{namespace, addresses, owner, source, steps})
}

func (r PrejoinPreparationReceipt) VoterPreparation(e PreparationExpected) (VoterPreparation, error) {
	if r.Validate(e, r.Source) != nil || e.Source.Development == "" || r.RuntimeManifestSHA256 == "" || e.K3sVersion != K3sPins().Version {
		return VoterPreparation{}, ErrSessionAuthority
	}
	return VoterPreparation{Admission: e.Target.OperationID, Attempt: e.Target.OperationAttempt, Boot: r.Node.BootID, Name: r.MemberName, ID: r.MemberID,
		Manifest: r.RuntimeManifestSHA256, Digest: voterDigest(e.Target, e.Source, e.KubeSystemUID, e.PeerAddresses, r.Steps)}, nil
}

// Operation, target, generation, release and all effect hashes are taken from
// disk. Reconstruct the original Node binding independently of the supplied
// digest. This observation never authorizes execution or a change of owner.
func (q VoterRequest) WithVoterPreparation(ctx context.Context, path string, read func(SessionBinding, Expected, func(context.Context) error) error) error {
	if !PrivateInitialization || IsPairExecutor() || read == nil || q.Joined == nil || !q.Valid(time.Now()) {
		return ErrSessionAuthority
	}
	j := *q.Joined
	var owner SessionBinding
	var source Expected
	return withSettledPreparation(ctx, path, func(s mutationState, steps [11]PreparationStepReceipt) bool {
		t := s.Owner
		if t.ClusterID != q.Installation || t.Hostname != q.Node || t.Address != q.Address || t.OperationID != j.Admission || t.OperationAttempt != j.Attempt ||
			s.Source.Release != q.Release || s.Source.SourceSHA != q.Revision || s.Source.Development == "" || voterDigest(t, s.Source, q.Namespace, q.Peers, steps) != j.Digest {
			return false
		}
		node := K3sJoinedNode{NodeUID: q.NodeUID, Hostname: t.Hostname, Address: t.Address, MachineID: t.MachineID, BootID: j.Boot, K3sVersion: K3sPins().Version, Ready: true}
		start, images, activate := steps[8], steps[9], steps[10]
		if start.ResultSHA256 != startedPreparationReceipt(start.InputSHA256, node, j.ID, j.Name) ||
			activate.InputSHA256 != identityActivationInput(images.InputSHA256, images.ResultSHA256, j.Manifest) || activate.ResultSHA256 != activate.InputSHA256 {
			return false
		}
		owner, source = t, s.Source
		return true
	}, func(check func(context.Context) error) error { return read(owner, source, check) })
}
