# Remote Desktop

Remote Desktop opens a Windows endpoint in the browser through Borealis-managed WireGuard and Apache Guacamole. UltraVNC remains default protocol. Windows RDP provides native alternative when endpoint and credential support it.

<figure class="bo-screenshot">
  <img src="../Reference/images/repo_screenshots/Remote_Desktop.png" alt="Borealis Remote Desktop session" loading="lazy">
  <figcaption>Remote Desktop uses Guacamole over managed WireGuard tunnel.</figcaption>
</figure>

!!! info

    Use an Agent and Site Worker from the same supported generation. An older Agent may report the Windows service ready but cannot open a tracked viewer. If the Agent reconnects or its Site Worker changes, start a fresh session. Do not disable the firewall or expose a Windows listener to work around a connection failure.

## Launch Session

1. Open a Windows device.
2. Open `Remote Desktop`.
3. Under `Session Control`, choose `UltraVNC` or `Windows RDP`. UltraVNC is selected by default.
4. Select launch action.
5. For Windows RDP, select eligible stored Windows credential or enter username, password, and optional domain for current session.
6. Wait for readiness checks.
7. Work in browser viewer.

UltraVNC keeps shared collaboration behavior. Windows RDP creates separate native RDP session.

!!! info

    Slower endpoints can spend extra time on `Authenticating Session` while the Agent finishes service and listener checks. Borealis allows up to 60 seconds for Agent readiness and 75 seconds for complete browser setup so underpowered virtual machines have time to become ready.

## Use Session Controls

- Reconnect if the browser stream drops after it was already ready.
- Choose `Prefer Speed` or `Prefer Quality` when bandwidth or visual fidelity matters. For RDP, Speed turns off Windows visual effects. Quality requests lossless rendering and enables wallpaper, themes, font smoothing, full-window dragging, desktop composition and menu animations. Both can use the same color depth. Changing the preference reconnects the stream to apply the profile.
- Use the always-open display selector or the viewfinder to fit the full desktop or focus one monitor when the Windows endpoint has multiple displays.
- After a display is selected, Borealis switches the viewer to `Fit`, clips video and mouse input to that display, and previews that display region by itself. The viewfinder center-fits multi-display layouts so wide monitor spans stay inside the sidebar preview.
- Use `Fit` or `Scaled` when `Display: All` is selected. Single-display focus uses `Fit` only.
- Use Ctrl+Alt+Del from session controls when Windows secure desktop needs it.
- Disconnect when finished. Closing the browser leaves a short reconnect window.

## Availability Rules

- Remote Desktop needs a supported Windows agent.
- Agent must be online with WireGuard plus selected VNC or RDP role healthy.
- `guacd` must be available on the Engine.
- Browser traffic stays same-origin under Borealis HTTPS; no separate public VNC or RDP endpoint is used.
- Windows RDP requires supported Windows edition and account allowed to sign in through Remote Desktop. Borealis does not add users to `Remote Desktop Users` or `Administrators`, and does not change Group Policy.
- Stored RDP credentials must use `Windows` or `WinRM` connection type, `Machine` or `Domain` credential type, username, and password. Site-scoped credentials appear only for matching device site; global credentials appear for all sites.

!!! info

    New RDP sessions request current browser viewer resolution and track later viewer-size changes. Borealis does not yet enumerate or select existing Windows Remote Desktop Services sessions. Windows decides whether supplied account resumes existing session, and viewport update may resize resumed session. Multi-user terminal-server session selection remains unsupported.

!!! warning

    Do not expose endpoint VNC or RDP listeners directly. Borealis keeps remote desktop traffic behind managed WireGuard reachability, site-worker routing, and same-origin Guacamole browser proxying.

    Windows RDP role enables `TermService` and native Remote Desktop setting. It creates only `Borealis - RDP - WireGuard`: inbound TCP 3389 scoped to Agent WireGuard `/32` as local address and Engine WireGuard `/32` as remote address. It preserves unrelated firewall rules.

!!! tip

    If Remote Desktop is unavailable, check Device Summary Agent Health first, then Server Info for `remote-desktop-guacd` health.

    If UltraVNC reports an occupied port or a missing password, pause connection attempts. Ask the endpoint administrator to compare the listener with the current Borealis UltraVNC service and its child processes. A previous process can still hold the port. Resolve the conflict in an approved maintenance window before reconnecting. Keep authentication enabled and allow any lockout to clear.

