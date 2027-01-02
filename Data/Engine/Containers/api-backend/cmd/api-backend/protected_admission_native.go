package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"borealis/api-backend/internal/clusterbootstrap"
)

// Retain the original dispatch identity even when a successor observes the
// outcome. No payload, command line, tokens or container output enter SQL.
// Neither this evidence nor its observer authorizes execution.
type nativeJobCharge struct {
	Cluster, Phase, Step, Job, Action, Node, NodeUID, Approval, Request, Submission string
	Owner                                                                           operationOwner
	StartBefore                                                                     int64
}
type nativeJobObservation struct {
	Charge                              nativeJobCharge
	JobUID, PodUID, RetryPodUID, Result string
}
type nativeJobHistory map[string]nativeJobObservation

func (c nativeJobCharge) valid() bool {
	return vipScopeUUID(c.Cluster) && c.Phase != "" && c.Step != "" && c.Job != "" && c.Action != "" &&
		vipScopeUUID(c.Node) && vipScopeUUID(c.NodeUID) && validClusterSSHPreparationDigest(c.Approval) &&
		validClusterSSHPreparationDigest(c.Request) && vipScopeUUID(c.Submission) && vipScopeUUID(c.Owner.ID) &&
		c.Owner.Holder != "" && c.Owner.Generation > 0 && c.Owner.Attempt > 0
}
func (c nativeJobCharge) permits(observer operationOwner) bool {
	return c.Owner == observer || (c.Owner.ID == observer.ID && c.Owner.Attempt == observer.Attempt &&
		observer.Holder != "" && observer.Generation > c.Owner.Generation)
}

// Both the signed approval and exact Job body are bound separately. The
// submission marker distinguishes an earlier same-name object on lost POST.
// Never regenerate a predecessor's deadline from the successor's lease.
func (c *nativeJobCharge) bind(manifest map[string]any, old nativeJobObservation) error {
	if old.Charge.Job != "" {
		if !old.Charge.permits(c.Owner) {
			return errExpansionHeld
		}
		c.Owner, c.Submission = old.Charge.Owner, old.Charge.Submission
	} else {
		c.Submission = newClusterUUID()
	}
	meta := clusterSSHStorageMap(manifest, "metadata")
	c.Job = cleanText(meta["name"])
	c.Step = clusterStringMap(meta["annotations"])["borealis.io/operation-step"]
	annotations := clusterStringMap(meta["annotations"])
	annotations["borealis.io/native-submission"] = c.Submission
	meta["annotations"] = annotations
	digest, err := clusterSSHPreparationDigest(manifest)
	c.Request = digest
	if err != nil || !c.valid() || (old.Charge.Job != "" && old.Charge != *c) {
		return errExpansionHeld
	}
	return nil
}

func (o nativeJobObservation) terminal() bool {
	return vipScopeUUID(o.PodUID) && o.PodUID != o.JobUID &&
		(o.RetryPodUID == "" || o.Charge.Action == "InspectCandidateHealth" && o.Charge.StartBefore == 0 && vipScopeUUID(o.RetryPodUID) && o.RetryPodUID != o.JobUID && o.RetryPodUID != o.PodUID) &&
		(textInSet(o.Result, "complete", "failed") || o.Result == "health_window" && o.Charge.Action == "InspectHealth" && o.Charge.StartBefore > 0)
}

const nativeJobEventTypes = "('private_job_submission','member_boot_requested','ssh_pair_native','native_job_identity','native_job_outcome')"

