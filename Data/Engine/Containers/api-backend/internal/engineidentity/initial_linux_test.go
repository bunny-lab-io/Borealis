//go:build borealis_c2 && !borealis_initial_db

package engineidentity

import (
	"encoding/base64"
	"errors"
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
			final, pending := filepath.Join(dir, EngineSecretPath), filepath.Join(stage, "api-secret-"+binding)
			var interrupt func() error
			run := func(create bool) error {
				return firstSessionSecret(dir, stage, "sha256:"+binding, os.Geteuid(), os.Getegid(), create, func() error {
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
					path := pending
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
			if _, err := os.Lstat(pending); !errors.Is(err, os.ErrNotExist) {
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
