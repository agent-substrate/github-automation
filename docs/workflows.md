# Reusable Workflows

Reusable workflows live under `.github/workflows/`. Caller templates live under `examples/caller-workflows/`.

## Pinning And Checkout

- Reusable workflows validate `automation_repo` (`owner/repo`) and `automation_ref` (40-character lowercase hex SHA, or a tag matching `^v[0-9]+(\.[0-9]+)*$`) before checkout.
- The `Validate inputs` step prefixes `v*` refs with `refs/tags/` before passing `checkout_ref` to `actions/checkout` so a branch with the same name cannot shadow a tag during checkout.
- In the repository hosting `github-automation`, pair the `refs/tags/v*` tag ruleset with a branch ruleset blocking creation of `refs/heads/v*`. GitHub disallows `refs/tags/` prefixes on caller `uses:` lines.
- `owners-check.yaml` and `merge-queue.yaml` compile `./cmd/github-automation` to `${RUNNER_TEMP}/github-automation` with `go build` before minting App tokens.

## Environments And Secrets

`owners-check.yaml` and `merge-queue.yaml` bind a job-level GitHub Actions environment and mint installation tokens inside the same job. GitHub strips masked values passed across job outputs and disallows `environment:` on a caller's `uses:` job.

| Workflow | Default environment | Required secrets | Suggested deployment branches |
|---|---|---|---|
| `owners-check.yaml` | `owners-bot` | `OWNERS_BOT_CLIENT_ID`, `OWNERS_BOT_PRIVATE_KEY` | Protected branches (for example `main`, active `release-*`) plus `gh-readonly-queue/<base>/*` |
| `merge-queue.yaml` | `merge-bot` | `MERGE_BOT_CLIENT_ID`, `MERGE_BOT_PRIVATE_KEY` | Protected branches (for example `main`, active `release-*`) |

- Callers must pass `secrets: inherit` so the reusable job can read environment-scoped secrets from the calling repository. Because `secrets: inherit` also exposes repository-level and organization-level secrets to the resolved reusable workflow ref, store unrelated sensitive secrets in their own environments.
- Store bot credentials only in their environments, not as repository secrets.
- Both jobs set `deployment: false` under `environment:` to avoid creating GitHub Deployment records on every check run. GitHub documents that deployment branch policies still apply, though custom deployment protection rule apps are incompatible and must not be attached to these environments.
- Custom deployment branch policies have no exclude syntax. A `release-*` pattern also matches excluded branches (`release-0.*`, `release-1.0`) and newly created `release-*` branches. Keep policies no wider than branches whose `.github/**` is root-gated by listing exact active branches, or by locking frozen branches and restricting `release-*` creation.
- GitHub documents `gh-readonly-queue/{base_branch}` as a reserved prefix (not live-verified here against user pushes).

## Branch Matching

- `owners-check.yaml` and `merge-queue.yaml` reject blank `branches` inputs and parse comma-separated `path.Match` patterns with optional `!` exclusions (`*` does not match `/`), such as `main,release-*,!release-0.*,!release-1.0`. Empty entries, whitespace, bare `!`, double `!`, invalid patterns, and lists without an include pattern fail closed.
- Keep `owners-check.yaml`'s `branches` aligned with the `require-owners` ruleset. PRs targeting an omitted protected branch are skipped and never receive an `owners` check; on a branch without a merge queue, they can also inherit a sibling PR's passing `owners` check on a shared `head_sha`.
- `merge-queue.yaml` requires `owners_app_id` (the numeric GitHub App ID of `substrate-owners-bot`). When `auto_merge` is false, it fails loudly if a matched branch has no merge queue enabled. It skips enqueuing (or enabling auto-merge on) a PR when another open PR with the same `head_sha` and base branch carries `DO NOT MERGE`.

## Triggers And Concurrency