// Read both the observer envelope and the original dispatch. A successor may
// attest to an earlier dispatch, never issue on its predecessor's behalf.
func (jobs nativeJobHistory) appendEvent(kind, raw, cluster, id, job string, attempt int64) error {
	var e struct {
		Native              nativeJobObservation
		Job, Step, Holder   string
		Attempt, Generation int64
		Node                string `json:"node_id"`
		NodeUID             string `json:"node_uid"`
	}
	if len(raw) > 8192 || json.Unmarshal([]byte(raw), &e) != nil {
		return errExpansionHeld
	}
	o := e.Native
	c := o.Charge
	observer := operationOwner{ID: id, Attempt: e.Attempt, Holder: e.Holder, Generation: e.Generation}
	if !c.valid() || attempt > 0 && e.Attempt > attempt || c.Cluster != cluster || !c.permits(observer) || c.Job != e.Job || c.Phase != e.Step || c.Node != e.Node || c.NodeUID != e.NodeUID ||
		(job != "" && c.Job != job) || c.Job != clusterActionJobName(id, fmt.Sprintf("attempt:%d:%s", c.Owner.Attempt, c.Step)) {
		return errExpansionHeld
	}
	prev, exists := jobs[c.Job]
	switch kind {
	case "native_job_identity", "native_job_outcome":
		if !exists || c != prev.Charge || !vipScopeUUID(o.JobUID) || prev.Result != "" || (prev.JobUID != "" && o.JobUID != prev.JobUID) {
			return errExpansionHeld
		}
		if kind == "native_job_identity" {
			if prev.JobUID != "" || o.PodUID != "" || o.RetryPodUID != "" || o.Result != "" {
				return errExpansionHeld
			}
		} else if !o.terminal() {
			return errExpansionHeld
		}
	case "private_job_submission", "member_boot_requested", "ssh_pair_native":
		if exists || observer != c.Owner || o.JobUID != "" || o.PodUID != "" || o.RetryPodUID != "" || o.Result != "" ||
			(kind == "member_boot_requested") != (c.Phase == clusterActivateMemberBoot && c.Action == clusterbootstrap.AdmittedMemberBootVerb) ||
			(kind == "ssh_pair_native") != (c.Phase == "apply_membership" && c.StartBefore > 0) ||
			kind != "ssh_pair_native" && c.StartBefore != 0 {
			return errExpansionHeld
		}
	default:
		return errExpansionHeld
	}
	jobs[c.Job] = o
	return nil
}

func readNativeJobs(ctx context.Context, tx *sql.Tx, cluster, id, job string) (nativeJobHistory, error) {
	rows, err := tx.QueryContext(ctx, `SELECT event_type,details_json FROM engine.cluster_operation_events
 WHERE cluster_id=$1 AND operation_id=$2 AND ($3='' OR details_json::jsonb->>'job'=$3 OR details_json::jsonb#>>'{native,Charge,Job}'=$3)
 AND event_type IN `+nativeJobEventTypes+` ORDER BY id`, cluster, id, job)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	jobs := nativeJobHistory{}
	for rows.Next() {
		var kind, raw string
		if err = rows.Scan(&kind, &raw); err != nil || jobs.appendEvent(kind, raw, cluster, id, job, 0) != nil {
			return nil, errors.Join(errExpansionHeld, err)
		}
	}
	return jobs, rows.Err()
}

// A contained read-only probe timeout is terminal only as part of a bounded
// observation chain that eventually obtained a positive health receipt.
func (jobs nativeJobHistory) settled() bool {
	for _, o := range jobs {
		if o.Result == "complete" {
			continue
		}
		if o.Result != "health_window" {
			return false
		}
		c := o.Charge
		base, _, _ := strings.Cut(c.Step, ":observation:")
		found := false
		previous := base
		for i := 2; i <= pairRecoveryAttempts; i++ {
			step := fmt.Sprintf("%s:observation:%d", base, i)
			if previous == c.Step {
				next := jobs[clusterActionJobName(c.Owner.ID, fmt.Sprintf("attempt:%d:%s", c.Owner.Attempt, step))].Charge
				found = c.permits(next.Owner) && next.Step == step && next.Node == c.Node && next.NodeUID == c.NodeUID && next.Action == c.Action && next.Approval == c.Approval && next.StartBefore > 0
				break
			}
			previous = step
		}
		if !found {
			return false
		}
	}
	return true
}

// One scan on the controller path. Group by operation to avoid retaining all
// completed history in memory. The active operation is reconciled separately.
func settledNativePredecessors(ctx context.Context, tx *sql.Tx, cluster, active string) error {
	rows, err := tx.QueryContext(ctx, `SELECT e.operation_id,o.kind,o.attempt,o.state,e.event_type,e.details_json
 FROM engine.cluster_operation_events e LEFT JOIN engine.cluster_operations o ON o.id=e.operation_id
 WHERE e.cluster_id=$1 AND ($2='' OR e.operation_id IS DISTINCT FROM $2)
 AND e.event_type IN `+nativeJobEventTypes+` ORDER BY e.operation_id,e.id`, cluster, active)
	if err != nil {
		return err
	}
	defer rows.Close()
	jobs := nativeJobHistory{}
	var previous string
	for rows.Next() {
		var id, op, state, kind, raw string
		var attempt int64
		if err = rows.Scan(&id, &op, &attempt, &state, &kind, &raw); err != nil || attempt < 1 || state != "succeeded" || !textInSet(op, "ssh_onboarding", "engine_update") ||
			(kind == "private_job_submission" && op != "engine_update") || (textInSet(kind, "member_boot_requested", "ssh_pair_native") && op != "ssh_onboarding") {
			return errors.Join(errExpansionHeld, err)
		}
		if previous != id {
			if !jobs.settled() {
				return errExpansionHeld
			}
			clear(jobs)
			previous = id
		}
		if jobs.appendEvent(kind, raw, cluster, id, "", attempt) != nil {
			return errExpansionHeld
		}
	}
	if !jobs.settled() {
		return errExpansionHeld
	}
	return rows.Err()
}

