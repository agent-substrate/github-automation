# Onboarding And Offboarding Repositories

This runbook lists the steps an organization admin needs to onboard an active public repository to `github-automation` or offboard one cleanly. Private, archived, and disabled repositories are not supported by the public `automation-runner`.

Creating a repository from `repo-template` copies `.github/workflows/*` and `OWNERS`, but GitHub does not copy repository rulesets, Actions policies, org secret access, or App installations. Complete the steps below (or use `github-admin onboard` and `github-admin audit` in [`agent-substrate/github-admin`](https://github.com/agent-substrate/github-admin)) before enrolling the repository in `repos.json`.

## Onboarding A Public Repository

1. **Bootstrap the repository with `github-admin onboard` (recommended) or configure manually.**
   - Using [`agent-substrate/github-admin`](https://github.com/agent-substrate/github-admin) as an org admin (`export GITHUB_TOKEN="$(gh auth token)"`):
     ```bash
     # Optional: add --create-from-template --description "..." to create from <org>/repo-template
     go run ./cmd/github-admin onboard \
       --org-config config/orgs/<org>.yaml \
       --repo <repo> \
       --dry-run=false
     ```
     This configures required squash merge support (and clean squash-only + branch auto-delete defaults for newly templated repositories), private vulnerability reporting, the scoped `allow-automation-pull-request-target` Actions policy, and baseline `protect-main` / `require-owners` / `protect-tags` rulesets (skipping repositories in `custom_rulesets_repos`), then validates `OWNERS` and caller workflows for the org.
2. **Add `OWNERS` and caller workflows on `main` (and any active `release-*` branches).**
   - Add a valid root `OWNERS` file listing at least one `approver` (see [docs/owners.md](owners.md)).
   - Copy `automation-nudge.yaml`, `automation-sweep-nudge.yaml`, `owners-review-trigger.yaml`, and `retest.yaml` (plus `label.yaml` for `/label` and `/remove-label` commands and `pr-gate.yaml` if the repository wants the `ready-for-pr` issue gate) from `examples/caller-workflows/`.
   - Update the bot actor names (`substrate-owners-bot[bot]` / `substrate-merge-bot[bot]`, or `substrate-plugins-owners-bot[bot]` / `substrate-plugins-merge-bot[bot]` in `agent-substrate-plugins`) and `ci_workflows` to match the repository.
   - If the repository enables `sha_pinning_required: true`, pin reusable workflow `uses:` (and `with.automation_ref`) to the release commit SHA (`@<40-char-sha> # vX.Y.Z`) instead of `@v1`.
   - If the repository has managed `release-*` branches, widen `push.branches` in `automation-nudge.yaml` to match its managed branch patterns, and cherry-pick `automation-nudge.yaml` and `owners-review-trigger.yaml` to all active `release-*` branches.
   - When updating an existing repository from an older `owners-review-trigger.yaml` (`if: false`), roll out the updated `owners-review-trigger.yaml` to `main` and all active `release-*` branches before enabling the `owners-review-trigger` `conclusion` filter in `automation-nudge.yaml`.
   - Validate all non-vendored `OWNERS` files locally before enabling enforcement:
     ```bash
     go run ./cmd/github-automation owners-check --repo <org>/<repo> --sweep --since=0s --dry-run=true
     ```
3. **Verify repository settings, Actions policy, and rulesets (if configuring manually).**
   - Ensure `allow_squash_merge` is enabled (required by `SQUASH` merge queues), enable private vulnerability reporting, and enable GitHub's `SQUASH` merge queue on `main`.
   - Add a repository Actions policy (`POST /repos/{owner}/{repo}/actions/policies`) allowing `pull_request_target`, `merge_group`, `workflow_run`, `issue_comment`, and `push` scoped strictly to `.github/workflows/automation-nudge.yaml` (plus `.github/workflows/pr-gate.yaml` only if used). `automation-sweep-nudge.yaml` uses only `schedule` and does not need `pull_request_target`.
   - Enable `protect-main`, `require-owners` (with `owners` pinned to the org's `owners-bot` numeric `integration_id`), and `protect-tags` (tag immutability on `refs/tags/v*`), plus org-level `enforce-DCO` pinned to `dco-2`'s `integration_id`. For `custom_rulesets_repos` with `release-*` branches (such as `substrate`), apply per-branch `merge-queue-release-X.Y` rulesets from [`agent-substrate/github-admin`](https://github.com/agent-substrate/github-admin) before enrolling `release-*` branches (or enroll `main`-only first). Keep native `required_approving_review_count: 1` during initial soak and drop it to `0` only after `require-owners` is enforced (and raise it back to `1` before disabling `require-owners` on rollback).
4. **Enroll the repository in `repos.json` in `<org>/automation-runner`.**
   - Add the bare repository name under `enrolled` (use `{}` to inherit `default`, or override only the fields that differ, such as `branches`, `default_branch`, `auto_merge`, `merge_method`, or `"enqueue": false` to soak `owners` checks on an active repository without `merge-bot` enqueuing or dequeuing PRs).
   - Open a PR on `<org>/automation-runner`, wait for `verify` (`runner-config validate`) to pass, and merge.
5. **Grant doorbell secret visibility and verify zero org drift.**
   - Run `github-admin audit --fix --dry-run=false` (recommended, syncs `AUTOMATION_NUDGE_*` org secrets from `repos.json` and verifies every enrolled repository's settings, policies, rulesets, `OWNERS`, and workflows):
     ```bash
     go run ./cmd/github-admin audit --org-config config/orgs/<org>.yaml --fix --dry-run=false
     ```
   - Alternatively, sync `AUTOMATION_NUDGE_CLIENT_ID` and `AUTOMATION_NUDGE_PRIVATE_KEY` directly with `hack/sync-nudge-secrets.sh`, passing the `binary_tag` pinned in `<org>/automation-runner/.github/workflows/reconcile.yaml` (on linux/amd64) or a `--bin` binary built from that pinned tag on macOS/arm64 (`git checkout <vX.Y.Z> && go build -trimpath -o /tmp/github-automation ./cmd/github-automation`):
     ```bash
     hack/sync-nudge-secrets.sh --org <org> --file /path/to/automation-runner/repos.json --tag <vX.Y.Z> --dry-run
     hack/sync-nudge-secrets.sh --org <org> --file /path/to/automation-runner/repos.json --tag <vX.Y.Z>
     ```
   - If `owners-bot` and `merge-bot` are on `selected` repository access, add the repository to both installations in the org's GitHub App settings.
6. **Smoke-test on a small PR.**
   - Open a test PR and verify `nudge / dispatch` succeeds, `owners` transitions from `Evaluating OWNERS` to `Waiting for OWNERS approval` (`queued`) with a working **Details** link, approval flips `owners` to `completed`/`success` and enqueues the PR, and `DO NOT MERGE` holds and dequeues it.

## Offboarding A Repository

1. Remove the repository from `enrolled` in `<org>/automation-runner`'s `repos.json` and merge.
2. Run `github-admin audit --org-config config/orgs/<org>.yaml --fix --dry-run=false` (or `hack/sync-nudge-secrets.sh --org <org> --file <path/to/repos.json> --tag <vX.Y.Z>`) to revoke `AUTOMATION_NUDGE_CLIENT_ID` and `AUTOMATION_NUDGE_PRIVATE_KEY` access from that repository.
3. If `owners-bot` and `merge-bot` are on `selected`, remove the repository from both installations.
4. Purge historical runs on `<org>/automation-runner` if offboarding for security reasons:
   ```bash
   hack/release.sh purge-runner-runs --runner-repo <org>/automation-runner
   ```
5. Remove `require-owners` from the repository's rulesets and remove the caller workflows (and Actions `pull_request_target` policy if no longer needed).