- Under GitHub's December 2025 change, `pull_request_target` loads workflow YAML and evaluates `GITHUB_REF` and environment branch policies from the default branch regardless of PR base branch, matching `workflow_run`, `check_run`, and `issue_comment`. Once confirmed on a live release-branch PR, both `owners-bot` and `merge-bot` can drop `release-*` from their deployment branch policies (keeping `gh-readonly-queue/<base>/*` on `owners-bot`).
- Keep `owners-check.yaml` aligned across active `release-*` branches because `merge_group` loads from `merge_group.head_sha`. Keep `owners-review-trigger.yaml` on active `release-*` branches because `pull_request_review` loads from `refs/pull/N/merge`.
- `owners-check.yaml` handles `merge_group` directly instead of through a 0-runner `workflow_run` trigger. GitHub's `workflow_run` webhook payload omits `merge_group` (`base_ref` and `base_sha`), `cmd/github-automation` routes `workflow_run` to open-PR `head_sha` lookup only, and `workflow_run` emission for `merge_group` is unconfirmed.
- Callers skip `substrate-owners-bot[bot]` and `substrate-merge-bot[bot]` on `pull_request_target` and `issue_comment` to avoid loops, while allowing `substrate-merge-bot[bot]` on `merge_group`.
- `merge-queue` subscribes to `check_run` `created` and `completed` so unapproved or held PR-head runs (which remain `queued` rather than completing) still trigger prompt dequeue checks with the PR's `head_sha`.
- `owners-check` and `merge-queue` callers set `concurrency` at the job level keyed on `head_sha` (or `pr-<number>` for `/enqueue` `issue_comment` events on `merge-queue`) with `cancel-in-progress: false` so filtered events do not occupy pending slots. Omit `branches:` on `workflow_run`, because `github.ref` is the default branch and `branches:` filters PR head branches.
- `retest` omits `concurrency` so rapid comments do not drop intermediate runs; its handler reads live state.

## Sweeps

For periodic `owners-check` resyncs, copy `examples/caller-workflows/owners-sweep.yaml`. It passes `owners_app_id` for deduplication, runs incremental sweeps every 30 minutes (`since: 45m`), and runs full sweeps (`since: 0s`) daily (`17 7 * * *`) and on `push` to `main` touching `**/OWNERS`.

## Public Repository Policy

Public repositories block `pull_request_target` by default with `startup_failure`. Add a repository Actions policy (`POST /repos/{owner}/{repo}/actions/policies`) scoped to `.github/workflows/owners-check.yaml`, `.github/workflows/pr-gate.yaml`, and `.github/workflows/merge-queue.yaml` with `allowed_events` covering `pull_request_target`, `merge_group`, `workflow_run`, and `check_run`. Add `issue_comment` when enabling `/enqueue` on `merge-queue.yaml`, and add `schedule` (and `push` if restricted) when enabling `owners-sweep.yaml`.

## Known Constraints

- Merge queues on branches covered by `owners-check` (including `main`) must use `SQUASH`. `merge_group` verification expects each queued commit to be a single-parent squash commit whose changed files are a subset of the PR's evaluated paths.
- If a push on any branch introduces invalid YAML in `.github/workflows/owners-review-trigger.yaml` (such as empty `steps: []`), GitHub can overwrite that workflow's registered `name` in `/actions/workflows` to `.github/workflows/owners-review-trigger.yaml` even while the default branch copy stays valid. That stops `owners-check.yaml`'s `workflow_run` trigger (`workflows: [owners-review-trigger]`) across the repository, leaving `owners-sweep` as the fallback until `.github/workflows/owners-review-trigger.yaml` is modified on the default branch.
- `owners-check` skips publishing PR-head Check Runs when the target SHA matches any live `refs/heads/gh-readonly-queue/*` ref (`isActiveMergeQueueHead`) so PR-head events do not overwrite active merge-group checks. On a branch without a merge queue, an open PR sharing that SHA keeps the existing check state (including a passing merge-group check) while that queue ref stays live.
- Dogfooding on `agent-substrate/github-automation` itself runs into a filename collision because the reusable workflows already occupy `.github/workflows/{owners-check,merge-queue,pr-gate,retest}.yaml`. Those paths remain unchanged so callers do not break.
