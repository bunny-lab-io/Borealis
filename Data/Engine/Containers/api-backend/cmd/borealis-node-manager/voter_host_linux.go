package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net/http"
	"os"
	"path"
	"strings"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

const (
	voterCatalogPath = "/var/lib/borealis-artifacts/candidates"
	voterCatalogEnv  = "BOREALIS_ENGINE_DEVELOPMENT_CANDIDATES"
)

type voterHostIdentity struct {
	Installation, Namespace, NodeUID, Node, MachineID, Deployment, Revision, Release, Image, Import, Binding, Completion string
	VoterID                                                                                                              uint64
}

func (h voterHostIdentity) matches(q clusterbootstrap.VoterRequest) bool {
	return q.Valid(time.Now()) && q.Installation == h.Installation && q.Namespace == h.Namespace && q.NodeUID == h.NodeUID &&
		q.Node == h.Node && q.Deployment == h.Deployment && q.Revision == h.Revision && q.Release == h.Release && q.Binding == h.Binding && q.Completion == h.Completion &&
		h.VoterID != 0 && (clusterbootstrap.InitialWorkload{Role: "api-backend"}).ValidImage(h.Image)
}

// The local kubelet may read a Pod assigned to this node. It is not an
// authority for Deployments. The controller independently checks that this
// same ReplicaSet belongs to the exact sealed Deployment and rechecks tenure.
func (h voterHostIdentity) controller(raw []byte, q clusterbootstrap.VoterRequest) bool {
	const role = "borealis-cluster-controller"
	var p struct {
		APIVersion, Kind string
		Metadata         struct {
			Name, Namespace, UID string
			DeletionTimestamp    json.RawMessage
			Labels, Annotations  map[string]string
			OwnerReferences      []struct {
				APIVersion, Kind, UID, Name string
				Controller                  bool
			}
		}
		Spec struct {
			NodeName, ServiceAccountName        string
			HostNetwork, HostPID, HostIPC       bool
			InitContainers, EphemeralContainers []json.RawMessage
			Volumes                             []struct {
				Name     string
				HostPath *struct{ Path, Type string }
			}
			Containers []struct {
				Name, Image   string
				Command, Args []string
				Env           []struct {
					Name, Value string
					ValueFrom   json.RawMessage
				}
				SecurityContext struct {
					RunAsUser, RunAsGroup                            int
					AllowPrivilegeEscalation                         *bool
					Privileged, RunAsNonRoot, ReadOnlyRootFilesystem bool
					Capabilities                                     struct{ Add, Drop []string }
				}
				VolumeMounts []struct {
					Name, MountPath, SubPath, SubPathExpr, MountPropagation string
					ReadOnly                                                bool
				}
			}
		}
		Status struct {
			Phase             string
			ContainerStatuses []struct {
				Name, Image, ImageID, ContainerID string
				State                             map[string]struct{ StartedAt string }
			}
		}
	}
	if _, err := clusterbootstrap.ParseK3sObservationObject(raw); err != nil || json.Unmarshal(raw, &p) != nil {
		return false
	}
	m, s := p.Metadata, p.Spec
	if p.APIVersion != "v1" || p.Kind != "Pod" || m.Namespace != "borealis" || m.Name != q.Holder || m.UID != q.ControllerPod || len(m.DeletionTimestamp) != 0 ||
		len(m.OwnerReferences) != 1 || m.Annotations["borealis.io/revision"] != h.Revision ||
		m.Labels["app.kubernetes.io/name"] != role || m.Labels["borealis.io/node-workload"] != "true" || m.Labels["borealis.io/traffic-state"] != "active" ||
		m.Labels["borealis.io/engine-node"] != h.Node || m.Labels["borealis.io/update-candidate"] != "false" ||
		s.NodeName != h.Node || s.ServiceAccountName != role || s.HostNetwork || s.HostPID || s.HostIPC ||
		len(s.InitContainers)+len(s.EphemeralContainers) != 0 || len(s.Containers) != 1 || p.Status.Phase != "Running" || len(p.Status.ContainerStatuses) != 1 {
		return false
	}
	// The generated Pod name may truncate a long ReplicaSet name. Match
	// the controlling owner UID, not an inferred name.
	r := m.OwnerReferences[0]
	if r.APIVersion != "apps/v1" || r.Kind != "ReplicaSet" || !r.Controller || r.UID != q.ReplicaSet || !strings.HasPrefix(r.Name, role+"-") {
		return false
	}
	c, status := s.Containers[0], p.Status.ContainerStatuses[0]
	sc := c.SecurityContext
	if sc.RunAsUser != actionRuntimeID || sc.RunAsGroup != actionRuntimeID || sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation ||
		sc.Privileged || !sc.ReadOnlyRootFilesystem || !sc.RunAsNonRoot || len(sc.Capabilities.Add) != 0 || len(sc.Capabilities.Drop) != 1 || sc.Capabilities.Drop[0] != "ALL" {
		return false
	}
	if c.Name != "controller" || strings.TrimPrefix(c.Image, "docker.io/") != strings.TrimPrefix(h.Image, "docker.io/") || len(c.Args) != 0 || len(c.Command) != 1 || c.Command[0] != "/usr/local/bin/borealis-cluster-controller" ||
		status.Name != c.Name || status.ContainerID != "containerd://"+q.Container || len(status.State) != 1 {
		return false
	}
	if _, err := time.Parse(time.RFC3339Nano, status.State["running"].StartedAt); err != nil {
		return false
	}
	image := strings.TrimPrefix(h.Image, "docker.io/")
	imported := strings.TrimPrefix(h.Import, "docker.io/")
	reported := strings.TrimPrefix(status.Image, "docker.io/")
	if strings.TrimPrefix(status.ImageID, "docker.io/") != image || reported == "" || reported != image && reported != imported {
		return false
	}
	// A joined voter uses the fixed catalog verified against the preparation
	// journal. The founding manager must still opt in to its own exact path.
	expected := map[string]string{"native-voter": clusterbootstrap.VoterDirectory}
	installation := false
	for _, e := range c.Env {
		if q.Joined != nil && e.Name == "BOREALIS_INSTALLATION_ID" {
			if installation || e.Value != h.Installation || len(e.ValueFrom) != 0 {
				return false
			}
			installation = true
		}
		if e.Name == voterCatalogEnv {
			if len(expected) != 1 || e.Value != voterCatalogPath || q.Joined == nil && os.Getenv(voterCatalogEnv) != voterCatalogPath || len(e.ValueFrom) != 0 {
				return false
			}
			expected["engine-development-catalog"] = voterCatalogPath
		}
	}
	if q.Joined != nil && (!installation || len(expected) != 2) {
		return false
	}
	volumes := map[string]bool{}
	for _, v := range s.Volumes {
		if v.Name == "native-voter" || v.Name == "engine-development-catalog" || v.HostPath != nil {
			if volumes[v.Name] || expected[v.Name] == "" || v.HostPath == nil || v.HostPath.Path != expected[v.Name] || v.HostPath.Type != "Directory" {
				return false
			}
			volumes[v.Name] = true
		}
	}
	if len(volumes) != len(expected) {
		return false
	}
	for _, m := range c.VolumeMounts {
		if m.Name == "native-voter" || m.Name == "engine-development-catalog" {
			if !volumes[m.Name] || m.MountPath != expected[m.Name] || !m.ReadOnly || m.MountPropagation != "" && m.MountPropagation != "None" || m.SubPath != "" || m.SubPathExpr != "" {
				return false
			}
			delete(volumes, m.Name)
			continue
		}
		for _, root := range expected {
			if path.Clean(m.MountPath) != m.MountPath || strings.HasPrefix(m.MountPath+"/", root+"/") || strings.HasPrefix(root+"/", m.MountPath+"/") || m.MountPath == "/" {
				return false
			}
		}
	}
	return len(volumes) == 0
}

