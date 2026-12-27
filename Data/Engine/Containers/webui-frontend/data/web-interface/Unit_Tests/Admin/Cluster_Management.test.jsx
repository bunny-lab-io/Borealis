import React from "react";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { MemoryRouter } from "react-router-dom";

import ClusterManagement, {
  RELEASE_MENU_PROPS,
  RELEASE_SELECT_PROPS,
  buildClusterOperationDetails,
  clusterReleaseOptionsAtOrAboveBaseline,
  clusterOperationNodeLabel,
  clusterWorkerPlacement,
  clusterNodeDatabaseStatus,
  clusterNodeRolesPresentation,
  clusterNodeStatusLabel,
  clusterNodeVersionPresentation,
  compareBorealisVersions,
  formatClusterTimestamp,
  friendlyClusterOperationName,
  loadClusterManagementPageData,
} from "@/Admin/Cluster_Management.jsx";

const state = vi.hoisted(() => ({
  enabled: true,
  profileEligible: true,
  hmrState: "active",
  activeSize: 3,
  desiredSize: 3,
  clusterStatus: "Healthy",
  releases: [],
  releaseError: "",
  releaseChannel: "stable",
  lastStableRelease: "2026.08.1",
  developmentCatalog: false,
  operations: [],
  events: [],
  database: { configured_instances: 3, ready_instances: 3, fully_ready: true },
  drainedNodeID: "",
  nodes: null,
  admissions: null,
  snapshotReceivedAt: null,
  activeOperationID: "",
  pageChrome: null,
}));

vi.mock("react-router-dom", async (importOriginal) => {
  const actual = await importOriginal();
  return {
    ...actual,
    useLoaderData: () => ({
      snapshotReceivedAt: state.snapshotReceivedAt ?? Date.now(),
      cluster: {
        enabled: state.enabled,
        cluster_profile_eligible: state.profileEligible,
        status: state.clusterStatus,
        active_size: state.activeSize,
        active_operation_id: state.activeOperationID,
        desired_size: state.desiredSize,
        baseline_release: "2026.08.1",
        release_channel: state.releaseChannel,
        development_catalog_enabled: state.developmentCatalog,
        last_stable_release: state.lastStableRelease,
        k3s_version: "v1.36.3+k3s1",
        hmr: { state: state.hmrState, node_id: ["active", "restore_failed"].includes(state.hmrState) ? "11111111-1111-4111-8111-111111111111" : "" },
        leaders: {
          etcd_leader: "11111111-1111-4111-8111-111111111111",
          control_vip_owner: "11111111-1111-4111-8111-111111111111",
          edge_vip_owner: "11111111-1111-4111-8111-111111111111",
          postgres_primary: "11111111-1111-4111-8111-111111111111",
          scheduler_leader: "11111111-1111-4111-8111-111111111111",
          wireguard_owner: "11111111-1111-4111-8111-111111111111",
        },
        database: state.database,
        nodes: state.nodes ?? [
          {
            id: "11111111-1111-4111-8111-111111111111",
            node_name: "engine-1",
            membership_state: "Active",
            application_state: state.drainedNodeID === "11111111-1111-4111-8111-111111111111" ? "drained" : "active",
            roles: { control_vip_owner: true, k3s_version: "v1.36.3+k3s1" },
            probe_health: {
              startup: "passed",
              readiness: "passed",
              liveness: "passed",
              api: "passed",
              agent_path: "passed",
              database: "passed",
              scheduler: "passed",
              webui: "passed",
              wireguard: "passed",
              storage: "passed",
            },
          },
          { id: "22222222-2222-4222-8222-222222222222", node_name: "engine-2", membership_state: "Active", application_state: state.drainedNodeID === "22222222-2222-4222-8222-222222222222" ? "drained" : "active", roles: {}, probe_health: {} },
          { id: "33333333-3333-4333-8333-333333333333", node_name: "engine-3", membership_state: "Active", application_state: state.drainedNodeID === "33333333-3333-4333-8333-333333333333" ? "drained" : "active", roles: {}, probe_health: {} },
        ],
        operations: state.operations,
        admissions: state.admissions ?? [{ id: "44444444-4444-4444-8444-444444444444", node_name: "engine-4", state: "Pending Quorum" }],
      },
      releases: { releases: state.releases },
      releaseError: state.releaseError,
      events: state.events,
      eventsReceivedAt: Date.now(),
      eventError: "",
      initialError: "",
    }),
  };
});

vi.mock("@/app/hooks/useAppNotifications.js", () => ({
  useAppNotifications: () => vi.fn(),
}));

vi.mock("@/app/hooks/useRoutePageChrome.js", () => ({
  useRoutePageChrome: (value) => { state.pageChrome = value; },
}));

function renderClusterManagement(initialEntry = "/cluster-management") {
  return render(
    <MemoryRouter initialEntries={[initialEntry]}>
      <ClusterManagement />
    </MemoryRouter>
  );
}

async function openNodeActions(nodeName = "engine-1") {
  fireEvent.click(await screen.findByRole("button", { name: `${nodeName} Actions` }));
}

