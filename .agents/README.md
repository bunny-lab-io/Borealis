# Maintaining repository instructions

The root AGENTS.md carries universal safeguards and a task table. Read the matching files explicitly before each kind of work. Combine rows for mixed tasks. The table is the direct route, so a deployment should not require traversing a chain of READMEs. A nested instruction may add local constraints. Check the effective instructions when changing directories or worktrees.

| Location | Responsibility |
|---|---|
| `conduct/` | Operator interaction, evidence-based decisions and engineering tradeoffs |
| `workflows/` | How to carry out and verify a particular kind of work |
| `efficiency/` | Tool use, evidence selection and context management |
| `tools/` | Optional, standalone development utilities |
| `skills/` | Reserved for future native skills. Create only for a real skill. |

Keep portable behavior here, domain knowledge under [Docs](../Docs/index.md), objectives and decisions in issues, review in PRs, and private records on the control host. Place a rule once at the narrowest effective level. Use lowercase directories and kebab-case names except conventional filenames. Keep the tree tracked in Git. Check ignore rules and staged files when adding material.

Aim for 6–10 KiB in the root. The runtime's effective project instruction budget can be different and is shared with nested files. Check applicable configuration and use the installed runtime's prompt inspection facility if available. Compare a fresh root prompt and a nested one, especially after an override or budget change. Inspect locally without saving credentials or unrelated prompt content. Test representative routes and verify that unrelated modules are absent at startup. Do not change global settings to make the instructions fit.

Run the [optional validator](tools/README.md) and repository documentation checks after edits. Keep every permanent instruction module directly reachable from the root table. Maintain changes alongside the relevant branch and preserve them in ordinary merges. No additional CI gate is required.
