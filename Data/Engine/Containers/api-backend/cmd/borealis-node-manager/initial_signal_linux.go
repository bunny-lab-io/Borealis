package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"context"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

// The read-only invocation must never fall through to policy installation.
// Authenticate the opened entry point before passing that exact fd to Python.
const initialSignalScript = "/opt/Borealis/Data/Engine/K3s/apparmor/ensure_profiles.py"
const initialSignalSHA = "251f544b0813bbb58f6e4da8f59820230eff418c7464c675b53e7e4e76f20d03"

func verifyInitialSignalProfile(parent context.Context, p clusterbootstrap.InitialReceipt) error {
	return initialSignalEvidence(parent, p, nil)
}
func initialSignalEvidence(parent context.Context, p clusterbootstrap.InitialReceipt, profile *string) error {
	if !clusterbootstrap.PrivateInitialization || os.Geteuid() != 0 || !p.Valid(p.Identity.Intent) || !p.Reached(clusterbootstrap.InitialServer) || p.Reached(clusterbootstrap.BootstrapSeal) {
		return errBootstrapSource
	}
	return observeInitialSignal(parent, p, profile)
}

// Reuse the same read-only kernel proof after sealing. Neither caller
// can enter the profile installer through this reader.
func observeInitialSignal(parent context.Context, p clusterbootstrap.InitialReceipt, profile *string) error {
	ctx, cancel := context.WithTimeout(parent, 60*time.Second)
	defer cancel()
	boot, err := readBootstrapSourceBoot()
	if err != nil {
		return errBootstrapSource
	}
	check := func(ctx context.Context) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return verifyBootstrapMachineAndBoot("/etc/machine-id", p.Binding.Seed.MachineID, strings.TrimSpace(boot))
	}
	return withPinnedK3sProcess(ctx, "/proc", readFirstK3s, checkSourceKubeletExecutable, check, func(refresh func(context.Context) error, _ *os.File, _ uint64) error {
		// verify_initial_signal_profile uses the installed launcher for two
		// local version probes. It is distinct from the running server above.
		pin := clusterbootstrap.K3sPins().Binary
		launcher, err := openBootstrapPublicFile("/usr/local/bin/k3s", pin.Size)
		if err != nil {
			return errBootstrapSource
		}
		defer launcher.Close()
		original, err := launcher.Stat()
		if err != nil || original.Size() != pin.Size {
			return errBootstrapSource
		}
		digest, err := hashBootstrapExecutable(ctx, launcher)
		if err != nil || digest != pin.SHA256 {
			return errBootstrapSource
		}
		script, err := openBootstrapPublicFile(initialSignalScript, 32<<10)
		if err != nil {
			return errBootstrapSource
		}
		defer script.Close()
		if refresh(ctx) != nil || checkSignalScript(ctx, script, profile) != nil {
			return errBootstrapSource
		}
		live, err := os.Lstat("/usr/local/bin/k3s")
		if err != nil || !sourceKubeletExecutableUnchanged(original, live) {
			return errBootstrapSource
		}
		return refresh(ctx)
	})
}

func initialSignalCheck(ctx context.Context, script *os.File) error {
	return checkSignalScript(ctx, script, nil)
}
func checkSignalScript(ctx context.Context, script *os.File, profile *string) error {
	digest, err := hashBootstrapExecutable(ctx, script)
	if err != nil || digest != initialSignalSHA {
		return errBootstrapSource
	}
	call, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(call, "/usr/bin/python3", "-I", "-B", "-S", "/proc/self/fd/3", "--verify-initial-signal")
	cmd.ExtraFiles = []*os.File{script}
	cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C"}
	cmd.WaitDelay = time.Second
	output := &sourceLinkOutput{cancel: cancel}
	cmd.Stdout, cmd.Stderr = output, io.Discard
	if cmd.Run() != nil || output.large || call.Err() != nil {
		return errBootstrapSource
	}
	s, ok := strings.CutSuffix(output.buffer.String(), "\n")
	if !ok || (!clusterbootstrap.InitialSignalVerified("24.04", s) && !clusterbootstrap.InitialSignalVerified("26.04", s)) {
		return errBootstrapSource
	}
	if profile != nil {
		*profile = s
	}
	return ctx.Err()
}

func readFirstK3s(ctx context.Context) (sourceKubeletService, error) {
	raw, err := readLocalK3sService(ctx)
	if err != nil {
		return sourceKubeletService{}, err
	}
	return parseSourceKubeletService(raw)
}