??? example "Detailed Codex Breakdown"

    ### API endpoints

    - `GET /api/vnc/viewers` - report Guacamole availability.
    - `POST /api/vnc/establish` - establish VNC or RDP session selected by `protocol`; omitted protocol defaults to `vnc`.
    - `POST /api/vnc/disconnect` - leave or close selected protocol session.
    - `POST /api/vnc/handoff` - reassign session-owner metadata.
    - `GET /api/vnc/sessions` - list active sessions.
    - `POST /api/agent/vnc/ensure` - agent readiness and session metadata.
    - `POST /api/agent/rdp/ensure` - Agent-authenticated RDP WireGuard scope and role readiness.

    ### Related documentation

    - [Remote Shell](remote-shell.md)
    - [Server Info](server-info.md)
    - [Agent Runtime](../Reference/Core%20Runtimes/agent-runtime.md)
    - [Engine Runtime](../Reference/Core%20Runtimes/engine-runtime.md)
    - [Security Whitepaper](../Reference/security-whitepaper.md)

    ### Source map

    - Remote Desktop UI: `Data/Engine/Containers/webui-frontend/data/web-interface/src/Devices/Tabs/Remote_Desktop.jsx`
    - Remote Desktop API routing: `Data/Engine/Containers/api-backend/cmd/api-backend/vnc_runtime.go`
    - RDP session broker: `Data/Engine/Containers/api-backend/cmd/api-backend/rdp_runtime.go`
    - Guacamole bridge: `Data/Engine/Containers/site-worker/data/services/RemoteDesktop/guacamole_proxy.py`
    - Agent VNC role: `Data/Agent/internal/roles/vnc/`
    - Agent RDP role: `Data/Agent/internal/roles/rdp/`

    ### Runtime behavior

    - The viewer is Windows-only. Device Summary passes the selected Windows Agent through navigation state. For a missing or mismatched selection, the route resolves device details and checks identity and platform before mounting the viewer. A Linux or unresolved endpoint cannot start viewer discovery through this path. This check is outside the protocol connection budget. Server authorization still applies.

    Guacamole bridge cleanup owns both forwarding tasks and each current guacd writer, including interrupted handshakes and retry attempts. Outer cancellation cancels and joins owned forwarding work, then joins writer closure through one shielded cleanup task; repeated cancellation cannot abandon that task. An independently canceled forwarding task fails bridge completion after cleanup. Expected WebSocket closure retains the existing caller classification, while other forwarding or stream-cleanup failures use fixed internal errors and cannot log successful bridge completion. This cleanup establishes the local transport outcome only. The proxy uses that evidence to settle the viewer’s separate admission as described below. Closing a viewer does not establish endpoint desktop termination.

    - Engine asks the Agent for the current runtime VNC credential only when establishing a live session.
    - Browser receives a Borealis one-time token, not the UltraVNC password.
    - Guacamole connects through local `guacd`, then to the agent VNC listener over WireGuard.
    - RDP launch accepts manual fields `rdp_username`, `rdp_password`, and optional `rdp_domain`, or `credential_id`. Manual password stays in current browser memory only for reconnects and is cleared on operator disconnect. Stored credential secret is decrypted inside Engine and never returned to browser; WebUI sends only credential ID.
    - Engine repeats stored-credential site, credential-type, connection-type, username, and password checks before decrypting and forwarding session material through authenticated site-worker route.
    - RDP uses Network Level Authentication (`security=nla`) and accepts endpoint-managed RDP certificate inside WireGuard path (`ignore-cert=true`). Guacamole disables RDP drive, printing, and audio redirection.
    - Windows Agent RDP role sets `fDenyTSConnections=0`, configures `TermService` for automatic startup, starts service when needed, and reports role health as `Borealis Agent - RDP`. It never mutates local groups or Group Policy.
    - RDP role owns only firewall rule `Borealis - RDP - WireGuard`. Rule allows TCP 3389 from Engine WireGuard `/32` to Agent WireGuard `/32`; ensure loop replaces this exact rule only when its managed scope drifts, re-queries created rule and filters, and leaves unrelated Windows Firewall configuration untouched.
    - Engine checks for the VNC RFB banner before opening the browser socket. This readiness check reads only the 12-byte protocol banner; it does not select VNCAuth or send a password, so it cannot consume an UltraVNC login attempt. Failures retain `vnc_backend_no_rfb_banner` for API compatibility and report `probe_stage` as `dial_failed`, `banner_read_timeout`, `banner_short_read`, or `invalid_banner`, plus attempt count and elapsed time. Engine logs the same structured stage so TCP refusal is no longer mislabeled as a listener that accepted TCP. The probe keeps existing fast and recovery wait budgets and does not add connections.
    - VNC role keeps UltraVNC available after firewall scope and runtime credentials are ready. Firewall mutation or verification failure keeps role non-ready even when local listener is accepting connections.
    - Agent VNC config sets UltraVNC `[admin]` values `primary=1` and `secondary=1` so multi-monitor Windows endpoints start Guacamole sessions with the full desktop framebuffer instead of primary-only capture.
    - VNC establish allows Agent credential and service readiness calls up to 60 seconds. Engine-side establish work is capped by `BOREALIS_VNC_ESTABLISH_DEADLINE_SECONDS`, defaulting to 75 seconds and clamped to 75 seconds so post-readiness RFB and Guacamole checks retain bounded time.
    - Site-worker registration performs a non-auth RFB security preflight before handing healthy launches to Guacamole. The preflight reads the RFB security-type list only; it does not select VNCAuth, send the UltraVNC password, or consume a login attempt. It fails fast when UltraVNC returns security type `0`, such as `This server does not have a valid password enabled`, so operators are not left waiting on guacd retries that cannot succeed. Password-not-enabled failures return `vnc_password_not_enabled` as a non-retryable session error because Engine credential rotation cannot repair an UltraVNC listener that is not accepting password auth. UltraVNC lockout text returns `vnc_auth_lockout` as a non-retryable session error because another immediate connection attempt extends endpoint-side recovery instead of fixing the listener. Disable with `BOREALIS_VNC_SECURITY_PREFLIGHT=0`; tune the single TCP/read timeout with `BOREALIS_VNC_SECURITY_PREFLIGHT_TIMEOUT_SECONDS`.
    - Site-worker registration can perform a bounded RFB VNCAuth probe before the browser socket opens when `BOREALIS_VNC_AUTH_PROBE=1` or when a caller explicitly sends `auth_probe=true`. Keep this diagnostic off for first attempts because each probe consumes an UltraVNC login attempt and can trigger lockout or credential-rotation recovery on slower endpoints. If the first browser/Guacamole open fails, WebUI enables request-scoped `auth_probe` on the second establish attempt so Engine can distinguish credential/auth failure from target-side Guacamole transport failure. The site-worker and Go broker log structured probe fields including stage, server version, offered security types, selected security type, auth result, framebuffer dimensions, elapsed time, and socket error without logging the VNC password or challenge-response bytes.
    - RFB security type 2 VNC Authentication is legacy protocol compatibility, not Borealis application cryptography. [RFC 6143 section 7.2.2](https://datatracker.ietf.org/doc/html/rfc6143#section-7.2.2) specifies a server 16-byte challenge and a client 16-byte DES response. Borealis limits that DES use to optional Engine auth-probe diagnostics and Windows Agent UltraVNC stored-password config generation. Borealis does not use DES for operator sessions, cookies, API tokens, Aegis storage, WireGuard, TLS, passkeys, MFA, or browser transport.
    - Engine VNC readiness waits can be tuned with `BOREALIS_VNC_ESTABLISH_DEADLINE_SECONDS`, `BOREALIS_VNC_LIVE_CREDENTIAL_WAIT_SECONDS`, `BOREALIS_VNC_START_READY_WAIT_SECONDS`, `BOREALIS_VNC_RFB_FAST_READY_WAIT_SECONDS`, `BOREALIS_VNC_RFB_READY_WAIT_SECONDS`, `BOREALIS_VNC_SECURITY_PREFLIGHT_TIMEOUT_SECONDS`, `BOREALIS_VNC_AUTH_RETRY_CREDENTIAL_WAIT_SECONDS`, `BOREALIS_VNC_AUTH_RETRY_START_READY_WAIT_SECONDS`, `BOREALIS_VNC_AUTH_RETRY_READY_WAIT_SECONDS`, `BOREALIS_VNC_AUTH_RETRY_COOLDOWN_SECONDS`, and `BOREALIS_VNC_AUTH_LOCKOUT_COOLDOWN_SECONDS`. Per-step waits and auth retry cooldowns are clipped to the active establish deadline.
    - Engine calls Agent `vnc_start` synchronously through the site-worker before issuing a browser Guacamole token, so stale TCP listener probes cannot race ahead of Agent-side VNC config and service readiness.
    - Browser startup has a 75-second operator-facing connection budget and at most two establish attempts per Connect action. The site-worker owns Guacamole backend retries inside that window, so failed first frames do not churn overlapping Guacamole tokens or stack multi-minute VNC attempts against one endpoint.
    - Engine debounces Agent `vnc_stop` after operator disconnect with `BOREALIS_VNC_STOP_DEBOUNCE_SECONDS` so quick reconnects do not fight an in-flight UltraVNC stop.
    - Site-worker emits `first_frame` events after Guacamole sees the first display instruction, and the Engine records `first_frame_at` on the shared VNC session snapshot.
    - Guacamole startup treats post-ready backend status `519` as a target-side Guacamole transport failure after guacd has already tried its configured VNC autoretry path. Borealis keeps Guacamole VNC `autoretry=3` for parity with the pre-hardening Remote Desktop path, but the site-worker does not stack additional fresh guacd sessions for the same `519` failure. If guacd still fails, Engine records a Guacamole transport failure instead of assuming password failure. Guacd mirrors normal daemon output to K3s pod logs for `deployment/remote-desktop-guacd` and keeps only transient in-container file logs under `/tmp/borealis-guacd-logs`.
    - Explicit VNCAuth diagnostics can report `vnc_auth_failed`. The next establish request uses the existing Agent `vnc_auth_retry` reason so the Agent rotates the runtime VNC credential and rewrites UltraVNC config without changing Agent code. Password-not-enabled preflight failures are kept separate as `vnc_password_not_enabled` and do not start Agent credential rotation.
    - Engine treats `vnc_auth_retry` as single-flight per Agent. While UltraVNC is restarting or settling after credential rotation, additional establish requests receive `vnc_auth_retry_in_progress` or `vnc_auth_retry_settling` with `retry_after_seconds` instead of sending another credential rotation request. Auth retry and UltraVNC lockout settle hints default to 30 seconds and are capped by the 75-second establish deadline; after that window, normal launches try the current credential through Guacamole, while explicit diagnostic launches can still request the RFB auth probe.
    - Remote Desktop speed/quality preference is a two-state WebUI toggle. `Prefer Speed` sends performance `-2` and `image_codec=jpeg`; `Prefer Quality` sends performance `2` and `image_codec=png`. For RDP, Speed requests 16-bit color and disables wallpaper, theming, font smoothing, full-window drag, desktop composition, and menu animations. Quality requests 24-bit color and lossless output and enables all listed visual effects. Both profiles keep bitmap, offscreen and glyph caching enabled and send `disable-gfx=false`. With the RDP Graphics Pipeline active, guacd 1.6.0 requires 32 bpp and logs that it ignores the requested depth. This message alone does not indicate a failed profile change. Verify the negotiated rendering, visual effects, input and resizing after reconnect. The setting flows from WebUI through the Go broker into the Site Worker Guacamole session. Changing it during active or connecting session disconnects browser stream and reconnects so Guacamole can renegotiate image codec and performance arguments.
    - WebUI measures remote desktop display surface before RDP establishment and sends validated `width`, `height`, and `dpi` values through Go broker. Guacamole starts session at that viewer size with `resize-method=display-update`; browser sends later Guacamole `size` instructions after debounced viewer resize events. Borealis does not inspect Windows session inventory, select among Remote Desktop Services users, or distinguish new sessions from resumed sessions. Windows owns account-session reconnection behavior, and display-update can resize resumed session.
    - WebUI display focus is client-side only: Guacamole keeps one full-framebuffer VNC session, while `Remote_Desktop.jsx` positions and scales the Guacamole display element inside an overflow-hidden clip layer to crop one monitor. `Display: All` supports `Fit` and `Scaled`; single-display focus forces `Fit` and clamps mouse coordinates to the selected display.
    - Windows Agent display topology prefers active monitor geometry from `EnumDisplayMonitors` when that data is at least as complete as `EnumDisplaySettingsEx`. This preserves physical positions such as secondary monitors to the left of the primary monitor instead of trusting a stale or flattened display-settings layout.
    - When live Agent topology only reports one display but the Guacamole framebuffer is clearly wider, WebUI uses `display_virtual_bounds` first to project the reported monitor into framebuffer coordinates, then uses reported framebuffer gaps when one monitor size is known. If Windows collapses the whole desktop into one very-wide display, WebUI uses aspect-ratio priors to expose best-effort display rows without hardcoding pixel resolutions.
    - Agent VNC and RDP start handlers return immediately when cached ready configuration still matches and local listener remains reachable. Heavy PowerShell, service, and firewall reconciliation runs at most every five minutes during steady state or immediately after desired scope/configuration changes.
    - Tracked `rdp_start` settles only its original readiness-command reference after native commands, output and local probe cleanup join. Unknown wait retains custody. Existing host-event admission and exact Agent receipt remain authoritative; `ready=true`, acknowledgement and TCP reachability cannot substitute. An Agent with an available operation journal also advertises `worker_operation_desktop_version=1`. Older connections fail before VNC control or browser admission. Each tracked VNC control owns its foreground work only. Command output and the credential response never enter terminal evidence.
    - Browser registration independently requires the signed operator, Agent, hostname, Site and route generation, the connected socket and the expected WireGuard lease. The Site Worker charges one local admission per viewer before probing. The pending one-time token expires at the earlier of the configured lifetime and signed deadline. Only one opener can reserve it. A fully joined failure before transport confirmation can return it within its original deadline. Confirmation, revocation, expiry and uncertain writer closure preclude reuse.
    - The Worker orders Guacamole connect and client writes against withdrawal of the recorded placement and admission. Direct RDP disconnect matches the operator and session. An UltraVNC participant can leave independently. Only the authorized collaboration close removes the whole shared session. On Agent loss the bridge withdraws local viewers. A replacement Worker cannot assume an old connection. Reconnect through the broker.
    - The browser refreshes UltraVNC metadata every four seconds without overlapping requests. Match the exact session and the Agent ID returned at establishment. An API replica without the local collaboration record checks current device access and the routed Worker’s authenticated internal `POST /remote-desktop/vnc/participant` read. Only a matching pending or connected VNC viewer with the same operator, device, generation and live admission can return its participant ID. This read cannot mint a token, rebuild the collaboration map or grant control. A partial response preserves the display geometry from establishment. Ignore stale replies after reconnect. A confirmed absence on the current attempt still closes the display.
    - An authorized disconnect can reach the Worker before the last buffered browser input. After the first frame the Worker discards that input and completes normal cleanup. The input guard must still succeed. A prior Agent loss, a placement failure or a backend error cannot use this path to claim success. A first-frame instruction alone does not prove interactive usability.
    - Pending expiry or withdrawal clears in-memory credentials. An opened bridge must join both forwarding tasks and prove writer closure before settlement. On a lost receipt acknowledgement the original Worker retries the same terminal receipt only, up to five deliveries. An uncertain cleanup or process loss without a committed receipt leaves the durable charge unresolved. Inspect Worker placement, activity and cleanup diagnostics before recovery. Never infer closure from a lost socket or replay a host command to settle a receipt.
    - RDP establishment probes Agent TCP 3389 across WireGuard after Agent reports local readiness. Failed first probe sends one `rdp_transport_recovery` request that bypasses cached readiness, forces service/firewall reconciliation, and performs one final bounded TCP probe before returning `rdp_backend_not_ready`.
    - A stopped UltraVNC service cannot own a surviving TCP listener. Before starting the service the Agent checks the configured local port. An accepting listener triggers an SCM recheck for an independent start. If the service is still down, report the conflict and leave the listener alone. A reload requires a confirmed stop. Failed starts preserve the outstanding configuration reload. Passive health checks can revoke readiness but cannot reestablish it. The next successful reconciliation restores the fast path.
    - To diagnose an occupied port, compare the listener owner from `Get-NetTCPConnection -LocalPort 5900 -State Listen` (use the configured port) with `Win32_Service` for `BorealisAgentUltraVNC` and `Win32_Process` for `winvnc.exe`. Compare parent IDs and creation times. A separate listener PID can be normal for a service child. A listener process older than the current service process cannot be its new child. Do not collect command lines, configuration contents or credentials. A successful TCP check alone cannot prove ownership or RFB readiness.
    - Agent readiness serializes local lifecycle mutation, coalesces overlapping background recovery checks, stops foreground lock waits when request budget expires, and rechecks ready state after another request completes. VNC still gives pending services time to settle, force-kills stuck `STOP_PENDING` UltraVNC processes after grace time, and waits for listener before reporting ready.
    - VNC and RDP firewall commands inspect Borealis-owned rule description, protocol, port, and address filters. Matching rules remain untouched; drifted rules are replaced. Agent creates Windows NetSecurity single-host filters with documented bare IPv4 syntax and accepts only that address or its exact `/32` equivalent during read-back verification, avoiding representation mismatches without broadening access. Readiness logs include lock, enablement, firewall, config, service, and listener phase durations. PowerShell postcondition failures include observed rule/filter values.
