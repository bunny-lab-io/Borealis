package clusterbootstrap

import (
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"
)

// InitialWorkload selects a single verified local recipe. It carries no
// manifest, file name, credential or caller-controlled process arguments.
type InitialWorkload struct {
	Cluster, Operation, NodeID, Node, KubeSystemUID, DatabaseUID, ProjectionUID, ControllerUID string
	Attempt, Generation                                                                        int64
	Holder, Revision, ReleaseDigest, Role                                                      string
}

func SetupRoles() [3]string { return [...]string{"api-backend", "webui-frontend", "traefik-edge"} }
func PermanentRoles() [7]string {
	first := SetupRoles()
	return [...]string{first[0], first[1], first[2], "borealis-operator", "job-scheduler", "remote-desktop-guacd", "wireguard-tunnel"}
}

func (r InitialWorkload) Validate() error {
	roles := PermanentRoles()
	if !slices.Contains(roles[:], r.Role) || !sessionHostname.MatchString(r.Node) ||
		!shaPattern.MatchString(r.Revision) || r.Generation < 1 || r.Attempt < 1 ||
		strings.TrimSpace(r.Holder) == "" || !strings.HasPrefix(r.ReleaseDigest, "sha256:") ||
		!digestPattern.MatchString(strings.TrimPrefix(r.ReleaseDigest, "sha256:")) {
		return ErrSessionAuthority
	}
	ids := map[string]bool{}
	for _, id := range []string{r.Cluster, r.Operation, r.NodeID, r.KubeSystemUID, r.DatabaseUID, r.ProjectionUID, r.ControllerUID} {
		if !nonzeroPreparationUUID(id) || ids[id] {
			return ErrSessionAuthority
		}
		ids[id] = true
	}
	return nil
}

// Same fixed names as deployment_name in reconcile-node-workloads.py.
func (r InitialWorkload) Deployment() string {
	if r.Validate() != nil {
		return ""
	}
	name := r.Role + "-" + r.Node
	if len(name) <= 63 {
		return name
	}
	digest := sha256.Sum256([]byte(r.Node))
	return fmt.Sprintf("%s-%s-%x", r.Role, r.Node[:63-len(r.Role)-10], digest[:4])
}

func (r InitialWorkload) ValidImage(image string) bool {
	path, pin, ok := strings.Cut(strings.TrimPrefix(image, "docker.io/"), "@sha256:")
	return ok && path == "borealis-engine/"+r.Role && digestPattern.MatchString(pin) && pin != strings.Repeat("0", 64)
}
