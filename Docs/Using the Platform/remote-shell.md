# Remote Shell

Remote Shell opens an interactive PowerShell or shell session over the managed WireGuard tunnel. Use it for focused diagnostics, command-line repairs, and quick inspection when full automation is unnecessary.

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

Use `Disconnect` when finished.

## Read Status

- `Connection Established` means browser, Engine bridge, WireGuard path, and agent shell listener are connected.
- `Agent Onboarding Underway` means the SYSTEM agent socket is not ready yet. Wait for onboarding to finish, then retry.
- If the Site Worker is temporarily unreachable, Borealis tries the connection up to three times. If it still fails, check the worker on the Sites page.
- If the Site Worker connects but cannot open the Agent shell over WireGuard, check the tunnel and the Agent listener. In a cluster, check which Engine hosts the worker and which owns the VIP.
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

    - In a cluster, the VIP owner manages the WireGuard peer. The API replica reads the shared tunnel record and checks whether the Agent is registered with its Site Worker. The Site Worker opens the connection using the Agent address recorded in its VPN lease and the configured shell port. Only the Engine sends the Agent its tunnel configuration. A failed connection from a different API replica used to trigger an unnecessary Agent tunnel restart.
    - WireGuard tunnel is persistent and shared across operators.
    - Remote shell uses agent TCP shell listener on port `47002` by default.
    - Engine and Agent log a shared shell `session_id` for cross-runtime correlation.
    - A worker that loses its placement rejects further input on an open shell. A failed connection releases its activity slot if the Agent has received no execution grant. Once the Agent has received a grant, its terminal receipt settles the operation.
    - One active shell per browser/session owner is kept; superseded sessions close explicitly.
    - Tracked shell restart owns a separate operation from each shell. It joins the old listener generation, pending binds, superseded sessions and confirmed child exits before acknowledging a replacement listener. Concurrent restart requests reject before effects; uncertain exits remain charged. Every new shell still needs its own bound operation. Startup and supervisor recovery cannot enable unbound stdin before the first Agent socket connection.
    - Dispatch acknowledgement and TCP readiness are transport observations, not terminal receipts or proof that prior work stopped. Reconnect retries exact persisted completion; process-crash recovery cannot infer completion from listener absence or replay uncertain restart.

    ### Cluster troubleshooting

    - Check the worker route through the VIP, then establish the tunnel through the normal shared API. Record the VIP owner, Site Worker host and Agent handshake separately. To verify the complete path, open a shell on the designated test device and compare its hostname with inventory.
    - When the worker and VIP are on different Engines, trace a single connection from the worker Pod to the assigned Agent virtual IP and shell port. Compare TCP SYNs on the worker bridge, both Engine LAN interfaces and the VIP owner's WireGuard interface. On RC8, Flannel translated the Pod source to the worker Engine address. The VIP owner received the retransmissions and its forwarding policy dropped them before WireGuard egress. The same Agent completed its WireGuard handshake.
