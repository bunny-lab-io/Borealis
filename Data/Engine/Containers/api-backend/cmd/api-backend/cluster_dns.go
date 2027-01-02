package main

import (
	"context"
	"errors"
	"net/http"
)

const clusterDNSDeployment = "/apis/apps/v1/namespaces/kube-system/deployments/coredns"

// K3s supplies the Pod template, DNS Service and hostname spread constraint.
// Its packaged manifest leaves replicas unset. Raising this one field leaves
// the original DNS configuration and any higher operator-selected count intact.
func (r *kubernetesClusterStepRunner) ensureClusterDNSReplicas(ctx context.Context) error {
	var deployment clusterNativeObservationObject
	if err := r.kube.clusterSSHPrivateJSON(ctx, http.MethodGet, clusterDNSDeployment, nil, &deployment); err != nil {
		return err
	}
	identity, ok := clusterSSHStorageMetadata(deployment, "apps/v1", "Deployment", "kube-system")
	spec := clusterSSHStorageMap(deployment, "spec")
	replicas, valid := clusterSSHStorageInteger(spec["replicas"])
	template := clusterSSHStorageMap(spec, "template")
	labels := clusterSSHStorageMap(clusterSSHStorageMap(template, "metadata"), "labels")
	selector := clusterSSHStorageMap(clusterSSHStorageMap(spec, "selector"), "matchLabels")
	if !ok || identity.Name != "coredns" || labels["k8s-app"] != "kube-dns" || selector["k8s-app"] != "kube-dns" || !valid || replicas < 1 || spec["paused"] == true {
		return errors.New("managed K3s CoreDNS Deployment is unavailable or paused")
	}
	if replicas >= 2 {
		return nil
	}
	patch := map[string]any{"metadata": map[string]string{"uid": identity.UID, "resourceVersion": identity.Revision}, "spec": map[string]int{"replicas": 2}}
	return r.kube.doJSON(ctx, http.MethodPatch, clusterDNSDeployment, patch, "application/merge-patch+json", nil, clusterControllerLeaseAcquireTimeout)
}
