package clusterremote

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
	"golang.org/x/crypto/ssh"
)

// This read runs only for an opted-in pair. Reuse the same fixed path and unit
// inventory as the full host proposal. NeedDaemonReload can legitimately be
// yes here: refreshing unit definitions is one purpose of this action.
const joiningPrerequisiteInventory = "import hashlib, json, os, selectors, stat, subprocess, time\n" + preparationHostInventoryLibrary

const joiningPrerequisiteResidueCheck = `
def joining_prerequisite_clean():
    require(os.geteuid() == EXPECTED_UID)
    snapshot = Snapshot()
    try:
        extra = ("var/lib/borealis/cluster-bootstrap", "usr/local/sbin/borealis-node-manager",
                 "etc/systemd/system/k3s.service", "etc/systemd/system/k3s-agent.service",
                 "etc/systemd/system/k3s.service.d", "etc/systemd/system/borealis-node-manager.service")
        if not all(snapshot.absent_path(path) for path in (*ABSENT_PATHS, *extra)):
            return False
        for directory in ("run/systemd/transient", "sys/fs/cgroup/system.slice"):
            if snapshot.entries(directory, 32768, prefix="borealis-bootstrap-"):
                return False
        for unit in UNITS:
            raw = command(["/usr/bin/systemctl", "show", "--property=LoadState,ActiveState",
                           "--no-pager", "--", unit], 1024, 2)
            if sorted(text(raw, 1024).splitlines()) != ["ActiveState=inactive", "LoadState=not-found"]:
                return False
        return True
    finally:
        os.close(snapshot.root)
`

var joiningPrerequisiteResidueCommand = buildPrivilegedInspectionCommand("/usr/sbin:/usr/bin:/sbin:/bin",
	"exec /usr/bin/python3 -I -B -c "+shellConstant(joiningPrerequisiteInventory+joiningPrerequisiteResidueCheck+
		"\nprint('clean' if joining_prerequisite_clean() else 'occupied')\n")+" 2>/dev/null")

func (client *Client) InspectJoiningPrerequisiteResidue(ctx context.Context, sudoPassword []byte) (bool, error) {
	out, err := client.inspectPrivilegedOutput(ctx, sudoPassword, joiningPrerequisiteResidueCommand)
	if err != nil {
		return false, err
	}
	switch string(out) {
	case "clean\n":
		return true, nil
	case "occupied\n":
		return false, nil
	default:
		return false, ErrPrivilegeInspection
	}
}

type joiningPrerequisiteError string

func (e joiningPrerequisiteError) Error() string { return string(e) }

// This result is constructed only after the verified script exits, the root
// staging directory is removed, and SSH confirms the same numeric exit status.
// Packages may have changed before that exit. A later attempt needs a fresh
// inspection and approval.
type joiningPrerequisiteScriptExit int

func (e joiningPrerequisiteScriptExit) Error() string {
	return fmt.Sprintf("joining prerequisite script exited with status %d; inspect host", e)
}

func JoiningPrerequisiteStopped(err error) bool {
	var exit joiningPrerequisiteScriptExit
	return errors.As(err, &exit)
}

// Before Session.Start, SSH has not received the prerequisite command. Once
// Start is attempted even loss of its acknowledgement has unknown effects.
type joiningPrerequisiteNotStarted struct{ cause error }

func (e joiningPrerequisiteNotStarted) Error() string { return e.cause.Error() }
func (e joiningPrerequisiteNotStarted) Unwrap() error { return e.cause }

func JoiningPrerequisiteNotStarted(err error) bool {
	var unstarted joiningPrerequisiteNotStarted
	return errors.As(err, &unstarted)
}

// JoiningPrerequisiteFailure returns only diagnostics from fixed local checks.
// Unknown SSH, OS and caller errors may carry secrets and are never formatted.
func JoiningPrerequisiteFailure(err error) string {
	var classified joiningPrerequisiteError
	var exit joiningPrerequisiteScriptExit
	switch {
	case err == nil:
		return ""
	case errors.As(err, &classified):
		return classified.Error()
	case errors.As(err, &exit):
		return exit.Error()
	case errors.Is(err, context.DeadlineExceeded):
		return "joining prerequisite deadline exceeded; inspect host"
	case errors.Is(err, context.Canceled):
		return "joining prerequisite cancelled; inspect host"
	case errors.Is(err, ErrInvalidAuth):
		return "joining prerequisite sudo credential format invalid"
	case errors.Is(err, ErrTransport):
		return "joining prerequisite SSH session could not be established; inspect host"
	case errors.Is(err, ErrOutputLimit):
		return "joining prerequisite SSH output exceeded the allowed limit; inspect host"
	default:
		return "joining prerequisite execution unconfirmed; inspect host"
	}
}

