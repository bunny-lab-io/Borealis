package main

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"strings"
)

// The caller must retain these identities from original trusted membership
// evidence, never discover replacements during recovery. ClusterID identifies
// the logical SQL cluster; KubeSystemUID independently identifies Kubernetes.
// Neither this binding nor its partial result grants maintenance/return rights.
type clusterAutomaticRecoveryNodeBinding struct {
	ClusterID, KubeSystemUID, NodeID, NodeName, NodeUID, Controller string
}

func (b clusterAutomaticRecoveryNodeBinding) valid() bool {
	for _, id := range []string{b.ClusterID, b.KubeSystemUID, b.NodeID, b.NodeUID} {
		if !clusterUUIDRE.MatchString(id) || id == "00000000-0000-0000-0000-000000000000" {
			return false
		}
	}
	return clusterControllerNodeRegex.MatchString(b.NodeName) && b.Controller != "" &&
		strings.TrimSpace(b.Controller) == b.Controller && len(b.Controller) <= 1024
}

// Partial single-member observer. SQL authority reads bracket native GETs
// without retaining a pool connection. Initial outage detection below reads
// the whole admitted cohort.
func (c *clusterAutomaticRecoveryCoordinator) nodeHealthObserver(binding clusterAutomaticRecoveryNodeBinding) clusterAutomaticRecoveryObserve {
	return c.nativeHealthObserver(binding, func(ctx context.Context, kube *kubernetesAPIClient) (clusterAutomaticRecoveryHealth, error) {
		return readClusterAutomaticRecoveryNodeHealth(ctx, kube.getClusterAutomaticRecoveryJSON, binding)
	})
}

func (c *clusterAutomaticRecoveryCoordinator) nativeHealthObserver(binding clusterAutomaticRecoveryNodeBinding, read func(context.Context, *kubernetesAPIClient) (clusterAutomaticRecoveryHealth, error)) clusterAutomaticRecoveryObserve {
	return func(parent context.Context, node clusterControllerNode) (clusterAutomaticRecoveryHealth, error) {
		fail := func() (clusterAutomaticRecoveryHealth, error) {
			return clusterAutomaticRecoveryHealth{}, errClusterConflict
		}
		if c == nil || c.controller == nil || c.controller.store == nil || c.controller.store.db == nil ||
			read == nil || !binding.valid() || binding.Controller != c.controller.holder || node.ID != binding.NodeID || node.Name != binding.NodeName {
			return fail()
		}
		runner, ok := c.controller.runner.(*kubernetesClusterStepRunner)
		if !ok || runner == nil || runner.kube == nil || runner.kube.httpClient == nil || runner.controllerHolder != binding.Controller {
			return fail()
		}
		kube, cleanup := scopedRecoveryKubeReader(runner.kube)
		ctx, cancel := context.WithTimeout(parent, clusterControllerLeaseAcquireTimeout)
		defer cancel()
		before, started, err := readClusterAutomaticRecoverySnapshot(ctx, c.controller.store.db, binding.Controller)
		if err != nil || before.ClusterID != binding.ClusterID || !reflect.DeepEqual(clusterNodeByID(before.Nodes, binding.NodeID), node) {
			return fail()
		}
		admitted, err := readAutomaticRecoveryAdmittedNode(ctx, c.controller.store.db, before, node.ID, binding.Controller)
		if err != nil || admitted != binding {
			return fail()
		}
		health, err := read(ctx, kube)
		if err != nil || !cleanup.clean() || ctx.Err() != nil {
			return fail()
		}
		after, finished, err := readClusterAutomaticRecoverySnapshot(ctx, c.controller.store.db, binding.Controller)
		if err != nil || ctx.Err() != nil || !cleanup.clean() || finished < started || !reflect.DeepEqual(before, after) ||
			c.controller.holder != binding.Controller || runner.controllerHolder != binding.Controller {
			return fail()
		}
		return health, nil
	}
}

// Track the lifetime of this observation's responses without closing a shared
// transport. A failed or late Close invalidates the native evidence.
func scopedRecoveryKubeReader(source *kubernetesAPIClient) (*kubernetesAPIClient, *clusterSSHMembershipHTTP) {
	transport := source.httpClient.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	cleanup := &clusterSSHMembershipHTTP{transport: clusterSSHPreparationConfigurationHTTP{transport}}
	client, kube := *source.httpClient, *source
	client.Transport, kube.httpClient = cleanup, &client
	return &kube, cleanup
}

// The generic GET decoder accepts a first JSON value and follows redirects.
// Reuse the existing full-body, bounded, no-redirect HTTPS transport while
// limiting this capability to namespace identity and a validated Node name.
func (c *kubernetesAPIClient) getClusterAutomaticRecoveryJSON(ctx context.Context, path string, out any) error {
	const nodes = "/api/v1/nodes/"
	if path != "/api/v1/namespaces/kube-system" &&
		(!strings.HasPrefix(path, nodes) || !clusterControllerNodeRegex.MatchString(strings.TrimPrefix(path, nodes))) {
		return errClusterConflict
	}
	return c.clusterSSHPrivateJSON(ctx, http.MethodGet, path, nil, out)
}

