package main

import (
	"bytes"
	"crypto/ed25519"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"borealis/api-backend/internal/engineidentity"
)

func TestWorkerVerifierMatchesConcurrentEngineSigners(t *testing.T) {
	root := t.TempDir()
	t.Setenv("BOREALIS_ENGINE_AUTH_TOKEN_ROOT", filepath.Join(root, "Auth_Tokens"))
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
			if err := publishWorkerJWTVerifier(root, signer); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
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
