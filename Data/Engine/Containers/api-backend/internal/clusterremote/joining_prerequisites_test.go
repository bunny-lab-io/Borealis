package clusterremote

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
	"golang.org/x/crypto/ssh"
)

func TestJoiningPrerequisiteRejectsRetainedHostState(t *testing.T) {
	for _, tc := range []struct{ name, path string }{
		{"clean", ""},
		{"earlier bootstrap", "var/lib/borealis/cluster-bootstrap"},
		{"node manager", "usr/local/sbin/borealis-node-manager"},
		{"orphan removal fence", "etc/systemd/system/k3s.service.d/90-borealis-member-removal-fence.conf"},
		{"other container runtime", "var/lib/containerd"},
		{"preparation in progress", "run/systemd/transient/borealis-bootstrap-example.service"},
		{"retained execution group", "sys/fs/cgroup/system.slice/borealis-bootstrap-example.service"},
		{"loaded unit", ""}, {"unit status unavailable", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if tc.path != "" {
				path := filepath.Join(root, tc.path)
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			lib := strings.Replace(joiningPrerequisiteInventory, `ROOT = "/"`, "ROOT = "+strconv.Quote(root), 1)
			lib = strings.Replace(lib, "EXPECTED_UID = 0", "EXPECTED_UID = "+strconv.Itoa(os.Getuid()), 1)
			lib = strings.Replace(lib, "EXPECTED_GID = 0", "EXPECTED_GID = "+strconv.Itoa(os.Getgid()), 1)
			mock := `
seen = []
def command(args, limit, seconds):
    assert args[:-1] == ["/usr/bin/systemctl", "show", "--property=LoadState,ActiveState", "--no-pager", "--"]
    seen.append(args[-1])
    if mode == "unit status unavailable":
        raise OSError()
    if mode == "loaded unit" and args[-1] == "borealis-node-manager.service":
        return b"LoadState=loaded\nActiveState=inactive\n"
    return b"LoadState=not-found\nActiveState=inactive\n"
clean = joining_prerequisite_clean()
if clean:
    assert seen == list(UNITS)
print("clean" if clean else "occupied")`
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			output, err := exec.CommandContext(ctx, "/usr/bin/python3", "-I", "-B", "-c", lib+joiningPrerequisiteResidueCheck+
				"\nmode = "+strconv.Quote(tc.name)+"\n"+mock).Output()
			if tc.name == "unit status unavailable" {
				if err == nil || len(output) != 0 {
					t.Fatal("unreadable manager yielded a clean result")
				}
				return
			}
			want := "occupied\n"
			if tc.name == "clean" {
				want = "clean\n"
			}
			if err != nil || string(output) != want {
				t.Fatalf("expected %q, got %q (%v)", want, output, err)
			}
		})
	}
}

func TestJoiningPrerequisitePinnedResidueInspection(t *testing.T) {
	const password = "private-sudo-fixture"
	for _, reply := range []string{"clean\n", "occupied\n", "clean\nuntrusted\n"} {
		t.Run(strings.TrimSpace(reply), func(t *testing.T) {
			server := newFakeSSH(t, "prerequisite", func(command string, ch ssh.Channel) uint32 {
				if command != joiningPrerequisiteResidueCommand || strings.Contains(command, password) {
					t.Error("unexpected privileged inspection command")
					return 1
				}
				input, err := io.ReadAll(ch)
				if err != nil || string(input) != password+"\n" {
					t.Error("expected a single sudo password line")
					return 1
				}
				_, _ = io.WriteString(ch, reply)
				return 0
			})
			credential, err := PasswordCredential("operator", server.password)
			if err != nil {
				t.Fatal(err)
			}
			defer credential.Destroy()
			client, err := server.transport.Connect(context.Background(), server.target, server.key, credential)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			clean, err := client.InspectJoiningPrerequisiteResidue(context.Background(), []byte(password))
			if clean != (reply == "clean\n") || (err != nil) != strings.Contains(reply, "untrusted") {
				t.Fatalf("unexpected clean=%v error=%v", clean, err)
			}
		})
	}
}