// Two complete passes give the same observation contract for a single Node
// and for the admitted three-member cohort. Each pass sees every member before
// the next pass begins. Namespace identity brackets both.
func readRecoveryReadiness(ctx context.Context, getJSON func(context.Context, string, any) error, members []clusterAutomaticRecoveryNodeBinding) ([]string, error) {
	if len(members) == 0 || getJSON == nil || ctx.Err() != nil {
		return nil, errClusterConflict
	}
	read := func(path, kind, name, uid string) (map[string]any, error) {
		var object clusterNativeObservationObject
		if getJSON(ctx, path, &object) != nil || ctx.Err() != nil {
			return nil, errClusterConflict
		}
		identity, ok := clusterSSHStorageMetadata(object, "v1", kind, "")
		if !ok || identity.Name != name || identity.UID != uid {
			return nil, errClusterConflict
		}
		return object, nil
	}
	for _, b := range members {
		if !b.valid() || b.ClusterID != members[0].ClusterID || b.KubeSystemUID != members[0].KubeSystemUID {
			return nil, errClusterConflict
		}
	}
	namespace := func() error {
		_, err := read("/api/v1/namespaces/kube-system", "Namespace", "kube-system", members[0].KubeSystemUID)
		return err
	}
	if err := namespace(); err != nil {
		return nil, err
	}
	conditions := make([]string, len(members))
	for pass := 0; pass < 2; pass++ {
		for i, b := range members {
			object, err := read("/api/v1/nodes/"+b.NodeName, "Node", b.NodeName, b.NodeUID)
			status := clusterSSHStorageMap(object, "status")
			if err != nil || !validSourceConditions(status) {
				return nil, fmt.Errorf("cannot verify Node identity and readiness for %s: %w", b.NodeName, errClusterConflict)
			}
			ready := ""
			for _, raw := range anySlice(status["conditions"]) {
				condition, _ := raw.(map[string]any)
				if condition["type"] == "Ready" {
					ready = cleanText(condition["status"])
					break
				}
			}
			if ready == "" || (pass == 1 && ready != conditions[i]) {
				return nil, fmt.Errorf("missing or changing Ready condition for %s: %w", b.NodeName, errClusterConflict)
			}
			conditions[i] = ready
		}
	}
	if err := namespace(); err != nil {
		return nil, err
	}
	return conditions, nil
}

func readClusterAutomaticRecoveryNodeHealth(ctx context.Context, getJSON func(context.Context, string, any) error, binding clusterAutomaticRecoveryNodeBinding) (clusterAutomaticRecoveryHealth, error) {
	conditions, err := readRecoveryReadiness(ctx, getJSON, []clusterAutomaticRecoveryNodeBinding{binding})
	if err != nil {
		return clusterAutomaticRecoveryHealth{}, errClusterConflict
	}
	return clusterAutomaticRecoveryHealth{NodeName: binding.NodeName, NodeUID: binding.NodeUID, Node: conditions[0] == "True"}, nil
}

// The ordinary readiness poll only nominates a member. An outage record needs
// the original three identities and explicit, consistent native conditions.
func (c *clusterController) recordAutomaticIsolation(parent context.Context, runner *kubernetesClusterStepRunner, suspect string) error {
	ctx, cancel := context.WithTimeout(parent, clusterControllerLeaseAcquireTimeout)
	defer cancel()
	if runner == nil || runner.kube == nil || runner.kube.httpClient == nil || c.holder == "" || runner.controllerHolder != c.holder {
		return errClusterConflict
	}
	if pending, err := automaticRecoveryPending(ctx, c.store.db); err != nil || pending {
		return err
	}
	coordinator := newClusterAutomaticRecoveryCoordinator(c)
	_, err := coordinator.reserve(ctx, suspect, func(ctx context.Context, node clusterControllerNode, members []clusterAutomaticRecoveryNodeBinding) (clusterAutomaticRecoveryHealth, error) {
		return observeOriginalIsolation(ctx, runner, node, members)
	})
	return err
}

func observeOriginalIsolation(ctx context.Context, runner *kubernetesClusterStepRunner, node clusterControllerNode, members []clusterAutomaticRecoveryNodeBinding) (clusterAutomaticRecoveryHealth, error) {
	kube, responses := scopedRecoveryKubeReader(runner.kube)
	var target clusterAutomaticRecoveryHealth
	var peers [2]string
	n := 0
	ready, err := readRecoveryReadiness(ctx, kube.getClusterAutomaticRecoveryJSON, members)
	if err != nil {
		return target, err
	}
	for i, binding := range members {
		if binding.NodeID == node.ID {
			if ready[i] == "True" {
				return target, errClusterAutomaticRecoveryHealthy
			}
			target.NodeName, target.NodeUID = binding.NodeName, binding.NodeUID
		} else {
			if ready[i] != "True" || n >= len(peers) {
				return target, fmt.Errorf("second admitted Engine unavailable: %w", errClusterConflict)
			}
			peers[n] = binding.NodeID
			n++
		}
	}
	if n != 2 || target.NodeUID == "" || !responses.clean() {
		return target, errClusterConflict
	}
	target.ReadyPeerIDs = peers
	return target, nil
}
