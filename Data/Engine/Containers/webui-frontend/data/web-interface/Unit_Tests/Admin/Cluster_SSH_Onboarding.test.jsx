import React from "react";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import ClusterSSHOnboarding, { validSSHInspectionProgress, validSSHQualification } from "@/Admin/Cluster_SSH_Onboarding.jsx";
import { createSSHInspectionSubmission, validateSSHInspectionSubmission } from "@/Admin/clusterSSHOnboarding.js";
import { validateBorealisFetchRequest } from "@/app/utils/inputValidation.js";

const requestID = "5bdb3c22-6cf3-4c18-a22a-c020e47bd286";
const targets = () => [1, 2].map((n) => ({ address: `192.168.90.${20 + n}`, port: 22, username: "operator", auth_method: "password",
  password: "  <password> $ exact  ", sudo_password: "  <sudo> $ exact  ", host_key_approved: true,
  host_key_algorithm: "ssh-ed25519", host_key_fingerprint: `SHA256:${String(n).repeat(43)}`, host_key_base64: "onerror=" }));

describe("SSH inspection submission contract", () => {
  it("keeps one request identity and exact nested secret/wire values through shared fetch guard", () => {
    const input = targets();
    input[1].auth_method = "private_key";
    delete input[1].password;
    input[1].private_key = "-----BEGIN OPENSSH PRIVATE KEY-----\nfixture\n-----END OPENSSH PRIVATE KEY-----";
    input[1].passphrase = "  <passphrase> $ exact  ";
    const body = createSSHInspectionSubmission(input, requestID);
    const checked = validateBorealisFetchRequest("/api/server/cluster/onboarding/operations", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body) }, "https://borealis.test");
    expect(checked.errors).toEqual([]);
    expect(JSON.parse(checked.init.body)).toEqual(body);
    expect(body.request_id).toBe(requestID);
    expect(body.confirmation).toBe("INSPECT ENGINE NODES");
    expect(validateSSHInspectionSubmission(createSSHInspectionSubmission(targets().slice(0, 1), requestID))).toBe("");
  });

  it("validates explicit prerequisite consent for a pair only", () => {
    const body = createSSHInspectionSubmission(targets(), requestID, true);
    expect(body.confirmation).toBe("PREPARE PREREQUISITES AND INSPECT");
    const checked = validateBorealisFetchRequest("/api/server/cluster/onboarding/operations", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body) }, "https://borealis.test");
    expect(checked.errors).toEqual([]);
    expect(JSON.parse(checked.init.body)).toEqual(body);
    expect(() => createSSHInspectionSubmission(targets().slice(0, 1), requestID, true)).toThrow(/two joining hosts/);
  });

  it.each(["unapproved", "duplicate address", "duplicate key", "invalid port", "sudo newline", "sudo byte limit", "sudo NUL", "mixed credentials", "null passphrase", "extra field", "invalid request ID", "too many targets"])("rejects %s before submission", (mode) => {
    const body = createSSHInspectionSubmission(targets(), requestID);
    const target = body.targets[1];
    if (mode === "unapproved") target.host_key_approved = false;
    if (mode === "duplicate address") target.address = body.targets[0].address;
    if (mode === "duplicate key") target.host_key_fingerprint = body.targets[0].host_key_fingerprint;
    if (mode === "invalid port") target.port = 22.5;
    if (mode === "sudo newline") target.sudo_password = "line1\nline2";
    if (mode === "sudo byte limit") target.sudo_password = "é".repeat(2049);
    if (mode === "sudo NUL") target.sudo_password = "before\0after";
    if (mode === "mixed credentials") target.private_key = "key";
    if (mode === "null passphrase") target.passphrase = null;
    if (mode === "extra field") target.command = "anything";
    if (mode === "invalid request ID") body.request_id = "../operations";
    if (mode === "too many targets") body.targets.push({ ...target });
    expect(validateSSHInspectionSubmission(body)).not.toBe("");
  });
});


