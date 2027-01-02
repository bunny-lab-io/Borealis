package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRouteConfigRejectsInvalidInputs(t *testing.T) {
	t.Setenv("BOREALIS_WIREGUARD_INTERFACE", "wg0;id")
	t.Setenv("BOREALIS_CLUSTER_EDGE_VIP", "192.168.50.10")
	t.Setenv("BOREALIS_WIREGUARD_ROUTE_CIDRS", "10.0.0.0/24")
	if _, err := configFromEnv(); err == nil {
		t.Fatal("expected interface injection rejection")
	}
	t.Setenv("BOREALIS_WIREGUARD_INTERFACE", "wg0")
	t.Setenv("BOREALIS_WIREGUARD_ROUTE_CIDRS", "not-a-network")
	if _, err := configFromEnv(); err == nil {
		t.Fatal("expected invalid CIDR rejection")
	}
	t.Setenv("BOREALIS_WIREGUARD_ROUTE_CIDRS", "10.0.0.0/24")
	t.Setenv("BOREALIS_CLUSTER_EDGE_VIP", "203.0.113.10")
	if _, err := configFromEnv(); err == nil {
		t.Fatal("expected public edge VIP rejection")
	}
}

func TestRouteConfigDeduplicatesCIDRs(t *testing.T) {
	t.Setenv("BOREALIS_WIREGUARD_INTERFACE", "wg0")
	t.Setenv("BOREALIS_CLUSTER_EDGE_VIP", "192.168.50.10")
	t.Setenv("BOREALIS_WIREGUARD_ROUTE_CIDRS", "10.0.0.0/24, 10.0.0.0/24,fd00::/64")
	config, err := configFromEnv()
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	if len(config.CIDRs) != 2 {
		t.Fatalf("expected two unique CIDRs, got %#v", config.CIDRs)
	}
	if config.EdgeVIP != "192.168.50.10" {
		t.Fatalf("unexpected edge VIP %q", config.EdgeVIP)
	}
}

