# Engineering decisions

Work toward the authorized outcome. Separate expected behavior from the mechanism someone proposed. Record the invariant at stake and what observation would establish it. Prefer existing contracts and native mechanisms.

## Look for a common cause

When similar failures recur, compare the cases before adding another exception. What does the existing mechanism already guarantee? Is an invariant missing, or is the comparison enforcing incidental details? Which differences change safety or correctness? Reproduce a failing case and a legitimate counterexample. Choose a shared mechanism only when both the demonstrated behavior and maintenance cost justify it. Keep domain-specific protections.

Name the owner of each changed field, who observes effects and when authority ends. Prefer an existing supported mechanism when it reduces total responsibility, including operational and recovery cost. Use one installation architecture and the same substantive deployment path across channels. Preserve deliberate policy and trust differences. Retire the superseded path after verifying every supported consumer, predecessor and recovery procedure.

Prefer explicit ownership, semantic comparisons, durable checkpoints, idempotent actions and reconciliation toward the approved outcome. Avoid arbitrary sleeps, unrelated exceptions and frameworks built for hypothetical cases. Document what each recurring expensive check prevents, why the plan or direct result cannot establish it, and why that frequency is necessary. Test observation counts alongside rejection cases. Measure repeated parsing, redundant discovery or serial work before recommending an optimization.

## Bound the work

- Reuse the verified part of the plan. Installation, time passing and process replacement alone do not invalidate stable prerequisites. Recheck affected bindings if inputs change or a specific failure calls them into question. Never cache current execution authority as a prerequisite.
- Prefer deterministic product-native recovery. Preserve completed work and choose a different supported strategy only with evidence that it is safe. No external inference dependency for ordinary self-healing.
- For a proposed prerequisite identify the existing acceptance requirement or invariant, the demonstrated gap, why current handling or safe rejection is inadequate, and the smallest remedy. Do not extend operator scope through documentation or implicit gates.
- For product behavior consult [Architecture](../../Docs/Reference/architecture-overview.md) and the relevant domain breakdown. For cluster recovery use [Managing Engine Clusters](../../Docs/Engine/managing-engine-clusters.md). Keep recovery evidence with its original operation.
