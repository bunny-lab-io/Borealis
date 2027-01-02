import React from "react";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import { isWindowsAgent } from "@/Devices/Tabs/devicePlatform.js";
import InstalledSoftwareTab from "@/Devices/Tabs/Installed_Software.jsx";
import { RemoteDesktopRoute } from "@/app/route-modules/inventoryRoutes.jsx";

const grid = vi.hoisted(() => vi.fn());
vi.mock("ag-grid-react", () => ({ AgGridReact: (props) => { grid(props); return null; } }));
vi.mock("@/app/hooks/useAppNotifications.js", () => ({ useAppNotifications: () => vi.fn() }));
vi.mock("@/Devices/Tabs/Remote_Desktop.jsx", () => ({
  default: ({ device }) => <div>Viewer {device.agent_guid}</div>,
}));

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.clearAllMocks();
});

describe("per-device software", () => {
  it("keeps Linux package identities and refresh without Windows controls or activity polling", async () => {
    const fetch = vi.fn().mockResolvedValue(new Response("{}"));
    vi.stubGlobal("fetch", fetch);
    const rows = ["rpm", "pacman", "dpkg"].map((source) => ({
      name: "test", source, version: "1:2.3-4", uninstall: { supported: true },
    }));
    const refresh = vi.fn();
    render(<InstalledSoftwareTab hostname="linux" softwareRows={rows} onSoftwareDataRefresh={refresh} />);
    expect(screen.getByText(/Inventory only/)).toBeTruthy();
    expect(screen.queryByText(/Windows Store/)).toBeNull();
    const props = grid.mock.calls.at(-1)[0];
    expect(props.rowData).toEqual(rows);
    expect(props.onCellContextMenu).toBeUndefined();
    expect(props.columnDefs.some(({ field }) => field === "action")).toBe(false);
    const sourceColumn = props.columnDefs.find(({ field }) => field === "source");
    expect(rows.map((data) => sourceColumn.valueGetter({ data }))).toEqual(["RPM", "pacman", "DPKG"]);
    expect(fetch).not.toHaveBeenCalled();
    fireEvent.click(screen.getByText("Query Software Changes"));
    await waitFor(() => expect(refresh).toHaveBeenCalledTimes(1));
    expect(fetch).toHaveBeenCalledTimes(1);
    expect(fetch).toHaveBeenCalledWith("/api/device/software/linux/refresh", expect.objectContaining({ method: "POST" }));
  });

  it("preserves Windows uninstall and overrides", () => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(new Response("{}")));
    render(<InstalledSoftwareTab windows hostname="test" />);
    const props = grid.mock.calls.at(-1)[0];
    expect(props.columnDefs.some(({ field }) => field === "action")).toBe(true);
    expect(props.onCellContextMenu).toBeTypeOf("function");
  });
});

function desktop(initialDevice, result) {
  const fetch = vi.fn().mockImplementation(async () => new Response(JSON.stringify(result)));
  vi.stubGlobal("fetch", fetch);
  render(
    <MemoryRouter initialEntries={[{ pathname: "/devices/target/remote-desktop", state: { initialDevice } }]}>
      <Routes><Route path="/devices/:deviceId/remote-desktop" element={<RemoteDesktopRoute />} /></Routes>
    </MemoryRouter>
  );
  return fetch;
}

describe("Windows-only tools", () => {
  it.each(["Arch Linux", "CachyOS", "Ubuntu 24.04", "Darwin", "", undefined])("excludes %s", (os) => {
    expect(isWindowsAgent(os)).toBe(false);
  });

  it("reuses the selected Windows device without another inventory", () => {
    const fetch = desktop({ agent_guid: "target", agent_operating_system: "Microsoft Windows 11 Pro" });
    expect(screen.getByText("Viewer target")).toBeTruthy();
    expect(fetch).not.toHaveBeenCalled();
  });

  it("ignores navigation state for a different device before loading a Linux link", async () => {
    const fetch = desktop({ agent_guid: "other", agent_operating_system: "Windows" },
      { agent_guid: "target", operating_system: "Ubuntu" });
    expect(await screen.findByText(/requires a Windows Agent/)).toBeTruthy();
    expect(fetch).toHaveBeenCalledTimes(1);
    expect(screen.queryByText(/Viewer/)).toBeNull();
  });

  it("keeps Linux navigation out of viewer discovery without another lookup", () => {
    const fetch = desktop({ agent_guid: "target", agent_operating_system: "CachyOS" });
    expect(screen.getByText(/requires a Windows Agent/)).toBeTruthy();
    expect(fetch).not.toHaveBeenCalled();
  });

  it("rejects a response for another device", async () => {
    desktop(null, { agent_guid: "wrong", operating_system: "Windows" });
    expect(await screen.findByText(/Cannot verify/)).toBeTruthy();
  });

  it("resolves a direct Windows link", async () => {
    desktop(null, { agent_guid: "target", summary: { operating_system: "Windows Server 2022" } });
    expect(await screen.findByText("Viewer target")).toBeTruthy();
  });
});