describe("Cluster Management", () => {
  it("opens a single Engine worker detail and counts connected Agents from worker sockets", async () => {
    const worker = (node, site, id, connected) => ({
      node_name: node, site_name: site, site_id: id, worker_guid: `worker-${id}`,
      container_name: `site-worker-${id}`, status: "running", ready: true,
      site_online_device_count: 99, task_links: [{ kind: "agent_sockets", count: connected }],
    });
    const workers = [worker("engine-1", "First Site", 1, 2), worker("engine-2", "Second Site", 2, 7)];
    vi.stubGlobal("fetch", vi.fn(async (url) => ({ ok: true, json: async () => String(url).startsWith("/api/server/workers?") ? { workers } : {} })));
    renderClusterManagement();
    fireEvent.click(screen.getByRole("tab", { name: "Nodes" }));
    const first = await screen.findByRole("button", { name: "Site Workers on engine-1: 1" });
    fireEvent.click(first);
    expect(await screen.findByText("First Site")).toBeTruthy();
    expect(screen.getByText("Active Devices")).toBeTruthy();
    expect(screen.queryByText("99")).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Site Workers on engine-2: 1" }));
    expect(await screen.findByText("Second Site")).toBeTruthy();
    expect(screen.queryByText("First Site")).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Site Workers on engine-2: 1" }));
    await waitFor(() => expect(screen.queryByText("Second Site")).toBeNull());
  });

  it("distinguishes missing placement, zero connected devices and missing worker telemetry", () => {
    const base = { status: "running", site_id: 1, worker_guid: "w1", node_name: "engine-1", ready: true };
    const placement = clusterWorkerPlacement([
      { ...base, task_links: [], site_online_device_count: 10 },
      { ...base, site_id: 2, worker_guid: "w2", ready: false, task_links: [{ kind: "agent_sockets", count: 3 }] },
      { ...base, site_id: 3, worker_guid: "draining", ready: false, docker_state: "Terminating", kubernetes_phase: "Running", connected_device_count: 2 },
      { ...base, node_name: null, worker_guid: "w3" },
      { ...base, status: "stopped", worker_guid: "old" },
      { ...base, site_id: 0, worker_guid: "manager" },
    ]);
    expect(placement.complete).toBe(false);
    expect(placement.byNode.get("engine-1").map(({ devices }) => devices)).toEqual([0, null, null]);
    expect(placement.byNode.get("engine-1")[2].state).toBe("Terminating");
  });

  afterEach(() => {
    cleanup();
    state.enabled = true;
    state.profileEligible = true;
    state.hmrState = "active";
    state.activeSize = 3;
    state.desiredSize = 3;
    state.clusterStatus = "Healthy";
    state.releases = [];
    state.releaseError = "";
    state.releaseChannel = "stable";
    state.lastStableRelease = "2026.08.1";
    state.developmentCatalog = false;
    state.operations = [];
    state.events = [];
    state.database = { configured_instances: 3, ready_instances: 3, fully_ready: true };
    state.drainedNodeID = "";
    state.nodes = null;
    state.admissions = null;
    state.snapshotReceivedAt = null;
    state.activeOperationID = "";
    state.pageChrome = null;
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
    vi.useRealTimers();
  });

  it.each(["pair", "replacement"])("opens complete %s inspection from current cluster topology", async (mode) => {
    state.activeSize = mode === "pair" ? 1 : 2;
    state.clusterStatus = mode === "pair" ? "Healthy" : "Degraded Quorum";
    state.hmrState = "inactive"; state.admissions = [];
    state.nodes = Array.from({ length: state.activeSize }, (_, i) => ({ id: `source-${i}`, membership_state: "Active", application_state: "active" }));
    renderClusterManagement();
    const action = state.pageChrome.actions.find((action) => action.id === "cluster-inspect-cohort");
    expect(action.disabled).toBe(false);
    act(() => action.onClick());
    expect(await screen.findByText(`Inspect Engine host 1 of ${mode === "pair" ? 2 : 1}`)).toBeInTheDocument();
  });

  it.each(["stale", "future timestamp", "isolation", "active operation", "drain", "admission", "database", "three members"])("blocks new inspection with %s", (mode) => {
    state.activeSize = 1; state.desiredSize = 1; state.hmrState = "inactive"; state.admissions = [];
    state.nodes = [{ id: "source", membership_state: "Active", application_state: "active" }];
    if (mode === "stale") state.snapshotReceivedAt = Date.now() - 16000;
    if (mode === "future timestamp") state.snapshotReceivedAt = Date.now() + 16000;
    if (mode === "isolation") state.hmrState = "active";
    if (mode === "active operation") state.activeOperationID = "11111111-1111-4111-8111-111111111111";
    if (mode === "drain") state.nodes[0].application_state = "drained";
    if (mode === "admission") state.admissions = [{ state: "Recovery Required" }];
    if (mode === "database") state.database.fully_ready = false;
    if (mode === "three members") { state.activeSize = 3; state.desiredSize = 3; }
    renderClusterManagement();
    const action = state.pageChrome.actions.find((action) => action.id === "cluster-inspect-cohort");
    expect(action.disabled).toBe(true);
    act(() => action.onClick());
    expect(screen.queryByText(/Inspect Engine host 1 of/)).toBeNull();
  });

  it("resumes public inspection UUID from URL without credential submission", async () => {
    const id = "11111111-1111-4111-8111-111111111111";
    const fetch = vi.fn().mockResolvedValue({ ok: false, status: 404, json: async () => ({ error: "ssh_onboarding_not_found" }) });
    vi.stubGlobal("fetch", fetch);
    renderClusterManagement(`/cluster-management?tab=overview&inspection=${id}`);
    await screen.findByText(/Submission is not recorded yet/);
    expect(fetch).toHaveBeenCalledTimes(1);
    expect(fetch.mock.calls[0][0]).toBe(`/api/server/cluster/onboarding/operations/${id}`);
    expect(fetch.mock.calls[0][1].method).toBeUndefined();
    expect(screen.getByRole("button", { name: "End inspection" })).toBeDisabled();
  });

  it("opens active inspection from header while keeping admission and generic cancellation separate", async () => {
    const id = "11111111-1111-4111-8111-111111111111";
    state.activeOperationID = id;
    state.operations = [{ id, kind: "ssh_onboarding", state: "waiting", current_step: "qualify_ssh_targets" }];
    vi.stubGlobal("fetch", vi.fn(() => new Promise(() => {})));
    renderClusterManagement("/cluster-management?tab=events");
    const action = state.pageChrome.actions.find((action) => action.id === "cluster-inspect-cohort");
    expect(action.label).toBe("View Host Inspection");
    expect(friendlyClusterOperationName(state.operations[0])).toBe("SSH Host Inspection");
    act(() => action.onClick());
    expect(await screen.findByText("Engine host inspection")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "End inspection" })).toBeDisabled();
  });

  it("keeps recorded release identity separate from report freshness and runtime verification", () => {
    const now = 1_787_770_000_000;
    const node = { release_tag: "2026.09.1.1", release_sha: "a".repeat(40), last_seen_at: now / 1000 - 10 };
    const version = clusterNodeVersionPresentation(node, [], now);
    expect(version.release).toBe("2026.09.1.1");
    expect(version.summary).toBe("Recorded · Recent report");
    expect(version.detail).toContain(`Recorded commit SHA: ${"a".repeat(40)}`);
    expect(version.detail).toContain("Runtime release identity: not freshly measured");
    expect(clusterNodeVersionPresentation({ ...node, last_seen_at: now / 1000 - 301 }, [], now).summary).toContain("Stale report");
    for (const last_seen_at of [null, undefined, 0, "bad", now / 1000 + 1]) {
      expect(clusterNodeVersionPresentation({ ...node, last_seen_at }, [], now).summary).toContain("Report time unknown");
    }
    expect(clusterNodeVersionPresentation({ ...node, release_sha: null }, [], now).summary).toContain("SHA unknown");
    expect(clusterNodeVersionPresentation({ last_seen_at: now / 1000 }, [], now).release).toBe("Unknown");
    expect(clusterNodeVersionPresentation(node, [], now, true).summary).toContain("Snapshot stale");
    expect(clusterNodeVersionPresentation({ ...node, release_tag: "2026.09.2-rc.1" }, [], now).release).toBe("2026.09.2-rc.1");
    expect(clusterNodeVersionPresentation({ ...node, release_tag: "dev-aaaaaaaaaaaa" }, [], now).release).toBe("dev-aaaaaaaaaaaa");
  });

  it("shows only applicable in-flight Engine targets without replacing recorded version", () => {
    const node = { id: "engine-1", membership_state: "Active", release_tag: "2026.09.1", release_sha: "a".repeat(40) };
    const operation = { kind: "engine_update", state: "running", target_release: "2026.09.2", target_sha: "b".repeat(40), payload: { scope: "all" } };
    for (const state of ["queued", "running", "waiting"]) {
      const version = clusterNodeVersionPresentation(node, [{ ...operation, state }]);
      expect(version.release).toBe("2026.09.1");
      expect(version.summary).toContain("Pending 2026.09.2");
      expect(version.detail).toContain(`Target commit SHA: ${"b".repeat(40)}`);
    }
    for (const state of ["failed", "cancelled", "succeeded"]) {
      expect(clusterNodeVersionPresentation(node, [{ ...operation, state }]).summary).not.toContain("Pending");
    }
    expect(clusterNodeVersionPresentation(node, [{ ...operation, kind: "k3s_update" }]).summary).not.toContain("Pending");
    expect(clusterNodeVersionPresentation({ ...node, membership_state: "Removed" }, [operation]).summary).not.toContain("Pending");
    expect(clusterNodeVersionPresentation(node, [{ ...operation, payload: { scope: "node", node_ids: ["engine-2"] } }]).summary).not.toContain("Pending");
    expect(clusterNodeVersionPresentation(node, [{ ...operation, payload: { scope: "node", node_ids: ["engine-1"] } }]).summary).toContain("Pending");
    expect(clusterNodeVersionPresentation(node, [{ ...operation, payload: { scope: "all", update_node_ids: ["engine-2"] } }]).summary).not.toContain("Pending");
    expect(clusterNodeVersionPresentation({ ...node, release_tag: operation.target_release, release_sha: operation.target_sha }, [operation]).summary).toContain("Target recorded 2026.09.2");
  });

  it("renders mixed versions and unknown identity across three node rows with full SHA tooltip", async () => {
    state.nodes = [
      { id: "node-1", node_name: "version-one", membership_state: "Active", release_tag: "2026.09.1", release_sha: "a".repeat(40) },
      { id: "node-2", node_name: "version-two", membership_state: "Active", release_tag: "2026.09.2", release_sha: "b".repeat(40) },
      { id: "node-3", node_name: "version-unknown", membership_state: "Active" },
    ];
    state.operations = [{ kind: "engine_update", state: "running", target_release: "2026.09.2", target_sha: "b".repeat(40), payload: { scope: "all" } }];
    renderClusterManagement("/cluster-management?tab=nodes");
    expect(await screen.findByText("Engine Version")).toBeInTheDocument();
    for (const [name, release] of [["version-one", "2026.09.1"], ["version-two", "2026.09.2"], ["version-unknown", "Unknown"]]) {
      const row = (await screen.findByText(name)).closest('[role="row"]');
      expect(within(row.querySelector('[col-id="engine-version"]')).getByText(release)).toBeInTheDocument();
    }
    const firstRow = screen.getByText("version-one").closest('[role="row"]');
    expect(within(firstRow).getByText(/Pending 2026.09.2/)).toBeInTheDocument();
    fireEvent.mouseOver(within(firstRow).getByText("2026.09.1"));
    expect(await screen.findByRole("tooltip")).toHaveTextContent(`Recorded commit SHA: ${"a".repeat(40)}`);
    expect(screen.getByRole("tooltip")).toHaveTextContent("not freshly measured");
  });

  it("refreshes per-node task status and clears finished or failed work back to actual node state", async () => {
    const ids = ["11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222", "33333333-3333-4333-8333-333333333333"];
    const now = Date.now() / 1000;
    state.hmrState = "inactive";
    state.nodes = ids.map((id, index) => ({ id, node_name: `engine-${index + 1}`, membership_state: "Active", application_state: "active", roles: {} }));
    state.operations = [{ id: "update", kind: "engine_update", state: "running", attempt: 1, updated_at: now,
      current_step: `node:${ids[1]}:inspect_health`, payload: { scope: "all", update_node_ids: ids } }];
    state.events = [{ id: 1, operation_id: "update", event_type: "operation_step_passed", created_at: now - 1,
      message: "Native candidate passed its health checks.", details: { step: `node:${ids[1]}:promote_candidate`, next_step: `node:${ids[1]}:inspect_health` } }];
    let poll;
    const originalInterval = window.setInterval.bind(window);
    vi.spyOn(window, "setInterval").mockImplementation((callback, delay, ...args) => {
      if (delay === 5000) { poll = callback; return 0; }
      return originalInterval(callback, delay, ...args);
    });
    vi.stubGlobal("fetch", vi.fn(async (path) => ({ ok: true, json: async () => path === "/api/server/cluster"
      ? { enabled: true, nodes: state.nodes, operations: state.operations, active_size: 3, status: "Healthy", hmr: { state: "inactive" } }
      : path === "/api/server/time" ? { utc: new Date().toISOString(), epoch: Math.floor(Date.now() / 1000) } : { events: state.events, releases: [] } })));
    renderClusterManagement("/cluster-management?tab=nodes");
    const row = (name) => screen.getByText(name).closest('[role="row"]');
    expect(await screen.findByText("engine-2")).toBeInTheDocument();
    expect(within(row("engine-1").querySelector('[col-id="node-status"]')).getByText("Active")).toBeInTheDocument();
    expect(within(row("engine-2")).getByText("Promote Candidate — passed")).toBeInTheDocument();
    expect(within(row("engine-2")).getByText("In progress · Verify workload health")).toBeInTheDocument();
    expect(within(row("engine-3")).getByText("Pending · Waiting for node turn")).toBeInTheDocument();
    expect(screen.queryByText("Native candidate passed its health checks.")).not.toBeInTheDocument();
    fireEvent.mouseOver(within(row("engine-2")).getByText("Promote Candidate — passed").closest("li"));
    expect(await screen.findByRole("tooltip")).toHaveTextContent("Native candidate passed its health checks.");
    state.operations = [{ ...state.operations[0], current_step: `node:${ids[2]}:enter_drain`, updated_at: now + 2 }];
    await act(async () => { poll(); });
    await waitFor(() => expect(within(row("engine-2")).queryByRole("list", { name: "Node task timeline" })).not.toBeInTheDocument());
    expect(within(row("engine-2").querySelector('[col-id="node-status"]')).getByText("Active")).toBeInTheDocument();
    expect(within(row("engine-3")).getByText("In progress · Enter maintenance")).toBeInTheDocument();
    state.operations = [{ ...state.operations[0], state: "failed", updated_at: now + 3 }];
    state.nodes = state.nodes.map((node, index) => index === 2 ? { ...node, application_state: "drained" } : node);
    await act(async () => { poll(); });
    await waitFor(() => expect(screen.queryByRole("list", { name: "Node task timeline" })).not.toBeInTheDocument());
    expect(within(row("engine-2").querySelector('[col-id="node-status"]')).getByText("Active")).toBeInTheDocument();
    expect(within(row("engine-3")).getByText("Drained")).toBeInTheDocument();
  });

  it("anchors soak countdown to server clock, ticks once per second and stops after clock failure", async () => {
    const serverMS = Date.parse("2026-10-28T12:00:00Z");
    let browserMS = serverMS + 6 * 60 * 60 * 1000;
    let monotonic = 100;
    vi.spyOn(Date, "now").mockImplementation(() => browserMS);
    vi.spyOn(performance, "now").mockImplementation(() => monotonic);
    let poll, tick;
    const originalInterval = window.setInterval.bind(window);
    vi.spyOn(window, "setInterval").mockImplementation((callback, delay, ...args) => {
      if (delay === 5000) { poll = callback; return 0; }
      if (delay === 1000) { tick = callback; return 0; }
      return originalInterval(callback, delay, ...args);
    });
    state.operations = [{ id: "op-soak", kind: "node_maintenance", state: "running", current_step: "minimum_ready_soak", attempt: 1, updated_at: serverMS / 1000 }];
    state.events = [{ id: 1, operation_id: "op-soak", event_type: "operation_soak_started", created_at: serverMS / 1000,
      details: { operation_id: "op-soak", attempt: 1, step: "minimum_ready_soak", run_id: "11111111-1111-4111-8111-111111111111", holder: "controller", phase: "ready",
        started_at_ms: serverMS, deadline_at_ms: serverMS + 30_000, observed_at_ms: serverMS, valid_until_ms: serverMS + 15_000 } }];
    let clockFailure = false;
    vi.stubGlobal("fetch", vi.fn(async (path) => {
      if (path === "/api/server/time" && clockFailure) throw new Error("clock unavailable");
      return { ok: true, json: async () => path === "/api/server/cluster" ? { enabled: true, operations: state.operations, nodes: [] }
        : path === "/api/server/time" ? { utc: new Date(serverMS).toISOString(), epoch: serverMS / 1000 } : { events: [], releases: [] } };
    }));
    renderClusterManagement("/cluster-management?tab=operations");
    const timeline = await screen.findByRole("list", { name: "Operation timeline" });
    fireEvent.mouseOver(within(timeline).getAllByRole("listitem").at(-1));
    expect(await screen.findByRole("tooltip")).toHaveTextContent(/Soak timing unavailable/);
    await act(async () => { poll(); });
    await waitFor(() => expect(screen.getByRole("tooltip")).toHaveTextContent("Configured soak wait: 30s remaining"));
    act(() => { browserMS += 1000; monotonic += 1000; tick(); });
    await waitFor(() => expect(screen.getByRole("tooltip")).toHaveTextContent("Configured soak wait: 29s remaining"));
    clockFailure = true;
    await act(async () => { poll(); });
    await waitFor(() => expect(screen.getByRole("tooltip")).toHaveTextContent(/Soak timing unavailable/));
    expect(screen.queryByText(/\ds remaining/)).not.toBeInTheDocument();
  });

  it.each(["failed", "hanging"])("ages retained version records during %s polling", async (failure) => {
    let now = 1_787_770_000_000;
    vi.spyOn(Date, "now").mockImplementation(() => now);
    let poll;
    const originalInterval = window.setInterval.bind(window);
    vi.spyOn(window, "setInterval").mockImplementation((callback, delay, ...args) => {
      if (delay === 5000) { poll = callback; return 0; }
      return originalInterval(callback, delay, ...args);
    });
    state.nodes = [{ id: "node-1", node_name: "version-one", membership_state: "Active", release_tag: "2026.09.1", release_sha: "a".repeat(40), last_seen_at: now / 1000 }];
    vi.stubGlobal("fetch", vi.fn(() => failure === "failed" ? Promise.reject(new Error("offline")) : new Promise(() => {})));
    renderClusterManagement("/cluster-management?tab=nodes");
    expect(await screen.findByText(/Recorded · Recent report/)).toBeInTheDocument();
    await act(async () => { now += failure === "failed" ? 5000 : 20_000; poll(); });
    expect(await screen.findByText(/Snapshot stale/)).toBeInTheDocument();
    expect(screen.getByText("2026.09.1")).toBeInTheDocument();
    const nextRelease = failure === "hanging" ? "2026.09.1" : "2026.09.2";
    vi.stubGlobal("fetch", vi.fn(async (path) => ({ ok: true, json: async () => String(path) === "/api/server/cluster" ? {
      enabled: true, nodes: [{ ...state.nodes[0], release_tag: nextRelease, release_sha: "b".repeat(40) }], operations: [],
    } : { releases: [], events: [] } })));
    await act(async () => { now += 5000; poll(); });
    expect(await screen.findByText(nextRelease)).toBeInTheDocument();
    expect(screen.getByText(/Recorded · Recent report/)).toBeInTheDocument();
    expect(screen.queryByText(/Snapshot stale/)).not.toBeInTheDocument();
    fireEvent.mouseOver(screen.getByText(nextRelease));
    expect(await screen.findByRole("tooltip")).toHaveTextContent(`Recorded commit SHA: ${"b".repeat(40)}`);
    // Same tag, report time and visible status: only the tooltip SHA changes.
    vi.stubGlobal("fetch", vi.fn(async (path) => ({ ok: true, json: async () => String(path) === "/api/server/cluster" ? {
      enabled: true, nodes: [{ ...state.nodes[0], release_tag: nextRelease, release_sha: "c".repeat(40) }], operations: [],
    } : { releases: [], events: [] } })));
    await act(async () => { now += 5000; poll(); });
    fireEvent.mouseOver(screen.getByText(nextRelease));
    await waitFor(() => expect(screen.getByRole("tooltip")).toHaveTextContent(`Recorded commit SHA: ${"c".repeat(40)}`));
  });

  it("receives node snapshots before slow catalog/history and does not redate them later", async () => {
    let now = 1_787_770_000_000;
    vi.spyOn(Date, "now").mockImplementation(() => now);
    let poll;
    const originalInterval = window.setInterval.bind(window);
    vi.spyOn(window, "setInterval").mockImplementation((callback, delay, ...args) => {
      if (delay === 5000) { poll = callback; return 0; }
      return originalInterval(callback, delay, ...args);
    });
    state.nodes = [{ id: "node-1", node_name: "version-one", membership_state: "Active", release_tag: "2026.09.1", release_sha: "a".repeat(40), last_seen_at: now / 1000 }];
    let requests = 0;
    const auxiliary = [];
    vi.stubGlobal("fetch", vi.fn((path) => {
      if (path === "/api/server/cluster") {
        requests += 1;
        if (requests > 1) return new Promise(() => {});
        return Promise.resolve({ ok: true, json: async () => ({ enabled: true, nodes: [{ ...state.nodes[0], release_tag: "2026.09.2" }], operations: [] }) });
      }
      return new Promise((resolve) => auxiliary.push(resolve));
    }));
    renderClusterManagement("/cluster-management?tab=nodes");
    expect(await screen.findByText("2026.09.1")).toBeInTheDocument();
    await act(async () => { now += 5000; poll(); });
    expect(await screen.findByText("2026.09.2")).toBeInTheDocument();
    expect(screen.getByText(/Recorded · Recent report/)).toBeInTheDocument();
    await act(async () => { now += 20_000; poll(); });
    expect(await screen.findByText(/Snapshot stale/)).toBeInTheDocument();
    await act(async () => { auxiliary.forEach((resolve) => resolve({ ok: true, json: async () => ({ releases: [], events: [] }) })); });
    expect(screen.getByText(/Snapshot stale/)).toBeInTheDocument();
  });

  it.each(["failure", "success"])("ignores older polling %s after newer snapshot arrives", async (completion) => {
    let now = 1_787_770_000_000;
    vi.spyOn(Date, "now").mockImplementation(() => now);
    let poll;
    const originalInterval = window.setInterval.bind(window);
    vi.spyOn(window, "setInterval").mockImplementation((callback, delay, ...args) => {
      if (delay === 5000) { poll = callback; return 0; }
      return originalInterval(callback, delay, ...args);
    });
    state.nodes = [{ id: "node-1", node_name: "version-one", membership_state: "Active", release_tag: "2026.09.1", release_sha: "a".repeat(40), last_seen_at: now / 1000 }];
    const pending = [];
    const response = (release) => ({ ok: true, json: async () => ({ enabled: true, nodes: [{ ...state.nodes[0], release_tag: release }], operations: [] }) });
    vi.stubGlobal("fetch", vi.fn((path) => path === "/api/server/cluster"
      ? new Promise((resolve, reject) => pending.push({ resolve, reject }))
      : Promise.resolve({ ok: true, json: async () => ({ releases: [], events: [] }) })));
    renderClusterManagement("/cluster-management?tab=nodes");
    expect(await screen.findByText("2026.09.1")).toBeInTheDocument();
    await act(async () => { now += 5000; poll(); });
    await act(async () => { now += 5000; poll(); });
    await act(async () => { pending[1].resolve(response("2026.09.2")); });
    expect(await screen.findByText("2026.09.2")).toBeInTheDocument();
    await act(async () => { completion === "failure" ? pending[0].reject(new Error("old failure")) : pending[0].resolve(response("2026.09.1")); });
    expect(screen.getByText("2026.09.2")).toBeInTheDocument();
    expect(screen.getByText(/Recorded · Recent report/)).toBeInTheDocument();
    expect(screen.queryByText(/Snapshot stale/)).not.toBeInTheDocument();
  });

  it("advances snapshots when responses consistently exceed polling interval", async () => {
    let now = 1_787_770_000_000;
    vi.spyOn(Date, "now").mockImplementation(() => now);
    let poll;
    const originalInterval = window.setInterval.bind(window);
    vi.spyOn(window, "setInterval").mockImplementation((callback, delay, ...args) => {
      if (delay === 5000) { poll = callback; return 0; }
      return originalInterval(callback, delay, ...args);
    });
    state.nodes = [{ id: "node-1", node_name: "version-one", membership_state: "Active", release_tag: "2026.09.1", release_sha: "a".repeat(40), last_seen_at: now / 1000 }];
    const pending = [];
    const response = (release) => ({ ok: true, json: async () => ({ enabled: true, nodes: [{ ...state.nodes[0], release_tag: release }], operations: [] }) });
    vi.stubGlobal("fetch", vi.fn((path) => path === "/api/server/cluster"
      ? new Promise((resolve) => pending.push(resolve))
      : Promise.resolve({ ok: true, json: async () => ({ releases: [], events: [] }) })));
    renderClusterManagement("/cluster-management?tab=nodes");
    expect(await screen.findByText("2026.09.1")).toBeInTheDocument();
    await act(async () => { now += 5000; poll(); });
    await act(async () => { now += 5000; poll(); });
    await act(async () => { now += 1000; pending[0](response("2026.09.2")); });
    expect(await screen.findByText("2026.09.2")).toBeInTheDocument();
    await act(async () => { now += 4000; poll(); });
    await act(async () => { now += 1000; pending[1](response("2026.09.3")); });
    expect(await screen.findByText("2026.09.3")).toBeInTheDocument();
    expect(screen.getByText(/Recorded · Recent report/)).toBeInTheDocument();
  });

  it("marks retained health and membership as historical after a failed poll and clears the warning on recovery", async () => {
    let poll;
    const originalInterval = window.setInterval.bind(window);
    vi.spyOn(window, "setInterval").mockImplementation((callback, delay, ...args) => {
      if (delay === 5000) { poll = callback; return 0; }
      return originalInterval(callback, delay, ...args);
    });
    let online = false;
    vi.stubGlobal("fetch", vi.fn(async (path) => {
      if (path === "/api/server/cluster") {
        if (!online) throw new Error("connection timed out");
        return { ok: true, json: async () => ({ status: "Degraded Quorum", active_size: 2, desired_size: 3 }) };
      }
      return { ok: true, json: async () => ({ releases: [], events: [] }) };
    }));
    renderClusterManagement("/cluster-management?tab=overview");
    expect(screen.getByText("Healthy")).toBeInTheDocument();
    await act(async () => { await poll(); });
    expect(await screen.findByText(/Last cluster update received/)).toBeInTheDocument();
    expect(screen.queryByText("Healthy")).not.toBeInTheDocument();
    expect(screen.getByText("Current status unavailable")).toBeInTheDocument();
    expect(screen.getByText("3 / 3")).toBeInTheDocument();
    online = true;
    await act(async () => { await poll(); });
    expect(await screen.findByText("2 / 3")).toBeInTheDocument();
    expect(screen.getByText("Degraded Quorum")).toBeInTheDocument();
    expect(screen.queryByText(/Last cluster update received/)).not.toBeInTheDocument();
  });

  it("preserves loader snapshot receipt time across delayed auxiliary hydration", async () => {
    const receivedAt = 1_787_770_000_000;
    let now = receivedAt;
    vi.spyOn(Date, "now").mockImplementation(() => now);
    const node = { id: "node-1", node_name: "version-one", membership_state: "Active", release_tag: "2026.09.1", release_sha: "a".repeat(40), last_seen_at: receivedAt / 1000 };
    const auxiliary = [];
    const jsonResponse = (body) => new Response(JSON.stringify(body), { headers: { "Content-Type": "application/json" } });
    vi.stubGlobal("fetch", vi.fn((input) => {
      const path = new URL(String(input), "http://borealis.local").pathname;
      if (path === "/api/bootstrap/state") return Promise.resolve(jsonResponse({ phase: "login_required" }));
      if (path === "/api/auth/me") return Promise.resolve(jsonResponse({ username: "operator", role: "Admin" }));
      if (path === "/api/server/cluster") return Promise.resolve(jsonResponse({ enabled: true, nodes: [node], operations: [] }));
      return new Promise((resolve) => auxiliary.push(resolve));
    }));
    const loading = loadClusterManagementPageData(new Request("http://borealis.local/cluster-management?tab=nodes"));
    await waitFor(() => expect(auxiliary).toHaveLength(2));
    now += 60_000;
    auxiliary.forEach((resolve) => resolve(jsonResponse({ releases: [], events: [] })));
    const data = await loading;
    expect(data.snapshotReceivedAt).toBe(receivedAt);
    state.nodes = data.cluster.nodes;
    state.snapshotReceivedAt = data.snapshotReceivedAt;
    renderClusterManagement("/cluster-management?tab=nodes");
    expect(await screen.findByText(/Snapshot stale/)).toBeInTheDocument();
    expect(screen.getByText("2026.09.1")).toBeInTheDocument();
  });

  it("accepts independent catalog/history completions while newer snapshots fail", async () => {
    let poll;
    const originalInterval = window.setInterval.bind(window);
    vi.spyOn(window, "setInterval").mockImplementation((callback, delay, ...args) => {
      if (delay === 5000) { poll = callback; return 0; }
      return originalInterval(callback, delay, ...args);
    });
    state.hmrState = "inactive";
    const operationID = "11111111-1111-4111-8111-111111111199";
    state.operations = [{ id: operationID, kind: "engine_update", current_step: "preflight", state: "running", created_at: 1_787_770_000 }];
    const catalogs = [];
    const histories = [];
    vi.stubGlobal("fetch", vi.fn((path) => {
      if (path === "/api/server/cluster") return Promise.reject(new Error("snapshot offline"));
      return new Promise((resolve) => (String(path).includes("/releases") ? catalogs : histories).push(resolve));
    }));
    renderClusterManagement("/cluster-management?tab=operations");
    await act(async () => { poll(); });
    await act(async () => { poll(); });
    // Generation 2 snapshot failed; generation 1 history still completes independently.
    await act(async () => { histories[0]({ ok: true, json: async () => ({ events: [{ id: 42, operation_id: operationID, event_type: "operation_step_passed", message: "History arrived while snapshots were offline", state: "running", created_at: 1_787_770_010 }] }) }); });
    fireEvent.mouseOver((await screen.findByText("Operation step passed")).closest("li"));
    expect(await screen.findByRole("tooltip")).toHaveTextContent("History arrived while snapshots were offline");
    await act(async () => { catalogs[0]({ ok: true, json: async () => ({ releases: [{ tag: "2026.09.2", channel: "stable", selectable: true }] }) }); });
    fireEvent.click(screen.getByRole("tab", { name: "Maintenance" }));
    fireEvent.mouseDown(screen.getByRole("combobox", { name: "Target Engine Version" }));
    expect(await screen.findByRole("option", { name: /2026\.09\.2 is compatible/ })).toBeInTheDocument();
  });

  it("cancels only pending admissions and exposes retained-target renewal", async () => {
    state.hmrState = "inactive";
    state.activeSize = 1;
    state.admissions = [
      { id: "44444444-4444-4444-8444-444444444444", node_name: "engine-4", state: "Pending Quorum" },
      { id: "55555555-5555-4555-8555-555555555555", node_name: "engine-5", state: "Recovery Required" },
    ];
    const fetchMock = vi.fn(async (path, options = {}) => {
      if (options.method === "POST") return { ok: true, json: async () => ({ state: "Cancelled" }) };
      if (String(path).endsWith("/releases")) return { ok: true, json: async () => ({ releases: [] }) };
      if (String(path).includes("/events")) return { ok: true, json: async () => ({ events: [] }) };
      return { ok: true, json: async () => ({ enabled: true, admissions: state.admissions, nodes: [], operations: [] }) };
    });
    vi.stubGlobal("fetch", fetchMock);
    renderClusterManagement("/cluster-management?tab=maintenance");
    expect(screen.getAllByRole("button", { name: "Cancel Admission" })).toHaveLength(1);
    expect(screen.getByRole("button", { name: "Renew Invitation" })).toBeEnabled();
    expect(screen.getByText(/Node identity retained/)).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Cancel Admission" }));
    await waitFor(() => expect(fetchMock).toHaveBeenCalledWith(
      "/api/server/cluster/admissions/44444444-4444-4444-8444-444444444444/cancel",
      expect.objectContaining({ method: "POST", body: JSON.stringify({ confirmation: "CANCEL ADMISSION" }) })
    ));
  });

  it.each(["failed", "cancelled"])("offers retry for retained %s admission operations without unsafe cancellation", async (operationState) => {
    state.operations = [
      { id: "44444444-4444-4444-8444-444444444444", kind: "membership_admit", state: "queued", current_step: "preflight", created_at: 1787770000 },
      { id: "55555555-5555-4555-8555-555555555555", kind: "membership_admit", state: operationState, current_step: "apply_membership", created_at: 1787770001 },
    ];
    renderClusterManagement("/cluster-management?tab=operations");
    expect(await screen.findByRole("button", { name: "Retry" })).toBeEnabled();
    expect(screen.queryByRole("button", { name: "Cancel" })).not.toBeInTheDocument();
  });

  it("shows blocked paired admission without offering a new execution", async () => {
    const id = "11111111-1111-4111-8111-111111111111";
    state.operations = [{ id, kind: "ssh_onboarding", state: "running", attempt: 1, updated_at: 102, current_step: "apply_membership" }];
    state.events = [{ id: 2, operation_id: id, event_type: "ssh_prepared_admission_blocked", created_at: 102,
      state: "running", details: { attempt: 1, step: "apply_membership", custody: "original_cohort_reserved" } }];
    renderClusterManagement("/cluster-management?tab=operations");
    expect(await screen.findByText("Blocked")).toBeVisible();
    expect(screen.getByText(/Keep the Engines online/)).toBeVisible();
    expect(screen.queryByRole("button", { name: /^(Retry|Cancel)$/ })).toBeNull();
  });

  it("distinguishes an automatic outage from manual maintenance in Cluster Events", async () => {
    const recovery = {
      version: 2, origin: "automatic", operation_id: "op-03", node_id: "engine-3",
      detected_at: 1798046022, recovery_deadline: 1798046322, phase: "recovering",
    };
    const operation = {
      kind: "node_maintenance", id: recovery.operation_id, target_node_id: recovery.node_id,
      state: "waiting", current_step: "await_original_engine", updated_at: recovery.detected_at,
      payload: { action: "enter", automatic_recovery: recovery },
    };
    state.operations = [operation];
    expect(friendlyClusterOperationName(operation)).toBe("Automatic Engine Recovery");
    renderClusterManagement("/cluster-management?tab=operations");
    expect(await screen.findByText("Automatic Engine Recovery")).toBeTruthy();
    expect(screen.getByText(/Waiting for the original Engine/)).toBeTruthy();
    expect(screen.getByText(/Initial recovery deadline/).textContent).toContain(formatClusterTimestamp(recovery.recovery_deadline));
    expect(screen.queryByText("Maintenance Mode Enabled")).toBeNull();
    const unrelated = { ...operation, target_node_id: "another" };
    expect(friendlyClusterOperationName(unrelated)).toBe("Maintenance origin unverified");
    expect(buildClusterOperationDetails(unrelated).recovery).toBe("");
    const blocked = { ...operation, current_step: "original_repair_requires_attention" };
    expect(buildClusterOperationDetails(blocked).recovery).toContain("Operator action required");
    expect(buildClusterOperationDetails({ ...blocked, state: "succeeded" }).recovery).not.toContain("Operator action");
    expect(buildClusterOperationDetails({ ...operation, superseded_by: "next" }).recovery).not.toContain("Waiting");
  });

  it.each([
    ["original_repair_readback_required", "Startup state is unknown. Keep this Engine fenced and inspect it."],
    ["original_repair_requires_attention", "Use Copy details to identify the failed repair step."],
  ])("shows operator guidance only for the affected automatic repair (%s)", async (step, guidance) => {
    const operation = {
      id: "op-03", kind: "node_maintenance", target_node_id: "engine-3",
      state: "waiting", current_step: step, updated_at: 1798046323,
      payload: { action: "enter", automatic_recovery: {
        version: 2, origin: "automatic", operation_id: "op-03", node_id: "engine-3",
        detected_at: 1798046022, recovery_deadline: 1798046322,
      } },
    };
    state.operations = [operation];
    renderClusterManagement("/cluster-management?tab=operations");
    const notice = await screen.findByText(/Operator action required/);
    expect(notice).toHaveTextContent(guidance);
    expect(notice).toHaveTextContent(/Initial recovery deadline/);
    for (const patch of [
      { state: "succeeded" }, { superseded_by: "next" }, { id: "other" },
      { target_node_id: "other" }, { payload: { action: "enter" } },
    ]) {
      expect(buildClusterOperationDetails({ ...operation, ...patch }).recovery).not.toContain("Operator action");
    }
  });

  it("formats operator-facing node and operation labels", () => {
    expect(clusterNodeStatusLabel({ membership_state: "Active", application_state: "drained" })).toBe("Drained");
    expect(clusterNodeStatusLabel({ membership_state: "Active", application_state: "active", cordoned: true })).toBe("Active / Cordoned");
    expect(friendlyClusterOperationName({ kind: "node_maintenance", payload: { action: "enter" } })).toBe("Maintenance Mode Enabled");
    expect(friendlyClusterOperationName({ kind: "node_maintenance", payload: { action: "exit" } })).toBe("Maintenance Mode Disabled");
    expect(friendlyClusterOperationName({ kind: "restore_refresh" })).toBe("Backup Restore Runtime Refresh");
    expect(friendlyClusterOperationName({ kind: "hmr_start" })).toBe("Cluster-Wide Node Isolation Enabled");
    expect(friendlyClusterOperationName({ kind: "hmr_exit" })).toBe("Cluster-Wide Node Isolation Disabled");
    expect(formatClusterTimestamp(1_787_770_000)).toMatch(/^\d{2}\/\d{2}\/\d{4} @ \d{2}:\d{2}:\d{2}$/);
  });

  it("separates database state from role ownership", () => {
    const primaryID = "11111111-1111-4111-8111-111111111111";
    const healthyDatabase = { configured_instances: 3, ready_instances: 3, fully_ready: true };
    expect(clusterNodeDatabaseStatus({ id: primaryID, membership_state: "Active", roles: {} }, primaryID, healthyDatabase, 3)).toBe("Active");
    expect(clusterNodeDatabaseStatus({ id: "22222222-2222-4222-8222-222222222222", membership_state: "Active", roles: {} }, primaryID, healthyDatabase, 3)).toBe("Replica Healthy");
    expect(clusterNodeDatabaseStatus({ id: "22222222-2222-4222-8222-222222222222", membership_state: "Active", roles: {} }, primaryID, { ...healthyDatabase, ready_instances: 2, fully_ready: false }, 3)).toBe("Not Ready");
    expect(clusterNodeDatabaseStatus({ id: "33333333-3333-4333-8333-333333333333", membership_state: "Removed", roles: {} }, primaryID, healthyDatabase, 3)).toBe("Not Active");
    expect(clusterNodeRolesPresentation({ roles: { edge_vip_owner: true, postgres_primary: true } })).toMatchObject({
      ownershipLabels: ["Cluster Virtual IP Owner"],
      label: "Cluster Virtual IP Owner",
    });
  });

  it("orders monthly revisions and hotfixes while hiding older release options", () => {
    expect(compareBorealisVersions("2026.08.7", "2026.08.7")).toBe(0);
    expect(compareBorealisVersions("2026.08.7.1", "2026.08.7")).toBe(1);
    expect(compareBorealisVersions("2026.09.1", "2026.08.99.9")).toBe(1);
    expect(compareBorealisVersions("2026.08.6", "2026.08.7")).toBe(-1);
    expect(compareBorealisVersions("2026.08.7-rc.1", "2026.08.7-rc.2")).toBe(-1);
    expect(compareBorealisVersions("2026.08.7-rc.2", "2026.08.7")).toBe(-1);
    expect(compareBorealisVersions("v2026.08.8", "2026.08.7")).toBeNull();

    const releases = [
      { tag: "2026.08.6", selectable: true },
      { tag: "2026.08.7", selectable: true },
      { tag: "2026.08.7.1", selectable: true },
      { tag: "2026.08.8", selectable: false, reason: "K3s baseline mismatch" },
      { tag: "2026.08.8-rc.1", channel: "qualification", selectable: true },
    ];
    expect(clusterReleaseOptionsAtOrAboveBaseline(releases, "2026.08.7").map((release) => release.tag)).toEqual([
      "2026.08.7",
      "2026.08.7.1",
      "2026.08.8",
    ]);
    expect(clusterReleaseOptionsAtOrAboveBaseline(releases, "dev-fedcba987654").map((release) => release.tag)).toEqual([
      "2026.08.6",
      "2026.08.7",
      "2026.08.7.1",
    ]);
    expect(clusterReleaseOptionsAtOrAboveBaseline(releases, "2026.08.7", "qualification").map((release) => release.tag)).toEqual([
      "2026.08.8-rc.1",
    ]);
  });

  it("resolves operation hostnames and redacts copied lifecycle details", () => {
    const operation = {
      id: "11111111-1111-4111-8111-111111111199",
      kind: "membership_admit",
      state: "running",
      current_step: "apply_membership",
      attempt: 1,
      payload: { admission_ids: ["44444444-4444-4444-8444-444444444444"], invite_bundle: "temporary-secret" },
    };
    const events = [{
      id: 42,
      event_type: "operation_step_passed",
      state: "running",
      message: "Kubernetes membership applied; node conformance started.",
      details: { next_step: "wait_node_conformance", token: "temporary-secret" },
    }];
    const nodeLabel = clusterOperationNodeLabel(
      operation,
      [],
      [{ id: "44444444-4444-4444-8444-444444444444", node_name: "engine-4" }],
      events
    );
    const details = buildClusterOperationDetails(operation, events, nodeLabel);

    expect(nodeLabel).toBe("engine-4");
    expect(details.summary).toBe("Kubernetes membership applied; node conformance started.");
    expect(details.copyText).toContain("operation_step_passed");
    expect(details.copyText).toContain("wait_node_conformance");
    expect(details.copyText).toContain("[redacted]");
    expect(details.copyText).not.toContain("temporary-secret");
  });

  it("shows role ownership and five management views without duplicate isolation warning", () => {
    renderClusterManagement();

    for (const tab of ["Overview", "Nodes", "Database", "Cluster Events", "Maintenance"]) {
      expect(screen.getByRole("tab", { name: tab })).toBeInTheDocument();
    }
    expect(screen.queryByRole("tab", { name: "Updates" })).not.toBeInTheDocument();
    expect(screen.queryByText(/Cluster-Wide Node Isolation active/)).not.toBeInTheDocument();
    expect(screen.getByText("etcd leader")).toBeInTheDocument();
    expect(screen.getByText("WireGuard owner")).toBeInTheDocument();
    expect(screen.getAllByText("engine-1").length).toBeGreaterThan(1);
  });

  it("labels isolation recovery and explains monthly revision and hotfix versions", async () => {
    state.hmrState = "inactive";
    renderClusterManagement();
    fireEvent.click(screen.getByRole("tab", { name: "Maintenance" }));

    expect(screen.getByText("Cluster-Wide Node Isolation")).toBeInTheDocument();
    expect(screen.queryByRole("combobox", { name: "Isolated Node" })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Enable Isolation" })).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Disable Isolation" })).toBeDisabled();
    expect(screen.getByText(/New clustered HMR entry is disabled/)).toBeInTheDocument();
    expect(screen.getByText(/published, non-prerelease GitHub releases/)).toBeInTheDocument();
    expect(screen.getByText(/YYYY\.MM\.REVISION for normal monthly releases/)).toBeInTheDocument();
    expect(screen.getByText(/YYYY\.MM\.REVISION\.HOTFIX for focused corrections/)).toBeInTheDocument();
    expect(screen.getByRole("combobox", { name: "Target Engine Version" })).toBeInTheDocument();
    expect(screen.getByText(/Older versions are not shown/)).toBeInTheDocument();

    fireEvent.mouseOver(screen.getByRole("button", { name: "Borealis version format" }));
    expect(await screen.findByRole("tooltip")).toHaveTextContent(/REVISION counts published updates within that month/);
  });

  it("renders node status, identity, database, role, probe, and action columns", async () => {
    // Keep the fixture's snapshot in place while hovering the grid cell.
    // Tooltip delays still run on the real clock.
    vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
    renderClusterManagement();
    fireEvent.click(screen.getByRole("tab", { name: "Nodes" }));

    for (const column of ["Status", "Node", "IP Address", "Database", "Roles", "Health Probes", "Actions"]) {
      expect(await screen.findByRole("columnheader", { name: column })).toBeInTheDocument();
    }
    expect(await screen.findAllByText("Active", { selector: '[col-id="node-status"] span' })).toHaveLength(3);
    expect(screen.getByText("Cluster Virtual IP Owner")).toBeInTheDocument();
    const activeDatabaseLink = screen.getByRole("button", { name: "Active" });
    expect(activeDatabaseLink).toHaveStyle({ color: "#58a6ff", fontWeight: "500", textDecoration: "none" });
    expect(screen.getAllByText("Replica Healthy")).toHaveLength(2);
    expect(screen.queryByText(/PostgreSQL \(/)).not.toBeInTheDocument();
    expect(screen.getByText("10/10 Passed")).toBeInTheDocument();
    fireEvent.mouseOver(screen.getByText("10/10 Passed"));
    const tooltip = await screen.findByRole("tooltip");
    expect(within(tooltip).getByText("Scheduler", { selector: "strong" }).parentElement).toHaveTextContent(/^Scheduler: Passed$/);
    expect(within(tooltip).getByText("Agent heartbeat API rejects unauthenticated requests (401)", { selector: "strong" }).parentElement).toHaveTextContent(/: Passed$/);
    expect(within(tooltip).getByText("Wireguard", { selector: "strong" }).parentElement).toHaveTextContent(/^Wireguard: Passed$/);
    expect(screen.queryByText(/k3s version/i)).not.toBeInTheDocument();

    fireEvent.click(activeDatabaseLink);
    expect(screen.getByRole("tab", { name: "Database" })).toHaveAttribute("aria-selected", "true");
  });

  it("shows only role-matched recorded results and marks a retained snapshot stale", () => {
    const node = { membership_state: "Active", application_state: "active", last_seen_at: Date.now() / 1000,
      roles: { scheduler_leader: true, wireguard_owner: true, edge_vip_owner: true, control_vip_owner: true, etcd_leader: true },
      probe_health: { scheduler: "failed", wireguard: "passed", service: "passed", database: "passed" } };
    expect(clusterNodeRolesPresentation(node).observations).toEqual([
      { label: "Scheduler Leader", health: "Last probe failed" }, { label: "WireGuard Owner", health: "Last probe passed" },
      { label: "Cluster Virtual IP Owner", health: "Unknown" }, { label: "etcd Leader", health: "Unknown" },
    ]);
    expect(clusterNodeRolesPresentation(node, true).observations.every(({ health }) => health === "Stale snapshot")).toBe(true);
    expect(clusterNodeRolesPresentation({ ...node, probe_health: {} }).observations.every(({ health }) => health === "Unknown")).toBe(true);
    expect(clusterNodeStatusLabel({ membership_state: "Joining", application_state: "drained" })).toBe("Joining / Drained");
    expect(clusterNodeStatusLabel({ membership_state: "Active" })).toBe("Active / Unknown");
  });

  it("explains empty node inventory when Cluster Management is not enabled", async () => {
    state.nodes = [];
    renderClusterManagement("/cluster-management?tab=nodes");

    expect(await screen.findByText("Borealis Cluster Management Not Enabled on this Node")).toBeInTheDocument();
  });

  it.each([1, 3])("offers no new HMR entry on %i-node clusters", (size) => {
    state.hmrState = "inactive";
    state.activeSize = size;
    state.desiredSize = size;
    renderClusterManagement("/cluster-management?tab=maintenance");
    expect(screen.queryByRole("button", { name: "Enable Isolation" })).not.toBeInTheDocument();
    expect(screen.queryByRole("combobox", { name: "Isolated Node" })).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Disable Isolation" })).toBeDisabled();
  });

  it.each(["active", "restore_failed"])("restores existing %s isolation through unchanged exit contract", async (hmrState) => {
    state.hmrState = hmrState;
    const fetchMock = vi.fn(async (path, options = {}) => {
      if (options.method === "POST") return { ok: true, status: 202, json: async () => ({ operation_id: "44444444-4444-4444-8444-444444444444" }) };
      if (String(path).endsWith("/releases")) return { ok: true, json: async () => ({ releases: [] }) };
      if (String(path).includes("/events")) return { ok: true, json: async () => ({ events: [] }) };
      return { ok: true, json: async () => ({ enabled: true, hmr: { state: "restoring" }, nodes: [], operations: [] }) };
    });
    vi.stubGlobal("fetch", fetchMock);
    renderClusterManagement("/cluster-management?tab=maintenance");
    expect(screen.getByText("Isolated node: engine-1")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Disable Isolation" }));
    fireEvent.change(screen.getByLabelText("Typed confirmation"), { target: { value: "EXIT HMR" } });
    fireEvent.click(screen.getByRole("button", { name: "Submit" }));
    await waitFor(() => expect(fetchMock).toHaveBeenCalledWith(
      "/api/server/cluster/hmr/exit",
      expect.objectContaining({ method: "POST", body: JSON.stringify({ confirmation: "EXIT HMR" }) }),
    ));
    expect(fetchMock.mock.calls.some(([path]) => String(path).endsWith("/hmr/start"))).toBe(false);
  });

  it("explains the hardware floor on a standalone-only profile", () => {
    state.enabled = false;
    state.profileEligible = false;
    renderClusterManagement("/cluster-management?tab=maintenance");
    expect(screen.getByRole("button", { name: "Enable Cluster" })).toBeDisabled();
    expect(screen.getByText(/46.86 GB of guest-visible RAM/)).toBeInTheDocument();
  });

  it.each([
    "Unlock Aegis on the original Engine.",
    "GitHub rejected the token.",
    "GitHub denied access to the selected release or source.",
    "GitHub API quota is exhausted. Retry after 2030-01-01T00:00:00Z",
  ])("keeps the conversion dialog actionable after rejection: %s", async (message) => {
    state.enabled = false;
    state.hmrState = "inactive";
    const fetchMock = vi.fn(async (path, options = {}) => {
      if (options.method === "POST") {
        return { ok: false, status: 409, json: async () => ({ error: "cluster_github_credential_blocked", message }) };
      }
      return { ok: true, json: async () => ({ enabled: false, cluster_profile_eligible: true, active_size: 1, nodes: [], operations: [] }) };
    });
    vi.stubGlobal("fetch", fetchMock);
    renderClusterManagement("/cluster-management?tab=maintenance");
    fireEvent.click(screen.getByRole("button", { name: "Enable Cluster" }));
    const dialog = within(screen.getByRole("dialog"));
    fireEvent.change(dialog.getByLabelText("Cluster Virtual IP"), { target: { value: "192.168.3.249" } });
    fireEvent.click(dialog.getByRole("button", { name: "Enable Cluster" }));
    expect(await dialog.findByText(message)).toBeInTheDocument();
    expect(dialog.getByRole("link", { name: /GitHub API Token/ })).toHaveAttribute("href", "/credentials");
    expect(fetchMock.mock.calls.filter(([, init]) => init?.method === "POST").map(([path]) => path)).toEqual(["/api/server/cluster/enable"]);
  });

  it("enables clustering with one private Cluster Virtual IP", async () => {
    state.enabled = false;
    state.hmrState = "inactive";
    const fetchMock = vi.fn(async (path, options = {}) => {
      if (options.method === "POST") {
        return { ok: true, status: 202, json: async () => ({ operation_id: "44444444-4444-4444-8444-444444444444" }) };
      }
      if (String(path).endsWith("/releases")) return { ok: true, json: async () => ({ releases: [] }) };
      if (String(path).includes("/events")) return { ok: true, json: async () => ({ events: [] }) };
      return { ok: true, json: async () => ({ enabled: false, cluster_profile_eligible: true, active_size: 1, hmr: { state: "inactive" }, nodes: [], operations: [] }) };
    });
    vi.stubGlobal("fetch", fetchMock);
    renderClusterManagement("/cluster-management?tab=maintenance");

    const content = screen.getByRole("region", { name: "Cluster management content" });
    expect(content).toHaveStyle({ overflowY: "auto" });
    expect(within(content).getAllByRole("heading")[0]).toHaveTextContent("Enable cluster mode");
    fireEvent.click(screen.getByRole("button", { name: "Enable Cluster" }));
    const enableDialog = screen.getByRole("dialog");
    expect(within(enableDialog).getByText("Enable cluster")).toBeInTheDocument();
    expect(within(enableDialog).getByRole("link", { name: /GitHub API Token/ })).toHaveAttribute("href", "/credentials");
    expect(within(enableDialog).getByText("Set address shared by K3s API, ingress, and WireGuard.")).toBeInTheDocument();
    expect(screen.getByLabelText("Cluster Virtual IP")).toBeInTheDocument();
    for (const removedField of ["Control-plane VIP", "Borealis edge VIP", "Current node management IPv4", "Current node name", "Architecture"]) {
      expect(screen.queryByLabelText(removedField)).not.toBeInTheDocument();
    }
    expect(screen.queryByLabelText("Typed confirmation")).not.toBeInTheDocument();
    fireEvent.change(screen.getByLabelText("Cluster Virtual IP"), { target: { value: "8.8.8.8" } });
    fireEvent.click(within(enableDialog).getByRole("button", { name: "Enable Cluster" }));
    expect(screen.getByText("Valid private Cluster Virtual IP required.")).toBeInTheDocument();
    expect(fetchMock.mock.calls.some(([, options]) => options?.method === "POST")).toBe(false);

    fireEvent.change(screen.getByLabelText("Cluster Virtual IP"), { target: { value: "192.168.3.249" } });
    fireEvent.click(within(enableDialog).getByRole("button", { name: "Enable Cluster" }));

    await waitFor(() => expect(fetchMock).toHaveBeenCalledWith(
      "/api/server/cluster/enable",
      expect.objectContaining({ method: "POST", body: JSON.stringify({ cluster_vip: "192.168.3.249" }) }),
    ));
  });

  it("disables isolation when operator exits maintenance on drained standby", async () => {
    state.drainedNodeID = "22222222-2222-4222-8222-222222222222";
    const fetchMock = vi.fn(async (path, options = {}) => {
      if (options.method === "POST") {
        return { ok: true, status: 202, json: async () => ({ operation_id: "44444444-4444-4444-8444-444444444444" }) };
      }
      if (String(path).endsWith("/releases")) return { ok: true, json: async () => ({ releases: [] }) };
      if (String(path).includes("/events")) return { ok: true, json: async () => ({ events: [] }) };
      return { ok: true, json: async () => ({ enabled: true, active_size: 3, hmr: { state: "restoring" }, nodes: [], operations: [] }) };
    });
    vi.stubGlobal("fetch", fetchMock);
    renderClusterManagement("/cluster-management?tab=nodes");

    await openNodeActions("engine-2");
    fireEvent.click(screen.getByRole("menuitem", { name: /Exit Maintenance Mode/ }));
    expect(screen.getByText("Cluster-Wide Node Isolation will be disabled if the node exits maintenance mode.")).toBeInTheDocument();
    fireEvent.change(screen.getByLabelText("Typed confirmation"), { target: { value: "EXIT HMR" } });
    fireEvent.click(screen.getByRole("button", { name: "Submit" }));

    await waitFor(() => expect(fetchMock).toHaveBeenCalledWith(
      "/api/server/cluster/hmr/exit",
      expect.objectContaining({ method: "POST", body: JSON.stringify({ confirmation: "EXIT HMR" }) }),
    ));
  });

  it("uses active Admin session without a cluster step-up prompt", async () => {
    state.hmrState = "inactive";
    renderClusterManagement();
    fireEvent.click(screen.getByRole("tab", { name: "Nodes" }));
    await openNodeActions();
    expect(screen.getByText("Drain active roles to other nodes")).toBeInTheDocument();
    expect(screen.getByText("Install selected same-version or newer Engine version")).toBeInTheDocument();
    expect(screen.getByText("Safely remove two cluster nodes")).toBeInTheDocument();
    expect(screen.getByText("Remove externally fenced node")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("menuitem", { name: /Enter Maintenance Mode/ }));

    expect(screen.getByText("Administrator access required. Destructive actions also require exact typed confirmation.")).toBeInTheDocument();
    expect(screen.queryByText(/Sign in again/)).not.toBeInTheDocument();
  });

  it("explains empty release catalog", () => {
    renderClusterManagement();
    fireEvent.click(screen.getByRole("tab", { name: "Maintenance" }));

    expect(screen.getByText(/No approved Engine release exists at or above baseline 2026.08.1/)).toBeInTheDocument();
  });

  it("shows unsupported qualification state and submits whole-cluster acknowledgement", async () => {
    state.hmrState = "inactive";
    state.releaseChannel = "qualification";
    state.releases = [{ tag: "2026.08.2-rc.1", title: "Cluster candidate", channel: "qualification", selectable: true }];
    const fetchMock = vi.fn(async (path, options = {}) => {
      if (options.method === "POST") {
        return { ok: true, status: 202, json: async () => ({ operation_id: "44444444-4444-4444-8444-444444444444" }) };
      }
      if (String(path).endsWith("/releases")) return { ok: true, json: async () => ({ releases: state.releases }) };
      if (String(path).includes("/events")) return { ok: true, json: async () => ({ events: [] }) };
      return { ok: true, json: async () => ({ enabled: true, status: "Healthy", active_size: 3, desired_size: 3, baseline_release: "2026.08.2-rc.1", release_channel: "qualification", last_stable_release: "2026.08.1", hmr: { state: "inactive" }, database: state.database, nodes: [], operations: [] }) };
    });
    vi.stubGlobal("fetch", fetchMock);
    renderClusterManagement("/cluster-management?tab=maintenance");

    expect(screen.getByText(/Qualification channel active/)).toHaveTextContent(/unsupported for production/);
    fireEvent.mouseDown(screen.getByRole("combobox", { name: "Qualification Version" }));
    fireEvent.click(await screen.findByRole("option", { name: /2026\.08\.2-rc\.1 is compatible/ }));
    const deployButton = screen.getByRole("button", { name: "Deploy Qualification One Node at a Time" });
    await waitFor(() => expect(deployButton).toBeEnabled());
    fireEvent.click(deployButton);
    expect(await screen.findByText(/cannot downgrade back to last stable source/)).toBeInTheDocument();
    fireEvent.change(screen.getByLabelText("Typed confirmation"), { target: { value: "DEPLOY QUALIFICATION" } });
    fireEvent.click(screen.getByRole("button", { name: "Submit" }));

    await waitFor(() => expect(fetchMock).toHaveBeenCalledWith(
      "/api/server/cluster/updates",
      expect.objectContaining({
        method: "POST",
        body: JSON.stringify({
          scope: "all",
          node_ids: [],
          release_tag: "2026.08.2-rc.1",
          confirmation: "DEPLOY QUALIFICATION",
          maintenance_outage_acknowledgement: "",
        }),
      }),
    ));
  });

  it("selects a retained snapshot and requires a single-member outage acknowledgement", async () => {
    state.developmentCatalog = true;
    state.hmrState = "inactive";
    state.activeSize = 1;
    const tag = "dev-" + "b".repeat(64);
    const entry = { tag, selectable: true, commit_sha: "c".repeat(40) };
    const fetchMock = vi.fn(async (url) => ({ ok: true, json: async () => url.endsWith("?channel=development") ? { releases: [entry] } : {} }));
    vi.stubGlobal("fetch", fetchMock);
    renderClusterManagement("/cluster-management?tab=maintenance");
    fireEvent.click(screen.getByRole("button", { name: "Deploy development snapshot" }));
    fireEvent.mouseDown(screen.getByRole("combobox", { name: "Local snapshot" }));
    fireEvent.click(await screen.findByRole("option", { name: tag }));
    fireEvent.change(screen.getByLabelText("Typed confirmation"), { target: { value: "DEPLOY DEVELOPMENT" } });
    expect(screen.getByRole("button", { name: "Submit" })).toBeDisabled();
    fireEvent.click(screen.getByRole("checkbox", { name: /accept the service outage/ }));
    fireEvent.click(screen.getByRole("button", { name: "Submit" }));
    await waitFor(() => expect(fetchMock).toHaveBeenCalledWith("/api/server/cluster/updates", expect.objectContaining({
      method: "POST", body: JSON.stringify({ scope: "all", node_ids: [], release_tag: tag, confirmation: "DEPLOY DEVELOPMENT", maintenance_outage_acknowledgement: "ACCEPT OUTAGE" }),
    })));
  });

  it("bounds release catalog menu dimensions", () => {
    expect(RELEASE_SELECT_PROPS).toMatchObject({ autoWidth: true, MenuProps: RELEASE_MENU_PROPS });
    expect(RELEASE_MENU_PROPS.PaperProps.sx).toMatchObject({
      width: 720,
      maxWidth: "calc(100vw - 32px)",
      maxHeight: 360,
    });
    expect(RELEASE_MENU_PROPS.PaperProps.sx["& .MuiMenuItem-root"].whiteSpace).toBe("normal");
  });

  it("shows reduced PostgreSQL readiness separately from configured instances", async () => {
    state.clusterStatus = "Degraded Database";
    state.database = {
      configured_instances: 3,
      ready_instances: 2,
      fully_ready: false,
      durability_quorum: true,
      synchronous_acknowledgements: 1,
      phase: "Waiting for the instances to become active",
    };
    renderClusterManagement();
    fireEvent.click(screen.getByRole("tab", { name: "Database" }));

    expect(screen.getAllByText(/2 of 3 PostgreSQL instances are Ready/).length).toBeGreaterThan(0);
    expect(screen.getByText("Configured / ready")).toBeInTheDocument();
    expect(screen.getByText("3 / 2")).toBeInTheDocument();

    fireEvent.click(screen.getByRole("tab", { name: "Nodes" }));
    await openNodeActions();
    expect(screen.getByRole("menuitem", { name: /Enter Maintenance/ })).toHaveAttribute("aria-disabled", "true");
    expect(screen.getByRole("menuitem", { name: /Update Node/ })).toHaveAttribute("aria-disabled", "true");
    expect(screen.getByRole("menuitem", { name: /Remove Pair/ })).toHaveAttribute("aria-disabled", "true");
    expect(screen.getByRole("menuitem", { name: /Emergency Remove/ })).not.toHaveAttribute("aria-disabled", "true");
  });

  it("keeps normal controls fenced when mixed-version status masks database recovery", () => {
    state.hmrState = "inactive";
    state.clusterStatus = "Mixed Version";
    state.database = { configured_instances: 3, ready_instances: 2, fully_ready: false, durability_quorum: true };
    renderClusterManagement();

    expect(screen.getByText(/PostgreSQL recovery remains required even while cluster lifecycle status is Mixed Version/)).toBeInTheDocument();
    fireEvent.click(screen.getByRole("tab", { name: "Maintenance" }));
    expect(screen.getByRole("button", { name: "Update All One at a Time" })).toBeDisabled();
  });

  it("allows drained-node recovery while fencing additional application drains", async () => {
    state.hmrState = "inactive";
    state.drainedNodeID = "11111111-1111-4111-8111-111111111111";
    renderClusterManagement();

    expect(screen.getByText(/active cluster members remain application-drained/)).toBeInTheDocument();
    fireEvent.click(screen.getByRole("tab", { name: "Nodes" }));
    expect(await screen.findByText("Drained")).toBeInTheDocument();
    await openNodeActions("engine-1");
    expect(screen.getByRole("menuitem", { name: /Exit Maintenance/ })).not.toHaveAttribute("aria-disabled", "true");
    expect(screen.getByRole("menuitem", { name: /Update Node/ })).toHaveAttribute("aria-disabled", "true");
  });

  it("uses friendly operation labels and removes retry from superseded failures", async () => {
    state.operations = [{
      id: "11111111-1111-4111-8111-111111111199",
      kind: "membership_admit",
      current_step: "apply_membership",
      state: "failed",
      attempt: 2,
      error: "apply_membership: Kubernetes API returned HTTP 503: noisy detail",
      superseded_by: "22222222-2222-4222-8222-222222222299",
    }];
    renderClusterManagement();
    fireEvent.click(screen.getByRole("tab", { name: "Cluster Events" }));

    expect(await screen.findByText("Cluster Node Added")).toBeInTheDocument();
    expect(screen.getByText("Superseded")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /Retry/ })).not.toBeInTheDocument();
  });

  it("requires the local shutdown reference and external power verification for the failed Engine", async () => {
    const id = "11111111-1111-4111-8111-111111111199";
    const node = "22222222-2222-4222-8222-222222222222";
    state.operations = [{ id, kind: "node_remove", state: "failed", current_step: `node:${node}:verify_member_removed`,
      attempt: 1, error: "workload grace expired on engine-2", target_node_id: node,
      payload: { emergency: false, removal_fences: { [node]: { node_name: "engine-2" } } } }];
    const fetchMock = vi.fn(async () => ({ ok: true, status: 202, json: async () => ({ operation_id: id }) }));
    vi.stubGlobal("fetch", fetchMock);
    renderClusterManagement("/cluster-management?tab=operations");
    fireEvent.click(await screen.findByRole("button", { name: "Verify shutdown" }));
    expect(screen.getByText(/shut down the entire Engine/)).toBeInTheDocument();
    const field = screen.getByLabelText("Typed confirmation");
    const submit = screen.getByRole("button", { name: "Submit" });
    fireEvent.change(field, { target: { value: "RETRY OPERATION" } });
    expect(submit).toBeDisabled();
    const confirmation = "VERIFIED OFF 99999999-9999-4999-8999-999999999999";
    fireEvent.change(field, { target: { value: confirmation } });
    fireEvent.click(submit);
    await waitFor(() => expect(fetchMock).toHaveBeenCalledWith(
      `/api/server/cluster/operations/${id}/retry`, expect.objectContaining({ method: "POST", body: JSON.stringify({ confirmation }) })
    ));
  });

  it("renders failed node removal with friendly timestamp and retries through existing operation contract", async () => {
    state.operations = [{
      id: "11111111-1111-4111-8111-111111111199",
      kind: "node_remove",
      current_step: "prepare_member_removal",
      state: "failed",
      attempt: 3,
      created_at: 1_787_770_000,
      error: "prepare_member_removal: node action failed",
      target_node_id: "11111111-1111-4111-8111-111111111111",
      payload: { emergency: false },
    }];
    const fetchMock = vi.fn(async (path, options = {}) => {
      if (options.method === "POST") return { ok: true, status: 202, json: async () => ({ operation_id: state.operations[0].id }) };
      return { ok: true, json: async () => ({ releases: [], events: [], nodes: [], operations: [] }) };
    });
    vi.stubGlobal("fetch", fetchMock);
    renderClusterManagement("/cluster-management?tab=operations");

    for (const column of ["Node", "Status", "Operation", "Details", "Timestamp"]) {
      expect(await screen.findByRole("columnheader", { name: column })).toBeInTheDocument();
    }
    const headers = await screen.findAllByRole("columnheader");
    expect(headers.map((header) => header.querySelector(".ag-header-cell-text")?.textContent)).toEqual([
      "Node",
      "Status",
      "Operation",
      "Details",
      "Timestamp",
    ]);
    expect(screen.getByText("engine-1")).toBeInTheDocument();
    expect(screen.getByText("Node Pair Removed")).toBeInTheDocument();
    expect(screen.getByText(/^\d{2}\/\d{2}\/\d{4} @ \d{2}:\d{2}:\d{2}$/)).toBeInTheDocument();
    expect(screen.getByText("Failed")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Retry" }));
    await waitFor(() => expect(fetchMock).toHaveBeenCalledWith(
      "/api/server/cluster/operations/11111111-1111-4111-8111-111111111199/retry",
      expect.objectContaining({ method: "POST", body: JSON.stringify({ confirmation: "RETRY OPERATION" }) })
    ));
    expect(fetchMock.mock.calls.filter(([, options]) => options?.method === "POST")).toHaveLength(1);
  });

  it.each([
    ["running", { state: "running" }],
    ["queued", { state: "queued" }],
    ["waiting", { state: "waiting" }],
    ["cancelled", { state: "cancelled" }],
    ["succeeded", { state: "succeeded" }],
    ["superseded", { superseded_by: "22222222-2222-4222-8222-222222222299" }],
    ["invalid operation ID", { id: "invalid/operation" }],
    ["unsupported operation kind", { kind: "engine_update" }],
  ])("omits removal Retry for %s records", async (_, patch) => {
    state.operations = [{
      id: "11111111-1111-4111-8111-111111111199", kind: "node_remove", state: "failed",
      current_step: "delete_member_node", target_node_id: "11111111-1111-4111-8111-111111111111",
      created_at: 1_787_770_000, ...patch,
    }];
    renderClusterManagement("/cluster-management?tab=operations");
    expect(await screen.findByText("engine-1")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Retry" })).not.toBeInTheDocument();
  });

  it("shows linked lifecycle details and copies redacted diagnostics", async () => {
    const operationID = "11111111-1111-4111-8111-111111111199";
    state.operations = [{
      id: operationID,
      kind: "membership_admit",
      current_step: "apply_membership",
      state: "running",
      attempt: 1,
      created_at: 1_787_770_000,
      requested_by: "admin",
      payload: { node_names: ["engine-2", "engine-3"], invite_bundle: "temporary-secret" },
    }];
    state.events = [{
      id: 42,
      operation_id: operationID,
      event_type: "operation_step_passed",
      state: "running",
      message: "Kubernetes membership applied; node conformance started.",
      details: { step: "apply_membership", next_step: "wait_node_conformance", token: "temporary-secret" },
      created_at: 1_787_770_010,
    }];
    const writeText = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(window.navigator, "clipboard", { configurable: true, value: { writeText } });

    renderClusterManagement("/cluster-management?tab=operations");

    expect(await screen.findByText("engine-2, engine-3")).toBeInTheDocument();
    expect(screen.queryByText("Kubernetes membership applied; node conformance started.")).not.toBeInTheDocument();
    fireEvent.mouseOver(screen.getByText("Apply Membership — passed").closest("li"));
    expect(await screen.findByRole("tooltip")).toHaveTextContent("Kubernetes membership applied; node conformance started.");
    fireEvent.click(screen.getByRole("button", { name: "Copy details for Cluster Node Added" }));
    await waitFor(() => expect(writeText).toHaveBeenCalledOnce());
    const copied = writeText.mock.calls[0][0];
    expect(copied).toContain("Node: engine-2, engine-3");
    expect(copied).toContain("operation_step_passed");
    expect(copied).toContain("wait_node_conformance");
    expect(copied).toContain("[redacted]");
    expect(copied).not.toContain("temporary-secret");
  });

  it.each(["failed", "hanging"])("retains timeline on %s event polling and recovers without duplicate milestones", async (failure) => {
    let now = 1_787_770_000_000;
    vi.spyOn(Date, "now").mockImplementation(() => now);
    let poll;
    const originalInterval = window.setInterval.bind(window);
    vi.spyOn(window, "setInterval").mockImplementation((callback, delay, ...args) => {
      if (delay === 5000) { poll = callback; return 0; }
      return originalInterval(callback, delay, ...args);
    });
    state.operations = [{ id: "timeline-op", kind: "node_maintenance", state: "running", current_step: "inspect_health", updated_at: now / 1000 }];
    state.events = [{ id: 40, operation_id: "timeline-op", event_type: "operation_started", created_at: now / 1000 - 1 }];
    let recover = false;
    let passed = { id: 41, operation_id: "timeline-op", event_type: "operation_step_passed", message: "Cluster operation step passed.", details: { step: "inspect_health", next_step: "minimum_ready_soak" }, created_at: now / 1000 + 20 };
    const fetchMock = vi.fn((path) => {
      if (String(path).includes("/events")) {
        if (!recover) return failure === "failed" ? Promise.reject(new Error("history offline")) : new Promise(() => {});
        return Promise.resolve({ ok: true, json: async () => ({ events: [state.events[0], passed, passed] }) });
      }
      return Promise.resolve({ ok: true, json: async () => path === "/api/server/cluster" ? { nodes: [], operations: state.operations } : { releases: [] } });
    });
    vi.stubGlobal("fetch", fetchMock);
    const view = renderClusterManagement("/cluster-management?tab=operations");
    expect(await screen.findByText("Current: In progress · Verify workload health")).toBeInTheDocument();
    await act(async () => { now += 20_000; poll(); });
    expect(await screen.findByText(/Updates delayed/)).toBeInTheDocument();
    expect(screen.getByText("Operation started")).toBeInTheDocument();
    expect(within(screen.getByRole("list", { name: "Operation timeline" })).queryByTestId("SyncRoundedIcon")).not.toBeInTheDocument();
    recover = true;
    await act(async () => { poll(); });
    expect(await screen.findByText("Current: In progress · Workload soak wait")).toBeInTheDocument();
    expect(screen.queryByText(/Updates delayed/)).not.toBeInTheDocument();
    expect(screen.getAllByText("Verify workload health — passed")).toHaveLength(1);
    expect(fetchMock).toHaveBeenCalledWith("/api/server/cluster/events?after_id=40", expect.anything());
    // Same generic event message; renderer still updates the nested timeline.
    passed = { ...passed, id: 42, details: { step: "minimum_ready_soak", next_step: "restore_roles" } };
    await act(async () => { poll(); });
    expect(await screen.findByText("Current: In progress · Restore cluster roles")).toBeInTheDocument();
    expect(fetchMock).toHaveBeenCalledWith("/api/server/cluster/events?after_id=41", expect.anything());
    view.unmount();
    // Browser refresh rebuilds progress from durable loader history.
    state.events = [state.events[0], passed];
    renderClusterManagement("/cluster-management?tab=operations");
    expect(await screen.findByText("Current: In progress · Restore cluster roles")).toBeInTheDocument();
  });

  it("requires paired safe removal and explicit external fencing for emergency removal", async () => {
    renderClusterManagement();
    fireEvent.click(screen.getByRole("tab", { name: "Nodes" }));

    await openNodeActions();
    fireEvent.click(screen.getByRole("menuitem", { name: /Remove Pair/ }));
    expect(screen.getByText(/Safe downscale removes two nodes sequentially/)).toBeInTheDocument();
    expect(screen.getByLabelText("Paired removal node")).toBeInTheDocument();
    expect(screen.getByText("Type REMOVE NODE PAIR")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());

    await openNodeActions();
    fireEvent.click(screen.getByRole("menuitem", { name: /Emergency Remove/ }));
    expect(screen.getByText(/Target must be powered off and unable to rejoin/)).toBeInTheDocument();
    expect(screen.getByLabelText("External fencing confirmation")).toBeInTheDocument();
    expect(screen.getByText("Type EMERGENCY REMOVE NODE")).toBeInTheDocument();
  });

  it.each([
    ["Remove Pair", "REMOVE NODE PAIR", false],
    ["Emergency Remove", "EMERGENCY REMOVE NODE", true],
  ])("preserves sequential spaces for %s drafts and normalizes only submitted text", async (action, expectedConfirmation, emergency) => {
    state.hmrState = "inactive";
    const fetchMock = vi.fn(async (path, options = {}) => {
      if (options.method === "POST") {
        const accepted = JSON.parse(options.body).confirmation === expectedConfirmation;
        return { ok: accepted, status: accepted ? 202 : 400, json: async () => accepted
          ? { operation_id: "removal-operation" } : { message: "Exact removal confirmation required." } };
      }
      return { ok: true, json: async () => ({ releases: [], events: [], nodes: [], operations: [] }) };
    });
    vi.stubGlobal("fetch", fetchMock);
    renderClusterManagement("/cluster-management?tab=nodes");
    await openNodeActions();
    fireEvent.click(screen.getByRole("menuitem", { name: new RegExp(action) }));
    const typeAcrossSpace = (input, prefix, suffix, space = " ") => {
      // Isolate the space keystroke and read back its controlled value before continuing.
      fireEvent.change(input, { target: { value: prefix } });
      fireEvent.change(input, { target: { value: input.value + space } });
      expect(input).toHaveValue(prefix + space);
      fireEvent.change(input, { target: { value: input.value + suffix } });
    };
    const confirmationInput = screen.getByLabelText("Typed confirmation");
    const firstSpace = expectedConfirmation.indexOf(" ");
    typeAcrossSpace(confirmationInput, expectedConfirmation.slice(0, firstSpace), expectedConfirmation.slice(firstSpace + 1, -1));
    expect(confirmationInput).toHaveValue(expectedConfirmation.slice(0, -1));
    const reasonInput = screen.getByLabelText("Reason");
    typeAcrossSpace(reasonInput, "  Planned", "cluster maintenance  ", "  ");
    expect(reasonInput).toHaveValue("  Planned  cluster maintenance  ");
    if (emergency) {
      const fencingInput = screen.getByLabelText("External fencing confirmation");
      typeAcrossSpace(fencingInput, "TARGET", "IS POWERED OFF");
      expect(fencingInput).toHaveValue("TARGET IS POWERED OFF");
    }
    const submit = screen.getByRole("button", { name: emergency ? "Remove Node" : "Submit" });
    fireEvent.click(submit);
    expect(await screen.findByText("Exact removal confirmation required.")).toBeInTheDocument();
    expect(screen.getByRole("dialog")).toBeInTheDocument();
    fireEvent.change(confirmationInput, { target: { value: confirmationInput.value + expectedConfirmation.at(-1) } });
    expect(confirmationInput).toHaveValue(expectedConfirmation);
    // Boundary whitespace still receives the existing submission normalization.
    fireEvent.change(confirmationInput, { target: { value: ` ${confirmationInput.value} ` } });
    fireEvent.click(submit);
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    const submissions = fetchMock.mock.calls.filter(([, options]) => options?.method === "POST");
    expect(submissions).toHaveLength(2);
    expect(submissions[1][0]).toBe("/api/server/cluster/nodes/11111111-1111-4111-8111-111111111111/remove");
    expect(JSON.parse(submissions[1][1].body)).toEqual({
      emergency,
      ...(emergency ? { fencing_confirmation: "TARGET IS POWERED OFF" } : { paired_node_id: "22222222-2222-4222-8222-222222222222" }),
      confirmation: expectedConfirmation,
      reason: "Planned cluster maintenance",
    });
  });

  it("fences expansion after supported three-node membership", async () => {
    renderClusterManagement();
    fireEvent.click(screen.getByRole("tab", { name: "Maintenance" }));

    expect(screen.getByText(/Three-node release limit reached/)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Create Node Invitation" })).toBeDisabled();
    expect(screen.queryByRole("button", { name: "Request Pair Expansion" })).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Approve Pair" })).toBeDisabled();

    fireEvent.click(screen.getByRole("tab", { name: "Nodes" }));
    await openNodeActions();
    expect(screen.getByRole("menuitem", { name: /Remove Pair/ })).not.toHaveAttribute("aria-disabled", "true");
  });

  it("fences removal from unsupported five-plus membership", async () => {
    state.activeSize = 5;
    renderClusterManagement();
    fireEvent.click(screen.getByRole("tab", { name: "Nodes" }));

    await openNodeActions();
    expect(screen.getByRole("menuitem", { name: /Remove Pair/ })).toHaveAttribute("aria-disabled", "true");
    expect(screen.getByRole("menuitem", { name: /Emergency Remove/ })).toHaveAttribute("aria-disabled", "true");
  });

  it("keeps one-to-three membership controls available", () => {
    state.activeSize = 1;
    state.desiredSize = 1;
    renderClusterManagement();
    fireEvent.click(screen.getByRole("tab", { name: "Maintenance" }));

    expect(screen.getByRole("button", { name: "Create Node Invitation" })).toBeEnabled();
    expect(screen.getByRole("button", { name: "Request Pair Expansion" })).toBeEnabled();
  });

  it("resumes an existing SSH replacement without offering another invitation", () => {
    const id = "11111111-1111-4111-8111-111111111111";
    state.activeSize = 2;
    state.desiredSize = 3;
    state.clusterStatus = "Degraded Quorum";
    state.hmrState = "inactive";
    state.admissions = [];
    state.activeOperationID = id;
    state.operations = [{ id, kind: "ssh_onboarding", state: "waiting", current_step: "qualify_ssh_targets" }];
    renderClusterManagement();
    fireEvent.click(screen.getByRole("tab", { name: "Maintenance" }));

    expect(state.pageChrome.actions.find((action) => action.id === "cluster-inspect-cohort").label).toBe("View Host Inspection");
    expect(screen.getByText(/View Host Inspection/)).toBeInTheDocument();
    expect(screen.queryByText(/create and approve one replacement invitation/i)).toBeNull();
    expect(screen.getByRole("button", { name: "Create Node Invitation" })).toBeDisabled();
  });

  it("offers exactly one replacement path for degraded two-of-three membership", () => {
    state.hmrState = "inactive";
    state.activeSize = 2;
    state.desiredSize = 3;
    state.clusterStatus = "Degraded Quorum";
    renderClusterManagement();
    fireEvent.click(screen.getByRole("tab", { name: "Maintenance" }));

    expect(screen.getByText(/running on two surviving members/)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Create Node Invitation" })).toBeEnabled();
    expect(screen.getByRole("button", { name: "Approve Replacement" })).toBeEnabled();
    expect(screen.queryByRole("button", { name: "Request Pair Expansion" })).not.toBeInTheDocument();
  });

  it("submits K3s upgrade through distinct ordered all-server contract", async () => {
    state.hmrState = "inactive";
    const fetchMock = vi.fn(async (path, options = {}) => {
      if (options.method === "POST") {
        return { ok: true, status: 202, json: async () => ({ operation_id: "44444444-4444-4444-8444-444444444444" }) };
      }
      if (String(path).endsWith("/releases")) return { ok: true, json: async () => ({ releases: [] }) };
      return { ok: true, json: async () => ({ enabled: true, active_size: 3, hmr: { state: "inactive" }, nodes: [], operations: [] }) };
    });
    vi.stubGlobal("fetch", fetchMock);
    renderClusterManagement();
    fireEvent.click(screen.getByRole("tab", { name: "Maintenance" }));
    fireEvent.click(screen.getByRole("button", { name: "Upgrade K3s One Server at a Time" }));
    fireEvent.change(screen.getByLabelText("Stable K3s target"), { target: { value: "v1.36.4+k3s1" } });
    fireEvent.change(screen.getByLabelText("Typed confirmation"), { target: { value: "UPDATE K3S" } });
    fireEvent.click(screen.getByRole("button", { name: "Submit" }));

    await waitFor(() => expect(fetchMock).toHaveBeenCalledWith(
      "/api/server/cluster/updates",
      expect.objectContaining({
        method: "POST",
        body: JSON.stringify({
          update_type: "k3s",
          scope: "all",
          node_ids: [],
          k3s_version: "v1.36.4+k3s1",
          confirmation: "UPDATE K3S",
          maintenance_outage_acknowledgement: "",
        }),
      }),
    ));
  });
});