func verifyInitialMachine(node, machineID string) (string, error) {
	name, err := os.Hostname()
	if err != nil || strings.ToLower(name) != node {
		return "", clusterbootstrap.ErrSessionAuthority
	}
	boot, err := readBootstrapSourceBoot()
	if err != nil {
		return "", clusterbootstrap.ErrSessionAuthority
	}
	boot = strings.TrimSuffix(boot, "\n")
	machine, err := readBootstrapPublicFile("/etc/machine-id", 128)
	if err != nil || machineID == "" || strings.TrimSpace(string(machine)) != machineID {
		return "", clusterbootstrap.ErrSessionAuthority
	}
	return boot, nil
}

func readNativeVoter(ctx context.Context, h voterHostIdentity, q clusterbootstrap.VoterRequest, check func(context.Context) error) (clusterbootstrap.VoterObservation, error) {
	var none clusterbootstrap.VoterObservation
	boot, err := verifyInitialMachine(h.Node, h.MachineID)
	if err != nil {
		return none, err
	}
	root, err := os.OpenRoot("/")
	if err != nil {
		return none, clusterbootstrap.ErrSessionAuthority
	}
	defer root.Close()
	return readNativeVoterAt(ctx, root, h, q, boot, check, func(config *tls.Config) *http.Client {
		client := newBootstrapJoinedNodeClient(config)
		// Reuse one authenticated connection inside the sample only. The following
		// sample observes fresh credential custody, even after certificate rotation.
		client.Transport.(*http.Transport).DisableKeepAlives = false
		return client
	})
}

func readNativeVoterAt(ctx context.Context, root *os.Root, h voterHostIdentity, q clusterbootstrap.VoterRequest, boot string, check func(context.Context) error, clientFor func(*tls.Config) *http.Client) (clusterbootstrap.VoterObservation, error) {
	var result clusterbootstrap.VoterObservation
	err := withBootstrapK3sObservationFiles(ctx, root, h.Node, true, check, func(files []bootstrapHostFile, refresh func(context.Context) error, localName string) error {
		config, err := bootstrapNodeTLS(files, h.Node)
		if err != nil {
			return err
		}
		defer clearBootstrapNodeTLS(config)
		client := clientFor(config)
		defer client.CloseIdleConnections()
		get := func(path string) ([]byte, error) {
			if check(ctx) != nil || ctx.Err() != nil {
				return nil, errBootstrapSource
			}
			return sourceNetworkHTTPGet(ctx, client, "https://127.0.0.1:6443", path)
		}
		pod, err := get("/api/v1/namespaces/borealis/pods/" + q.Holder)
		defer clear(pod)
		if err != nil || !h.controller(pod, q) {
			return errBootstrapSource
		}
		node, err := get("/api/v1/nodes/" + h.Node)
		defer clear(node)
		if err != nil {
			return errBootstrapSource
		}
		raw, err := get("/db/info")
		defer clear(raw)
		if err != nil {
			return errBootstrapSource
		}
		result, err = q.VerifyVoters(node, raw, h.MachineID, boot, localName, h.VoterID)
		return err
	})
	if err != nil || ctx.Err() != nil {
		return clusterbootstrap.VoterObservation{}, clusterbootstrap.ErrSessionAuthority
	}
	return result, nil
}
