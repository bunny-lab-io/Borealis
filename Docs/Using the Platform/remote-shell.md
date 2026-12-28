# Remote Shell

Remote Shell opens an interactive PowerShell session on Windows or a Bash or sh session on Linux over the managed WireGuard tunnel. Use it for focused diagnostics, command-line repairs, and quick inspection when full automation is unnecessary.

<figure class="bo-screenshot">
  <img src="../Reference/images/repo_screenshots/Device_Remote_Shell.png" alt="Borealis Remote Shell" loading="lazy">
  <figcaption>Remote Shell bridges operator shell sessions to the agent over the persistent WireGuard tunnel.</figcaption>
</figure>

## Open Shell

1. Open a device.
2. Open `Remote Shell`.
3. Select `Open Shell`.
4. Wait for the tunnel and shell readiness check.
5. Run commands in the terminal area.

Use `Disconnect` after the command finishes. If a shell closes during a command, check its effects before running it again. Activity History reports how the shell exited. It cannot confirm the result of every command.

In a cluster the Site Worker and the Engine that owns the virtual IP (VIP) can run on different machines. If either owner changes or the worker’s temporary identity expires, open a new shell after the device reconnects.

## Read Status

- `Connection Established` means browser, Engine bridge, WireGuard path, and agent shell listener are connected.
- `Agent Onboarding Underway` means the SYSTEM agent socket is not ready yet. Wait for onboarding to finish, then retry.
- If the Site Worker is temporarily unreachable, Borealis tries the connection up to three times. If it still fails, check the worker on the Sites page.
- If the Site Worker connects but cannot open the Agent shell over WireGuard, check the tunnel and the Agent listener. In a cluster, check which Engine hosts the worker and which owns the VIP.
- On Linux, a healthy tunnel and a listening Agent can still coexist with a blocked shell connection. Check the host firewall policy for traffic from the Engine’s WireGuard address to the Agent’s shell port over the tunnel. Keep the port closed to the LAN and the internet.
- Quiet shell sessions stay connected through keepalive pings even when no visible output is flowing.

## When To Use Other Tools

- Use File Management for browse, upload, download, and edits.
- Use Process Management for process inspection and End Task.
- Use Service Management for service start, stop, and restart.
- Use Scheduled Jobs or Scripts when the same command should run on more than one device.

??? example "Detailed Codex Breakdown"

    ### API endpoints

    - `POST /api/shell/establish` - prepare shell session for an in-scope device.
    - `POST /api/shell/disconnect` - disconnect shell session.
    - `POST /api/tunnel/connect` - ensure tunnel material for in-scope agent.
    - `GET /api/tunnel/status` - tunnel status by agent.
    - `GET /api/tunnel/active` - active tunnel list.
    - `POST /api/agent/vpn/ensure` - persistent agent tunnel bootstrap.
    - `POST /api/agent/vpn/ready` - active tunnel readiness for dispatch.

    ### Related documentation

    - [Remote Desktop](remote-desktop.md)
    - [Engine Log Access](engine-log-management.md)
    - [Agent Runtime](../Reference/Core%20Runtimes/agent-runtime.md)
    - [Security Whitepaper](../Reference/security-whitepaper.md)
    - [SSH Connection Logic](../Reference/ssh-connection-logic.md)

    ### Source map

    - Remote Shell UI: `Data/Engine/Containers/webui-frontend/data/web-interface/src/Devices/Tabs/Remote_Shell.jsx`
    - Shell API: `Data/Engine/Containers/api-backend/cmd/api-backend/remote_shell.go`
    - Shell bridge/runtime: `Data/Engine/Containers/site-worker/data/services/job_scheduler/worker_socket.py` and `Data/Engine/Containers/site-worker/data/services/WebSocket/vpn_shell.py`
    - Tunnel service: `Data/Engine/Containers/api-backend/cmd/api-backend/vpn_tunnel.go`
    - Agent shell role: `Data/Agent/internal/roles/remote_shell/`
    - Agent WireGuard role: `Data/Agent/internal/roles/wireguard_tunnel/`

    ### Runtime behavior

    - In a cluster, the Site Worker presents the signed Remote Shell approval and its Pod-bound identity to the VIP over HTTPS. Traefik routes only the shell upgrade to the active local API via the `worker-shell` Service. That replica verifies worker identity through the Operator, matches the scheduled shell operation to the current placement and device, and checks the assigned WireGuard key and address against the local listener. Only the Engine selects the destination and configured shell port. Standalone workers connect directly as before.
    - The activity hostname and the inventory hostname can differ in case. The relay matches them case-insensitively, just like Worker results. Hostname alone never identifies the endpoint. The signed device GUID, Agent ID, Site, operation, current placement and WireGuard peer must still agree.
    - The relay checks placement and peer before forwarding input. It rechecks worker identity and ownership every three seconds even when idle. Loss of authority, identity expiry or a failed check closes both connections. An approved bind is required before input and the Agent still obtains the execution grant. The relay cannot select arbitrary ports or accept desktop sessions.
    - WireGuard tunnel is persistent and shared across operators.
    - Remote Shell uses the Agent TCP listener on port `47002` by default. Linux tunnel setup does not manage host firewall rules. For a timeout before input, correlate the Worker connect result with the current handshake, Agent listener and process identity. Check the effective interface and source zones, services, rich rules and policies. A single negative port query cannot establish the effective verdict.
    - Engine and Agent log a shared shell `session_id` for cross-runtime correlation.
    - A worker that loses its placement rejects further input on an open shell. A failed connection releases its activity slot if the Agent has received no execution grant. Once the Agent has received a grant, its terminal receipt settles the operation.
    - Only an explicit `vpn_shell_close` on a bound session adds `reason: close_request` to the internal close frame. For the matching session, the Agent stops input by closing stdin and allows up to one second for the interpreter to exit on EOF. No command is injected. Supersession, lost authority, older unmarked frames and transport failures retain immediate teardown. Concurrent cancellation can interrupt the grace period. The deadline triggers the existing teardown, never a success receipt. The original process `Wait` supplies the actual result, including any nonzero exit. An unconfirmed exit keeps the operation charged.
    - One active shell per browser/session owner is kept; superseded sessions close explicitly.
    - Tracked shell restart owns a separate operation from each shell. It joins the old listener generation, pending binds, superseded sessions and confirmed child exits before acknowledging a replacement listener. Concurrent restart requests reject before effects; uncertain exits remain charged. Every new shell still needs its own bound operation. Startup and supervisor recovery cannot enable unbound stdin before the first Agent socket connection.
    - Dispatch acknowledgement and TCP readiness are transport observations, not terminal receipts or proof that prior work stopped. Reconnect retries exact persisted completion; process-crash recovery cannot infer completion from listener absence or replay uncertain restart.

    ### Cluster troubleshooting

    - Check the worker route through the VIP, then establish the tunnel through the normal shared API. Record the VIP owner, Site Worker host and Agent handshake separately. To verify the complete path, open a shell on the designated test device and compare its hostname with inventory.
    - For split placement check the VIP owner’s local `worker-shell` Service endpoint, the Operator identity decision, the matching operation and the current WireGuard peer. A healthy handshake alone does not prove shell connectivity. Verify an authorized hostname response and clean exit. An old worker must lose its existing session when its assignment is withdrawn.
