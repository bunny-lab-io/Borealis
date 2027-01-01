package engineidentity

import (
	"crypto/ed25519"
	"crypto/hmac"
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// InstalledFiles describes the private destination tree only. The authenticated
// envelope, source digest and rollback journal still carry four originals.
func (m *Material) InstalledFiles() map[string][]byte {
	files := m.Files()
	if files != nil {
		for _, name := range installedPaths[len(identityPaths):] {
			files[name] = m.workerValue(name)
		}
	}
	return files
}

func (m *Material) workerValue(name string) []byte {
	switch name {
	case WorkerVerifierFile:
		return m.jwt.Public().(ed25519.PublicKey)
	case WorkerInternalTokenFile:
		return []byte(WorkerToken([]byte(m.secret)))
	}
	return nil
}

var errWorkerIdentity = errors.New("Worker identity publication or verification failed; keep consumers stopped")

func (i Installation) verifyWorkers(root *os.Root, m *Material) error {
	for _, name := range installedPaths[len(identityPaths):] {
		got, meta, err := readIdentityFile(root, name)
		want := m.workerValue(name)
		ok := err == nil && meta.Present && meta.UID == i.UID && meta.GID == i.GID && len(want) > 0 && hmac.Equal(got, want)
		clear(got)
		clear(want)
		if !ok {
			return errWorkerIdentity
		}
	}
	return nil
}

// Only the exclusive marked transaction calls this. No named temporary
// credential or two-link window survives interruption of a publication.
func (i Installation) publishWorker(root *os.Root, name string, raw []byte, current func() error) error {
	if (name != WorkerVerifierFile && name != WorkerInternalTokenFile) || len(raw) == 0 {
		return errWorkerIdentity
	}
	dir, err := root.Open(".")
	if err != nil {
		return errWorkerIdentity
	}
	defer dir.Close()
	tmp, err := root.OpenFile(".", unix.O_TMPFILE|os.O_WRONLY, 0600)
	if err != nil {
		return errWorkerIdentity
	}
	defer tmp.Close()
	if _, err = tmp.Write(raw); err != nil || tmp.Chown(i.UID, i.GID) != nil || tmp.Chmod(0600) != nil || tmp.Sync() != nil {
		return errWorkerIdentity
	}
	if err = current(); err != nil {
		return err
	}
	if unix.Linkat(int(tmp.Fd()), "", int(dir.Fd()), name, unix.AT_EMPTY_PATH) != nil || dir.Sync() != nil {
		return errWorkerIdentity
	}
	return nil
}

// Always re-read the installed originals, including the script keypair, before
// deriving either file. Rollback supplies the independently verified backup.
func (i Installation) finishIdentity(root *os.Root, expected *Material) error {
	if !i.deriveWorkers {
		return nil
	}
	current := func() error {
		if err := i.Check(); err != nil {
			return err
		}
		return i.Quiesced()
	}
	if err := current(); err != nil {
		return err
	}
	if expected == nil {
		for _, name := range installedPaths {
			if _, err := root.Lstat(name); !errors.Is(err, os.ErrNotExist) {
				return errWorkerIdentity
			}
		}
		return current()
	}
	actual, err := i.readOriginals(root)
	if err != nil || !expected.Equal(actual) {
		return errWorkerIdentity
	}
	for _, name := range installedPaths[len(identityPaths):] {
		raw := actual.workerValue(name)
		err = i.publishWorker(root, name, raw, current)
		clear(raw)
		if err != nil {
			return err
		}
	}
	if err = i.verifyInstalled(root, expected); err != nil {
		return err
	}
	return current()
}

func (i Installation) readOriginals(root *os.Root) (*Material, error) {
	files := make(map[string][]byte, len(identityPaths))
	defer func() {
		for _, raw := range files {
			clear(raw)
		}
	}()
	for _, name := range identityPaths {
		raw, meta, err := readIdentityFile(root, name)
		if err != nil || !meta.Present || meta.UID != i.UID || meta.GID != i.GID {
			return nil, errors.New("committed identity files changed")
		}
		files[name] = raw
	}
	return ParseFiles(files)
}

func (i Installation) verifyInstalled(root *os.Root, expected *Material) error {
	actual, err := i.readOriginals(root)
	if err != nil || !expected.Equal(actual) {
		return errors.New("committed identity files changed")
	}
	return i.verifyWorkers(root, actual)
}
