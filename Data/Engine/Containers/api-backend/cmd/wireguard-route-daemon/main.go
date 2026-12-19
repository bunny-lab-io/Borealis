package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"time"

	"borealis/api-backend/internal/wireguardcontrol"
)

var interfacePattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,15}$`)

type routeConfig struct {
	Interface string
	EdgeVIP   string
	CIDRs     []string
	localVIP  func(string) (bool, error)
}

func main() {
	config, err := configFromEnv()
	if err != nil {
		fatal(err)
	}
	command := "serve"
	if len(os.Args) > 1 {
		command = strings.TrimSpace(os.Args[1])
	}
	switch command {
	case "serve":
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		if err := serve(ctx, config); err != nil {
			fatal(err)
		}
	case "startup":
		return
	case "health":
		if err := verify(config); err != nil {
			fatal(err)
		}
	case "live":
		if err := syscall.Kill(1, 0); err != nil {
			fatal(err)
		}
	case "withdraw":
		if err := withdraw(config); err != nil {
			fatal(err)
		}
	default:
		fatal(fmt.Errorf("unsupported command %q", command))
	}
}

func configFromEnv() (routeConfig, error) {
	config := routeConfig{
		localVIP:  wireguardcontrol.LocalEdgeVIP,
		Interface: strings.TrimSpace(os.Getenv("BOREALIS_WIREGUARD_INTERFACE")),
		EdgeVIP:   strings.TrimSpace(os.Getenv("BOREALIS_CLUSTER_EDGE_VIP")),
	}
	if !interfacePattern.MatchString(config.Interface) {
		return routeConfig{}, errors.New("BOREALIS_WIREGUARD_INTERFACE is invalid")
	}
	if address := net.ParseIP(config.EdgeVIP); address == nil || address.To4() == nil || !address.IsPrivate() {
		return routeConfig{}, errors.New("BOREALIS_CLUSTER_EDGE_VIP must be a private IPv4 address")
	}
	seen := map[string]bool{}
	for _, raw := range strings.Split(os.Getenv("BOREALIS_WIREGUARD_ROUTE_CIDRS"), ",") {
		cidr := strings.TrimSpace(raw)
		if cidr == "" {
			continue
		}
		if _, _, err := net.ParseCIDR(cidr); err != nil {
			return routeConfig{}, fmt.Errorf("invalid route CIDR %q", cidr)
		}
		if !seen[cidr] {
			config.CIDRs = append(config.CIDRs, cidr)
			seen[cidr] = true
		}
	}
	if len(config.CIDRs) == 0 || len(config.CIDRs) > 32 {
		return routeConfig{}, errors.New("BOREALIS_WIREGUARD_ROUTE_CIDRS must contain 1 through 32 CIDRs")
	}
	return config, nil
}

func serve(ctx context.Context, config routeConfig) error {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		if err := reconcile(config); err != nil {
			fmt.Fprintf(os.Stderr, "route reconciliation pending: %v\n", err)
		}
		select {
		case <-ctx.Done():
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			return withdrawContext(shutdownCtx, config)
		case <-ticker.C:
		}
	}
}

func reconcile(config routeConfig) error {
	direct, err := config.directRoute()
	if err != nil {
		return err
	}
	for _, cidr := range config.CIDRs {
		args := []string{"route", "replace", cidr}
		if direct {
			args = append(args, "dev", config.Interface)
		} else {
			args = append(args, "via", config.EdgeVIP)
		}
		args = append(args, "proto", "static")
		if output, err := exec.Command("ip", args...).CombinedOutput(); err != nil {
			return fmt.Errorf("replace route %s: %w: %s", cidr, err, strings.TrimSpace(string(output)))
		}
	}
	return verify(config)
}

func verify(config routeConfig) error {
	direct, err := config.directRoute()
	if err != nil {
		return err
	}
	for _, cidr := range config.CIDRs {
		prefix, err := netip.ParsePrefix(cidr)
		if err != nil {
			return err
		}
		family := "-4"
		if prefix.Addr().Is6() {
			family = "-6"
		}
		output, err := exec.Command("ip", "-j", family, "route", "show", "exact", cidr).Output()
		expected := "via " + config.EdgeVIP
		if direct {
			expected = "dev " + config.Interface
		}
		if err != nil || !matchesRoute(output, prefix.Masked(), config, direct) {
			return fmt.Errorf("route %s through %s is unavailable", cidr, expected)
		}
	}
	return nil
}

func matchesRoute(output []byte, prefix netip.Prefix, config routeConfig, direct bool) bool {
	// Accept the ordinary metadata of a single unicast route. Other forwarding
	// forms (such as nexthop groups, encapsulation or source-specific routes)
	// cannot establish the direct interface or single gateway we installed.
	var routes []struct {
		Dst, Dev, Gateway, Type        string
		Flags                          []string
		Protocol, Scope, Prefsrc, Pref string
		Metric                         int
		Metrics                        json.RawMessage
	}
	decoder := json.NewDecoder(bytes.NewReader(output))
	decoder.DisallowUnknownFields()
	if !json.Valid(output) || decoder.Decode(&routes) != nil || len(routes) != 1 {
		return false
	}
	route := routes[0]
	if route.Dst != prefix.String() &&
		!(prefix.IsSingleIP() && route.Dst == prefix.Addr().String()) &&
		!(prefix.Bits() == 0 && route.Dst == "default") {
		return false
	}
	if route.Dev == "" || (route.Type != "" && route.Type != "unicast") {
		return false
	}
	for _, flag := range route.Flags {
		if flag != "onlink" && flag != "offload" {
			return false
		}
	}
	if direct {
		return route.Dev == config.Interface && route.Gateway == ""
	}
	return route.Dev != config.Interface && route.Gateway == config.EdgeVIP
}

func (config routeConfig) directRoute() (bool, error) {
	owner, err := config.localVIP(config.EdgeVIP)
	if err != nil {
		return false, fmt.Errorf("locate cluster edge VIP: %w", err)
	}
	if owner {
		if err := exec.Command("ip", "link", "show", "dev", config.Interface).Run(); err != nil {
			return false, fmt.Errorf("local VIP is waiting for WireGuard interface %s: %w", config.Interface, err)
		}
	}
	return owner, nil
}

func withdraw(config routeConfig) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return withdrawContext(ctx, config)
}

func withdrawContext(ctx context.Context, config routeConfig) error {
	var result error
	for _, cidr := range config.CIDRs {
		output, err := exec.CommandContext(ctx, "ip", "route", "del", cidr, "proto", "static").CombinedOutput()
		if err != nil && !strings.Contains(strings.ToLower(string(output)), "no such process") {
			result = errors.Join(result, fmt.Errorf("withdraw route %s: %w", cidr, err))
		}
	}
	return result
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}