func (o nativeJobObservation) event(ctx context.Context, tx *sql.Tx, kind string, observer operationOwner, now int64) error {
	c := o.Charge
	if !c.valid() || !c.permits(observer) {
		return errExpansionHeld
	}
	return insertClusterEvent(ctx, tx, c.Owner.ID, "", c.Cluster, kind, "running", "Protected native Job observation.", map[string]any{
		"native": o, "job": c.Job, "node_id": c.Node, "node_uid": c.NodeUID, "step": c.Phase, "attempt": observer.Attempt,
		"holder": observer.Holder, "generation": observer.Generation,
	}, now)
}

// Serialize observations against step/lease changes. A lost commit reply is
// reconciled on the next read. Never overwrite an earlier terminal result.
func (o nativeJobObservation) persist(ctx context.Context, db *sql.DB, owner operationOwner) error {
	c := o.Charge
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var now int64
	if err = tx.QueryRowContext(ctx, `SELECT floor(extract(epoch FROM clock_timestamp()))::bigint
 FROM engine.cluster_state s JOIN engine.cluster_operations o ON o.id=s.active_operation_id
 JOIN engine.cluster_application_leases l ON l.name=$1 AND l.holder=$2 AND l.expires_at>extract(epoch FROM clock_timestamp())
 WHERE s.id=1 AND s.cluster_id=$3 AND o.id=$4 AND o.attempt=$5 AND o.current_step=$6 AND o.state='running'
 FOR UPDATE OF o FOR SHARE OF l`, clusterControllerLeaseName, owner.Holder, c.Cluster, c.Owner.ID, c.Owner.Attempt, c.Phase).Scan(&now); err != nil {
		return errors.Join(errExpansionHeld, err)
	}
	// The same process can reacquire an expired lease. Bind a private
	// callback to its actual tenure while the lease and operation are locked.
	if u, private := ctx.Value(privateUpdateKey{}).(*privateUpdate); private {
		if u == nil || u.observing || owner != u.owner || c.Cluster != u.writer.origin.Installation || c.Phase != u.step {
			return errExpansionHeld
		}
		live, until, err := readTenure(ctx, tx, u.writer.origin)
		if err != nil || live != owner || !time.Now().Before(until) {
			return errors.Join(errExpansionHeld, err)
		}
	}
	jobs, err := readNativeJobs(ctx, tx, c.Cluster, c.Owner.ID, c.Job)
	if err != nil {
		return err
	}
	before := jobs[c.Job]
	if before.Charge != c || !c.permits(owner) || !vipScopeUUID(o.JobUID) || before.JobUID != "" && o.JobUID != before.JobUID {
		return errExpansionHeld
	}
	if before == o {
		return nil
	}
	if before.Result != "" {
		return errExpansionHeld
	}
	kind := "native_job_identity"
	if o.Result != "" {
		if !o.terminal() {
			return errExpansionHeld
		}
		kind = "native_job_outcome"
	} else if o.PodUID != "" || o.RetryPodUID != "" {
		return errExpansionHeld
	}
	if err = o.event(ctx, tx, kind, owner, now); err != nil {
		return err
	}
	return commitExpansion(tx)
}

func (o nativeJobObservation) result() error {
	switch o.Result {
	case "complete":
		return nil
	case "health_window":
		return errAdmissionHealthWindow
	case "failed":
		return errors.Join(errExpansionHeld, errors.New("verified native action failed"))
	default:
		return errExpansionHeld
	}
}

