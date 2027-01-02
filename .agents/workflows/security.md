# Security and privilege

Verify scope, current branch, target host and path, operation, possible side effects, least privilege and documented procedure before privileged work. Use elevated privileges only for necessary authorized deployment, builds, diagnostics, permission checks or repair. Never use them to overcome incomplete instructions, failed validation or unresolved decisions.

Respect trusted boundaries, validate caller-controlled data server-side, preserve meaningful syntax and test malformed input and redaction. Follow the [API reference](../../Docs/Reference/Data%20and%20Schema/api-reference.md) and [security reference](../../Docs/Reference/security-whitepaper.md). Never use a failing security check as a reason to disable it.

## Sandbox failures

If namespace creation fails before the command runs, check the actual kernel, sandbox and AppArmor diagnostics. Prefer a narrow supported configuration or operator-managed environment. Host-wide relaxation is a last resort for the operator on an explicitly authorized isolated development host. Do not apply it automatically or persist it without separate permission. Never change production or unrelated hosts. Report the exact failure if unresolved.

On Linux, a failure such as `bwrap: loopback: Failed RTM_NEWADDR: Operation not permitted` may accompany an AppArmor `unprivileged_userns` denial. Check the actual denial first. If narrower options failed and the operator explicitly approved a temporary change on the dedicated development host, the developer can run `sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0`. This affects the entire host until restored or rebooted. Never automate the relaxation. Verify namespace access with `unshare --user --map-root-user --net sh -c 'ip link set lo up && ip link show lo'`.

## Dependabot

Read the exact alert via the authenticated Dependabot API first. Resolve the repository from the checkout unless explicitly supplied. For a queue request list open alerts with pagination. If inaccessible, check alternative authorized access before requesting sanitized alert text or a screenshot.

Retain alert number, state, URL and dates, dependency ecosystem, manifest, scope, relationship and tags, advisory identifiers, severity, CVSS, weaknesses, summary, vulnerable ranges, functions and first patched version. Create a separate issue per alert before implementation. Include reachability, runtime, authentication, exposure, confidentiality, integrity and availability impact, project criticality, minimal remediation, migration, validation and documentation obligations.

Follow the operator's order. Use a separate issue branch and PR for each unless explicitly directed otherwise. Use native minimal updates with the documented toolchain. Verify module resolution, lockfiles, relevant tests, generated artifacts and SBOM. Prefer a verified fix followed by rescan after authorized integration. Do not dismiss or manually close alerts without explicit direction. Record the reason for any authorized dismissal.
