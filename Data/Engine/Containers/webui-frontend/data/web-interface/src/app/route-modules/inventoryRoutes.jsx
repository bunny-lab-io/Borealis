import React, { useEffect, useState } from "react";
import { Link, useLocation, useParams } from "react-router-dom";
import { APP_PATHS } from "../routes/paths.js";
import { isWindowsAgent } from "../../Devices/Tabs/devicePlatform.js";
import DeviceList, { loadDeviceListPageData } from "../../Devices/Device_List";
import AgentDevices from "../../Devices/Agent_Devices.jsx";
import SSHDevices from "../../Devices/SSH_Devices.jsx";
import WinRMDevices from "../../Devices/WinRM_Devices.jsx";
import DeviceSummary, { loadDesktopDevice, loadDeviceSummaryPageData } from "../../Devices/Tabs/Device_Summary.jsx";
import RemoteDesktop from "../../Devices/Tabs/Remote_Desktop.jsx";
import DeviceApprovals from "../../Devices/Device_Approvals.jsx";

export async function DeviceListRouteLoader({ request }) {
  return loadDeviceListPageData(request);
}

export async function AgentDevicesRouteLoader({ request }) {
  return loadDeviceListPageData(request);
}

export function DeviceListRoute() {
  return <DeviceList />;
}

export function AgentDevicesRoute() {
  return <AgentDevices />;
}

export function SSHDevicesRoute() {
  return <SSHDevices />;
}

export function WinRMDevicesRoute() {
  return <WinRMDevices />;
}

export async function DeviceSummaryRouteLoader({ request, params }) {
  return loadDeviceSummaryPageData(request, params?.deviceId);
}

export function DeviceSummaryRouteShouldRevalidate({ currentParams, nextParams }) {
  return String(currentParams?.deviceId || "") !== String(nextParams?.deviceId || "");
}

export function DeviceSummaryRoute() {
  // Keep per-device form state, timers and open operations on their original endpoint.
  const { deviceId } = useParams();
  return <DeviceSummary key={deviceId} />;
}

export function RemoteDesktopRoute() {
  const { deviceId } = useParams();
  const { state } = useLocation();
  const initial = state?.initialDevice;
  const selected = initial?.agent_guid === deviceId && initial?.agent_operating_system ? initial : null;
  return <DesktopTarget key={deviceId} deviceId={deviceId} initial={selected} />;
}

// Reuse Device Summary on normal navigation. Resolve direct and legacy links
// before mounting the viewer, which starts session and credential discovery.
function DesktopTarget({ deviceId, initial }) {
  const [resolved, setResolved] = useState(null);
  const device = initial || resolved;
  useEffect(() => {
    if (initial) return;
    const controller = new AbortController();
    loadDesktopDevice(deviceId, controller.signal)
      .then((target) => {
        if (!controller.signal.aborted) setResolved(target);
      })
      .catch(() => {
        if (!controller.signal.aborted) setResolved({});
      });
    return () => controller.abort();
  }, [deviceId, initial]);

  if (!device) return <p role="status">Checking device platform…</p>;
  if (!isWindowsAgent(device.agent_operating_system)) {
    return (
      <p role="status">
        {device.agent_operating_system ? "Remote Desktop requires a Windows Agent." : "Cannot verify the device platform."}
        {" "}<Link to={APP_PATHS.device(deviceId)}>Device Summary</Link>
      </p>
    );
  }
  return <RemoteDesktop device={device} />;
}

export function DeviceApprovalsRoute() {
  return <DeviceApprovals />;
}
