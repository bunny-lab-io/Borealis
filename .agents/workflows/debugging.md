# Investigate a failure

1. Locate the last verified success and first failed predicate. Identify the component, operation, owner and execution boundary. Preserve evidence before cleanup. Distinguish a stopped observer from a stopped operation.
2. List the expected state, observations, competing causes and a test that could disprove each. Compare a prior success with the same relevant dependencies. Separate environmental triggers, product defects and harness failures. Timing alone does not prove causality.
3. Reproduce narrowly with a sanitized fixture or recorded-state replay. Include a valid intermediate state and unsafe counterexample. Prefer a failing control on the prior code where practical. Change one demonstrated cause at a time.
4. Classify incomplete work as verified complete, absent, safely resumable, uncertain or conflicting. Retry only bounded safe reads or verified idempotent effects under current authority. Reconcile an uncertain write before any further mutation. Do not reset budgets or extend deadlines to disguise deterministic failures. Reconcile the last verified effect, then recover automatically within current authority when repetition is safe.
5. Verify the correction and safety rejections independently. Preserve the incident, resolution and residual risk. A green final state alone cannot establish how recovery occurred.

For distributed work, follow [cluster recovery and diagnostics](../../Docs/Engine/managing-engine-clusters.md). Preserve actionable stage, duration, cause and outcome through each layer. Treat unexplained stops as defects. Use the domain runbook for diagnosis and repair. Never turn a fixture shortcut into production behavior.
