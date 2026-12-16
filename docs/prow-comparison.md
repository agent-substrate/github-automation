# Coming From Prow

This page maps common Kubernetes Prow commands and habits to how PR automation works here. If you already use Prow on `kubernetes/*`, this is what changed and what stayed the same.

For full reference details, see [docs/using.md](using.md), [docs/owners.md](owners.md), [docs/commands.md](commands.md), and [docs/pr-gate.md](pr-gate.md).

## Command Mapping

| Prow | Here | Notes |
|---|---|---|
| `/lgtm` and `/approve` | GitHub **Approve** review | One step. There is no separate `/lgtm` and `/approve` split, and no slash command for approval. |
| `/lgtm cancel` or `/approve cancel` | Dismiss your review or submit **Request changes** | **Request changes** only withdraws your own approval. It does not veto another approver. |
| `/hold` and `/hold cancel` | `/hold [reason]` and `/hold cancel` (or `DO NOT MERGE` label) | Approvers only (not reviewer-only). Toggles `DO NOT MERGE`, blocks `owners`, and dequeues or reconciles the merge queue immediately. |
| `/retest` | `/retest` | Same standalone comment line. Reruns failed, timed-out, or cancelled `pull_request` workflows on the current head commit. |
| `/ok-to-test` | `/ok-to-test` | Same standalone comment line. Approves pending first-time fork workflow runs (`action_required`). Authors cannot run it on their own PR. |
| `/test <job>` | GitHub Actions **Re-run failed jobs** or `/retest` | Per-job slash commands are not supported. |
| Tide auto-merge | GitHub Merge Queue (plus `/enqueue`) | `merge-bot` attempts to enqueue once `owners` passes and the PR is not a draft or held; GitHub accepts the enqueue once DCO and required CI checks pass. Comment `/enqueue` to nudge a green PR back into the queue after a flake or sweep. |
| `/cc`, `/assign`, `/uncc`, `/unassign` | GitHub UI (Reviewers / Assignees) | Not handled by the bot. |
| `/kind`, `/area`, `/priority`, `/sig` | `/label <name>` and `/remove-label <name>` | One existing repo label per line on issues and PRs (requires `label.yaml`). `ready-for-pr` is approvers-only; policy labels (`DO NOT MERGE`, `needs-dco`, `milestone-ack`, `skip-issue-check`) are denied. |
| `/milestone`, `/title`, `/close`, `/reopen` | GitHub UI (Milestones / Edit) | Not handled by the bot. |
| `/cherry-pick <branch>` | Manual cherry-pick PR | Include `cherry-pick of #N` (or `backport #N`) in the PR description so `pr-gate` exempts it from needing a `ready-for-pr` issue. |

## Reviews And Approvals

- **Single-step review:** Submitting a GitHub **Approve** review is equivalent to both `/lgtm` and `/approve` in Prow for every changed file you are an eligible `approver` for.
- **No cross-approver veto:** Submitting **Request changes** withdraws only your own earlier approval. Another eligible approver can still approve the PR, matching Prow's `/lgtm cancel` behavior instead of GitHub's native review veto. Use `DO NOT MERGE` when you want to block merge.
- **Comment reviews are ignored:** Regular review comments do not grant or withdraw approval.
- **No self-approval:** Authors cannot approve their own PR (same as Prow `/lgtm`; note that unlike Prow, root/directory approvers are not implicitly `/approve`d on their own PRs either, so every PR needs an **Approve** review from another eligible approver).
- **Approvals reset on push or retarget:** Pushing a new commit or changing the base branch invalidates earlier approvals.
- **Checking what is missing:** While unapproved or held, the `owners` check stays pending (`queued`) instead of red. Open its **Details** page to see uncovered paths, eligible approvers, and any ignored reviews.

## `OWNERS` Files

`OWNERS` uses a strict subset of Prow's format:

- **Supported fields:** `approvers`, `reviewers`, `emeritus_approvers`, `emeritus_reviewers`, and `options.no_parent_owners`. (`emeritus_approvers` and `emeritus_reviewers` are documentary only and grant no permissions.)
- **Not supported (rejected):** `OWNERS_ALIASES` (any PR adding a root `OWNERS_ALIASES` fails the `owners` check rather than silently ignoring it), `filters`, `labels`, GitHub teams (`org/team`), `@mentions`, and `[bot]` accounts.
- **Subdirectory `OWNERS` delegation:** Approvers in a directory can approve adding or editing `OWNERS` files in their directory and subdirectories (with normal non-self review), same as Prow. Root `OWNERS`, `.github`, and everything under `.github/` always require a root `OWNERS` approver. Unlike Prow, root approvers always remain eligible on every `OWNERS` file even under `options.no_parent_owners: true`, so a subdirectory with a sole or departed approver can still be updated without admin bypass.
- **PR-time validation:** `owners-check` validates any added or modified `OWNERS` file in the PR head before merge, so broken syntax, unsupported Prow fields, or symlinks fail the `owners` check on the PR instead of breaking the repository.
- **Vendored `OWNERS`:** `vendor/<subdir>/...` and `node_modules/**` `OWNERS` files are ignored automatically and inherit enclosing directory ownership (`vendor/OWNERS` still applies).
- **`reviewers` role:** Does not grant merge approval, `/hold`, or `ready-for-pr`. Grants `/retest`, `/ok-to-test`, `/enqueue`, non-sensitive `/label` / `/remove-label`, and the `release-*` cherry-pick exemption in `pr-gate`.

## Slash Command Rules

- Put `/retest`, `/ok-to-test`, `/enqueue`, or `/hold cancel` alone on its own line (case-insensitive, no trailing arguments). `/hold` accepts an optional trailing reason (for example `/hold waiting on #123`), and `/label <name>` / `/remove-label <name>` take one label per line (case-insensitive match against existing repository labels). Lines inside fenced code blocks, HTML comments, or `>` quotes are ignored.
- You must be listed in an `OWNERS` file on the default branch (`main`) and be an org member or repository collaborator (`Read` access is enough). `/hold` and `ready-for-pr` require an `OWNERS` `approver`; the other commands accept any `reviewer` or `approver`.

## Issue Gate (`pr-gate`)

Repositories that opt into `pr-gate` require open PRs to link an open same-repo issue labeled `ready-for-pr` (for example `Fixes #1234` or `Refs #1234`) unless exempt (root `OWNERS` approver, `dependabot[bot]`, `skip-issue-check` label, or a `release-*` cherry-pick of a merged default-branch PR opened by the original author or an `OWNERS` member). See [docs/pr-gate.md](pr-gate.md).
