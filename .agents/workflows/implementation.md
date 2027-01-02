# Implement a change

Trace the real entry point, callers, tests and error handling. Read the relevant breakdown before editing generated files, vendored code, runtime scripts, migrations or deployment artifacts. Use existing conventions. Change durable source, regenerate from its owner and check the diff for unrelated changes. Keep failure behavior observable. Preserve existing behavior unless the authorized objective requires a change.

Trace change impact through declared inputs, shared dependencies, contracts, generated artifacts, version skew and effective configuration. Update only the compatible affected set. Use the supported coordinated path when safety requires coupled changes. Establish recovery responsibility before disruption. Check service readiness before transfer and current exclusive authority before activation. Keep both checks valid through handoff.

| Change | Read and apply |
|---|---|
| Public routes or external input | [API reference](../../Docs/Reference/Data%20and%20Schema/api-reference.md) and [input conventions](../../Docs/Reference/ui-and-notifications.md). Validate at the server boundary. Include negative tests, documentation and regenerated route inventory. |
| Database interactions, including diagnosis | [Database reference](../../Docs/Reference/Data%20and%20Schema/db-reference.md). Minimize connection lifetime. Release before unrelated computation and external calls. |
| Interface or navigation | [UI and notifications](../../Docs/Reference/ui-and-notifications.md). Check layout, grid selection, routes, toasts and field handling. Use the style template only as reference. Supply a preview path or reproduction and browser notes where practical. Run applicable checks too. |
| Build inputs, dependencies or new tests | [Unit testing](../../Docs/Reference/Unit_Testing.md). Reconcile owning manifests, lockfiles, inventories, documentation and SBOM. |

Do not run npm or Vite builds from staged Agent or Engine source, including container data directories. Use documented isolated validation copies or an explicitly authorized remote runtime. Do not deploy merely to inspect page formatting. Keep test dependencies, virtual environments, reports, binaries and caches outside staged source.
