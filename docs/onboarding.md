# Onboarding And Offboarding Repositories

This runbook lists the steps an organization admin needs to onboard an active public repository to `github-automation` or offboard one cleanly. Private, archived, and disabled repositories are not supported by the public `automation-runner`.

Creating a repository from `repo-template` copies `.github/workflows/*` and `OWNERS`, but GitHub does not copy repository rulesets, Actions policies, org secret access, or App installations. Complete the steps below before enrolling the repository in `repos.json`.

## Onboarding A Public Repository

1. **Add `OWNERS` and caller workflows on `main` (and any active `release-*` branches).**
   - Add a valid root `OWNERS` file listing at least one `approver` (see [docs/owners.md](owners.md)).
   - Copy `automation-nudge.yaml`, `automation-sweep-nudge.yaml`, `owners-review-trigger.yaml`, and `retest.yaml` (plus `pr-gate.yaml` if the repository wants the `ready-for-pr` issue gate) from `examples/caller-workflows/`.
   - Update the bot actor names (`substrate-owners-bot[bot]` / `substrate-merge-bot[bot]`, or `substrate-plugins-owners-bot[bot]` / `substrate-plugins-merge-bot[bot]` in `agent-substrate-plugins`) and `ci_workflows` to match the repository.
   - If the repository has managed `release-*` branches, widen `push.branches` in `automation-nudge.yaml` to match its managed branch patterns, and cherry-pick `automation-nudge.yaml` and `owners-review-trigger.yaml` to all active `release-*` branches.
   - When updating an existing repository from an older `owners-review-trigger.yaml` (`if: false`), roll out the updated `owners-review-trigger.yaml` to `main` and all active `release-*` branches before enabling the `owners-review-trigger` `conclusion` filter in `automation-nudge.yaml`.
   - Validate all non-vendored `OWNERS` files locally before enabling enforcement:
     ```bash
     go run ./cmd/github-automation owners-check --repo <org>/<repo> --sweep --since=0s --dry-run=true
     ```
2. **Configure repository settings, Actions policy, and rulesets.**
   - Enable squash merge (and disable merge commits/rebase if enforcing `SQUASH` merge queue), enable auto-delete head branches, and enable GitHub's `SQUASH` merge queue on `main`.
   - Add a repository Actions policy (`POST /repos/{owner}/{repo}/actions/policies`) allowing `pull_request_target`, `merge_group`, `workflow_run`, `issue_comment`, and `push` scoped strictly to `.github/workflows/automation-nudge.yaml` (plus `.github/workflows/pr-gate.yaml` only if used). `automation-sweep-nudge.yaml` uses only `schedule` and does not need `pull_request_target`.
   - Enable `protect-main` and `require-owners` rulesets with `owners` pinned to the org's `owners-bot` numeric `integration_id` (and `DCO` pinned to `dco-2`'s `integration_id`). For repositories with `release-*` branches, add a config entry in [`agent-substrate/github-admin`](https://github.com/agent-substrate/github-admin) so per-branch `merge-queue-release-X.Y` and `require-owners` rulesets stay reconciled.
3. **Enroll the repository in `repos.json` in `<org>/automation-runner`.**
   - Add the bare repository name under `enrolled` (use `{}` to inherit `default`, or override only the fields that differ, such as `branches`, `default_branch`, `auto_merge`, or `merge_method`).
   - Open a PR on `<org>/automation-runner`, wait for `verify` (`runner-config validate`) to pass, and merge.
4. **Grant doorbell secret visibility and App installation access.**
   - Sync `AUTOMATION_NUDGE_CLIENT_ID` and `AUTOMATION_NUDGE_PRIVATE_KEY` org secret visibility (`selected`) from `repos.json`:
     ```bash
     hack/sync-nudge-secrets.sh --org <org> --file /path/to/automation-runner/repos.json --dry-run
     hack/sync-nudge-secrets.sh --org <org> --file /path/to/automation-runner/repos.json
     ```
   - If `owners-bot` and `merge-bot` are on `selected` repository access, add the repository to both installations in the org's GitHub App settings.
5. **Smoke-test on a small PR.**
   - Open a test PR and verify `nudge / dispatch` succeeds, `owners` transitions from `Evaluating OWNERS` to `Waiting for OWNERS approval` (`queued`) with a working **Details** link, approval flips `owners` to `completed`/`success` and enqueues the PR, and `DO NOT MERGE` holds and dequeues it.

## Offboarding A Repository

1. Remove the repository from `enrolled` in `<org>/automation-runner`'s `repos.json` and merge.
2. Re-run `hack/sync-nudge-secrets.sh` to revoke `AUTOMATION_NUDGE_CLIENT_ID` and `AUTOMATION_NUDGE_PRIVATE_KEY` access from that repository.
3. If `owners-bot` and `merge-bot` are on `selected`, remove the repository from both installations.
4. Purge historical runs on `<org>/automation-runner` if offboarding for security reasons:
   ```bash
   hack/release.sh purge-runner-runs --runner-repo <org>/automation-runner
   ```
5. Remove `require-owners` from the repository's rulesets and remove the caller workflows (and Actions `pull_request_target` policy if no longer needed).