const response = (payload, status = 200) => ({ ok: status >= 200 && status < 300, status, json: async () => payload });
const progress = (state = "waiting") => ({ operation_id: requestID, state, current_step: "qualify_ssh_targets", attempt: 1,
  targets: targets().map((target, index) => ({ id: `${index + 1}1111111-1111-4111-8111-111111111111`, address: target.address, port: target.port,
    host_key_fingerprint: target.host_key_fingerprint, state: "running", current_step: "inspection_complete", credentials_available: state === "waiting",
    inspected_at: 1788920000, inspected_attempt: 1, inspected_generation: 2, report: { hostname: `engine-${index + 2}`, cpu_count: 4, memory_kib: 8388608 } })) });

const qualification = () => ({ version: 1, attempt: 1, observed_at: Math.floor(Date.now() / 1000), ready: false, storage: [],
  checks: ["source_inputs", "host_profile", "replica_capacity", "network_boot", "network_arp", "remaining_prerequisites"].map((code, index) => ({ code, state: index === 0 ? "blocked" : "pending" })) });

async function fillHost(index, address = targets()[index].address) {
  fireEvent.change(screen.getByLabelText("Private IPv4 address"), { target: { value: address } });
  fireEvent.click(screen.getByRole("button", { name: "Discover host key" }));
  fireEvent.click(await screen.findByLabelText("I verified and approve this host key"));
  fireEvent.change(screen.getByLabelText("Linux admin username"), { target: { value: "operator" } });
  fireEvent.change(screen.getByLabelText("Linux password"), { target: { value: targets()[index].password } });
  fireEvent.change(screen.getByLabelText("Sudo password (if required)"), { target: { value: targets()[index].sudo_password } });
}

function mockDiscovery(path, init) {
  if (path.endsWith("/host-key")) {
    const { address, port } = JSON.parse(init.body);
    const target = targets().find((target) => target.address === address) || targets()[0];
    return Promise.resolve(response({ address, port, host_key_algorithm: target.host_key_algorithm, host_key_fingerprint: target.host_key_fingerprint, host_key_base64: target.host_key_base64 }));
  }
  throw new Error("Unexpected request");
}

