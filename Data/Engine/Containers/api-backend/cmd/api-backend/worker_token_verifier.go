package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/subtle"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"borealis/api-backend/internal/engineidentity"
	"golang.org/x/sys/unix"
)

func publishWorkerCredentials(root string, signer *agentJWTSigner, engineSecret []byte) error {
	if err := publishWorkerJWTVerifier(root, signer); err != nil {
		return err
	}
	return publishWorkerInternalToken(root, engineSecret)
}

// The worker holds its recovery lock on the parent directory. The operator
// masks its private key subdirectories and leaves this public file visible.
func publishWorkerJWTVerifier(identityRoot string, signer *agentJWTSigner) error {
	return publishWorkerIdentityFile(filepath.Join(identityRoot, engineidentity.WorkerVerifierFile), signer.privateKey.Public().(ed25519.PublicKey))
}

func publishWorkerInternalToken(identityRoot string, secret []byte) error {
	token := goInternalToken(secret)
	if token == "" {
		return errors.New("missing Engine credential for worker authentication")
	}
	return publishWorkerIdentityFile(filepath.Join(identityRoot, engineidentity.WorkerInternalTokenFile), []byte(token))
}

func publishWorkerIdentityFile(path string, data []byte) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		// A Kubernetes subPath pins the inode. Concurrent API startups that
		// derive identical bytes must keep the first published file.
		if err := publishTokenFile(path, data, true); !errors.Is(err, os.ErrExist) {
			return err
		}
		info, err = os.Lstat(path)
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 {
		return errors.New("invalid worker identity file")
	}
	if info.Mode().Perm() == 0600 && info.Size() == int64(len(data)) {
		if existing, err := os.ReadFile(path); err == nil && bytes.Equal(existing, data) {
			return nil
		}
	}
	return publishTokenFile(path, data, false)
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

// Protected API startup may consume already provisioned Worker identity,
// never recreate it on an absent, incomplete or conflicting projection.
func verifyExistingWorkerCredentials(root string, signer *agentJWTSigner, secret []byte) error {
	if signer == nil || len(signer.privateKey) != ed25519.PrivateKeySize || len(secret) == 0 {
		return errBootstrapPassive
	}
	token := []byte(goInternalToken(secret))
	defer clear(token)
	for name, want := range map[string][]byte{
		engineidentity.WorkerVerifierFile:      signer.privateKey.Public().(ed25519.PublicKey),
		engineidentity.WorkerInternalTokenFile: token,
	} {
		path := filepath.Join(root, name)
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Sys().(*syscall.Stat_t).Nlink != 1 ||
			info.Size() != int64(len(want)) || len(want) == 0 {
			return errBootstrapPassive
		}
		f, err := os.Open(path)
		if err != nil {
			return errBootstrapPassive
		}
		actual, err := f.Stat()
		if err != nil || !os.SameFile(info, actual) {
			_ = f.Close()
			return errBootstrapPassive
		}
		data, err := io.ReadAll(io.LimitReader(f, int64(len(want)+1)))
		defer clear(data)
		if closeErr := f.Close(); closeErr != nil || err != nil || subtle.ConstantTimeCompare(data, want) != 1 {
			return errBootstrapPassive
		}
	}
	return nil
}