func (o *nativeJobObservation) identify(job, manifest map[string]any) error {
	meta := nestedMap(job, "metadata")
	uid := cleanText(meta["uid"])
	if !vipScopeUUID(uid) || o.JobUID != "" && uid != o.JobUID || meta["deletionTimestamp"] != nil ||
		clusterStringMap(meta["annotations"])["borealis.io/native-submission"] != o.Charge.Submission ||
		job["apiVersion"] != "batch/v1" || job["kind"] != "Job" || validateClusterActionJobIdentity(job, manifest) != nil {
		return errExpansionHeld
	}
	if o.Charge.StartBefore > 0 && !validClusterSSHSourceJob(job, manifest, uid) {
		return errExpansionHeld
	}
	o.JobUID = uid
	return nil
}

// Completed and failed statuses are evidence only with an unambiguous
// terminated action Pod, owned by the very same Job. A failed client proves
// failure of the Job, never absence of an underlying administrative effect.
func (o *nativeJobObservation) outcome(job, manifest, pod map[string]any) error {
	if err := o.identify(job, manifest); err != nil {
		return err
	}
	status := nestedMap(job, "status")
	if !validSourceConditions(status) || !sourceCount(status["active"], 0) || !sourceCount(status["terminating"], 0) {
		return errExpansionHeld
	}
	complete, err := validClusterSSHPreparedAdmissionPod(pod, manifest, o.JobUID)
	podUID := cleanText(nestedMap(pod, "metadata")["uid"])
	retries := 0
	if o.RetryPodUID != "" {
		retries++
	}
	switch {
	case complete && err == nil && sourceConditionTrue(status, "Complete") && !sourceConditionTrue(status, "Failed") && !sourceConditionTrue(status, "FailureTarget") && sourceCount(status["succeeded"], 1) && sourceCount(status["failed"], retries):
		o.Result = "complete"
	case err == errAdmissionPodTermination && sourceConditionTrue(status, "Failed") && !sourceConditionTrue(status, "Complete") && sourceCount(status["succeeded"], 0) && sourceCount(status["failed"], 1+retries):
		ps := nestedMap(pod, "status")
		container, _ := anySlice(ps["containerStatuses"])[0].(map[string]any)
		term := nestedMap(nestedMap(container, "state"), "terminated")
		exit, ok := clusterSSHStorageInteger(term["exitCode"])
		if ps["phase"] != "Failed" || !ok || exit <= 0 || exit > 255 {
			return errExpansionHeld
		}
		o.Result = "failed"
		if o.Charge.Action == "InspectHealth" && o.Charge.StartBefore > 0 && exit == clusterbootstrap.PreparedHealthWindowExit && term["reason"] == "Error" && sourceCount(term["signal"], 0) {
			o.Result = "health_window"
		}
	default:
		return errExpansionHeld
	}
	o.PodUID = podUID
	if !o.terminal() {
		return errExpansionHeld
	}
	return nil
}

func (o *nativeJobObservation) observe(ctx context.Context, k *kubernetesAPIClient, db *sql.DB, owner operationOwner, job, manifest map[string]any) error {
	if err := o.identify(job, manifest); err != nil {
		return err
	}
	var list clusterNativeObservationObject
	path := "/api/v1/namespaces/borealis/pods?labelSelector=" + url.QueryEscape("batch.kubernetes.io/controller-uid="+o.JobUID)
	if err := k.getJSON(ctx, path, &list); err != nil {
		return err
	}
	pods, ok := clusterSSHTypedListItems(list, "v1", "Pod", 2)
	if !ok {
		return errExpansionHeld
	}
	if err := o.podResults(job, manifest, pods); err != nil {
		return err
	}
	return o.persist(ctx, db, owner)
}
func (o *nativeJobObservation) podResults(job, manifest map[string]any, pods []map[string]any) error {
	// The existing health-only retry permits one known pre-start failure.
	if len(pods) == 2 && o.Charge.Action == "InspectCandidateHealth" && o.Charge.StartBefore == 0 && sourceCount(nestedMap(job, "spec")["backoffLimit"], 1) {
		for i, p := range pods {
			s := nestedMap(p, "status")
			if s["phase"] != "Failed" {
				continue
			}
			if _, err := validClusterSSHPreparedAdmissionPod(p, manifest, o.JobUID); err != errAdmissionPodTermination {
				return errExpansionHeld
			}
			container, _ := anySlice(s["containerStatuses"])[0].(map[string]any)
			if !sourceCount(nestedMap(nestedMap(container, "state"), "terminated")["exitCode"], 128) || nestedMap(p, "metadata")["uid"] == nestedMap(pods[1-i], "metadata")["uid"] {
				return errExpansionHeld
			}
			o.RetryPodUID = cleanText(nestedMap(p, "metadata")["uid"])
			pods = []map[string]any{pods[1-i]}
			break
		}
	}
	if len(pods) != 1 {
		return errExpansionHeld
	}
	return o.outcome(job, manifest, pods[0])
}