func TestJoiningPrerequisitePinnedDelivery(t *testing.T) {
	for _, mode := range []string{"complete", "script failure", "unconfirmed cleanup", "exit mismatch", "watchdog", "borrowed stdout", "deadline", "unverified", "bad password", "session unavailable", "cancel before start"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			const secret = "fixture-sudo-input"
			const privateOutput = "fixture-private-package-output"
			marker := filepath.Join(root, "ran")
			content := fmt.Sprintf(`#!/bin/bash
set -eu
test "$#" -eq 1
test -z "${BOREALIS_FIXTURE_POISON:-}"
if IFS= read -r line; then exit 22; fi
case "$1" in
    --joining-host-prerequisites)
        printf prepared > %s
        printf '%s' >&2
        exit %d ;;
esac
exit 23
`, shellConstant(marker), privateOutput, map[bool]int{true: 42}[mode == "script failure"])
			source := clusterbootstrap.Expected{Repository: "bunny-lab-io/Borealis", Release: "2026.11.1", SourceSHA: strings.Repeat("a", 40)}
			proof, err := clusterbootstrap.ReadJoiningPrerequisiteScript(strings.NewReader(content), source, int64(len(content)), fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(content))))
			if err != nil {
				t.Fatal(err)
			}
			// Refuse the session on a live transport. Racing NewSession against
			// local mux teardown can strand the channel-open acknowledgement.
			serverMode := "prerequisite"
			if mode == "session unavailable" {
				serverMode = "reject session"
			}
			server := newFakeSSH(t, serverMode, func(command string, ch ssh.Channel) uint32 {
				if strings.Contains(command, secret) || strings.Contains(command, marker) {
					t.Error("credential or script bytes in SSH command")
					return 1
				}
				if mode == "deadline" {
					_, _ = io.Copy(io.Discard, ch)
					time.Sleep(200 * time.Millisecond)
					return 0
				}
				if mode == "borrowed stdout" {
					_, _ = io.Copy(io.Discard, ch)
					_, _ = io.WriteString(ch, privateOutput)
					return 0
				}
				switch mode {
				case "unconfirmed cleanup", "exit mismatch", "watchdog":
					_, _ = io.Copy(io.Discard, ch)
					_, _ = io.WriteString(ch, "verified\nscript_exit=42\n")
					if mode == "exit mismatch" {
						_, _ = io.WriteString(ch, "cleaned\n")
						return 1
					}
					if mode == "watchdog" {
						return 124
					}
					return 42
				}
				// Isolated nonprivileged fixture. Preserve both actual shell
				// wrappers, the streamed artifact, checksum, arguments and sudo
				// stdin handling. Only the scratch location and UID branch vary.
				command = strings.ReplaceAll(command, "/var/tmp/borealis-", root+"/borealis-")
				command = strings.ReplaceAll(command, `if [ "$(id -u)" = 0 ]; then`, "if true; then")
				cmd := exec.Command("/bin/sh", "-c", command)
				cmd.Stdin, cmd.Stdout, cmd.Stderr = ch, ch, ch.Stderr()
				cmd.Env = append(os.Environ(), "BOREALIS_FIXTURE_POISON=unexpected")
				if err := cmd.Run(); err != nil {
					var exit *exec.ExitError
					if errors.As(err, &exit) {
						return uint32(exit.ExitCode())
					}
					return 1
				}
				return 0
			})
			credential, err := PasswordCredential("operator", server.password)
			if err != nil {
				t.Fatal(err)
			}
			defer credential.Destroy()
			client, err := server.transport.Connect(context.Background(), server.target, server.key, credential)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			ctx := context.Background()
			if mode == "deadline" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 100*time.Millisecond)
				defer cancel()
			}
			password := []byte(secret)
			if mode == "bad password" {
				password = append(password, '\n')
			}
			if mode == "unverified" {
				proof = &clusterbootstrap.JoiningPrerequisiteScript{}
			}
			if mode == "cancel before start" {
				cancelled, cancel := context.WithCancel(ctx)
				cancel()
				ctx = cancelled
			}
			err = client.PrepareJoiningPrerequisites(ctx, password, proof)
			if (err == nil) != (mode == "complete") {
				t.Fatalf("unexpected SSH result: %v", err)
			}
			if err != nil && (strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), privateOutput)) {
				t.Fatal("remote details exposed")
			}
			if JoiningPrerequisiteStopped(err) != (mode == "script failure") {
				t.Fatal("stopped prerequisite result did not match its cleanup and SSH acknowledgement")
			}
			expectedUnstarted := mode == "bad password" || mode == "unverified" || mode == "session unavailable" || mode == "cancel before start"
			if JoiningPrerequisiteNotStarted(err) != expectedUnstarted {
				t.Fatal("prerequisite command dispatch boundary classified incorrectly")
			}
			if mode == "script failure" && !strings.Contains(JoiningPrerequisiteFailure(fmt.Errorf("%s: %w", privateOutput, err)), "status 42") {
				t.Fatal("sanitized exit classification lost its numeric status")
			}
			if mode == "script failure" && !strings.Contains(err.Error(), "status 42") ||
				mode == "deadline" && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("missing failure classification: %v", err)
			}
			if expectedUnstarted && server.execCalls.Load() != 0 {
				t.Fatal("invalid authority reached SSH execution")
			}
			_, statErr := os.Stat(marker)
			if (statErr == nil) != (mode == "complete" || mode == "script failure") {
				t.Fatal("fixed script execution did not match authorized outcome")
			}
			remaining, err := filepath.Glob(root + "/borealis-*")
			if err != nil || len(remaining) != 0 {
				t.Fatal("remote scratch retained")
			}
		})
	}
}

func TestJoiningPrerequisiteRootRejectsSubstitutedOrTruncatedScript(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, "ran")
	source := filepath.Join(root, "source")
	content := "touch -- " + shellConstant(marker)
	if err := os.WriteFile(source, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(source, link); err != nil {
		t.Fatal(err)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(content)))
	for _, tc := range []struct {
		path, digest string
		size         int
	}{
		{source, strings.Repeat("b", 64), len(content)},
		{source, digest, len(content) + 1},
		{link, digest, len(content)},
	} {
		script := strings.ReplaceAll(joiningPrerequisiteRootScript, "/var/tmp/borealis-", root+"/borealis-")
		cmd := exec.Command("/bin/sh", "-c", script, "fixture", tc.path, tc.digest, "", strconv.Itoa(tc.size))
		if out, err := cmd.Output(); err == nil || len(out) != 0 {
			t.Fatal("unsafe root copy reached prerequisite execution")
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatal("unverified root copy executed")
		}
	}
}
