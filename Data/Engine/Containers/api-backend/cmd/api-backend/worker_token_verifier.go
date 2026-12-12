package main

import (
	"bytes"
	"crypto/ed25519"
	"errors"
	"os"
	"path/filepath"

	"borealis/api-backend/internal/engineidentity"
	"golang.org/x/sys/unix"
)

// The worker holds its recovery lock on the parent directory. The operator
// masks its private key subdirectories and leaves this public file visible.
func publishWorkerJWTVerifier(identityRoot string, signer *agentJWTSigner) error {
	path := filepath.Join(identityRoot, engineidentity.WorkerVerifierFile)
	info, err := os.Lstat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err == nil && !info.Mode().IsRegular() {
		return errors.New("invalid worker verification key file")
	}
	key := signer.privateKey.Public().(ed25519.PublicKey)
	if existing, err := os.ReadFile(path); err == nil && bytes.Equal(existing, key) {
		return nil
	}
	return publishTokenFile(path, key, false)
}

// Publish complete bytes in one filesystem operation. A newly generated
// signing key must never replace a key published by a concurrent API startup.
func publishTokenFile(path string, data []byte, exclusive bool) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".token-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if exclusive {
		err = unix.Renameat2(unix.AT_FDCWD, f.Name(), unix.AT_FDCWD, path, unix.RENAME_NOREPLACE)
	} else {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		return err
	}
	directory, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer directory.Close()
	return directory.Sync()
}
