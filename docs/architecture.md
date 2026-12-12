# Architecture And Threat Model

This document describes the architecture, trust boundaries, credential model, and known security tradeoffs for Agent Substrate's GitHub PR automation and ruleset administration repositories.

## Components And Repositories

We split PR automation and repository administration across three roles so no single repository or GitHub App holds every privilege:

- [`agent-substrate/github-automation`](https://github.com/agent-substrate/github-automation) holds the Go CLI (`cmd/github-automation`), reusable workflows (`.github/workflows/`), caller templates (`examples/caller-workflows/`), and immutable `vX.Y.Z` release binaries (`github-automation-linux-amd64` plus `.sha256`). It also maintains a floating `v1` tag used by target-repository callers.
- Per-organization central runner repositories ([`agent-substrate/automation-runner`](https://github.com/agent-substrate/automation-runner) and [`agent-substrate-plugins/automation-runner`](https://github.com/agent-substrate-plugins/automation-runner)) are org-admin-only repositories that hold `repos.json` and the `owners-bot` and `merge-bot` private keys in `main`-only GitHub Environments. They call `runner-reconcile.yaml` and `runner-sweep.yaml` pinned to a 40-character `github-automation` commit SHA and binary SHA-256 digest.
- [`agent-substrate/github-admin`](https://github.com/agent-substrate/github-admin) is kept separate from PR automation so PR tooling never holds `administration: write`. It runs scheduled read-only plans with a read-only App (`admin-plan-bot`) and manual `main`-only applies with `admin-bot` (`administration: write`, `contents: read`) inside its `production-rulesets` environment.
- Managed public target repositories run local `pr-gate.yaml` (optional) and `retest.yaml` with `GITHUB_TOKEN`, plus `automation-nudge.yaml` and `owners-review-trigger.yaml` to trigger `automation-runner`.

## Credentials And Privilege Separation

Each GitHub organization runs its own dedicated GitHub Apps. App private keys are never shared across organizations.

- `nudge-bot` (doorbell App): holds only `actions: write` (plus mandatory `metadata: read`), webhooks disabled, installed solely on that org's `automation-runner` repository. Stored in org secrets `AUTOMATION_NUDGE_CLIENT_ID` and `AUTOMATION_NUDGE_PRIVATE_KEY` with `selected` visibility limited to enrolled active public repositories (never `automation-runner`, `github-admin`, `github-automation`, excluded repos, or private repos).
- `owners-bot`: stored only in `automation-runner`'s `main`-only `owners-bot` environment. Mints single-repository installation tokens scoped to `checks: write`, `contents: read`, `pull_requests: read`, and `merge_queues: read` (plus a read-only `metadata: read` token for listing installation repositories during sweeps).
- `merge-bot`: stored only in `automation-runner`'s `main`-only `merge-bot` environment. Mints single-repository installation tokens scoped to `contents: write`, `merge_queues: write`, `pull_requests: write`, `issues: write`, and `checks: read`. GitHub requires `contents: write` for `enqueuePullRequest`. `merge-bot` intentionally omits `workflows: write`, so fork PRs modifying `.github/workflows/*` require a maintainer with Write access to enqueue manually.
- Local target-repository `GITHUB_TOKEN`: used by `pr-gate.yaml` (`contents: read`, `pull-requests: write`, `issues: read`, `actions: write`) and `retest.yaml` (`contents: read`, `pull-requests: read`, `actions: write`). No org or App secrets are exposed to `pr-gate` or `retest`.
- `admin-plan-bot` and `admin-bot`: isolated in `agent-substrate/github-admin` (`administration: read` for scheduled plans; `administration: write` in `production-rulesets` for manual `main`-only applies).

## Control Flow And Trust Boundaries

### Doorbell Hint Boundary

Target repositories never hold `owners-bot` or `merge-bot` credentials. When an event happens on a target repository (`pull_request_target`, `merge_group`, `workflow_run`, `issue_comment`, or `push` to active `OWNERS`), `automation-nudge.yaml` calls `nudge.yaml@v1`, which mints a short-lived `actions: write` token scoped to `automation-runner` and sends a `workflow_dispatch` hint to `reconcile.yaml` on `main`.

`automation-runner` treats every dispatch input as untrusted:

- Both `reconcile.yaml` and `sweep.yaml` callers and every job inside `runner-reconcile.yaml` and `runner-sweep.yaml` enforce `github.ref == 'refs/heads/main' && github.run_attempt == 1`, preventing replay of old runs at stale `repos.json` or workflow commits.
- `runner-config resolve` validates the target repository and inputs against `repos.json` checked out from live `refs/heads/main`, always rejecting the runner repo itself, `github-admin`, `github-automation`, and any repository in `exclude`.
- `owners-check` and `merge-queue` call `GET /repos/{owner}/{repo}` to reject private, archived, disabled, or renamed/aliased repositories before reading pull requests, then re-derive all PR files, reviews, `OWNERS` trees (from live `refs/heads/<base_ref>`), `base_ref_changed` timelines, and merge-queue state directly from GitHub.
- `owners-check` does not publish a fail-closed Check Run until a target SHA is confirmed to belong to an open managed PR or active merge-queue entry, so forged dispatch hints cannot overwrite unrelated Check Runs.

### Release And Runner Supply-Chain Boundary

- `.github/workflows/release.yaml` validates that `github.ref` matches `refs/tags/vX.Y.Z` and that `github.sha` is an ancestor of `refs/heads/main`, checks out `github.sha` directly, builds a static `linux/amd64` binary with `-trimpath -buildvcs=false`, and publishes it into an immutable GitHub Release.
- `automation-runner` pins `uses:` to a 40-character lowercase commit SHA together with `binary_tag`, `binary_sha256`, and `owners_app_id`. Runtime jobs download the release binary into a fresh directory under `RUNNER_TEMP`, check it is a regular non-symlink file matching `binary_sha256`, and `chmod 0500` it before invoking `runner-config` or minting any App token.
- `examples/caller-workflows/runner-verify.yaml` runs on PRs and pushes to `automation-runner` `main`. It rejects extra workflow files and duplicate YAML keys (including YAML 1.1 `on:` vs `"on":`), validates trigger/permission/secret/guard invariants, confirms `refs/tags/<binary_tag>` peels to the pinned SHA on `origin/main`, checks the published release asset digest, rebuilds the pinned commit from source to reproduce `binary_sha256`, and runs `runner-config validate`.

### Ruleset And Merge-Queue Boundary

- Target repositories require the `owners` Check Run pinned by numeric `integration_id` (`owners-bot`), so neither `GITHUB_TOKEN`, another GitHub App (`dco-2` also holds `checks: write`), nor a repo collaborator can forge a passing `owners` check.
- Managed branches use a `SQUASH` merge queue. On `merge_group`, `owners-check` verifies a continuous single-parent squash chain from the live base tip to `merge_group.head_sha`, maps every commit to a unique queued PR, evaluates each PR against its parent commit's `OWNERS` tree (so queued `OWNERS` edits take effect in order), and verifies every commit file is covered by the PR's evaluated paths.

## Threat Model

### Threat Actors

- Unauthenticated external users and first-time fork PR contributors: can open PRs, push commits to forks, submit reviews, and post comments on public repositories.
- Collaborators with Write or Maintain access on an enrolled target repository: can push unprotected branches in that repository, run workflows on those branches, dismiss reviews, add or remove labels, and read org secrets exposed to that repository (`AUTOMATION_NUDGE_*`).
- Subdirectory `OWNERS` approvers: trusted to approve code under their directory, but not to modify `OWNERS` files, `.github/**`, or directories outside their scope.
- Organization owners and admins of `github-automation`, `github-admin`, and `automation-runner`: trusted control-plane operators. Compromise of an org owner or `main` on these three repositories is outside the automation's trust boundary and is mitigated via GitHub 2FA, branch/tag rulesets, `CODEOWNERS`, and Immutable Releases.

### Security Invariants

- Unapproved code cannot merge into a protected `SQUASH` merge-queue branch carrying pinned `owners`.
- Active `OWNERS` paths (any path containing an active `OWNERS` segment, excluding vendored `vendor/<subdir>/...` and `node_modules/`), `.github`, `.github/**`, and empty PRs always require a root `OWNERS` approver.
- Self-approval is blocked (`review.user.id == pr.user.id`), bot reviews and comments are ignored, approvals must match `pr.head.sha` and postdate the latest `base_ref_changed` event, and `DO NOT MERGE` blocks approval and triggers dequeue.
- Malformed `OWNERS` files (unknown fields, multi-document YAML, invalid usernames, non-`100644` modes/symlinks), non-canonical paths, PRs at or above 3000 files, PR snapshot drift, and GraphQL timeline errors fail closed.
- Untrusted fork PR code never runs with `owners-bot`, `merge-bot`, or `nudge-bot` credentials, and `/ok-to-test` requires `OWNERS` membership, non-self approval, `pr.created_at`, force-push `beforeCommit` checks, strict post-force-push timing, matching `head_branch` and `head_repository`, and pre-approve PR state re-verification.
- `automation-runner` runs publicly and refuses private, archived, disabled, and reserved infrastructure repositories.

## Known Tradeoffs And Accepted Risks

These tradeoffs are known limitations of the current GitHub-Actions-only design. If we outgrow any of them (especially #1), the planned long-term migration is replacing the doorbell App with a small hosted webhook relay or per-repo protected environments.

### 1. Shared Doorbell Key On Unprotected Branches Of Enrolled Repositories

Any user with Write or Maintain access on an enrolled repository can push an unprotected branch with a workflow that reads `AUTOMATION_NUDGE_PRIVATE_KEY` and mints an `actions: write` token on `automation-runner`.

- What they cannot do: read `owners-bot` or `merge-bot` secrets, mint `owners-bot` or `merge-bot` tokens, forge `owners` checks, approve PRs, or enqueue ineligible PRs.
- What they can do: disrupt availability or run history on `automation-runner` (cancel or delete runs and logs, disable workflows, suspend or uninstall the doorbell App). By cancelling `reconcile` and `sweep` runs right after someone adds `DO NOT MERGE` or withdraws approval while slow merge-queue CI is running, they can also suppress automatic dequeue until CI finishes or a human clicks **Remove from queue** in GitHub.
- Mitigations: monitor non-dispatch audit events for `nudge-bot`, alert on sweep age, or tighten enrolled repositories by moving `AUTOMATION_NUDGE_*` into per-repo protected GitHub Environments (`main`, `release-*`, `gh-readonly-queue/*`, editable by repo Admins only) or pivoting triggers to a hosted webhook relay.

### 2. Floating `@v1` Tag Shared Across Organizations

Target repositories in both `agent-substrate` and `agent-substrate-plugins` reference `nudge.yaml@v1`, `pr-gate.yaml@v1`, and `retest.yaml@v1` (and `pr-gate` and `retest` build `@v1` from source). Moving `v1` in `agent-substrate/github-automation` rolls out to every enrolled repository in both organizations at once. Pair `protect-release-tags` (`refs/tags/v*`) with a branch ruleset blocking `refs/heads/v*`, keep strict admin control over `github-automation`, and SHA-pin high-sensitivity repositories if they need isolated rollouts.

### 3. `owners-bot` And `merge-bot` Installation Scope (`selected` vs `All repositories`)

Installing `owners-bot` and `merge-bot` on `selected` repositories enforces isolation at GitHub's layer so reserved infra repositories (`automation-runner`, `github-admin`, `github-automation`), excluded repositories, and private repositories cannot mint installation tokens at all. Installing on `All repositories` avoids per-repo install clicks, but leaves `automation-runner`'s `repos.json` check and infra-repo `protect-main` rulesets as the barrier, lets an excluded repo's admin bypass name-based `exclude` by renaming it, and exposes a private-repository name oracle in public runner logs (dispatching a guessed private repo name logs a refusal after token minting rather than failing at token minting). Note that GitHub's `PUT`/`DELETE /user/installations/{id}/repositories/{repo_id}` endpoints reject GitHub App installation tokens (`403`), so automating `selected` installs requires an org-admin user token or PAT run outside unattended CI.

### 4. Public Trigger Spam And Shared Rate Limits

On public repositories, any GitHub account can trigger `issue_comment` or `pull_request_review` events. Example caller workflows filter `issue_comment` slash commands to `OWNER`, `MEMBER`, and `COLLABORATOR`, and `owners-review-trigger.yaml` filters out `COMMENTED` reviews before runner allocation. `owners-review-trigger.yaml` intentionally does not filter on `github.event.review.author_association` because GitHub reports private organization members as `CONTRIBUTOR`/`NONE` on `pull_request_review`. Residual spam (such as non-member Approve reviews or first-time fork `action_required` runs) is bounded per PR by `automation-runner` concurrency groups, sweep `OWNERS` caching, `max-parallel: 4`, and `Retry-After` rate-limit backoff.

### 5. Residual Fast-Forward Race On SHA-less `/ok-to-test`

Because `issue_comment` events omit the PR head SHA and GitHub emits no server-side timestamp for fast-forward pushes, `/ok-to-test` defends in depth using `pr.created_at`, `HEAD_REF_FORCE_PUSHED_EVENT` `beforeCommit` history, strict post-force-push timing, `head_branch`/`head_repository` matching, latest-run selection, post-comment `pull_request` abort, and pre-approve re-verification. A narrow multi-commit race remains theoretically possible if an attacker pushes commits `Y -> Z`, force-pushes back to `X` while `Y`'s run is created asynchronously after the force-push, and fast-forwards `X -> Y` after `/ok-to-test` before GitHub creates `Y`'s new `synchronize` run. Closing that completely requires binding approval to an explicit commit SHA (`/ok-to-test <sha>`).

### 6. Single `owners` Check Context Across Multiple Base Branches

GitHub attaches Check Runs to commit SHAs rather than `(PR, base_ref)` pairs. When multiple open PRs on managed base branches share one `head_sha`, `owners-check` groups approval per base branch and requires every matched base branch to be approved and unheld. On repositories without a merge queue, a collaborator who can create branches could reuse a passing `owners` check across bases. On merge-queue repositories, an external user can open an unapproved fork PR against another managed branch sharing an approved PR's `head_sha` to keep the shared `owners` check in `queued` until that spam PR is closed.

### 7. GitHub 60-Day Scheduled Workflow Auto-Disable

On public repositories, GitHub automatically disables `on: schedule` workflows (`sweep.yaml` on `automation-runner`) if the repository receives no git commits for 60 days (`workflow_dispatch` runs of `reconcile.yaml` do not reset the timer). Real-time reconciles keep working, so backup sweeps would stop silently unless checked. Check `sweep.yaml` workflow state (`disabled_inactivity`) periodically in org drift audits.

### 8. Single-Maintainer Edits On Another Author's PR

Self-approval checks `review.user.id == pr.user.id` only (matching Kubernetes Prow `/lgtm` and default GitHub `CODEOWNERS`). If a maintainer pushes commits directly onto another user's PR branch (or a `dependabot[bot]` PR), that maintainer can still approve the PR.
