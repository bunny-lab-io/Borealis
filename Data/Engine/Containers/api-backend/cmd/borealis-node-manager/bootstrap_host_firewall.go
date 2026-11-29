package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

const bootstrapHostFirewallChain = "BOREALIS-K3S-API"
const bootstrapHostFirewallLimit = 64 << 10

// This proves only the installed IPv4 filter contract. It neither executes the
// generated script nor treats files, enabled units or an exit code as rules.
// Complete host proof must additionally retain source/account/identity custody,
// prove packages/kernel/services and recheck the exact generated host files.
func proveBootstrapPrejoinFirewall(ctx context.Context, expected clusterbootstrap.PreparationExpected, check func(context.Context) error) error {
	if os.Geteuid() != 0 || os.Getegid() != 0 {
		return errBootstrapSource
	}
	return proveBootstrapFirewallTables(ctx, expected, check, readBootstrapHostFirewall)
}

// K3s owns the order of its filter rules. The full priority proof is required
// in mangle INPUT, which runs before filter. Filter still admits the same ports
// for a default-DROP host. Changes to unrelated rules grant no early exception.
func proveBootstrapFirewallTables(ctx context.Context, expected clusterbootstrap.PreparationExpected, check func(context.Context) error, read func(context.Context, string) ([]byte, error)) error {
	for _, table := range []string{"mangle", "filter"} {
		err := proveBootstrapPrejoinFirewallWith(ctx, expected, check, func(ctx context.Context, chain string) ([]byte, error) {
			query := chain
			if table == "mangle" {
				query = "mangle/" + chain
			}
			raw, err := read(ctx, query)
			if err != nil {
				return nil, err
			}
			if table == "mangle" {
				return bootstrapMangleProof(raw, false)
			}
			if chain == "INPUT" {
				// Preserve order of all Borealis jumps, excluding unrelated filter
				// rules only after the earlier independent guard has passed.
				lines := strings.SplitAfter(string(raw), "\n")
				var owned strings.Builder
				for i, line := range lines {
					if i == 0 || strings.Contains(line, bootstrapHostFirewallChain) {
						owned.WriteString(line)
					}
				}
				return []byte(owned.String()), nil
			}
			return raw, nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// Translate the exact mangle verdicts for the shared rule-order verifier.
// ACCEPT in this chain could skip unrelated administrator mangle rules.
func bootstrapMangleProof(raw []byte, whole bool) ([]byte, error) {
	lines := strings.SplitAfter(string(raw), "\n")
	if whole {
		if len(lines) < 6 || !validBootstrapPolicy(lines[0], "PREROUTING") || !validBootstrapPolicy(lines[4], "POSTROUTING") {
			return nil, errBootstrapSource
		}
		lines = append(lines[1:4:4], lines[5:]...)
	}
	for i, line := range lines {
		if !strings.HasPrefix(line, "-A "+bootstrapHostFirewallChain+" ") {
			continue
		}
		switch {
		case strings.HasSuffix(line, " -j RETURN\n"):
			lines[i] = strings.TrimSuffix(line, " -j RETURN\n") + " -j ACCEPT\n"
		case line == "-A "+bootstrapHostFirewallChain+" -m comment --comment borealis-k3s-input-v1 -j DROP\n" ||
			line == "-A "+bootstrapHostFirewallChain+" -m comment --comment \"borealis-k3s-input-v1\" -j DROP\n":
			lines[i] = "-A " + bootstrapHostFirewallChain + " -j DROP\n"
		default:
			return nil, errBootstrapSource
		}
	}
	return []byte(strings.Join(lines, "")), nil
}

func validBootstrapPolicy(line, name string) bool {
	return line == "-P "+name+" ACCEPT\n" || line == "-P "+name+" DROP\n"
}

func proveBootstrapPrejoinFirewallWith(ctx context.Context, expected clusterbootstrap.PreparationExpected, check func(context.Context) error,
	read func(context.Context, string) ([]byte, error)) error {
	if expected.Validate() != nil || check == nil || read == nil {
		return errBootstrapSource
	}
	boundary := func() error {
		if ctx.Err() != nil || check(ctx) != nil || ctx.Err() != nil {
			return errBootstrapSource
		}
		return nil
	}
	// Two full snapshots detect changes across separate kernel reads. Keep owned
	// bytes: an injected reader must not rewrite the first observation by alias.
	previous := make(map[string][]byte, 2)
	for pass := 0; pass < 2; pass++ {
		for _, chain := range []string{"INPUT", bootstrapHostFirewallChain} {
			if boundary() != nil {
				return errBootstrapSource
			}
			raw, err := read(ctx, chain)
			if err != nil || boundary() != nil || validateBootstrapHostFirewall(raw, chain, expected) != nil {
				return errBootstrapSource
			}
			if pass == 0 {
				previous[chain] = bytes.Clone(raw)
			} else if !bytes.Equal(previous[chain], raw) {
				return errBootstrapSource
			}
		}
	}
	return boundary()
}

func readBootstrapHostFirewall(parent context.Context, chain string) ([]byte, error) {
	table := "filter"
	if chain == "mangle" || strings.HasPrefix(chain, "mangle/") {
		table = "mangle"
		chain = strings.TrimPrefix(chain, "mangle/")
	}
	if chain != "INPUT" && chain != bootstrapHostFirewallChain && chain != table {
		return nil, errBootstrapSource
	}
	ctx, cancel := context.WithTimeout(parent, 3*time.Second)
	defer cancel()
	// Fixed command, fixed chains, no shell. Prevent automatic module loading:
	// observation cannot turn a missing filter table into a prepared host.
	args := []string{"--wait", "2", "--modprobe=/bin/false", "--table", table, "--list-rules"}
	if chain != table {
		args = append(args, chain)
	}
	command := exec.CommandContext(ctx, "/usr/sbin/iptables", args...)
	command.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C"}
	command.WaitDelay = 250 * time.Millisecond
	output := &bootstrapHostFirewallOutput{}
	command.Stdout, command.Stderr = output, io.Discard
	if command.Run() != nil || ctx.Err() != nil {
		return nil, errBootstrapSource
	}
	return output.buffer.Bytes(), nil
}

// The generated script replaces its named chain. Fresh preparation must prove
// no preexisting chain/reference before invoking it; command failure is unknown,
// never absence. Read the complete bounded filter table twice without autoload.
func proveBootstrapFreshFirewall(ctx context.Context, check func(context.Context) error, read func(context.Context, string) ([]byte, error)) error {
	if read == nil || proveBootstrapUnusedFirewallTable(ctx, check, read) != nil {
		return errBootstrapSource
	}
	return proveBootstrapUnusedFirewallTable(ctx, check, func(ctx context.Context, _ string) ([]byte, error) {
		raw, err := read(ctx, "mangle")
		if err != nil {
			return nil, err
		}
		return bootstrapMangleProof(raw, true)
	})
}

func proveBootstrapUnusedFirewallTable(ctx context.Context, check func(context.Context) error, read func(context.Context, string) ([]byte, error)) error {
	if check == nil || read == nil {
		return errBootstrapSource
	}
	var previous []byte
	for pass := 0; pass < 2; pass++ {
		if ctx.Err() != nil || check(ctx) != nil || ctx.Err() != nil {
			return errBootstrapSource
		}
		raw, err := read(ctx, "filter")
		if err != nil || len(raw) == 0 || len(raw) > bootstrapHostFirewallLimit || raw[len(raw)-1] != '\n' ||
			bytes.Contains(raw, []byte(bootstrapHostFirewallChain)) || ctx.Err() != nil || check(ctx) != nil || ctx.Err() != nil {
			return errBootstrapSource
		}
		for _, value := range raw {
			if value != '\n' && (value < ' ' || value > '~') {
				return errBootstrapSource
			}
		}
		lines := strings.Split(string(raw[:len(raw)-1]), "\n")
		if len(lines) < 3 {
			return errBootstrapSource
		}
		for i, chain := range []string{"INPUT", "FORWARD", "OUTPUT"} {
			if lines[i] != "-P "+chain+" ACCEPT" && lines[i] != "-P "+chain+" DROP" {
				return errBootstrapSource
			}
		}
		for _, line := range lines[3:] {
			if !strings.HasPrefix(line, "-N ") && !strings.HasPrefix(line, "-A ") {
				return errBootstrapSource
			}
		}
		if pass == 0 {
			previous = bytes.Clone(raw)
		} else if !bytes.Equal(previous, raw) {
			return errBootstrapSource
		}
	}
	return nil
}

type bootstrapHostFirewallOutput struct{ buffer bytes.Buffer }

func (out *bootstrapHostFirewallOutput) Write(raw []byte) (int, error) {
	if len(raw) > bootstrapHostFirewallLimit-out.buffer.Len() {
		return 0, errBootstrapSource
	}
	return out.buffer.Write(raw)
}

func validateBootstrapHostFirewall(raw []byte, chain string, expected clusterbootstrap.PreparationExpected) error {
	if expected.Validate() != nil || len(raw) == 0 || len(raw) > bootstrapHostFirewallLimit || raw[len(raw)-1] != '\n' {
		return errBootstrapSource
	}
	for _, value := range raw {
		if value != '\n' && (value < ' ' || value > '~') {
			return errBootstrapSource
		}
	}
	lines := strings.Split(string(raw[:len(raw)-1]), "\n")
	if chain == "INPUT" {
		if len(lines) < 8 || lines[0] != "-P INPUT ACCEPT" && lines[0] != "-P INPUT DROP" {
			return errBootstrapSource
		}
		// The installer inserts each jump at position one. Require that exact
		// prefix, not merely -C membership: an earlier ACCEPT would bypass it.
		for i, want := range bootstrapHostFirewallInputRules() {
			if lines[i+1] != want {
				return errBootstrapSource
			}
		}
		for _, line := range lines[8:] {
			if !strings.HasPrefix(line, "-A INPUT ") || strings.Contains(line, bootstrapHostFirewallChain) {
				return errBootstrapSource
			}
		}
		return nil
	}
	if chain != bootstrapHostFirewallChain {
		return errBootstrapSource
	}
	want := bootstrapHostFirewallChainRules(expected)
	if len(lines) != len(want) {
		return errBootstrapSource
	}
	for i := range want {
		if lines[i] != want[i] {
			return errBootstrapSource
		}
	}
	return nil
}

func bootstrapHostFirewallInputRules() []string {
	rules := make([]string, 0, 7)
	for i, port := range []string{"51821", "51820", "8472", "5001", "10250", "2379:2381", "6443"} {
		protocol := "tcp"
		if i < 3 {
			protocol = "udp"
		}
		rules = append(rules, "-A INPUT -p "+protocol+" -m "+protocol+" --dport "+port+" -j "+bootstrapHostFirewallChain)
	}
	return rules
}

func bootstrapHostFirewallChainRules(expected clusterbootstrap.PreparationExpected) []string {
	prefix := "-A " + bootstrapHostFirewallChain
	want := []string{
		"-N " + bootstrapHostFirewallChain,
		prefix + " -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT",
		prefix + " -i lo -j ACCEPT",
		prefix + " -s 127.0.0.0/8 -j ACCEPT",
	}
	for _, cidr := range []string{expected.PodCIDR, expected.ServiceCIDR} {
		for _, iface := range []string{"cni+", "flannel+"} {
			want = append(want, prefix+" -s "+cidr+" -i "+iface+" -j ACCEPT")
		}
	}
	for _, peer := range expected.PeerAddresses {
		want = append(want, prefix+" -s "+peer+"/32 -j ACCEPT")
	}
	want = append(want, prefix+" -j DROP")
	return want
}