// Called inside the scope's existing reservation transaction. Only a caller
// which knows this commit succeeded may submit. A later caller can only
// observe a charged Job, even if Kubernetes no longer has it.
func (c nativeJobCharge) issue(ctx context.Context, tx *sql.Tx, kind string, now int64) error {
	if !textInSet(kind, "private_job_submission", "member_boot_requested", "ssh_pair_native") || !c.valid() {
		return errExpansionHeld
	}
	var id string
	if err := tx.QueryRowContext(ctx, `SELECT id FROM engine.cluster_operations WHERE id=$1 AND attempt=$2 AND current_step=$3 AND state='running' FOR UPDATE`, c.Owner.ID, c.Owner.Attempt, c.Phase).Scan(&id); err != nil {
		return errors.Join(errExpansionHeld, err)
	}
	jobs, err := readNativeJobs(ctx, tx, c.Cluster, c.Owner.ID, "")
	if err != nil {
		return err
	}
	if _, exists := jobs[c.Job]; exists {
		return errExpansionHeld
	}
	for _, prior := range jobs {
		// A new attempt cannot settle an earlier host action.
		if !prior.Charge.permits(c.Owner) || prior.Result == "" || prior.Result == "failed" {
			return errExpansionHeld
		}
	}
	if kind == "ssh_pair_native" {
		var held bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM engine.cluster_operation_events WHERE cluster_id=$1 AND operation_id=$2 AND event_type='ssh_pair_containment')`, c.Cluster, c.Owner.ID).Scan(&held); err != nil || held {
			return errors.Join(errExpansionHeld, err)
		}
	}
	return (nativeJobObservation{Charge: c}).event(ctx, tx, kind, c.Owner, now)
}

func (c nativeJobCharge) previous(ctx context.Context, db *sql.DB, manifest map[string]any) (nativeJobObservation, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nativeJobObservation{}, err
	}
	defer tx.Rollback()
	name := cleanText(nestedMap(manifest, "metadata")["name"])
	jobs, err := readNativeJobs(ctx, tx, c.Cluster, c.Owner.ID, name)
	if err != nil {
		return nativeJobObservation{}, err
	}
	old := jobs[name]
	if err = c.bind(manifest, old); err != nil {
		return nativeJobObservation{}, err
	}
	old.Charge = c
	return old, nil
}

// Make API-server default values explicit for the same strict Pod readback
// already used by SSH admission. No service account, image or policy change.
func nativeJobDefaults(manifest map[string]any) {
	pod := clusterSSHStorageMap(clusterSSHStorageMap(clusterSSHStorageMap(manifest, "spec"), "template"), "spec")
	pod["terminationGracePeriodSeconds"] = 30
	pod["securityContext"] = map[string]any{}
	c := anySlice(pod["containers"])[0].(map[string]any)
	c["terminationMessagePath"] = "/dev/termination-log"
	if c["terminationMessagePolicy"] == nil {
		c["terminationMessagePolicy"] = "File"
	}
	c["resources"] = map[string]any{}
}

func (u *privateUpdate) updateJob(ctx context.Context, op clusterControllerOperation, node clusterControllerNode, verb string, manifest map[string]any) (nativeJobObservation, error) {
	if node.Name != u.name || node.ID != u.node || u.startup == nil || u.startup.pendingDB == nil || !u.matches(op) {
		return nativeJobObservation{}, errExpansionHeld
	}
	digest, err := updateApprovalDigest(op)
	if err != nil {
		return nativeJobObservation{}, err
	}
	c := nativeJobCharge{Cluster: u.writer.origin.Installation, Phase: u.step, Owner: u.owner, Node: u.node, NodeUID: u.nodeUID, Action: verb, Approval: digest}
	nativeJobDefaults(manifest)
	return c.previous(ctx, u.startup.pendingDB, manifest)
}

func updateApprovalDigest(op clusterControllerOperation) (string, error) {
	payload := copyMap(op.Payload)
	delete(payload, snapshotReceiptKey) // independently read back for this operation
	return clusterSSHPreparationDigest([]any{op.TargetSHA, op.TargetRelease, payload})
}
