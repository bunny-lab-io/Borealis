package clusterbootstrap

import (
	"borealis/api-backend/internal/engineidentity"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestPrejoinPrivateTransferAtomicHandoff(t *testing.T) {
	p, j, root, parent, install, material := prejoinDirectoryFixture(t)
	ctx := context.Background()
	for _, phase := range []string{"directory", "install", "reconcile"} {
		if phase == "reconcile" {
			j = reopenSourcePublication(t, p, j, root)
		}
		var wire bytes.Buffer
		expected := p.configuration.wire.Expected
		_, helper, _, _ := p.bundle.ManagerProof()
		if p.WritePrejoinPreparation(ctx, expected, install.Binding, material, &wire, mutationAuthority) != nil {
			t.Fatal("transfer generation failed")
		}
		err := ConsumePrejoinPreparation(ctx, mutationTempDir(t), expected, helper, install.Binding, &wire, mutationAuthority, func(ctx context.Context, received *PreparationInputs, keys *engineidentity.Material) error {
			var err error
			switch phase {
			case "directory":
				_, err = received.preparePrejoinIdentityRoot(ctx, j, install, keys, parent)
			case "install":
				_, err = received.installPreparedPrejoinIdentity(ctx, j, install, keys, parent)
			case "reconcile":
				_, err = received.reconcilePreparedPrejoinIdentity(ctx, j, install, keys, parent)
			}
			return err
		})
		if err != nil {
			t.Fatal(phase, err)
		}
		identityConsumerBlocked(t, install.Root)
	}
	if install.ProvePrejoinFencedCommitted(material) != nil {
		t.Fatal("retained shared material proof failed")
	}
}

func TestPreparedPrejoinReconciliationExactEffect(t *testing.T) {
	for _, mode := range []string{"inner committed", "outer committed", "source drift", "key drift", "extra private file", "account receipt", "root receipt", "directory mode", "producer running", "producer self"} {
		t.Run(mode, func(t *testing.T) {
			p, j, root, parent, install, material := prejoinDirectoryFixture(t)
			ctx := context.Background()
			if _, err := p.preparePrejoinIdentityRoot(ctx, j, install, material, parent); err != nil {
				t.Fatal(err)
			}
			check := j.check
			lost := false
			j.check = func(ctx context.Context) error {
				if check(ctx) != nil {
					return ErrSessionAuthority
				}
				lost = lost || mode == "inner committed" && identityJournalState(install.Journal) == "committed" || mode == "outer committed" && j.state.Steps["install_identity"].State == "applied"
				if lost {
					return ErrSessionAuthority
				}
				return nil
			}
			_, err := p.installPreparedPrejoinIdentity(ctx, j, install, material, parent)
			if (err != nil) != (mode == "inner committed" || mode == "outer committed") {
				t.Fatal("unexpected initial result", err)
			}
			j.check = check
			if mode != "producer self" {
				j = reopenSourcePublication(t, p, j, root)
			}
			switch mode {
			case "source drift":
				err = os.WriteFile(filepath.Join(parent, "Borealis", "Engine.sh"), []byte("changed"), 0755)
			case "key drift":
				err = os.WriteFile(filepath.Join(install.Root, engineidentity.EngineSecretPath), []byte("changed"), 0600)
			case "extra private file":
				err = os.WriteFile(filepath.Join(install.Root, "unknown"), []byte("extra"), 0600)
			case "account receipt":
				r := j.state.Steps["prepare_runtime_identity"]
				r.ResultSHA256 = mutationDigest("other")
				j.state.Steps["prepare_runtime_identity"] = r
			case "root receipt":
				r := j.state.Steps["prepare_identity_root"]
				r.ResultSHA256 = mutationDigest("other")
				j.state.Steps["prepare_identity_root"] = r
			case "directory mode":
				err = os.Chmod(filepath.Join(install.Root, "Auth_Tokens"), 0755)
			case "producer running":
				j.quiescent = func(context.Context, ExecutorIdentity) error { return ErrExecutorContainment }
			}
			// Initial uncertain errors were expected; mutation fixture writes are
			// checked separately from that retained error.
			if err != nil && mode != "inner committed" && mode != "outer committed" {
				t.Fatal(err)
			}
			_, err = p.reconcilePreparedPrejoinIdentity(ctx, j, install, material, parent)
			valid := mode == "inner committed" || mode == "outer committed"
			if (err == nil) != valid {
				t.Fatal("unexpected reconciliation", err)
			}
			identityConsumerBlocked(t, install.Root)
		})
	}
}

func TestPreparedPrejoinInstallRejectsPostCommitSourceDrift(t *testing.T) {
	p, j, _, parent, install, material := prejoinDirectoryFixture(t)
	ctx := context.Background()
	if _, err := p.preparePrejoinIdentityRoot(ctx, j, install, material, parent); err != nil {
		t.Fatal(err)
	}
	changed := false
	install.Check = func() error {
		if !changed && identityJournalState(install.Journal) == "committed" {
			if err := os.WriteFile(filepath.Join(parent, "Borealis", "Engine.sh"), []byte("changed during identity commit"), 0755); err != nil {
				return err
			}
			changed = true
		}
		return nil
	}
	if _, err := p.installPreparedPrejoinIdentity(ctx, j, install, material, parent); err != ErrMutationUnknown || !changed {
		t.Fatal("source drift acknowledged", err)
	}
	identityConsumerBlocked(t, install.Root)
	if j.state.Steps["install_identity"].State != "applied" {
		t.Fatal("committed effect erased")
	}
}

// Interrupt the real transaction after two publications. Losing both fences
// prevents rollback, just as a canceled receiver must leave the keys stopped.
func TestPreparedIdentityPrefixContinuation(t *testing.T) {
	for _, mode := range []string{"resume", "self", "running", "changed", "extra", "marker", "hole", "authority"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			p, j, path, parent, install, material := prejoinDirectoryFixture(t)
			if _, err := p.preparePrejoinIdentityRoot(ctx, j, install, material, parent); err != nil {
				t.Fatal(err)
			}
			first := filepath.Join(install.Root, engineidentity.EngineSecretPath)
			second := filepath.Join(install.Root, engineidentity.AgentJWTPath)
			next := filepath.Join(install.Root, engineidentity.ScriptKeyPath)
			interrupted := install
			interrupted.Check = func() error {
				if _, err := os.Stat(second); err == nil {
					return ErrSessionAuthority
				}
				return nil
			}
			interrupted.Quiesced = interrupted.Check
			if _, err := p.installPreparedPrejoinIdentity(ctx, j, interrupted, material, parent); err == nil || identityJournalState(install.Journal) != "prepared" || j.state.Steps["install_identity"].State != "intent" {
				t.Fatal("interruption fixture", err)
			}
			old, err := os.Stat(second)
			if err != nil {
				t.Fatal(err)
			}
			if mode != "self" {
				j = reopenSourcePublication(t, p, j, path)
			}
			switch mode {
			case "running":
				j.quiescent = func(context.Context, ExecutorIdentity) error { return ErrMutationUnknown }
			case "changed":
				err = os.WriteFile(second, []byte("unrelated"), 0600)
			case "extra":
				err = os.WriteFile(filepath.Join(install.Root, "extra"), []byte("other"), 0600)
			case "marker":
				err = os.Remove(filepath.Join(install.Root, engineidentity.RecoveryMarkerName))
			case "hole":
				err = os.Remove(first)
			case "authority":
				j.check = func(context.Context) error { return ErrSessionAuthority }
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err = p.reconcilePreparedPrejoinIdentity(ctx, j, install, material, parent); err == nil {
				t.Fatal("proof accepted prefix")
			}
			_, err = p.settlePrejoinIdentity(ctx, j, install, material, parent, true)
			if mode != "resume" {
				if err == nil {
					t.Fatal("unsafe continuation")
				}
				if _, e := os.Stat(next); !os.IsNotExist(e) {
					t.Fatal("unexpected write")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			after, err := os.Stat(second)
			if err != nil || !os.SameFile(old, after) || len(j.state.History) != 1 || j.state.History[0].Step != "install_identity" || j.state.Steps["install_identity"].State != "applied" {
				t.Fatal("lost prefix or history")
			}
			identityConsumerBlocked(t, install.Root)
			j = reopenSourcePublication(t, p, j, path)
			if _, err = p.reconcilePreparedPrejoinIdentity(ctx, j, install, material, parent); err != nil {
				t.Fatal(err)
			}
			if _, err = p.settlePrejoinIdentity(ctx, j, install, material, parent, true); err == nil {
				t.Fatal("replayed completion")
			}
		})
	}
}

func TestProtectedWorkerPrefixContinuation(t *testing.T) {
	if !PrivateInitialization {
		t.Skip("protected identity import")
	}
	for _, slot := range []string{engineidentity.ScriptPublicPath, engineidentity.WorkerVerifierFile, engineidentity.WorkerInternalTokenFile} {
		t.Run(slot, func(t *testing.T) {
			ctx := context.Background()
			p, j, path, parent, i, m := prejoinDirectoryFixture(t)
			if _, err := p.preparePrejoinIdentityRoot(ctx, j, i, m, parent); err != nil {
				t.Fatal(err)
			}
			cut := filepath.Join(i.Root, slot)
			interrupted := i
			interrupted.Check = func() error {
				if _, e := os.Stat(cut); e == nil {
					return ErrSessionAuthority
				}
				return nil
			}
			interrupted.Quiesced = interrupted.Check
			if _, err := p.installPreparedPrejoinIdentity(ctx, j, interrupted, m, parent); err == nil || identityJournalState(i.Journal) != "prepared" {
				t.Fatal("missing interruption", err)
			}
			first, err := os.Stat(cut)
			if err != nil {
				t.Fatal(err)
			}
			identityConsumerBlocked(t, i.Root)
			j = reopenSourcePublication(t, p, j, path)
			if _, err = p.reconcilePreparedPrejoinIdentity(ctx, j, i, m, parent); err == nil {
				t.Fatal("incomplete transaction accepted")
			}
			if _, err = p.settlePrejoinIdentity(ctx, j, i, m, parent, true); err != nil {
				t.Fatal(err)
			}
			again, err := os.Stat(cut)
			if err != nil || !os.SameFile(first, again) {
				t.Fatal("existing publication replaced")
			}
			j = reopenSourcePublication(t, p, j, path)
			if _, err = p.reconcilePreparedPrejoinIdentity(ctx, j, i, m, parent); err != nil {
				t.Fatal(err)
			}
			if err = i.ProvePrejoinFencedCommitted(m); err != nil {
				t.Fatal(err)
			}
			identityConsumerBlocked(t, i.Root)
		})
	}
}
