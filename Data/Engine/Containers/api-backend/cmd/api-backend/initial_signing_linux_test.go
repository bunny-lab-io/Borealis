//go:build borealis_c2 && !borealis_initial_db

package main

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"borealis/api-backend/internal/engineidentity"
)

func TestInitialProtectedRouteIdentity(t *testing.T) {
	root := t.TempDir()
	bound := sshIdentitySourceMaterial(t, root)
	t.Setenv("BOREALIS_ENGINE_AUTH_TOKEN_ROOT", filepath.Join(root, "Auth_Tokens"))
	t.Setenv("BOREALIS_ENGINE_CERT_ROOT", filepath.Join(root, "Certificates"))
	t.Setenv("SECRET_KEY", "")
	cfg := gatewayConfig{EngineSecretPath: filepath.Join(root, engineidentity.EngineSecretPath), protected: new(expansionWriter)}
	old := processIdentityConsumer
	if err := holdProcessIdentityConsumer(cfg); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = processIdentityConsumer.Close(); processIdentityConsumer = old }()
	secret, err := mountedEngineSecret(cfg)
	if err != nil || secret == "" {
		t.Fatal("no mounted identity")
	}
	start := func(value string, ok bool) {
		t.Helper()
		auth := &authService{verifier: &tokenVerifier{secret: []byte(value)}}
		e := registerAgentTokenRoutes(http.NewServeMux(), auth, nil, cfg.EngineSecretPath)
		if (e == nil) != ok || (auth.workerInventorySigner != nil) != ok {
			t.Fatal("unexpected protected registration")
		}
	}
	start(secret, false)
	for _, file := range []string{engineidentity.WorkerVerifierFile, engineidentity.WorkerInternalTokenFile} {
		if _, e := os.Lstat(filepath.Join(root, file)); !errors.Is(e, os.ErrNotExist) {
			t.Fatal("runtime issued missing derivative")
		}
	}
	signer, err := loadOrCreateAgentJWTSigner()
	if err != nil || publishWorkerCredentials(root, signer, []byte(secret)) != nil {
		t.Fatal("fixture provisioning")
	}
	start(secret, true)
	start(strings.Repeat("x", 64), false)
	t.Run("foreign key path", func(t *testing.T) {
		t.Setenv("BOREALIS_ENGINE_CERT_ROOT", t.TempDir())
		start(secret, false)
	})
	pub := filepath.Join(root, engineidentity.ScriptPublicPath)
	foreign := sshIdentitySourceMaterial(t, t.TempDir())
	if err := os.WriteFile(pub, foreign.Files()[engineidentity.ScriptPublicPath], 0600); err != nil {
		t.Fatal(err)
	}
	start(secret, false)
	if err := os.WriteFile(pub, bound.Files()[engineidentity.ScriptPublicPath], 0600); err != nil {
		t.Fatal(err)
	}
	start(secret, true)
}
