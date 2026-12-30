package clusterbootstrap

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
)

func TestFirstHostPositiveCustody(t *testing.T) {
	a := FirstHostAllocation{
		Seed: InstallationSeed{
			ClusterID: "30000000-4000-4000-a000-000000000001", OriginalNodeID: "30000000-4000-4000-a000-000000000002",
			MachineID: strings.Repeat("7", 32), SourceSHA: strings.Repeat("8", 40), OperationID: "30000000-4000-4000-a000-000000000003", Generation: 1,
		},
		Release: "dev-" + strings.Repeat("1", 64), PlanSHA256: strings.Repeat("2", 64), ManagerSHA256: strings.Repeat("3", 64), InstallerSHA256: strings.Repeat("4", 64),
		Node: "first", Address: "192.168.5.15", Ubuntu: "24.04", Filesystem: "00000123456789ff", AllocationID: "30000000-4000-4000-a000-000000000004",
		FQDN: "first.example.test", Storage: "new-local-k3s-and-longhorn", Predecessor: "none", ExternalCustody: "none", Attempt: 1,
	}
	if !a.Valid() {
		t.Fatal("complete allocation rejected")
	}
	for name, change := range map[string]func(*FirstHostAllocation){
		"missing allocation":   func(b *FirstHostAllocation) { b.AllocationID = "" },
		"ambiguous owner":      func(b *FirstHostAllocation) { b.AllocationID = b.Seed.ClusterID },
		"other filesystem":     func(b *FirstHostAllocation) { b.Filesystem = "00000123456789ff/../" },
		"absent filesystem":    func(b *FirstHostAllocation) { b.Filesystem = strings.Repeat("0", 16) },
		"mixed authority":      func(b *FirstHostAllocation) { b.Storage = "external" },
		"unknown predecessor":  func(b *FirstHostAllocation) { b.Predecessor = "" },
		"query denied":         func(b *FirstHostAllocation) { b.ExternalCustody = "unknown" },
		"reused storage":       func(b *FirstHostAllocation) { b.Predecessor = "adopt" },
		"later generation":     func(b *FirstHostAllocation) { b.Seed.Generation++ },
		"later attempt":        func(b *FirstHostAllocation) { b.Attempt++ },
		"wrong audience":       func(b *FirstHostAllocation) { b.Release = b.Release[4:] },
		"malformed address":    func(b *FirstHostAllocation) { b.Address = "127.0.0.1" },
		"ambiguous DNS":        func(b *FirstHostAllocation) { b.FQDN = b.Address },
		"wrong host":           func(b *FirstHostAllocation) { b.Node = "../root" },
		"unchecked plan":       func(b *FirstHostAllocation) { b.PlanSHA256 = "" },
		"unchecked helper":     func(b *FirstHostAllocation) { b.InstallerSHA256 = "" },
		"unchecked executable": func(b *FirstHostAllocation) { b.ManagerSHA256 = "" },
	} {
		b := a
		change(&b)
		if b.Valid() {
			t.Errorf("%s accepted", name)
		}
	}
	raw, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	raw = append(raw, '\n')
	digest := fmt.Sprintf("%x", sha256.Sum256(raw))
	if got, err := parseFirstAllocation(raw, digest); err != nil || got != a {
		t.Fatal("canonical allocation refused")
	}
	for _, bad := range [][]byte{raw[:len(raw)-1], append([]byte(" "), raw...), append([]byte("{\"Attempt\":1,"), raw[1:]...), append([]byte("{\"ignored\":\"yes\","), raw[1:]...)} {
		if _, err := parseFirstAllocation(bad, fmt.Sprintf("%x", sha256.Sum256(bad))); err == nil {
			t.Error("noncanonical inventory accepted")
		}
	}
	a.Filesystem = "00000123456789fe"
	raw, _ = json.Marshal(a)
	if _, err := parseFirstAllocation(append(raw, '\n'), digest); err == nil {
		t.Fatal("replaced allocation adopted")
	}
}

func TestFirstExchangeRejectsDelayedReply(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	done := make(chan error, 1)
	go func() {
		var q [17]byte
		_, err := io.ReadFull(b, q[:])
		if err == nil {
			_, err = b.Write(q[:])
		}
		var next [17]byte
		if err == nil {
			_, err = io.ReadFull(b, next[:])
		}
		if err == nil {
			_, err = b.Write(q[:])
		}
		done <- err
	}()
	if firstExchange(t.Context(), a, 'v') != nil || firstExchange(t.Context(), a, 'v') == nil || <-done != nil {
		t.Fatal("each observation requires a fresh live reply")
	}
}
