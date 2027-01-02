package clusterbootstrap

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
)

const HostPackageInventoryLimit = 2 << 20

type HostPackageState struct {
	Name, Architecture, State, Version string
}

// This projection selects only absent packages from the compiled release plan.
// It proves no dependency resolution, installation, readiness or authority.
// Native APT simulation still proves compatible installed packages stay intact.
type HostPackageSelection struct {
	PlanSHA256      string   `json:"plan_sha256"`
	InventorySHA256 string   `json:"inventory_sha256"`
	Missing         []string `json:"missing"`
	// Empty in inventory-only projections and historical approvals.
	ProfileSHA256 string `json:"profile_sha256,omitempty"`
}

func (s HostPackageSelection) Clone() HostPackageSelection {
	s.Missing = slices.Clone(s.Missing)
	return s
}

func (s HostPackageSelection) Pins() ([]HostPackagePin, error) {
	plan, digest, err := s.Plan()
	if s.ProfileSHA256 != "" && (!digestPattern.MatchString(s.ProfileSHA256) || s.ProfileSHA256 == strings.Repeat("0", 64)) {
		return nil, ErrPreparationConfig
	}
	if err != nil || s.PlanSHA256 != digest || !digestPattern.MatchString(s.InventorySHA256) || s.InventorySHA256 == strings.Repeat("0", 64) || s.Missing == nil || len(s.Missing) > len(plan.Packages) {
		return nil, ErrPreparationConfig
	}
	pins := make([]HostPackagePin, 0, len(s.Missing))
	for i, name := range s.Missing {
		if i > 0 && s.Missing[i-1] >= name {
			return nil, ErrPreparationConfig
		}
		index := slices.IndexFunc(plan.Packages, func(p HostPackagePin) bool { return p.Name == name })
		if index < 0 {
			return nil, ErrPreparationConfig
		}
		pins = append(pins, plan.Packages[index])
	}
	return pins, nil
}

func (s HostPackageSelection) Validate() error {
	_, err := s.Pins()
	return err
}

// Same bounded dpkg-query contract used by the native transaction. Neither
// package descriptions nor private configuration cross this parser boundary.
func ParseHostPackageState(raw []byte) (map[string]HostPackageState, error) {
	if len(raw) == 0 || len(raw) > HostPackageInventoryLimit || raw[len(raw)-1] != '\n' {
		return nil, ErrPreparationConfig
	}
	states := map[string]HostPackageState{}
	required := map[string]bool{"apt": false, "dpkg": false, "base-files": false}
	for _, line := range strings.Split(string(raw[:len(raw)-1]), "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 4 || !hostPackageName.MatchString(f[0]) || !hostPackageName.MatchString(f[1]) ||
			!hostPackageVersion.MatchString(f[3]) || f[2] != "install ok installed" && f[2] != "deinstall ok config-files" {
			return nil, ErrPreparationConfig
		}
		key := f[0] + ":" + f[1]
		if _, exists := states[key]; exists {
			return nil, ErrPreparationConfig
		}
		states[key] = HostPackageState{f[0], f[1], f[2], f[3]}
		if _, exists := required[f[0]]; exists {
			if required[f[0]] || f[2] != "install ok installed" || f[1] != "amd64" && f[1] != "all" {
				return nil, ErrPreparationConfig
			}
			required[f[0]] = true
		}
	}
	for _, present := range required {
		if !present {
			return nil, ErrPreparationConfig
		}
	}
	return states, nil
}

func SelectHostPackages(raw []byte) (HostPackageSelection, error) {
	return SelectHostPackagesForSuite(raw, "noble")
}

func SelectHostPackagesForSuite(raw []byte, suite string) (HostPackageSelection, error) {
	states, err := ParseHostPackageState(raw)
	plan, digest, pinErr := HostPackagePlanForSuite(suite)
	if err != nil || pinErr != nil {
		return HostPackageSelection{}, ErrPreparationConfig
	}
	missing, err := missingHostPackages(plan, states)
	if err != nil {
		return HostPackageSelection{}, err
	}
	hash := sha256.Sum256(raw)
	return HostPackageSelection{PlanSHA256: digest, InventorySHA256: hex.EncodeToString(hash[:]), Missing: missing}, nil
}

// ParseFreshHostPackageState excludes existing container runtimes, including
// residual configuration. The ordinary parser also serves post-install proofs.
func ParseFreshHostPackageState(raw []byte) (map[string]HostPackageState, error) {
	states, err := ParseHostPackageState(raw)
	if err != nil {
		return nil, err
	}
	for _, p := range states {
		if strings.HasPrefix(p.Name, "docker") || strings.HasPrefix(p.Name, "containerd") || p.Name == "runc" || p.Name == "podman-docker" {
			return nil, ErrPreparationConfig
		}
	}
	return states, nil
}

// ValidateFreshInventory keeps the original inventory digest bound to the
// approval. A completed OS update may change versions without changing which
// pinned archives are needed. APT still has to prove the current transaction.
func (s HostPackageSelection) ValidateFreshInventory(raw []byte) error {
	if err := s.Validate(); err != nil {
		return err
	}
	plan, _, err := s.Plan()
	if err != nil {
		return err
	}
	states, err := ParseFreshHostPackageState(raw)
	if err != nil {
		return err
	}
	missing, err := missingHostPackages(plan, states)
	if err != nil || !slices.Equal(s.Missing, missing) {
		return ErrPreparationConfig
	}
	return nil
}

func missingHostPackages(plan HostPackagePlan, states map[string]HostPackageState) ([]string, error) {
	missing := []string{}
	for _, pin := range plan.Packages {
		present := false
		for _, state := range states {
			if state.Name != pin.Name {
				continue
			}
			if present || state.Architecture != pin.Architecture || state.State != "install ok installed" {
				return nil, ErrPreparationConfig
			}
			present = true
		}
		if !present {
			missing = append(missing, pin.Name)
		}
	}
	slices.Sort(missing)
	return missing, nil
}