// The existing bounded staging transport verifies the unprivileged copy and
// feeds sudo only a single password line. Rehash the private root copy before
// use. Never pass sudo's remaining stdin or the login environment to Engine.sh.
const joiningPrerequisiteRootScript = `set -eu
umask 077
root_stage=$(mktemp -d /var/tmp/borealis-prerequisite-root.XXXXXXXXXX)
trap 'rm -rf -- "$root_stage"' EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM
cp -P -- "$1" "$root_stage/Engine.sh"
test -f "$root_stage/Engine.sh" && test ! -L "$root_stage/Engine.sh" || exit 1
test "$(wc -c < "$root_stage/Engine.sh")" = "$4"
actual=$(sha256sum -- "$root_stage/Engine.sh")
test "${actual%% *}" = "$2"
printf 'verified\n'
status=0
/usr/bin/env -i PATH=/usr/sbin:/usr/bin:/sbin:/bin HOME=/root LC_ALL=C DEBIAN_FRONTEND=noninteractive /bin/bash "$root_stage/Engine.sh" --joining-host-prerequisites </dev/null >/dev/null 2>&1 || status=$?
printf 'script_exit=%s\n' "$status"
rm -rf -- "$root_stage"
trap - EXIT
printf 'cleaned\n'
exit "$status"`

func (client *Client) PrepareJoiningPrerequisites(ctx context.Context, sudoPassword []byte, script *clusterbootstrap.JoiningPrerequisiteScript) error {
	content, digest, valid := script.Contents()
	if !valid {
		return joiningPrerequisiteNotStarted{joiningPrerequisiteError("verified joining prerequisite asset required")}
	}
	if err := ValidateSudoPassword(sudoPassword); err != nil {
		return joiningPrerequisiteNotStarted{err}
	}
	if err := ctx.Err(); err != nil {
		return joiningPrerequisiteNotStarted{err}
	}
	ctx, cancel := context.WithTimeout(ctx, 6*time.Minute+30*time.Second)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { client.Close() })
	defer stop()
	session, err := client.ssh.NewSession()
	if err != nil {
		return joiningPrerequisiteNotStarted{ErrTransport}
	}
	defer session.Close()
	output := boundedOutput{close: func() { client.Close() }}
	diagnostics := boundedOutput{close: func() { client.Close() }}
	session.Stdout, session.Stderr = &output, &diagnostics
	stdin, err := session.StdinPipe()
	if err != nil {
		return joiningPrerequisiteNotStarted{ErrTransport}
	}
	defer stdin.Close()
	command := bootstrapCommandWithRoot(int64(len(content)), digest, "", joiningPrerequisiteRootScript)
	if err := session.Start(command); err != nil {
		return ErrTransport
	}
	if _, err = io.Copy(stdin, strings.NewReader(content)); err == nil {
		passwordLine := append(bytes.Clone(sudoPassword), '\n')
		// Root or NOPASSWD can complete without consuming any password. The
		// result still requires the full transcript, cleanup and SSH exit.
		_, _ = stdin.Write(passwordLine)
		clear(passwordLine)
	}
	_ = stdin.Close()
	waitErr := session.Wait()
	clear(diagnostics.buffer.Bytes())
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case output.overflow || diagnostics.overflow:
		return ErrOutputLimit
	case err != nil:
		return joiningPrerequisiteError("joining prerequisite script upload interrupted; inspect host")
	}
	transcript := output.buffer.String()
	if waitErr == nil && transcript == "verified\nscript_exit=0\ncleaned\n" {
		return nil
	}
	// Return only a bounded numeric status from the fixed wrapper. Neither
	// the script's output, the login shell's output nor sudo diagnostics
	// can enter an operation event.
	var exit *ssh.ExitError
	if errors.As(waitErr, &exit) {
		status := exit.ExitStatus()
		if status >= 1 && status <= 255 && transcript == "verified\nscript_exit="+strconv.Itoa(status)+"\ncleaned\n" {
			return joiningPrerequisiteScriptExit(status)
		}
		if status == 124 || status == 137 {
			return joiningPrerequisiteError("joining prerequisite watchdog ended execution; inspect host")
		}
		if strings.HasPrefix(transcript, "verified\nscript_exit=") {
			if strings.HasSuffix(transcript, "\ncleaned\n") {
				return joiningPrerequisiteError("joining prerequisite SSH exit differs from the verified script result; inspect host")
			}
			return joiningPrerequisiteError("joining prerequisite cleanup unconfirmed; inspect host")
		}
	}
	return joiningPrerequisiteError("joining prerequisite execution unconfirmed; inspect host")
}
