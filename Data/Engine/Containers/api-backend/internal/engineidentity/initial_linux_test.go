//go:build borealis_c2 && !borealis_initial_db

package engineidentity

import (
	"bytes"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFirstSessionSecret(t *testing.T) {
	binding := strings.Repeat("3", 64)
	for _, test := range []string{"reservation", "receipt", "lost acknowledgement", "foreign", "old key", "consumer", "recovery", "stale", "conflict", "changed", "loss"} {
		t.Run(test, func(t *testing.T) {
			dir, stage := t.TempDir(), t.TempDir()
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			must(os.Chmod(dir, 0750))
			must(os.Chmod(stage, 0700))
			must(os.WriteFile(filepath.Join(stage, "SHA256SUMS"), []byte("fixture"), 0600))
			final, pending := filepath.Join(dir, EngineSecretPath), filepath.Join(stage, "pending-0-"+binding+"-*")
			var interrupt func() error
			run := func(create bool) error {
				return firstAPIIdentity(dir, stage, "sha256:"+binding, os.Geteuid(), os.Getegid(), create, func() error {
					if interrupt != nil {
						return interrupt()
					}
					return nil
				})
			}
			refuse := func(create bool) {
				t.Helper()
				if !errors.Is(run(create), errFirstSecret) {
					t.Fatal("ambiguous state accepted")
				}
			}
			refuse(false)
			switch test {
			case "foreign", "old key", "recovery", "consumer", "stale":
				switch test {
				case "foreign":
					must(os.WriteFile(final, make([]byte, 87), 0600))
				case "old key":
					must(os.WriteFile(filepath.Join(dir, WorkerVerifierFile), nil, 0600))
				case "recovery":
					must(os.WriteFile(filepath.Join(dir, recoveryMarker), nil, 0600))
				case "consumer":
					c, err := AcquireConsumer(dir)
					must(err)
					defer c.Close()
				case "stale":
					interrupt = func() error { return errFirstSecret }
				}
				refuse(true)
				files, err := os.ReadDir(stage)
				must(err)
				if len(files) != 1 {
					t.Fatal("emitted new secret while ineligible")
				}
				return
			case "reservation", "receipt", "lost acknowledgement":
				var seen os.FileInfo
				interrupt = func() error {
					entries, err := os.ReadDir(stage)
					if err != nil {
						return err
					}
					if test == "receipt" && len(entries) != 3 {
						return nil
					}
					path := ""
					if matches, e := filepath.Glob(pending); e == nil && len(matches) == 1 {
						path = matches[0]
					}
					if test == "lost acknowledgement" {
						path = final
					}
					if f, e := os.Lstat(path); e == nil {
						seen = f
						return errFirstSecret
					}
					return nil
				}
				refuse(true)
				if seen == nil {
					t.Fatal("did not reach interrupt boundary")
				}
				interrupt = nil
				must(run(true))
				fi, err := os.Lstat(final)
				must(err)
				if !os.SameFile(fi, seen) {
					t.Fatal("re-issued after interruption")
				}
			}
			must(run(true))
			must(run(false))
			file, err := os.ReadFile(final)
			must(err)
			decoded, err := base64.RawURLEncoding.Strict().DecodeString(string(file))
			defer clear(decoded)
			defer clear(file)
			if err != nil || len(decoded) != 64 {
				t.Fatal("unexpected format")
			}
			if matches, err := filepath.Glob(pending); err != nil || len(matches) > 0 {
				t.Fatal("second material copy retained")
			}
			switch test {
			case "conflict":
				must(os.Mkdir(filepath.Join(stage, "issued-"+binding+"-unrelated"), 0700))
			case "changed":
				must(os.Chmod(final, 0640))
			case "loss":
				must(os.Remove(final))
			default:
				return
			}
			refuse(true)
			refuse(false)
		})
	}
}

func apiInitialFixture(t *testing.T) (string, string, func(bool, func() error) error) {
	t.Helper()
	dir, stage := t.TempDir(), t.TempDir()
	if os.Chmod(dir, 0750) != nil || os.Chmod(stage, 0700) != nil || os.WriteFile(filepath.Join(stage, "SHA256SUMS"), []byte("fixture"), 0600) != nil {
		t.Fatal("identity fixture")
	}
	return dir, stage, func(create bool, guard func() error) error {
		if guard == nil {
			guard = func() error { return nil }
		}
		return firstAPIIdentity(dir, stage, "sha256:"+strings.Repeat("b", 64), os.Geteuid(), os.Getegid(), create, guard)
	}
}

// Interrupt before and after each publication, restart with only the files
// on disk, and check the independently derived Worker projections.
func TestFirstAPIIdentityInterrupted(t *testing.T) {
	for i, relative := range firstPaths {
		for _, when := range []string{"staged", "receipted", "published"} {
			t.Run(fmt.Sprintf("%d-%s", i, when), func(t *testing.T) {
				dir, stage, run := apiInitialFixture(t)
				var observed os.FileInfo
				interruption := func() error {
					path := filepath.Join(dir, relative)
					if when != "published" {
						pending, _ := filepath.Glob(filepath.Join(stage, fmt.Sprintf("pending-%d-*", i)))
						proof, _ := filepath.Glob(filepath.Join(stage, fmt.Sprintf("issued-%d-*", i)))
						if len(pending) != 1 || when == "receipted" && len(proof) != 1 {
							return nil
						}
						path = pending[0]
					}
					if f, e := os.Lstat(path); e == nil {
						observed = f
						return errFirstSecret
					}
					return nil
				}
				if run(true, interruption) == nil || observed == nil {
					t.Fatal("missed interrupt")
				}
				prefix := map[string]os.FileInfo{relative: observed}
				for _, prior := range firstPaths[:i] {
					info, err := os.Lstat(filepath.Join(dir, prior))
					if err != nil {
						t.Fatal("prior identity disappeared")
					}
					prefix[prior] = info
				}
				if (i < len(firstPaths)-1 || when != "published") && run(false, nil) == nil {
					t.Fatal("passive verification repaired incomplete issuance")
				}
				if run(true, nil) != nil || run(false, nil) != nil {
					t.Fatal("restart did not reconcile")
				}
				before, e := Load(dir)
				if e != nil || run(true, nil) != nil {
					t.Fatal("completed restart failed")
				}
				after, e := Load(dir)
				if e != nil || !before.Equal(after) || before.jwt.Equal(before.script) {
					t.Fatal("identity changed or signers aliased")
				}
				for name, previous := range prefix {
					current, e := os.Lstat(filepath.Join(dir, name))
					if e != nil || !os.SameFile(previous, current) {
						t.Fatal("replaced a previously issued file")
					}
				}
				for _, name := range firstPaths {
					fi, e := os.Lstat(filepath.Join(dir, name))
					if e != nil || fi.Mode() != 0600 {
						t.Fatal("identity file exposed")
					}
				}
				mac := hmac.New(sha256.New, []byte(after.secret))
				mac.Write([]byte("borealis-job-scheduler-internal-v1"))
				for name, want := range map[string][]byte{WorkerVerifierFile: after.jwt.Public().(ed25519.PublicKey), WorkerInternalTokenFile: []byte(hex.EncodeToString(mac.Sum(nil)))} {
					got, e := os.ReadFile(filepath.Join(dir, name))
					defer clear(got)
					if e != nil || !bytes.Equal(got, want) {
						t.Fatal("Worker credential mismatch")
					}
				}
			})
		}
	}
}

func TestFirstAPIIdentityConflict(t *testing.T) {
	for _, which := range []string{"allocation", "link", "script", "token", "jwt", "absent", "receipt", "foreign-prefix", "foreign-directory", "pending-directory", "pending-unowned"} {
		t.Run(which, func(t *testing.T) {
			dir, stage, run := apiInitialFixture(t)
			must := func(e error) {
				t.Helper()
				if e != nil {
					t.Fatal("fixture construction failed")
				}
			}
			jwt := filepath.Join(dir, AgentJWTPath)
			switch which {
			case "foreign-directory":
				must(os.Symlink(t.TempDir(), filepath.Join(dir, "Certificates")))
			case "pending-directory", "pending-unowned":
				ticket := filepath.Join(stage, "directory-"+strings.Repeat("b", 64))
				must(os.Mkdir(ticket, 0700))
				if which == "pending-directory" {
					must(run(true, nil))
					must(run(false, nil))
					return
				}
				must(os.WriteFile(filepath.Join(ticket, "other"), nil, 0600))
			case "foreign-prefix":
				must(os.Mkdir(filepath.Dir(jwt), 0700))
				foreign, _ := fixture(t)
				must(os.WriteFile(jwt, foreign.Files()[AgentJWTPath], 0600))
			default:
				must(run(true, nil))
				switch which {
				case "allocation":
					if firstAPIIdentity(dir, stage, "sha256:"+strings.Repeat("c", 64), os.Geteuid(), os.Getegid(), true, func() error { return nil }) == nil {
						t.Fatal("unrelated attempt adopted credentials")
					}
					must(run(false, nil))
					return
				case "link":
					must(os.Link(jwt, filepath.Join(dir, "copy")))
				case "token":
					must(os.WriteFile(filepath.Join(dir, WorkerInternalTokenFile), []byte(strings.Repeat("a", 64)), 0600))
				case "absent":
					must(os.Remove(jwt))
				case "script":
					must(os.WriteFile(filepath.Join(dir, ScriptPublicPath), []byte("broken"), 0600))
				case "jwt":
					foreign, _ := fixture(t)
					info, e := os.Stat(jwt)
					must(e)
					must(os.WriteFile(jwt, foreign.Files()[AgentJWTPath], 0600))
					must(os.Chtimes(jwt, info.ModTime(), info.ModTime()))
				case "receipt":
					tickets, _ := filepath.Glob(filepath.Join(stage, "issued-1-*"))
					if len(tickets) != 1 {
						t.Fatal("missing proof")
					}
					must(os.Remove(tickets[0]))
				}
			}
			if run(false, nil) == nil || run(true, nil) == nil {
				t.Fatal("repaired or adopted conflicting identity")
			}
			if which == "absent" {
				if _, e := os.Lstat(jwt); !errors.Is(e, os.ErrNotExist) {
					t.Fatal("reminted missing key")
				}
			}
		})
	}
}

func TestFirstAPIIdentityInterruptionGuard(t *testing.T) {
	for _, which := range []string{"directory", "changed signing reservation", "changed credential directory", "cross allocation prefix"} {
		t.Run(which, func(t *testing.T) {
			dir, stage, run := apiInitialFixture(t)
			var reached bool
			var staged string
			foreign := t.TempDir()
			guard := func() error {
				if which == "directory" {
					matches, _ := filepath.Glob(filepath.Join(stage, "directory-*"))
					if len(matches) == 1 {
						reached = true
						return errFirstSecret
					}
					return nil
				}
				pending, _ := filepath.Glob(filepath.Join(stage, "pending-1-*"))
				if len(pending) != 1 {
					return nil
				}
				staged = pending[0]
				if which == "changed credential directory" {
					proof, _ := filepath.Glob(filepath.Join(stage, "issued-1-*"))
					if len(proof) == 0 {
						return nil
					}
					tokens := filepath.Join(dir, "Auth_Tokens")
					if os.Rename(tokens, tokens+".saved") != nil || os.Symlink(foreign, tokens) != nil {
						t.Fatal("fixture swap failed")
					}
					reached = true
					return nil
				}
				reached = true
				return errFirstSecret
			}
			if run(true, guard) == nil || !reached {
				t.Fatal("missed custody interruption")
			}
			switch which {
			case "directory":
				if run(true, nil) != nil || run(false, nil) != nil {
					t.Fatal("directory publication not resumable")
				}
				return
			case "changed signing reservation":
				if os.WriteFile(staged, []byte("damaged"), 0600) != nil {
					t.Fatal("fixture corruption failed")
				}
			case "changed credential directory":
				if list, err := os.ReadDir(foreign); err != nil || len(list) > 0 {
					t.Fatal("publication escaped identity directory")
				}
			case "cross allocation prefix":
				if firstAPIIdentity(dir, stage, "sha256:"+strings.Repeat("c", 64), os.Geteuid(), os.Getegid(), true, func() error { return nil }) == nil {
					t.Fatal("cross-attempt recovery")
				}
				if run(true, nil) != nil {
					t.Fatal("original allocation unable to continue")
				}
				return
			}
			if run(true, nil) == nil || run(false, nil) == nil {
				t.Fatal("unverifiable prefix accepted")
			}
		})
	}
}
