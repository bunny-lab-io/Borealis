//go:build borealis_c2 && !borealis_initial_db

package engineidentity

import (
	"bytes"
	"crypto/ed25519"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func assertInstalledWorkers(t *testing.T, i Installation, m *Material) {
	t.Helper()
	root, err := openIdentityRoot(i.Root)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	for name, want := range map[string][]byte{WorkerVerifierFile: m.jwt.Public().(ed25519.PublicKey), WorkerInternalTokenFile: []byte(WorkerToken([]byte(m.secret)))} {
		got, info, err := readIdentityFile(root, name)
		if err != nil || !info.Present || info.UID != i.UID || info.GID != i.GID || !bytes.Equal(got, want) {
			t.Fatalf("unverified local derivative %s", name)
		}
	}
}

func TestProtectedWorkerImport(t *testing.T) {
	for _, mode := range []string{"joined", "prejoin", "lost commit", "rollback", "empty rollback"} {
		t.Run(mode, func(t *testing.T) {
			fresh := mode == "prejoin" || mode == "empty rollback"
			i, before, after := installationFixture(t, fresh)
			if !fresh {
				for _, n := range []string{WorkerVerifierFile, WorkerInternalTokenFile} {
					if err := os.WriteFile(filepath.Join(i.Root, n), []byte("outdated"), 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
			aborted := errors.New("interrupted")
			rollback := mode == "rollback" || mode == "empty rollback"
			lost := false
			if rollback {
				i.Check = func() error {
					if _, e := os.Stat(filepath.Join(i.Root, ScriptPublicPath)); e == nil && !lost {
						if got, e := Load(i.Root); e == nil && got.Equal(after) {
							lost = true
							return aborted
						}
					}
					return nil
				}
			}
			commit := func(write func() (string, error)) error {
				_, e := write()
				if e == nil && mode == "lost commit" {
					return aborted
				}
				return e
			}
			do := i.InstallFencedJournaledRetained
			if fresh {
				do = i.InstallPrejoinFencedJournaledRetained
			}
			state, err := do(after, commit)
			requireStartupBlocked(t, i.Root)
			if rollback {
				if !lost || err == nil {
					t.Fatal("rollback not exercised")
				}
				if fresh {
					entries, e := os.ReadDir(i.Root)
					if e != nil || len(entries) != 1 || entries[0].Name() != RecoveryMarkerName {
						t.Fatal("original empty target not restored")
					}
				} else {
					if m, e := Load(i.Root); e != nil || !m.Equal(before) {
						t.Fatal("original identity lost")
					}
					assertInstalledWorkers(t, i, before)
				}
				return
			}
			if state != "committed" || (err != nil) != (mode == "lost commit") {
				t.Fatal(state, err)
			}
			assertInstalledWorkers(t, i, after)
			prove := i.ProveFencedCommitted
			release := i.ReleaseFencedCommitted
			if fresh {
				prove = i.ProvePrejoinFencedCommitted
				release = i.ReleasePrejoinFencedCommitted
			}
			if e := prove(after); e != nil {
				t.Fatal(e)
			}
			path := filepath.Join(i.Root, WorkerInternalTokenFile)
			st, e := os.Stat(path)
			if e != nil {
				t.Fatal(e)
			}
			if mode == "lost commit" {
				state, e = do(after, func(write func() (string, error)) error { _, e := write(); return e })
				current, read := os.Stat(path)
				if state != "already_committed" || e != nil || read != nil || !os.SameFile(st, current) {
					t.Fatal("committed effect repeated", state, e)
				}
			}
			if state, e = release(after); e != nil || state != "released" {
				t.Fatal(state, e)
			}
			assertInstalledWorkers(t, i, after)
		})
	}
}

func TestProtectedWorkerRelease(t *testing.T) {
	for _, fault := range []string{"missing", "conflicting", "wrong mode", "script", "after marker removal", "after activation"} {
		t.Run(fault, func(t *testing.T) {
			i, before, after := installationFixture(t, true)
			if len(after.Files()) != 4 || len(after.InstalledFiles()) != 6 {
				t.Fatal("transfer contract or private inventory changed")
			}
			commit := func(write func() (string, error)) error { _, err := write(); return err }
			if _, err := i.InstallPrejoinFencedJournaledRetained(after, commit); err != nil {
				t.Fatal(err)
			}
			p := filepath.Join(i.Root, WorkerVerifierFile)
			must := func(err error) {
				if err != nil {
					t.Fatal(err)
				}
			}
			switch fault {
			case "missing":
				must(os.Remove(p))
			case "conflicting":
				must(os.WriteFile(p, before.jwt.Public().(ed25519.PublicKey), 0600))
			case "wrong mode":
				must(os.Chmod(p, 0644))
			case "script":
				must(os.WriteFile(filepath.Join(i.Root, ScriptPublicPath), before.Files()[ScriptPublicPath], 0600))
			case "after marker removal":
				changed := false
				i.Check = func() error {
					if _, err := os.Stat(filepath.Join(i.Root, RecoveryMarkerName)); os.IsNotExist(err) && !changed {
						changed = true
						return os.Remove(p)
					}
					return nil
				}
				if _, err := i.ReleasePrejoinFencedCommitted(after); err == nil || !changed {
					t.Fatal("release survived verifier removal")
				}
				requireStartupBlocked(t, i.Root)
				return
			case "after activation":
				changed := false
				err := i.WithPrejoinActivationFencedCommitted(after, false, func(_ *os.File, _ bool, release func() error) error {
					if err := release(); err != nil {
						return err
					}
					changed = true
					return os.Remove(p)
				})
				if err == nil || !changed {
					t.Fatal("activation missed lost verifier", err)
				}
				requireStartupBlocked(t, i.Root)
				return
			}
			if i.ProvePrejoinFencedCommitted(after) == nil {
				t.Fatal("invalid proof")
			}
			if _, err := i.ReleasePrejoinFencedCommitted(after); err == nil {
				t.Fatal("released mismatched identity")
			}
			if fault == "missing" {
				if _, err := os.Stat(p); !os.IsNotExist(err) {
					t.Fatal("proof repaired missing verifier")
				}
			}
			requireStartupBlocked(t, i.Root)
		})
	}
}

func TestProtectedWorkerAuthorityLoss(t *testing.T) {
	for _, name := range []string{WorkerVerifierFile, WorkerInternalTokenFile} {
		t.Run(name, func(t *testing.T) {
			i, prior, next := installationFixture(t, false)
			p := filepath.Join(i.Root, name)
			expired := false
			i.Check = func() error {
				if _, e := os.Stat(p); e == nil {
					expired = true
				}
				if expired {
					return errors.New("authority expired")
				}
				return nil
			}
			if _, err := i.InstallFenced(next); err == nil || !expired {
				t.Fatal("lost ownership ignored")
			}
			requireStartupBlocked(t, i.Root)
			for _, n := range []string{WorkerVerifierFile, WorkerInternalTokenFile} {
				if _, err := os.Stat(filepath.Join(i.Root, n)); !os.IsNotExist(err) {
					t.Fatal("published without authority")
				}
			}
			i.Check = func() error { return nil }
			if state, err := i.InstallFenced(next); state != "rolled_back" || err != nil {
				t.Fatal(state, err)
			}
			requireStartupBlocked(t, i.Root)
			assertInstalledWorkers(t, i, prior)
		})
	}
}

func TestProtectedWorkerRejectInvalidPredecessor(t *testing.T) {
	i, _, next := installationFixture(t, false)
	if err := os.WriteFile(filepath.Join(i.Root, ScriptPublicPath), next.Files()[ScriptPublicPath], 0600); err != nil {
		t.Fatal(err)
	}
	before := fileInventory(t, i.Root)
	if _, err := i.InstallFenced(next); err == nil {
		t.Fatal("unrecoverable predecessor accepted")
	}
	requireInventory(t, i.Root, before)
	requireStartupBlocked(t, i.Root)
	for _, n := range []string{WorkerVerifierFile, WorkerInternalTokenFile} {
		if _, err := os.Stat(filepath.Join(i.Root, n)); !os.IsNotExist(err) {
			t.Fatal("derived from rejected material")
		}
	}
}
