import React, { useEffect, useRef, useState } from "react";
import { Alert, Button, Dialog, DialogActions, DialogContent, DialogTitle, Stack, Typography } from "@mui/material";
import ClusterSSHInspection, { validateSSHInspectionTarget } from "./Cluster_SSH_Inspection.jsx";
import ClusterSSHPreparation from "./Cluster_SSH_Preparation.jsx";
import { createSSHInspectionSubmission } from "./clusterSSHOnboarding.js";
import { pairCheckCodes, preparationProgressBinding } from "./clusterSSHPreparation.js";
import { DIALOG_ACTIONS_SX, DIALOG_BUTTON_SX, DIALOG_CONTENT_SX, DIALOG_DANGER_BUTTON_SX, DIALOG_PAPER_SX, DIALOG_TITLE_SX } from "../DialogStyles.jsx";

const uuid = /^[0-9a-f]{8}-[0-9a-f]{4}-[1-5][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/;
const phases = new Set(["preflight", "inspect_ssh_targets", "qualify_ssh_targets"]);
const terminalStates = new Set(["failed", "cancelled", "succeeded"]);
const statusUnavailable = "Inspection status is unavailable. Retained results may be stale.";
export const validSSHInspectionID = (value) => typeof value === "string" && uuid.test(value);
const clearCredentials = (targets) => targets.forEach((target) => {
  for (const field of ["password", "private_key", "passphrase", "sudo_password"]) delete target[field];
});

const qualificationChecks = {
  source_inputs: ["Source release and storage policy", "Check the source release, unlocked credentials and storage health before starting another inspection."],
  host_profile: ["Inherited profile and application budget", "Preview checks the source profile, inherited memory reference, default scheduled slots and explicit default application CPU/memory caps. Review source deployment settings, workload limits and target hardware before retrying."],
  replica_capacity: ["Replica storage and rebuild space", "Each target needs space for its replicas, bootstrap copies, application images and rebuild headroom. Existing storage needs a separate recovery plan."],
  network_boot: ["Persistent network configuration", "The Engine could not establish supported persistent network ownership. Review host configuration before retrying."],
  network_arp: ["Local network reachability", "Check the management network, peer identities and cluster virtual IP ownership."],
  cluster_connectivity: ["System disk and cluster endpoint","Verify the 240 GB system disk and TCP access from this host to the control-plane VIP on port 6443."],
  installation_inputs: ["Pinned installation inputs","Inspect both hosts again if the approved release or shared configuration changed."],
  remaining_prerequisites: ["Remaining join prerequisites", "Full workload and runtime disk sizing, mount/reboot persistence, recovery and preparation still need qualification. Joining remains unavailable."],
};

export function validSSHQualification(value, attempt, targets) {
  const pair = value?.version === 2;
  const codes = pair ? pairCheckCodes : ["source_inputs","host_profile","replica_capacity","network_boot","network_arp","remaining_prerequisites"];
  if (!value || ![1,2].includes(value.version) || value.attempt !== attempt || typeof value.ready !== "boolean" || (!pair && value.ready) || (pair && targets.length !== 2)
    || !Number.isSafeInteger(value.observed_at) || value.observed_at < 1 || value.observed_at > Math.floor(Date.now() / 1000) + 5
    || !Array.isArray(value.checks) || value.checks.length !== codes.length
    || !Array.isArray(value.storage) || (value.ready && value.storage.length !== 2) || (value.storage.length !== 0 && value.storage.length !== targets.length)) return false;
  if (!value.checks.every((check, index) => check?.code === codes[index] && ["passed", "blocked", "pending"].includes(check.state)
    && (pair ? !value.ready || check.state === "passed" : index !== codes.length - 1 || check.state === "pending"))) return false;
  const seen = new Set();
  for (const target of value.storage) {
    if (!target || !targets.some((known) => known.id === target.target_id) || seen.has(target.target_id)
      || typeof target.fits !== "boolean" || typeof target.storage_path !== "string" || target.storage_path.length > 1024
      || !/^\/[\x20-\x7e]+$/.test(target.storage_path) || target.storage_path.split("/").some((part, index) => index > 0 && (!part || part === "." || part === ".." || part.length > 255))
      || !Array.isArray(target.budgets) || target.budgets.length < 1 || target.budgets.length > 8) return false;
    seen.add(target.target_id);
    const filesystems = new Set();
    for (const budget of target.budgets) {
      if (!budget || !/^[0-9a-f]{16}$/.test(budget.filesystem) || filesystems.has(budget.filesystem) || typeof budget.fits !== "boolean"
        || ![budget.available_bytes, budget.other_bytes, budget.replica_bytes, budget.rebuild_bytes, budget.minimum_free_bytes, budget.logical_limit_bytes].every((n) => Number.isSafeInteger(n) && n >= 0)
        || !Number.isSafeInteger(budget.other_bytes + budget.replica_bytes + budget.rebuild_bytes + budget.minimum_free_bytes)) return false;
      filesystems.add(budget.filesystem);
    }
    if ((value.ready && !target.fits) || target.fits !== target.budgets.every((budget) => budget.fits)) return false;
  }
  return true;
}

export function validSSHInspectionProgress(value, id) {
  if (!value || value.operation_id !== id || !validSSHInspectionID(id) || !["queued", "running", "waiting", "failed", "cancelled", "succeeded"].includes(value.state)
    || typeof value.current_step !== "string" || !/^[a-z_]{1,64}$/.test(value.current_step) || !Number.isSafeInteger(value.attempt) || value.attempt < 1
    || !Array.isArray(value.targets) || value.targets.length < 1 || value.targets.length > 2) return false;
  const ids = new Set();
  const addresses = new Set();
  for (const target of value.targets) {
    if (!target || !validSSHInspectionID(target.id) || ids.has(target.id) || typeof target.address !== "string" || addresses.has(target.address)
      || !Number.isInteger(target.port) || validateSSHInspectionTarget(target.address, target.port)
      || typeof target.host_key_fingerprint !== "string" || !/^SHA256:[A-Za-z0-9+/]{43}$/.test(target.host_key_fingerprint)
      || !["queued", "running", "recovery_required", "prepared", "joined", "completed", "failed", "cancelled"].includes(target.state)
      || typeof target.current_step !== "string" || !/^[a-z_]{1,64}$/.test(target.current_step)
      || typeof target.credentials_available !== "boolean"
      || ![target.inspected_at, target.inspected_attempt, target.inspected_generation].every((n) => Number.isSafeInteger(n) && n >= 0)) return false;
    ids.add(target.id); addresses.add(target.address);
    if (target.report != null) {
      if (typeof target.report !== "object" || Array.isArray(target.report) || typeof target.report.hostname !== "string"
        || !/^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/.test(target.report.hostname)
        || ![target.report.cpu_count, target.report.memory_kib, target.inspected_at, target.inspected_attempt, target.inspected_generation].every((n) => Number.isSafeInteger(n) && n > 0)
        || target.inspected_at > 8640000000000 || target.inspected_attempt > value.attempt) return false;
    } else if (target.inspected_at || target.inspected_attempt || target.inspected_generation) return false;
  }
  if (value.sizing !== undefined && (!value.sizing || typeof value.sizing !== "object" || value.qualification?.version !== 2
    || Object.keys(value.sizing).length !== value.targets.length || !value.targets.every((target) => {
      const budget = value.sizing[target.id];
      return budget && [budget.system_disk_bytes, budget.required_cpu_milli, budget.required_memory_bytes].every((n) => Number.isSafeInteger(n) && n > 0);
    }))) return false;
  return value.qualification == null || validSSHQualification(value.qualification, value.attempt, value.targets);
}

export default function ClusterSSHOnboarding({ targetCount = 2, initialOperationID = "", onClose, onOperation, onChanged }) {
  const [index, setIndex] = useState(0);
  const [operationID, setOperationID] = useState(initialOperationID);
  const [submittingID, setSubmittingID] = useState("");
  const [progress, setProgress] = useState(null);
  const [error, setError] = useState("");
  const [submissionIssue, setSubmissionIssue] = useState(null);
  const [receivedAt, setReceivedAt] = useState(0);
  const [cancelling, setCancelling] = useState(false);
  const [mutationPending, setMutationPending] = useState(false);
  const [refresh, setRefresh] = useState(0);
  const [submissionRejected, setSubmissionRejected] = useState(false);
  const drafts = useRef([]);
  const requests = useRef(new Set());
  const mounted = useRef(true);
  const mutation = useRef(null);
  const cancelAction = useRef(null);
  const currentEvidence = useRef(null);
  currentEvidence.current = { operationID: initialOperationID && initialOperationID !== submittingID ? initialOperationID : operationID,
    binding: preparationProgressBinding(progress, operationID) };
  const callbacks = useRef({ onClose, onOperation, onChanged });
  callbacks.current = { onClose, onOperation, onChanged };
  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
      requests.current.forEach((controller) => controller.abort());
      clearCredentials(drafts.current); drafts.current = [];
    };
  }, []);

  const request = async (path, init, timeout, controller = new AbortController()) => {
    requests.current.add(controller);
    const timer = setTimeout(() => controller.abort(), timeout);
    try {
      const response = await fetch(path, { credentials: "include", redirect: "error", cache: "no-store", ...init, signal: controller.signal });
      const payload = await response.json();
      if (controller.signal.aborted) throw new Error("request stopped");
      return { response, payload };
    } finally { clearTimeout(timer); requests.current.delete(controller); }
  };

  useEffect(() => {
    if (initialOperationID && initialOperationID !== submittingID && initialOperationID !== operationID) {
      requests.current.forEach((controller) => controller.abort());
      clearCredentials(drafts.current); drafts.current = [];
      setProgress(null); setReceivedAt(0); setSubmissionRejected(false); setSubmissionIssue(null);
      cancelAction.current = null; setCancelling(false);
      setOperationID(initialOperationID);
    }
  }, [initialOperationID, submittingID, operationID]);

  useEffect(() => {
    if (!validSSHInspectionID(operationID)) return undefined;
    let stopped = false;
    let timer;
    let activeRequest;
    const poll = async () => {
      let terminal = false;
      try {
        activeRequest = new AbortController();
        const { response, payload } = await request(`/api/server/cluster/onboarding/operations/${operationID}`, {}, 10000, activeRequest);
        if (stopped || !mounted.current) return;
        if (!response.ok || !validSSHInspectionProgress(payload, operationID)) {
          setReceivedAt(0);
          setError(response.status === 404 ? (submissionRejected ? "Request was rejected and no inspection is recorded. Close, refresh cluster state and check the source, host details and Admin session before starting over." : "Submission is not recorded yet. Check status before starting another inspection.") : statusUnavailable);
        } else {
          setProgress(payload); setReceivedAt(Date.now()); setError("");
          terminal = terminalStates.has(payload.state);
        }
      } catch { if (!stopped && mounted.current) { setReceivedAt(0); setError(statusUnavailable); } }
      if (!stopped && !terminal) timer = setTimeout(poll, 5000);
    };
    void poll();
    return () => { stopped = true; clearTimeout(timer); activeRequest?.abort(); };
  }, [operationID, refresh, submissionRejected]);

  const selectTarget = async (target, preparePrerequisites = false) => {
    const targets = [...drafts.current, target];
    if (![1, 2].includes(targetCount) || targets.length > targetCount) { clearCredentials([target]); return "Choose one replacement or two joining Engine hosts."; }
    let body;
    try { body = createSSHInspectionSubmission(targets, undefined, preparePrerequisites); }
    catch (failure) { clearCredentials([target]); return failure.message; }
    if (targets.length < targetCount) { drafts.current = targets; setIndex(index + 1); return ""; }
    const id = body.request_id;
    const encoded = JSON.stringify(body);
    clearCredentials(targets); drafts.current = [];
    setSubmittingID(id); callbacks.current.onOperation?.(id); setError("");
    try {
      const { response, payload } = await request("/api/server/cluster/onboarding/operations", { method: "POST", headers: { "Content-Type": "application/json" }, body: encoded }, 25000);
      if (mounted.current && (response.status !== 202 || payload?.operation_id !== id)) {
        if (payload?.error === "cluster_github_credential_blocked" && [409, 503].includes(response.status)) {
          setSubmissionIssue({ message: typeof payload.message === "string" ? payload.message : "Verify the GitHub API token on the original Engine.", credentials: true });
        } else if (payload?.error === "cluster_prerequisite_release_required" && response.status === 409) {
          setSubmissionIssue({ message: "Automatic prerequisite preparation requires a published release. Prepare these development hosts from the matching trusted source and use Inspect hosts." });
        } else setError("Submission needs status verification. No request has been replayed.");
        // Only definitive rejection plus a later 404 permits a new request.
        // A timeout, lost receipt or server failure can hide a committed queue.
        setSubmissionRejected((response.status === 503 && payload?.error === "cluster_github_credential_blocked") || [400, 401, 403, 409, 413, 422, 429].includes(response.status));
      }
    } catch { if (mounted.current) setError("Submission response was lost. Checking the original request's status."); }
    finally {
      if (mounted.current) { setSubmittingID(""); setOperationID(id); callbacks.current.onChanged?.(); }
    }
    return "";
  };

  const cancel = async () => {
    if (!canCancel) return;
    if (Date.now() - receivedAt > 15000) { setReceivedAt(0); setError(statusUnavailable); return; }
    const release = acquireMutation();
    if (!release) return;
    const action = { operationID, binding: preparationProgressBinding(progress, operationID) };
    cancelAction.current = action;
    const isCurrent = () => mounted.current && cancelAction.current === action && currentEvidence.current.operationID === action.operationID
      && currentEvidence.current.binding === action.binding;
    setCancelling(true);
    try {
      const { response, payload } = await request(`/api/server/cluster/operations/${operationID}/cancel`, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ confirmation: "CANCEL OPERATION" }) }, 15000);
      if (!response.ok || (payload?.state !== "cancelled" && payload?.stop_requested !== true)) throw new Error("cancellation not confirmed");
      if (isCurrent()) { setReceivedAt(0); setRefresh((n) => n + 1); callbacks.current.onChanged?.(); }
    } catch { if (isCurrent()) { setReceivedAt(0); setError("Cancellation is not confirmed. Refresh status before taking another action."); } }
    finally {
      release();
      if (cancelAction.current === action) { cancelAction.current = null; if (mounted.current) setCancelling(false); }
    }
  };

  // Shared synchronous claim prevents two clicks from racing before React's
  // disabled state renders. Preparation and cancellation cannot overlap.
  const acquireMutation = () => {
    if (mutation.current) return null;
    const claim = {};
    mutation.current = claim; setMutationPending(true);
    return () => {
      if (mutation.current === claim) {
        mutation.current = null;
        if (mounted.current) setMutationPending(false);
      }
    };
  };

  if (!operationID && !submittingID) return <ClusterSSHInspection key={index} title={`Inspect Engine host ${index + 1} of ${targetCount}`}
    firstPrerequisiteHost={targetCount === 2 && index === 1 ? `${drafts.current[0].address}:${drafts.current[0].port}` : undefined}
    submitLabel={index + 1 < targetCount ? "Next host" : "Inspect hosts"} onApprovedTarget={selectTarget} onClose={onClose}
    onBack={index ? () => { clearCredentials(drafts.current); drafts.current = []; setIndex(0); } : undefined} />;

  const inspectionFailed = progress?.state === "failed" && progress.current_step === "inspect_ssh_targets";
  const installingPair = progress?.state === "running" && progress.current_step === "prepare_ssh_targets" && progress.qualification?.version === 2 && !progress.stop_requested;
  const preparingHosts = progress?.state === "running" && progress.current_step === "inspect_ssh_targets" && progress.targets.some((target) => target.current_step.startsWith("prerequisite"));
  const canCancel = !submittingID && !cancelling && !mutationPending && !progress?.stop_requested && receivedAt > 0 && Date.now() - receivedAt <= 15000 && ["queued", "running", "waiting"].includes(progress?.state) && (installingPair || preparingHosts || (phases.has(progress?.current_step)
    && progress.targets.every((target) => ["queued", "running", "recovery_required"].includes(target.state) && ["inspect", "inspection_complete", "qualify", "qualification_complete", "prerequisites", "prerequisite_failed", "prerequisite_done"].includes(target.current_step))));
  return <Dialog open onClose={onClose} maxWidth="sm" fullWidth PaperProps={{ sx: DIALOG_PAPER_SX }}>
    <DialogTitle sx={DIALOG_TITLE_SX}>{progress?.qualification?.version === 2 ? "Engine pair installation" : "Engine host inspection"}</DialogTitle>
    <DialogContent sx={{ ...DIALOG_CONTENT_SX, overflowY: "auto" }}><Stack spacing={2} sx={{ pt: 1.25 }}>
      {submissionIssue && <Alert severity="warning">{submissionIssue.message}{submissionIssue.credentials && <> <a href="/credentials">Open Credentials</a></>}</Alert>}
      {operationID && !validSSHInspectionID(operationID) ? <Alert severity="error">Invalid inspection request ID. Open an inspection from operation history.</Alert> : error ? <Alert severity="warning">{error}</Alert> : null}
      <Typography>{submittingID ? "Submitting approved hosts…" : progress?.state === "waiting" ? (progress.qualification ? "Readiness checks recorded. Review results below." : "Inspection complete. Checking host readiness…") : progress?.state === "cancelled" ? "Inspection ended. Temporary credentials and host reservations released." : progress?.state === "failed" ? "Inspection stopped. Review retained host results before starting over." : progress?.state === "succeeded" ? "Operation finished. Review recorded results and cluster membership." : "Checking approved hosts from this Engine…"}</Typography>
      {progress?.state === "waiting" && !progress.qualification?.ready ? <Typography>Joining requires further readiness checks. End inspection to release hosts and temporary credentials.</Typography> : null}
      {progress?.stop_requested && <Alert severity="warning">{preparingHosts ? "Stop requested. Both hosts remain reserved while Borealis checks the outcome of dispatched prerequisite commands. If a host outcome is unknown, use the recovery steps in the cluster maintenance guide." : "Installation stopped. Both hosts remain reserved for reconciliation."}</Alert>}
      {progress?.targets.map((target) => <Stack key={target.id} spacing={0.5} sx={{ p: 1.5, border: "1px solid rgba(148,163,184,0.2)", borderRadius: 2 }}>
        <Typography sx={{ fontWeight: 600 }}>{target.address}:{target.port}</Typography>
        <Typography variant="caption" sx={{ overflowWrap: "anywhere" }}>{target.host_key_fingerprint}</Typography>
        <Typography>{({ prerequisites: "Waiting for verified prerequisite dispatch", prerequisite_started: "Preparing joining-host prerequisites", prerequisite_done: "Prerequisites completed", prerequisite_failed: "Prerequisites blocked before dispatch. Review Cluster Events.", prerequisite_exit_failed: "Prerequisite command failed. Some packages may have been installed. Review Cluster Events.", prerequisite_stopped: "Original host reboot verified. The previous prerequisite command stopped. Packages may remain.", prerequisite_unknown: "Prerequisite outcome unknown. Host reserved for reconciliation. Review Cluster Events.", inspect: progress.state === "running" ? "SSH inspection pending. Check Cluster Events for connection failures." : target.state, inspection_blocked: "SSH inspection stopped. Review the failed check in Cluster Events.", inspection_complete: "Host inspection recorded", qualify: "Checking host readiness", qualification_complete: "Readiness results recorded" })[target.current_step] || target.state.replaceAll("_", " ")}</Typography>
        <Typography variant="body2">{target.credentials_available ? "Temporary credentials available" : "Temporary credentials unavailable"}</Typography>
        {progress.sizing?.[target.id] && <Typography variant="body2">System disk {(progress.sizing[target.id].system_disk_bytes / 1e9).toFixed(1)} GB · installation requires {(progress.sizing[target.id].required_cpu_milli / 1000).toFixed(2)} CPU cores and {(progress.sizing[target.id].required_memory_bytes / 1073741824).toFixed(1)} GiB RAM including the host reserve</Typography>}
        {inspectionFailed && target.inspected_attempt === progress.attempt && target.report?.no_existing_installation === false && (
          <Alert severity="error">Borealis cannot confirm a clean installation on {target.report.hostname}. Check the host address and existing cluster membership. Use a clean Ubuntu host and inspect again.</Alert>
        )}
        {target.report ? <Typography variant="body2">{target.report.hostname} · {target.report.cpu_count} CPUs · {(target.report.memory_kib / 1048576).toFixed(1)} GiB RAM<br />Recorded {new Date(target.inspected_at * 1000).toLocaleString()} · attempt {target.inspected_attempt}, generation {target.inspected_generation}</Typography> : null}
      </Stack>)}
      {progress?.qualification ? <Stack spacing={1} aria-label="Host readiness results">
        <Typography variant="caption">Recorded {new Date(progress.qualification.observed_at * 1000).toLocaleString()}. Review the measured capacity before approving installation.</Typography>
        {progress.qualification.checks.map((check) => <Alert key={check.code} severity={check.state === "blocked" ? "warning" : check.state === "passed" ? "success" : "info"}>
          <Typography variant="body2" sx={{ fontWeight: 600 }}>{qualificationChecks[check.code][0]}: {check.state === "passed" ? "Observed" : check.state === "blocked" ? "Blocked" : "Pending"}</Typography>
          {check.state === "blocked" || check.code === "remaining_prerequisites" ? <Typography variant="body2">{qualificationChecks[check.code][1]}</Typography> : null}
        </Alert>)}
        {progress.qualification.storage.map((storage) => <Stack key={storage.target_id} spacing={0.5}>
          <Typography variant="body2">{progress.targets.find((target) => target.id === storage.target_id).address} · {storage.storage_path}</Typography>
          {storage.budgets.map((budget) => <Typography key={budget.filesystem} variant="caption">
            {(budget.available_bytes / 1073741824).toFixed(1)} GiB available · {((budget.other_bytes + budget.replica_bytes + budget.rebuild_bytes + budget.minimum_free_bytes) / 1073741824).toFixed(1)} GiB required (installation {(budget.other_bytes / 1073741824).toFixed(1)}, replicas {(budget.replica_bytes / 1073741824).toFixed(1)}, rebuild {(budget.rebuild_bytes / 1073741824).toFixed(1)}, free reserve {(budget.minimum_free_bytes / 1073741824).toFixed(1)} GiB) · {budget.fits ? "Fits checked demands" : "Insufficient capacity"}
          </Typography>)}
        </Stack>)}
      </Stack> : null}
      {progress && progress.current_step !== "inspect_ssh_targets" && validSSHInspectionID(operationID) ? <ClusterSSHPreparation key={`${operationID}:${progress?.attempt || 0}`} operationID={operationID} progress={progress}
        receivedAt={receivedAt} cancelling={cancelling} acquireMutation={acquireMutation}
        onConfirmed={() => { setReceivedAt(0); setRefresh((value) => value + 1); callbacks.current.onChanged?.(); }} /> : null}
      <Typography variant="caption" sx={{ overflowWrap: "anywhere" }}>Request: {operationID || submittingID}</Typography>
    </Stack></DialogContent>
    <DialogActions sx={DIALOG_ACTIONS_SX}>
      <Button sx={DIALOG_BUTTON_SX} onClick={onClose}>Close</Button>
      <Button sx={DIALOG_BUTTON_SX} disabled={!validSSHInspectionID(operationID) || Boolean(submittingID) || mutationPending} onClick={() => { setReceivedAt(0); setRefresh((n) => n + 1); }}>Refresh status</Button>
      <Button sx={DIALOG_DANGER_BUTTON_SX} disabled={!canCancel} onClick={() => void cancel()}>{preparingHosts ? "Stop prerequisites" : installingPair ? "Stop installation" : "End inspection"}</Button>
    </DialogActions>
  </Dialog>;
}
