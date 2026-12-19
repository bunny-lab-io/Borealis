import React from "react";
import { EventEmitter } from "node:events";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { io } from "socket.io-client";
import RemoteShell from "@/Devices/Tabs/Remote_Shell.jsx";

vi.mock("socket.io-client", () => ({ io: vi.fn() }));

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.clearAllMocks();
});

async function startOpen(openResponse = { status: "ok", session_id: "session-one" }) {
  const socket = new EventEmitter();
  socket.io = new EventEmitter();
  socket.io.reconnection = vi.fn();
  socket.active = true;
  socket.disconnect = vi.fn();
  const open = vi.fn((_payload, ack) => ack(openResponse));
  socket.on("vpn_shell_open", open);
  socket.on("vpn_shell_close", (_payload, ack) => ack({ status: "ok" }));
  io.mockReturnValue(socket);
  const session = { token: "test", worker: { route_path_prefix: "/_borealis/site-workers/site-one" } };
  vi.stubGlobal("fetch", vi.fn(async () => ({
    ok: true, json: async () => ({ agent_id: "agent-one", agent_socket: true, remote_ops_session: session }),
  })));
  const view = render(<RemoteShell device={{ agent_id: "agent-one" }} />);
  fireEvent.click(screen.getByRole("button", { name: "Open Shell" }));
  await waitFor(() => expect(socket.listenerCount("connect_error")).toBe(1));
  return { view, socket, open };
}

it("waits for a recovering worker route and opens the shell once", async () => {
  const { socket, open } = await startOpen();
  expect(io.mock.calls[0][1].reconnectionAttempts).toBe(2);
  act(() => socket.emit("connect_error", new Error("temporary network loss")));
  expect(open).not.toHaveBeenCalled();
  await act(async () => socket.emit("connect"));
  expect(open).toHaveBeenCalledTimes(1);
  expect(socket.io.reconnection).toHaveBeenCalledWith(false);
  expect(screen.getByRole("button", { name: "Disconnect" })).toBeEnabled();
});

it.each(["exhaustion", "rejection"])("disposes the worker socket on %s before opening a shell", async (reason) => {
  const { socket, open } = await startOpen();
  await act(async () => {
    if (reason === "exhaustion") socket.io.emit("reconnect_failed");
    else {
      socket.active = false;
      socket.emit("connect_error", new Error("connection refused"));
    }
  });
  expect(screen.getByText(/Could not connect to the Site Worker/)).toBeInTheDocument();
  expect(screen.getByRole("button", { name: "Open Shell" })).toBeEnabled();
  expect(socket.disconnect).toHaveBeenCalledTimes(1);
  expect(socket.io.listenerCount("reconnect_failed")).toBe(0);
  expect(open).not.toHaveBeenCalled();
});

it("reports the Agent tunnel failure separately and closes the failed socket", async () => {
  const { socket, open } = await startOpen({ error: "shell_connect_failed" });
  await act(async () => socket.emit("connect"));
  expect(screen.getByText(/could not open the Agent shell over WireGuard/)).toBeInTheDocument();
  expect(socket.disconnect).toHaveBeenCalledTimes(1);
  expect(open).toHaveBeenCalledTimes(1);
});

it("discards a late worker connection after switching devices", async () => {
  const { view, socket, open } = await startOpen();
  view.rerender(<RemoteShell device={{ agent_id: "agent-two" }} />);
  await act(async () => socket.emit("connect"));
  expect(socket.disconnect).toHaveBeenCalledTimes(1);
  expect(open).not.toHaveBeenCalled();
});