describe("SSH cohort inspection dialog", () => {
  afterEach(() => { cleanup(); vi.unstubAllGlobals(); vi.restoreAllMocks(); window.sessionStorage.clear(); });

  it("keeps paired inspection separate from replacement preparation during SSH retries", async () => {
    const value = progress("running");
    value.current_step = "inspect_ssh_targets";
    Object.assign(value.targets[1], { current_step: "inspect", inspected_at: 0, inspected_generation: 0, inspected_attempt: 0 });
    delete value.targets[1].report;
    vi.stubGlobal("fetch", vi.fn(() => Promise.resolve(response(value))));
    render(<ClusterSSHOnboarding initialOperationID={requestID} onClose={vi.fn()} />);
    expect(await screen.findByText(/SSH inspection pending/)).toHaveTextContent("Cluster Events");
    expect(screen.queryByText(/review the replacement host/i)).toBeNull();
  });

  it("identifies the unclean host after paired inspection fails without offering replacement preparation", async () => {
    const value = progress("failed");
    value.current_step = "inspect_ssh_targets";
    value.targets.forEach((target, index) => {
      target.state = "failed";
      target.report.no_existing_installation = index === 0;
    });
    const fetcher = vi.fn(() => Promise.resolve(response(value)));
    vi.stubGlobal("fetch", fetcher);
    render(<ClusterSSHOnboarding initialOperationID={requestID} onClose={vi.fn()} />);
    const warning = await screen.findByText(/cannot confirm a clean installation/i);
    expect(warning).toHaveTextContent("engine-3");
    expect(warning).toHaveTextContent("clean Ubuntu host");
    expect(screen.queryByText(/review the replacement host/i)).toBeNull();
    expect(screen.queryByRole("button", { name: "Review preparation" })).toBeNull();
    expect(fetcher).toHaveBeenCalledTimes(1);
  });

  it("shows recorded readiness blockers and permits cancellation after read-only qualification", async () => {
    const value = progress(); value.qualification = qualification();
    value.targets.forEach((target) => { target.state = "queued"; target.current_step = "qualification_complete"; });
    vi.stubGlobal("fetch", vi.fn(() => Promise.resolve(response(value))));
    render(<ClusterSSHOnboarding initialOperationID={requestID} onClose={vi.fn()} />);
    expect(await screen.findByText("Source release and storage policy: Blocked")).toBeInTheDocument();
    expect(screen.getByText("Remaining join prerequisites: Pending")).toBeInTheDocument();
    expect(screen.getByText(/Joining remains unavailable/)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "End inspection" })).toBeEnabled();
    expect(screen.getByRole("button", { name: "Review preparation" })).toBeDisabled();
    expect(screen.queryByRole("button", { name: /Prepare|Join hosts/ })).toBeNull();
  });

  it("uses the qualified pair plan and serializes explicit confirmation against cancellation", async () => {
    const value = progress(); value.qualification = qualification();
    value.qualification.version = 2;
    value.qualification.ready = true;
    value.qualification.checks = ["source_inputs","host_profile","replica_capacity","cluster_connectivity","installation_inputs"].map((code) => ({code,state:"passed"}));
    value.qualification.storage = value.targets.map((target) => ({ target_id:target.id, storage_path:"/var/lib/longhorn", fits:true,
      budgets:[{filesystem:"0000000000000001",available_bytes:256,other_bytes:32,replica_bytes:16,rebuild_bytes:16,minimum_free_bytes:8,logical_limit_bytes:64,fits:true}] }));
    value.targets.forEach((target) => { target.state = "queued"; target.current_step = "qualification_complete"; });
    const sourceID = "33333333-3333-4333-8333-333333333333";
    const plan = { operation_id: requestID, attempt: 1, plan_sha256: "a".repeat(64), baseline_release: "2026.9.5.1", source_sha: "b".repeat(40),
      targets: value.targets.map((target) => ({ target_id: target.id, address: target.address, port: target.port, hostname: target.report.hostname, host_key_fingerprint: target.host_key_fingerprint })),
      identity_sources: [{ source_id: sourceID, hostname: "engine-1" }], confirmation: null, preparation_authorized: false, state: "awaiting_readiness" };
    let finishReview;
    let planReads = 0;
    const changed = vi.fn();
    const fetch = vi.fn((path, init) => {
      if (path.endsWith("preparation-plan")) return ++planReads === 1 ? Promise.resolve(response(plan)) : new Promise((resolve) => { finishReview = resolve; });
      if (path.endsWith("/prepare")) {
        const body = JSON.parse(init.body);
        return Promise.resolve(response({ operation_id: requestID, request_id: body.request_id, plan_sha256: body.plan_sha256, source_id: body.source_id,
          confirmed_at: Math.floor(Date.now() / 1000), preparation_authorized: false, state: "awaiting_readiness" }, 202));
      }
      return Promise.resolve(response(value));
    });
    vi.stubGlobal("fetch", fetch);
    render(<ClusterSSHOnboarding initialOperationID={requestID} onClose={vi.fn()} onChanged={changed} />);
    await screen.findByText("Pinned installation inputs: Observed");
    expect(fetch).toHaveBeenCalledTimes(1);
    fireEvent.click(screen.getByRole("button", { name: "Review preparation" }));
    fireEvent.mouseDown(await screen.findByLabelText("Original identity source"));
    fireEvent.click(await screen.findByRole("option", { name: "engine-1" }));
    fireEvent.change(screen.getByLabelText("Type PREPARE ENGINE NODES"), { target: { value: "PREPARE ENGINE NODES" } });
    fireEvent.click(screen.getByRole("button", { name: "Record preparation confirmation" }));
    expect(screen.getByRole("button", { name: "End inspection" })).toBeDisabled();
    expect(screen.getByRole("button", { name: "Refresh status" })).toBeDisabled();
    fireEvent.click(screen.getByRole("button", { name: "End inspection" }));
    expect(fetch.mock.calls.some(([path]) => path.endsWith("/cancel"))).toBe(false);
    await act(async () => finishReview(response(plan)));
    await screen.findByText(/Confirmation recorded for identity source/);
    expect(changed).toHaveBeenCalledTimes(1);
    expect(screen.getByText("Pinned installation inputs: Observed")).toBeInTheDocument();
    expect(screen.queryByText(/Joining remains unavailable/)).toBeNull();
    expect(fetch.mock.calls.filter(([path]) => path.endsWith("/prepare"))).toHaveLength(1);
  });

  it.each(["ready", "attempt", "future", "check omission", "unknown check", "partial storage", "unsafe number"])("rejects malformed qualification: %s", (mode) => {
    const value = qualification(); const known = progress().targets;
    if (mode === "ready") value.ready = true;
    if (mode === "attempt") value.attempt++;
    if (mode === "future") value.observed_at += 60;
    if (mode === "check omission") value.checks.pop();
    if (mode === "unknown check") value.checks[0].code = "<script>";
    if (mode === "partial storage") value.storage = [{ target_id: known[0].id }];
    if (mode === "unsafe number") value.observed_at = Number.MAX_SAFE_INTEGER + 1;
    expect(validSSHQualification(value, 1, known)).toBe(false);
  });

  it("collects both approved hosts before one POST, preserves secret syntax, clears forms and shows durable ownership", async () => {
    const saved = vi.fn();
    vi.spyOn(crypto, "randomUUID").mockReturnValue(requestID);
    const fetch = vi.fn((path, init) => {
      if (path.endsWith("/host-key")) return mockDiscovery(path, init);
      if (init.method === "POST") return Promise.resolve(response({ operation_id: requestID }, 202));
      return Promise.resolve(response(progress()));
    });
    vi.stubGlobal("fetch", fetch);
    render(<React.StrictMode><ClusterSSHOnboarding onClose={vi.fn()} onOperation={saved} /></React.StrictMode>);
    await fillHost(0);
    fireEvent.click(screen.getByRole("button", { name: "Next host" }));
    expect(await screen.findByText("Inspect Engine host 2 of 2")).toBeInTheDocument();
    expect(fetch).toHaveBeenCalledTimes(1);
    expect(screen.queryByLabelText("Linux password")).toBeNull();
    await fillHost(1);
    fireEvent.click(screen.getByRole("button", { name: "Inspect hosts" }));
    await screen.findByText(/Inspection complete/);
    const submissions = fetch.mock.calls.filter(([path]) => path.endsWith("/operations"));
    expect(submissions).toHaveLength(1);
    expect(JSON.parse(submissions[0][1].body)).toEqual(createSSHInspectionSubmission(targets(), requestID));
    expect(saved).toHaveBeenCalledExactlyOnceWith(requestID);
    expect(screen.queryByLabelText("Linux password")).toBeNull();
    expect(screen.getAllByText(/attempt 1, generation 2/)).toHaveLength(2);
    expect(screen.getByText(/Joining requires further readiness checks/)).toBeInTheDocument();
    expect(screen.queryByText(targets()[0].password)).toBeNull();
  });

  it("offers distinct pair prerequisite consent and keeps a credential rejection actionable", async () => {
    vi.spyOn(crypto, "randomUUID").mockReturnValue(requestID);
    const fetch = vi.fn((path, init) => {
      if (path.endsWith("/operations")) return Promise.resolve(response({ error: "cluster_github_credential_blocked", message: "GitHub denied access to the selected release." }, 409));
      if (path.endsWith(requestID)) return Promise.resolve(response({}, 404));
      return mockDiscovery(path, init);
    });
    vi.stubGlobal("fetch", fetch);
    render(<ClusterSSHOnboarding onClose={vi.fn()} />);
    await fillHost(0);
    expect(screen.queryByRole("button", { name: "Prepare prerequisites and inspect" })).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Next host" }));
    await fillHost(1);
    expect(screen.getByRole("button", { name: "Inspect hosts" })).toBeEnabled();
    for (const { address, port } of targets()) expect(screen.getByText(`${address}:${port}`, { selector: "strong" })).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Prepare prerequisites and inspect" }));
    expect(await screen.findByText(/GitHub denied access/)).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "Open Credentials" })).toHaveAttribute("href", "/credentials");
    const requests = fetch.mock.calls.filter(([path]) => path.endsWith("/operations"));
    expect(requests).toHaveLength(1);
    expect(JSON.parse(requests[0][1].body)).toEqual(createSSHInspectionSubmission(targets(), requestID, true));
  });

  it("can stop the remaining prerequisite work after reopening a running request", async () => {
    const running = { ...progress("running"), current_step: "inspect_ssh_targets" };
    running.targets[0].current_step = "prerequisite_started";
    running.targets[1].current_step = "prerequisites";
    const fetch = vi.fn().mockResolvedValueOnce(response(running))
      .mockResolvedValueOnce(response({ state: "running", stop_requested: true }))
      .mockResolvedValue(response({ ...running, stop_requested: true }));
    vi.stubGlobal("fetch", fetch);
    render(<ClusterSSHOnboarding initialOperationID={requestID} onClose={vi.fn()} />);
    fireEvent.click(await screen.findByRole("button", { name: "Stop prerequisites" }));
    expect(await screen.findByText(/Stop requested. Both hosts remain reserved/)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Stop prerequisites" })).toBeDisabled();
    expect(fetch.mock.calls.map(([path]) => path)).toEqual([
      `/api/server/cluster/onboarding/operations/${requestID}`,
      `/api/server/cluster/operations/${requestID}/cancel`,
      `/api/server/cluster/onboarding/operations/${requestID}`,
    ]);
  });

  it("rejects a duplicate second host before operation submission", async () => {
    const fetch = vi.fn(mockDiscovery); vi.stubGlobal("fetch", fetch);
    render(<ClusterSSHOnboarding onClose={vi.fn()} />);
    await fillHost(0);
    fireEvent.click(screen.getByRole("button", { name: "Next host" }));
    await screen.findByText("Inspect Engine host 2 of 2");
    await fillHost(1, targets()[0].address);
    fireEvent.click(screen.getByRole("button", { name: "Inspect hosts" }));
    await screen.findByText(/distinct addresses and SSH host keys/);
    expect(fetch.mock.calls.every(([path]) => path.endsWith("/host-key"))).toBe(true);
    fireEvent.click(screen.getByRole("button", { name: "Start over" }));
    expect(screen.getByLabelText("Private IPv4 address")).toHaveValue("");
    expect(screen.queryByLabelText("Linux password")).toBeNull();
  });

  it("drops collected credentials on close and starts with an empty first target on reopen", async () => {
    const fetch = vi.fn(mockDiscovery); vi.stubGlobal("fetch", fetch);
    function Harness() { const [open, setOpen] = React.useState(true); return open ? <ClusterSSHOnboarding onClose={() => setOpen(false)} /> : <button onClick={() => setOpen(true)}>Reopen</button>; }
    render(<Harness />);
    await fillHost(0);
    fireEvent.click(screen.getByRole("button", { name: "Next host" }));
    await screen.findByText("Inspect Engine host 2 of 2");
    fireEvent.click(screen.getByRole("button", { name: "Close" }));
    fireEvent.click(screen.getByRole("button", { name: "Reopen" }));
    expect(screen.getByText("Inspect Engine host 1 of 2")).toBeInTheDocument();
    expect(screen.getByLabelText("Private IPv4 address")).toHaveValue("");
    expect(fetch).toHaveBeenCalledTimes(1);
  });

  it("recovers a lost submission response using the same UUID without POST replay", async () => {
    vi.spyOn(crypto, "randomUUID").mockReturnValue(requestID);
    const saved = vi.fn();
    const fetch = vi.fn((path, init) => {
      if (path.endsWith("/host-key")) return mockDiscovery(path, init);
      if (init.method === "POST") return Promise.reject(new Error("private transport details"));
      return Promise.resolve(response({ ...progress(), targets: progress().targets.slice(0, 1) }));
    }); vi.stubGlobal("fetch", fetch);
    render(<ClusterSSHOnboarding targetCount={1} onClose={vi.fn()} onOperation={saved} />);
    await fillHost(0);
    fireEvent.click(screen.getByRole("button", { name: "Inspect hosts" }));
    await screen.findByText(/Inspection complete/);
    expect(saved).toHaveBeenCalledExactlyOnceWith(requestID);
    expect(fetch.mock.calls.filter(([, init]) => init.method === "POST" && !JSON.parse(init.body).address)).toHaveLength(1);
    expect(fetch.mock.calls.at(-1)[0]).toBe(`/api/server/cluster/onboarding/operations/${requestID}`);
    expect(screen.queryByText(/private transport details/)).toBeNull();
  });

  it("keeps submission alive when its public UUID is echoed by navigation, then aborts on close", async () => {
    vi.spyOn(crypto, "randomUUID").mockReturnValue(requestID);
    const fetch = vi.fn((path, init) => path.endsWith("/host-key") ? mockDiscovery(path, init) : new Promise(() => {}));
    vi.stubGlobal("fetch", fetch);
    function Harness() {
      const [id, setID] = React.useState("");
      return <ClusterSSHOnboarding targetCount={1} initialOperationID={id} onOperation={setID} onClose={vi.fn()} />;
    }
    const view = render(<Harness />);
    await fillHost(0);
    fireEvent.click(screen.getByRole("button", { name: "Inspect hosts" }));
    await screen.findByText("Submitting approved hosts…");
    expect(fetch).toHaveBeenCalledTimes(2);
    expect(fetch.mock.calls[1][1].signal.aborted).toBe(false);
    expect(screen.getByText(`Request: ${requestID}`)).toBeInTheDocument();
    view.unmount();
    expect(fetch.mock.calls[1][1].signal.aborted).toBe(true);
  });

  it("keeps rejected submissions distinct from uncertain receipts without displaying diagnostics", async () => {
    vi.spyOn(crypto, "randomUUID").mockReturnValue(requestID);
    const fetch = vi.fn((path, init) => {
      if (path.endsWith("/host-key")) return mockDiscovery(path, init);
      return Promise.resolve(response({ message: "private server details" }, init.method === "POST" ? 409 : 404));
    }); vi.stubGlobal("fetch", fetch);
    render(<ClusterSSHOnboarding targetCount={1} onClose={vi.fn()} />);
    await fillHost(0);
    fireEvent.click(screen.getByRole("button", { name: "Inspect hosts" }));
    await screen.findByText(/Request was rejected and no inspection is recorded/);
    expect(fetch).toHaveBeenCalledTimes(3);
    expect(screen.queryByText(/private server details/)).toBeNull();
    expect(screen.getByRole("button", { name: "End inspection" })).toBeDisabled();
  });

  it("invalidates cancellation on failed status and ignores an aborted older response", async () => {
    let finishOld;
    const fetch = vi.fn().mockResolvedValueOnce(response(progress()))
      .mockImplementationOnce(() => new Promise((resolve) => { finishOld = resolve; }))
      .mockRejectedValueOnce(new Error("private status failure"));
    vi.stubGlobal("fetch", fetch);
    render(<ClusterSSHOnboarding initialOperationID={requestID} onClose={vi.fn()} />);
    await screen.findByText(/Inspection complete/);
    expect(screen.getByRole("button", { name: "End inspection" })).toBeEnabled();
    fireEvent.click(screen.getByRole("button", { name: "Refresh status" }));
    await waitFor(() => expect(fetch).toHaveBeenCalledTimes(2));
    expect(screen.getByRole("button", { name: "End inspection" })).toBeDisabled();
    fireEvent.click(screen.getByRole("button", { name: "Refresh status" }));
    await screen.findByText(/Retained results may be stale/);
    expect(fetch.mock.calls[1][1].signal.aborted).toBe(true);
    await act(async () => { finishOld(response(progress())); });
    expect(screen.getByRole("button", { name: "End inspection" })).toBeDisabled();
    expect(screen.getAllByText(/attempt 1, generation 2/)).toHaveLength(2);
    expect(screen.queryByText(/private status failure/)).toBeNull();
  });

  it.each(["success", "failure"])("ignores old cancellation %s after navigation to another operation", async (outcome) => {
    const nextID = "33333333-3333-4333-8333-333333333333";
    let complete, reject;
    const changed = vi.fn();
    const fetch = vi.fn((path) => path.endsWith("/cancel") ? new Promise((resolve, failure) => { complete = resolve; reject = failure; })
      : Promise.resolve(response({ ...progress(), operation_id: path.endsWith(nextID) ? nextID : requestID })));
    vi.stubGlobal("fetch", fetch);
    const view = render(<ClusterSSHOnboarding initialOperationID={requestID} onClose={vi.fn()} onChanged={changed} />);
    await screen.findByText(/Inspection complete/);
    fireEvent.click(screen.getByRole("button", { name: "End inspection" }));
    view.rerender(<ClusterSSHOnboarding initialOperationID={nextID} onClose={vi.fn()} onChanged={changed} />);
    await screen.findByText(`Request: ${nextID}`);
    await waitFor(() => expect(fetch.mock.calls.some(([path]) => path.endsWith(nextID))).toBe(true));
    await act(async () => outcome === "success" ? complete(response({ state: "cancelled" })) : reject(new Error("old cancel failure")));
    expect(screen.queryByText(/Cancellation is not confirmed/)).toBeNull();
    expect(screen.getByRole("button", { name: "End inspection" })).toBeEnabled();
    expect(changed).not.toHaveBeenCalled();
    expect(fetch).toHaveBeenCalledTimes(3);
  });

  it("cancels read-only inspection and reloads retained reports without resubmitting credentials", async () => {
    const fetch = vi.fn().mockResolvedValueOnce(response(progress())).mockResolvedValueOnce(response({ state: "cancelled" }))
      .mockResolvedValueOnce(response({ ...progress("cancelled"), targets: progress("cancelled").targets.map((target) => ({ ...target, state: "cancelled" })) }));
    vi.stubGlobal("fetch", fetch);
    render(<ClusterSSHOnboarding initialOperationID={requestID} onClose={vi.fn()} />);
    await screen.findByText(/Inspection complete/);
    fireEvent.click(screen.getByRole("button", { name: "End inspection" }));
    await screen.findByText(/Inspection ended/);
    expect(fetch.mock.calls[1][0]).toBe(`/api/server/cluster/operations/${requestID}/cancel`);
    expect(JSON.parse(fetch.mock.calls[1][1].body)).toEqual({ confirmation: "CANCEL OPERATION" });
    expect(screen.getByRole("button", { name: "End inspection" })).toBeDisabled();
    expect(screen.getAllByText("Temporary credentials unavailable")).toHaveLength(2);
  });

  it.each(["parent preparation", "target joined", "stale receipt"])("blocks cancellation after %s", async (mode) => {
    const value = progress();
    if (mode === "parent preparation") value.current_step = "prepare_ssh_targets";
    if (mode === "target joined") value.targets[0].state = "joined";
    const fetch = vi.fn().mockResolvedValue(response(value)); vi.stubGlobal("fetch", fetch);
    render(<ClusterSSHOnboarding initialOperationID={requestID} onClose={vi.fn()} />);
    await screen.findByText(/Inspection complete/);
    if (mode === "stale receipt") {
      vi.spyOn(Date, "now").mockReturnValue(Date.now() + 16000);
      fireEvent.click(screen.getByRole("button", { name: "End inspection" }));
    }
    expect(screen.getByRole("button", { name: "End inspection" })).toBeDisabled();
    expect(fetch).toHaveBeenCalledTimes(1);
  });

  it("aborts status requests on unmount and never sends malformed URL identity", async () => {
    const fetch = vi.fn(() => new Promise(() => {})); vi.stubGlobal("fetch", fetch);
    const view = render(<ClusterSSHOnboarding initialOperationID={requestID} onClose={vi.fn()} />);
    await waitFor(() => expect(fetch).toHaveBeenCalledTimes(1));
    view.unmount(); expect(fetch.mock.calls[0][1].signal.aborted).toBe(true);
    render(<ClusterSSHOnboarding initialOperationID="../secret" onClose={vi.fn()} />);
    expect(screen.getByText(/Invalid inspection request ID/)).toBeInTheDocument();
    expect(fetch).toHaveBeenCalledTimes(1);
    expect(screen.getByRole("button", { name: "End inspection" })).toBeDisabled();
  });

  it.each(["wrong operation", "duplicate target", "missing hostname", "invalid capacity", "missing ownership", "future attempt", "report absent"])("rejects malformed public progress: %s", (mode) => {
    const value = progress();
    if (mode === "wrong operation") value.operation_id = value.targets[0].id;
    if (mode === "duplicate target") value.targets[1].id = value.targets[0].id;
    if (mode === "missing hostname") delete value.targets[0].report.hostname;
    if (mode === "invalid capacity") value.targets[0].report.memory_kib = -1;
    if (mode === "missing ownership") value.targets[0].inspected_generation = 0;
    if (mode === "future attempt") value.targets[0].inspected_attempt = 2;
    if (mode === "report absent") delete value.targets[0].report;
    expect(validSSHInspectionProgress(value, requestID)).toBe(false);
  });
});
