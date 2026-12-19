package main

import (
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestBackupServingIdentity(t *testing.T) {
	t.Setenv("BOREALIS_CLUSTER_LOCAL_TRUST_DIR", "")
	if err := verifyBackupServingIdentity(nil); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	t.Setenv("BOREALIS_CLUSTER_LOCAL_TRUST_DIR", dir)
	now := time.Now()
	ca := newAegisTestCA(t, now, 1)
	leaf := ca.identity(t, now, 2, time.Hour)
	peer := newAegisTestCA(t, now, 3)
	key, err := x509.MarshalPKCS8PrivateKey(ca.key)
	if err != nil {
		t.Fatal(err)
	}
	file := func(v []byte) engineBackupFile {
		return engineBackupFile{ContentB64: base64.StdEncoding.EncodeToString(v)}
	}
	files := map[string]engineBackupFile{
		"traefik_local_ca_cert":  file(ca.pem),
		"traefik_local_ca_key":   file(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key})),
		"traefik_local_tls_cert": file(leaf.cert),
		"traefik_local_tls_key":  file(leaf.key),
	}
	reject := func() {
		t.Helper()
		var e engineBackupUserError
		if !errors.As(verifyBackupServingIdentity(files), &e) || e.status != http.StatusServiceUnavailable {
			t.Fatal("expected unavailable identity")
		}
	}
	reject()
	for name, data := range map[string][]byte{"ca.crt": ca.pem, "tls.crt": leaf.cert} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := verifyBackupServingIdentity(files); err != nil {
		t.Fatal(err)
	}
	for k, v := range files {
		files[k] = engineBackupFile{}
		reject()
		files[k] = v
	}
	files["traefik_local_tls_key"] = files["traefik_local_ca_key"]
	reject()
	files["traefik_local_tls_key"] = file(leaf.key)
	peerKey, err := x509.MarshalPKCS8PrivateKey(peer.key)
	if err != nil {
		t.Fatal(err)
	}
	files["traefik_local_ca_key"] = file(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: peerKey}))
	files["traefik_local_ca_cert"] = file(peer.pem)
	reject()
	// Two valid pairs from different issuers cannot form a recovery set.
	if err := os.WriteFile(filepath.Join(dir, "ca.crt"), peer.pem, 0600); err != nil {
		t.Fatal(err)
	}
	reject()
}
