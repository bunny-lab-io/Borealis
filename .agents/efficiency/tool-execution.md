# Tool execution and evidence

Use a small deterministic computation for deterministic work. Choose the runtime's available programmatic tools, standard libraries or ordinary local commands. No particular execution interface, model or experimental feature is required. Do not install RTK, rewriting hooks, external proxies, third-party inference services or global dependencies to reduce context.

1. Decide what question the command answers and which fields can safely leave the host. Validate paths, identities and input shape. Prefer structured output. Filter locally before returning data to the model.
2. Batch independent reads within CPU, memory, I/O, network and remote service limits. Serialize conflicting writes, approvals, dependent actions and shared-state operations. Bound process lifetimes and concurrency. Check exit status for every worker and pipeline stage, including the producer.
3. Select relevant source sections, changed files, failing tests, CI conclusions by head, new log records and materially changed observations. For incremental evidence retain a reliable cursor, such as file identity and byte offset or a journal cursor. Detect rotation, truncation, gaps and partial records. Recover the missing interval or state the limitation.
4. Compare structured inventories by stable keys. Correlate operation IDs and timestamps, account for clock differences and overlapping durations, and calculate totals from the canonical set. Check for missing or duplicate records. Keep estimates separate from measurements. Never claim token or time savings without a measurement.
5. Preserve reproducible evidence outside tracked source. Record source, scope, time, command, return code, filters and protected evidence location. Retain necessary originals securely, encrypt sensitive evidence and disclose only allowlisted fields. Never print secret payloads, raw authentication responses or unbounded binary output.
6. Keep unexpected warnings, errors, skipped or incomplete validation, uncertain effects, security findings and integrity risks visible. Inspect protected originals if summaries are incomplete or contradictory. Empty output cannot establish absence without successful coverage. Reuse verified results only while relevant inputs and validity conditions hold.

Reuse observations while their identity, dependencies and freshness conditions hold. Record elapsed work and waiting separately, transferred and reused bytes, repeated reads, attempts, intervention and observed outcome where material. Compare equivalent workloads. Preserve relevant failures and uncertainty. Claim improvements only from measurements.

For repeated transformations use existing tools first. A short one-off calculation need not become a repository utility.
