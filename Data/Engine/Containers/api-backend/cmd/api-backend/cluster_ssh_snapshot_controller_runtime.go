package main

import (
	"borealis/api-backend/internal/clusterbootstrap"
	"strings"
)

const clusterSSHSnapshotPodsPrefix = "/api/v1/namespaces/kube-system/pods?labelSelector=app.kubernetes.io%2Fname%3Dsnapshot-controller" + clusterSSHInfrastructurePodsSelector
const clusterSSHSnapshotReplicaSetPrefix = "/apis/apps/v1/namespaces/kube-system/replicasets/"

func clusterSSHSnapshotPodsPath(node string) string {
	return clusterSSHSnapshotPodsPrefix + node + "&limit=16"
}
func clusterSSHSnapshotPodsPathValid(path string) bool {
	node, ok := strings.CutPrefix(path, clusterSSHSnapshotPodsPrefix)
	if !ok {
		return false
	}
	node, ok = strings.CutSuffix(node, "&limit=16")
	return ok && clusterSSHStorageName(node)
}
func clusterSSHSnapshotReplicaSetPathValid(path string) bool {
	name, ok := strings.CutPrefix(path, clusterSSHSnapshotReplicaSetPrefix)
	return ok && strings.HasPrefix(name, "snapshot-controller-") && clusterSSHStorageName(name)
}
func observeClusterSSHSnapshotControllerRuntime(read func(string) (map[string]any, error), readList func(string, string, string, int) ([]map[string]any, error), source clusterSSHSourceCohort, image string) (string, clusterSSHSnapshotResources, error) {
	object, err := read(clusterSSHSnapshotControllerPath)
	id, ok := clusterSSHStorageMetadata(object, "apps/v1", "Deployment", "kube-system")
	if err != nil || !ok || id.Name != "snapshot-controller" || !clusterSSHSnapshotControllerImageValid(image) {
		return "", clusterSSHSnapshotResources{}, clusterbootstrap.ErrPreparationConfig
	}
	plan, ok := clusterSSHSnapshotResourcePlan(object)
	if !ok || readList == nil {
		return "", clusterSSHSnapshotResources{}, clusterbootstrap.ErrPreparationConfig
	}
	checkedList := func(path, kind, namespace string, limit int) ([]map[string]any, error) {
		pods, err := readList(path, kind, namespace, limit)
		if err != nil {
			return nil, err
		}
		for _, pod := range pods {
			if !clusterSSHBoundedPodResources(plan.Envelope, pod, "snapshot-controller", "") {
				return nil, clusterbootstrap.ErrPreparationConfig
			}
		}
		plan.Observed += uint64(len(pods))
		return pods, nil
	}
	resolved, err := observeClusterSSHLonghornDeploymentRuntime(read, checkedList, source, id, image, clusterSSHLonghornDeploymentWorkload{
		namespace: "kube-system", labelKey: "app.kubernetes.io/name", name: "snapshot-controller", serviceAccount: "snapshot-controller", repository: clusterSSHSnapshotControllerRepository,
		runtimeImageAlias: clusterSSHPinnedConfigDigest(clusterSSHSnapshotControllerRepository, image),
		podsPath:          clusterSSHSnapshotPodsPath, replicaSetPrefix: clusterSSHSnapshotReplicaSetPrefix, replicaSetPathValid: clusterSSHSnapshotReplicaSetPathValid,
		templateImage: clusterSSHSnapshotControllerTemplateImage,
		specValid: func(spec map[string]any, pod bool) bool {
			_, err := clusterSSHSnapshotControllerSpecImage(spec, pod)
			resources, ok := clusterSSHSnapshotResourceSpec(spec, pod)
			return err == nil && ok && resources == plan.Envelope
		},
	})
	if _, _, ok := plan.budget(); err != nil || !ok {
		return "", clusterSSHSnapshotResources{}, clusterbootstrap.ErrPreparationConfig
	}
	return resolved, plan, nil
}
