package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

var errGraceExpired = errors.New("K3s workloads did not exit cleanly; keep Engine fenced")

const localExitReceipt = "borealis.io/local-retirement"
const shutdownReceipt = "borealis.io/removed-engine-shutdown"

// Only a local foreground administrator can request this escalation. It is
// intentionally absent from the manager socket and all remote action verbs.
func shutdownRemovedEngine() error {
	if os.Geteuid() != 0 || len(os.Args) != 2 {
		return errors.New("run locally as root without arguments")
	}
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return errors.New("interactive administrator terminal required")
	}
	defer tty.Close()
	node, err := os.Hostname()
	if err != nil {
		return err
	}
	m, err := loadRemovalMarker(memberFencePath, node)
	if err != nil || !m.Witness.valid() {
		return errors.New("verified permanent removal fence required")
	}
	code, err := os.ReadFile("/proc/sys/kernel/random/uuid")
	receipt := strings.TrimSpace(string(code))
	if err != nil || !clusterUUIDPattern.MatchString(receipt) {
		return errors.New("cannot create shutdown reference")
	}
	return authorizeRemovedShutdown(tty, tty, m, func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		if err := localRetirementFence(ctx, m); err != nil {
			return err
		}
		if err := m.Witness.checkSurvivor(ctx, m, "grace-expired"); err != nil {
			return err
		}
		if err := localRetirementFence(ctx, m); err != nil {
			return err
		}
		mounts, err := os.ReadFile("/proc/1/mountinfo")
		if err != nil || !removedStorageDetached(string(mounts)) {
			return errors.New("cannot verify local storage detachment. Keep Engine fenced")
		}
		if _, err := fmt.Fprintf(tty, "Record shutdown reference %s for Cluster Events.\n", receipt); err != nil {
			return err
		}
		// Receipt records authorization, never successful power-off.
		return m.Witness.report(ctx, m, "shutdown-requested/"+receipt)
	}, func() error { return exec.Command("/usr/bin/systemctl", "poweroff", "--no-block").Run() })
}

func authorizeRemovedShutdown(in io.Reader, out io.Writer, m removalMarker, verify func() error, shutdown func() error) error {
	phrase := "SHUT DOWN " + m.NodeName
	if _, err := fmt.Fprintf(out, "Permanent removal %s. The entire Engine %s will shut down, including all host services. Keep it off. Type %s to authorize: ", m.OperationID, m.NodeName, phrase); err != nil {
		return err
	}
	answer, err := bufio.NewReader(io.LimitReader(in, 128)).ReadString('\n')
	if err != nil || strings.TrimSuffix(answer, "\n") != phrase {
		return errors.New("shutdown not authorized")
	}
	if err := verify(); err != nil {
		return err
	}
	fmt.Fprintln(out, "Requesting graceful shutdown. Independently verify power off in the host management console before continuing the original removal.")
	return shutdown()
}

// Require a readable host mount table in addition to the survivor's CSI and
// Longhorn observations. Kubelet projected secrets can remain after exit.
func removedStorageDetached(mounts string) bool {
	root := false
	for _, line := range strings.Split(strings.TrimSpace(mounts), "\n") {
		before, after, ok := strings.Cut(line, " - ")
		f, fs := strings.Fields(before), strings.Fields(after)
		if !ok || len(f) < 6 || len(fs) < 3 || strings.HasPrefix(fs[1], "/dev/longhorn/") || strings.Contains(f[4], "/kubernetes.io~csi/") || strings.Contains(f[4], "/kubernetes.io/csi/") {
			return false
		}
		root = root || f[4] == "/"
	}
	return root
}
