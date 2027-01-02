package main

import (
	"bytes"
	"crypto/ed25519"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"borealis/api-backend/internal/engineidentity"
)

func TestWorkerVerifierMatchesConcurrentEngineSigners(t *testing.T) {
	root := t.TempDir()
	t.Setenv("BOREALIS_ENGINE_AUTH_TOKEN_ROOT", filepath.Join(root, "Auth_Tokens"))
	// First use in a protected process must read a released import. Ordinary
	// builds still exercise concurrent create-on-first-use from an empty root.
	var secret []byte
	var published os.FileInfo
	if protectedBuild {
		if _, err := loadOrCreateAgentJWTSigner(); !os.IsNotExist(err) {
			t.Fatal("unexpected signer on empty target", err)
		}
		m := sshIdentitySourceMaterial(t, t.TempDir())
		install := engineidentity.Installation{Root: root, Journal: filepath.Join(t.TempDir(), "journal"),
			Binding: engineidentity.Binding{ClusterID: newClusterUUID(), SourceID: newClusterUUID(), SourceUID: newClusterUUID()},
			Target:  engineidentity.TargetBinding{ProvisioningID: newClusterUUID(), SSHFingerprint: "SHA256:" + strings.Repeat("A", 43)},
			UID:     os.Geteuid(), GID: os.Getegid(), Check: func() error { return nil }, Quiesced: func() error { return nil }}
		if _, err := install.InstallPrejoinFencedJournaledRetained(m, func(write func() (string, error)) error { _, err := write(); return err }); err != nil {
			t.Fatal(err)
		}
		if _, err := install.ReleasePrejoinFencedCommitted(m); err != nil {
			t.Fatal(err)
		}
		held, err := engineidentity.AcquireConsumer(root)
		if err != nil {
			t.Fatal(err)
		}
		defer held.Close()
		raw, err := os.ReadFile(filepath.Join(root, engineidentity.EngineSecretPath))
		if err != nil {
			t.Fatal(err)
		}
		secret = bytes.TrimSpace(raw)
		published, err = os.Stat(filepath.Join(root, engineidentity.WorkerVerifierFile))
		if err != nil {
			t.Fatal(err)
		}
	}
	signers := make([]*agentJWTSigner, 8)
	var wg sync.WaitGroup
	for i := range signers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			signer, err := loadOrCreateAgentJWTSigner()
			if err != nil {
				t.Error(err)
				return
			}
			signers[i] = signer
			if protectedBuild {
				err = verifyExistingWorkerCredentials(root, signer, secret)
			} else {
				err = publishWorkerJWTVerifier(root, signer)
			}
			if err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if protectedBuild {
		current, err := os.Stat(filepath.Join(root, engineidentity.WorkerVerifierFile))
		if err != nil || !os.SameFile(published, current) {
			t.Fatal("API startup replaced Worker verifier")
		}
	}
	public, err := os.ReadFile(filepath.Join(root, engineidentity.WorkerVerifierFile))
	if err != nil || len(public) != ed25519.PublicKeySize {
		t.Fatal("invalid worker verification key", err)
	}
	for _, signer := range signers {
		if signer == nil || !bytes.Equal(public, signer.privateKey.Public().(ed25519.PublicKey)) {
			t.Fatal("two first-use callers disagreed about the signing key")
		}
	}
	// A malformed existing signing key requires recovery, never replacement.
	path, _ := agentJWTKeyPath()
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadOrCreateAgentJWTSigner(); err == nil {
		t.Fatal("overwrote an empty existing signing key")
	}
}

func TestWorkerBearerPreservesInternalProtocol(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, engineidentity.WorkerInternalTokenFile)
	for _, key := range []string{"first Engine test key", "second Engine test key"} {
		if err := publishWorkerInternalToken(root, []byte(key)); err != nil {
			t.Fatal(err)
		}
		info, err := os.Lstat(path)
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatal("invalid private file", err)
		}
		data, err := os.ReadFile(path)
		if err != nil || string(data) != goInternalToken([]byte(key)) {
			t.Fatal("internal credential mismatch", err)
		}
	}
	if err := publishWorkerInternalToken(root, nil); err == nil {
		t.Fatal("empty Engine secret accepted")
	}
}

func TestProtectedWorkerIdentity(t *testing.T) {
	root := t.TempDir()
	signer, err := newAgentJWTSignerFromKey(ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)))
	if err != nil {
		t.Fatal(err)
	}
	secret := []byte("isolated-fixture")
	if verifyExistingWorkerCredentials(root, signer, secret) == nil {
		t.Fatal("missing accepted")
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Fatal("missing files created")
	}
	// The fixture, not protected startup, supplies both existing files.
	if err := publishWorkerCredentials(root, signer, secret); err != nil {
		t.Fatal(err)
	}
	if verifyExistingWorkerCredentials(root, signer, secret) != nil || verifyExistingWorkerCredentials(root, signer, []byte("foreign")) == nil || verifyExistingWorkerCredentials(root, signer, secret) != nil {
		t.Fatal("identity mismatch or replacement")
	}
	if err := os.Link(filepath.Join(root, engineidentity.WorkerVerifierFile), filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	if verifyExistingWorkerCredentials(root, signer, secret) == nil {
		t.Fatal("unsafe alias")
	}
}