func TestVerifyRoute(t *testing.T) {
	// Exercise the same ip invocations as readiness without changing host routes.
	bin := t.TempDir()
	const ip = `#!/bin/sh
case "$*" in
  "link show dev wg0") exit "$LINK_STATUS" ;;
  "-j $FAMILY route show exact $CIDR") printf '%s\n' "$ROUTES"; exit "$ROUTE_STATUS" ;;
  *) exit 9 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "ip"), []byte(ip), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	for _, tc := range []struct {
		name, cidr, routes string
		owner, healthy     bool
	}{
		{"owner", "10.0.0.0/24", `[{"dst":"10.0.0.0/24","dev":"wg0","protocol":"static","scope":"link","flags":[]}]`, true, true},
		{"standby", "10.0.0.0/24", `[{"dst":"10.0.0.0/24","gateway":"192.168.50.10","dev":"ens18","metric":100,"prefsrc":"192.168.50.20","flags":["onlink"]}]`, false, true},
		{"owner IPv4 host", "10.0.0.1/32", `[{"dst":"10.0.0.1","dev":"wg0"}]`, true, true},
		{"owner IPv6 host", "fd00::1/128", `[{"dst":"fd00::1","dev":"wg0","metric":1024,"pref":"medium","flags":[]}]`, true, true},
		{"owner IPv6 default", "::/0", `[{"dst":"default","dev":"wg0"}]`, true, true},
		{"gateway prefix collision", "10.0.0.0/24", `[{"dst":"10.0.0.0/24","gateway":"192.168.50.100","dev":"ens18"}]`, false, false},
		{"device prefix collision", "10.0.0.0/24", `[{"dst":"10.0.0.0/24","dev":"wg01"}]`, true, false},
		{"network differs", "10.0.0.0/24", `[{"dst":"10.0.0.0/25","dev":"wg0"}]`, true, false},
		{"bare address for subnet", "10.0.0.0/24", `[{"dst":"10.0.0.0","dev":"wg0"}]`, true, false},
		{"gateway on owner interface", "10.0.0.0/24", `[{"dst":"10.0.0.0/24","gateway":"192.168.50.10","dev":"wg0"}]`, true, false},
		{"standby via absent tunnel", "10.0.0.0/24", `[{"dst":"10.0.0.0/24","gateway":"192.168.50.10","dev":"wg0"}]`, false, false},
		{"two routes", "10.0.0.0/24", `[{"dst":"10.0.0.0/24","dev":"wg0"},{"dst":"10.0.0.0/24","dev":"ens18"}]`, true, false},
		{"nexthop group", "10.0.0.0/24", `[{"dst":"10.0.0.0/24","dev":"wg0","nhid":3}]`, true, false},
		{"multipath", "10.0.0.0/24", `[{"dst":"10.0.0.0/24","nexthops":[{"dev":"wg0"},{"dev":"ens18"}]}]`, true, false},
		{"blackhole", "10.0.0.0/24", `[{"dst":"10.0.0.0/24","type":"blackhole","dev":"wg0"}]`, true, false},
		{"down link", "10.0.0.0/24", `[{"dst":"10.0.0.0/24","dev":"wg0","flags":["linkdown"]}]`, true, false},
		{"no route", "10.0.0.0/24", `[]`, true, false},
		{"trailing output", "10.0.0.0/24", `[{"dst":"10.0.0.0/24","dev":"wg0"}][]`, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			family := "-4"
			if strings.Contains(tc.cidr, ":") {
				family = "-6"
			}
			linkStatus := "1"
			if tc.owner {
				linkStatus = "0"
			}
			t.Setenv("LINK_STATUS", linkStatus)
			t.Setenv("ROUTE_STATUS", "0")
			t.Setenv("FAMILY", family)
			t.Setenv("CIDR", tc.cidr)
			t.Setenv("ROUTES", tc.routes)
			config := routeConfig{Interface: "wg0", EdgeVIP: "192.168.50.10", CIDRs: []string{tc.cidr}, localVIP: func(string) (bool, error) { return tc.owner, nil }}
			if err := verify(config); (err == nil) != tc.healthy {
				t.Fatalf("expected healthy=%t, got %v", tc.healthy, err)
			}
			if tc.healthy {
				t.Setenv("ROUTE_STATUS", "2")
				if err := verify(config); err == nil {
					t.Fatal("accepted route output from failed lookup")
				}
			}
		})
	}
}

func TestReconcileVIPMovesBeforeInterface(t *testing.T) {
	bin := t.TempDir()
	cmdLog := filepath.Join(bin, "routes")
	const ip = `#!/bin/sh
case "$*" in
  "link show dev wg0") exit "$LINK_STATUS" ;;
  "route replace 10.0.0.0/24 "*) printf '%s\n' "$*" >> "$ROUTE_LOG" ;;
  "-j -4 route show exact 10.0.0.0/24") printf '%s\n' "$ROUTES" ;;
  *) exit 9 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "ip"), []byte(ip), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	t.Setenv("ROUTE_LOG", cmdLog)
	t.Setenv("LINK_STATUS", "0")
	owner := false
	c := routeConfig{Interface: "wg0", EdgeVIP: "192.168.50.10", CIDRs: []string{"10.0.0.0/24"}, localVIP: func(string) (bool, error) { return owner, nil }}
	t.Setenv("ROUTES", `[{"dst":"10.0.0.0/24","gateway":"192.168.50.10","dev":"ens18"}]`)
	if err := reconcile(c); err != nil {
		t.Fatal(err)
	}
	owner = true
	t.Setenv("LINK_STATUS", "1")
	if err := reconcile(c); err == nil {
		t.Fatal("VIP owner with no tunnel installed a route via itself")
	}
	t.Setenv("LINK_STATUS", "0")
	t.Setenv("ROUTES", `[{"dst":"10.0.0.0/24","dev":"wg0"}]`)
	if err := reconcile(c); err != nil {
		t.Fatal(err)
	}
	c.localVIP = func(string) (bool, error) { return false, os.ErrPermission }
	if err := reconcile(c); err == nil {
		t.Fatal("unknown VIP ownership accepted")
	}
	raw, err := os.ReadFile(cmdLog)
	if err != nil || string(raw) != "route replace 10.0.0.0/24 via 192.168.50.10 proto static\nroute replace 10.0.0.0/24 dev wg0 proto static\n" {
		t.Fatalf("incorrect route changes %q: %v", raw, err)
	}
}
