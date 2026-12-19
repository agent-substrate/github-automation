# Merge Queue

`merge-queue` adds approved pull requests to GitHub's merge queue and removes them when they are held, converted to draft, or lose `OWNERS` approval. It runs with the `substrate-merge-bot` GitHub App.

## Reconcile Rules

- `owners_app_id` (`--owners-app-id`) is required and must be positive. Only the latest Check Run matching `check_name` (default `owners`) from that numeric GitHub App ID is trusted.
- Only open pull requests whose base branch matches `branches` (comma-separated `path.Match` patterns with optional `!` exclusions, defaulting to `main`) are reconciled.
- If `dequeue` (`--dequeue`) is true, the pull request is a draft, or the pull request has `hold_label` (default `DO NOT MERGE`), `merge-queue` dequeues it (and disables auto-merge when `auto_merge` is true) without running live `OWNERS` evaluation.
- Otherwise, before enqueuing, dequeuing, or disabling armed auto-merge, `merge-queue` checks the `owners` Check Run and runs live `OWNERS` evaluation (`ownerscheck.EvaluatePR`) against the pull request. When a pull request is not queued, has no armed `auto_merge` to disable (either `auto_merge` is false or the pull request has no armed `auto_merge`), and `owners` is not `completed`/`success`, `merge-queue` returns `noop` without running `EvaluatePR`.
- When `owners` is actively evaluating (`ownerscheck.IsEvaluatingCheckRun`) on a queued or auto-merge-armed pull request:
  - If live `OWNERS` evaluation reports an error, `merge-queue` records the error and skips without enqueuing or dequeuing.
  - If live evaluation reports held or unapproved, `merge-queue` dequeues (or disables auto-merge) immediately.
  - If live evaluation passes, `merge-queue` returns `noop` and waits for `completed`/`success`.
- When `owners` is resting `queued` (unapproved or held) on a queued or auto-merge-armed pull request:
  - If live evaluation fails, is held, or is unapproved, `merge-queue` dequeues (or disables auto-merge).
  - If the pull request passes live evaluation (for example when a sibling sharing the head SHA keeps `owners` queued), `merge-queue` returns `noop` without enqueuing or dequeuing.
- When `owners` is missing or failed closed (`completed`/`failure` or another non-`success` state) on a queued or auto-merge-armed pull request:
  - If live evaluation hits a transient API or transport error, `merge-queue` records the error and skips without dequeuing.
  - Otherwise, if live evaluation fails, is held, or is unapproved, `merge-queue` dequeues (or disables auto-merge); if it passes, `merge-queue` returns `noop`.
- When `owners` is `completed`/`success`:
  - If live evaluation fails, `merge-queue` records an error and skips.
  - If live evaluation reports held or unapproved, `merge-queue` dequeues.
  - Otherwise, if not already queued, `merge-queue` calls `enqueuePullRequest` pinned to `expectedHeadOid` equal to `pr.head.sha` (or `enablePullRequestAutoMerge` with `--merge-method`, default `SQUASH`, when `auto_merge` is true).

## Shared Head SHA And Holds

- On non-comment `--pr` events (when `--dequeue` is false), `merge-queue` also loads open sibling pull requests sharing `pr.head.sha` and reconciles them in the same run.
- Enqueuing and enabling auto-merge are skipped if another open pull request sharing both `head_sha` and target base branch carries `hold_label`, or if fetching any sibling pull request fails. Held sibling pull requests are still dequeued.
- For `/enqueue` comments, siblings are still fetched for the hold and fetch-failure checks, but only the commented pull request is reconciled. See [docs/commands.md](commands.md).

## Missing Queues And Fork Workflow Edits

- With `auto_merge` disabled (default), encountering a matched branch without a merge queue (`ErrNoMergeQueue`) returns an error during targeted reconciles. With `auto_merge` enabled, or during `--sweep-queued`, `ErrNoMergeQueue` is treated as an empty queue.
- `--sweep-queued` inspects literal managed branch patterns plus active branches with `refs/heads/gh-readonly-queue/*` refs, joins per-branch listing errors without aborting other branches, and only dequeues (or disables auto-merge on) ineligible queued pull requests. It never calls `enqueuePullRequest`.
- Passing `--enqueue=false` (set via `"enqueue": false` in `repos.json`) puts `merge-queue` into observe-only soak mode: it returns `noop` without enqueuing or dequeuing pull requests (including skipping automatic dequeue for `DO NOT MERGE` or revoked approvals) unless `--dequeue` is set explicitly. In `automation-runner`, `"enqueue": false` skips the `merge-queue` and `dequeue-queued` jobs so `contents: write` / `merge-queues: write` tokens are not minted during soak; `pr-hold` still runs on `/hold` and `/enqueue` comment dispatches with a label-scoped `merge-bot` token (`contents: read`, `issues: write`, `pull-requests: write`) so `/hold` and `/hold cancel` still refresh `owners` checks.
- If GitHub refuses `enqueuePullRequest` or `enablePullRequestAutoMerge` because required status checks are still running, `merge-queue` logs `waiting_for_ci` and exits cleanly.
- If GitHub refuses the call because the pull request has merge conflicts, is out of date, or has unknown/dirty mergeability, `merge-queue` logs `not_mergeable` and exits cleanly.
- If GitHub refuses the call because a fork pull request edits `.github/workflows/*` and `substrate-merge-bot` intentionally lacks `workflows: write`, `merge-queue` posts or updates a single bot comment marked `<!-- github-automation:merge-queue -->` asking a maintainer with Write access to enqueue manually.

See [docs/workflows.md](workflows.md) for event triggers, concurrency keys, and environment configuration.
