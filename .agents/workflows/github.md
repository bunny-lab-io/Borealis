# Issues, review and publication

## Establish ownership

Read the issue, recent edits, comments, reviews, base, head, ancestry, CI and local work before editing. For GitHub or Gitea retain an issue goal covering expected behavior, subsystem, relevant documentation, validation, SBOM and debt impact. Reuse the established implementation branch and PR. For a new source issue without an implementation PR, use `issue/<dashed-name>` and open its PR. Discussion, tracking and diagnosis alone do not require code PRs.

Prefer authenticated local Git and the service CLI where available. CLI and connector authentication are independent. Discover actual supported connector operations and schemas before use. Never extract credentials or print raw secrets or encoded content. If no authorized method works, preserve local changes and report the exact limitation.

## Publish without losing history

- Reconcile the remote head immediately before publishing. Preserve dirty files, original commits, types, modes, symlinks, deletions and binary contents. Stop on unexpected divergence. Never blindly reset, replay integrated changes or force-push.
- If using supported Git Objects operations, create blobs and a complete equivalent tree against the correct base tree. Verify tree identity, parent and message. Update the ref with the expected current SHA and force disabled. Preserve originals under handoff refs before reconciling different commit IDs. Verify ancestry and exact tree equality.
- Verify the resulting branch, PR head, tree and checks on that revision. Keep review scope and integration evidence in the PR, ongoing progress in the issue. Record agreed scope, acceptance and deferrals in both before requesting merge.

## Track clustering

Read the [current tracker](https://github.com/bunny-lab-io/Borealis/issues/530) resume, decisions, register and latest reviews. Resolve the current PR from the tracker. Fetch the issue immediately before updating its body in place. Reconcile concurrent edits, preserve history and links, and verify the result. The former append-only process is superseded here. Do not repeat the historical compaction.

Aim for a resume of at most 200 words and an active summary of roughly 1,500–2,500 words without losing evidence. Include PR, full SHA, exact-head validation, deployed identity, actual progress, operation IDs, unfinished work, missing approvals, cleanup, first remaining production gap and precise next action. Maintain the permanent tree from the canonical register using the tracker instructions. Verify unique IDs and totals before publication. Do not change the denominator or acceptance decisions by inference.

Keep milestone estimates, comparisons and charts exclusively in the tracker. Judge implementation, validation and live gaps against existing criteria. Justify each change, count shared results once unless distinct outcomes are evidenced and carry forward unchanged estimates when evidence is insufficient. Preserve history. Use the equal-weight mean of unrounded milestone values displayed to one decimal. Never infer weights or regressions from unverifiable historical aggregates. Propose recalibrations with both bases and their effects before adoption. Completion estimates neither predict deployment nor grant acceptance.

## Merge only when authorized

Require explicit permission for the exact deliverable and target. Recheck scope, current head, required CI, approved reviews, resolved comments and absence of unrelated changes, conflicts or known breakage. Missing, skipped, pending, failing or wrong-revision checks block merge. An early scoped merge still needs all its safeguards. Risk acknowledgement cannot waive validation. Ask before conflict resolution.

Reserve `ISSUE RESOLVED: Merge Pull Request?` for completion of the entire issue. Keep larger objectives open after a partial merge. Avoid automatic closing references to unfinished work. Verify the resulting merge, ancestry and issue state. Close only satisfied issues within authority. Record remaining work, reconcile local state and clean up only explicitly authorized, identified branches and worktrees.
