# Architecture And Threat Model

This document describes the architecture, trust boundaries, credential model, and known security tradeoffs for Agent Substrate's GitHub PR automation and ruleset administration repositories.

## Components And Repositories

We split PR automation and repository administration across three roles so no single repository or GitHub App holds every privilege:

- [`agent-substrate/github-automation`](https://github.com/agent-substrate/github-automation) holds the Go CLI (`cmd/github-automation`), reusable workflows (`.github/workflows/`), caller templates (`examples/caller-workflows/`), and immutable `vX.Y.Z` release binaries (`github-automation-linux-amd64` plus `.sha256`). It also maintains a floating `v1` tag used by target-repository callers.
- Per-organization central runner repositories ([`agent-substrate/automation-runner`](https://github.com/agent-substrate/automation-runner) and [`agent-substrate-plugins/automation-runner`](https://github.com/agent-substrate-plugins/automation-runner)) are org-admin-only repositories that hold `repos.json` and the `owners-bot` and `merge-bot` private keys in `main`-only GitHub Environments. They call `runner-reconcile.yaml` and `runner-sweep.yaml` pinned to a 40-character `github-automation` commit SHA and binary SHA-256 digest.
- [`agent-substrate/github-admin`](https://github.com/agent-substrate/github-admin) is kept separate from PR automation so PR tooling never holds `administration: write`. Today org admins run `github-admin` interactively with `gh auth token`; its CI workflow is designed for scheduled read-only plans with `admin-plan-bot` and manual `main`-only applies with `admin-bot` (`administration: write`, `contents: read`) inside its `production-rulesets` environment once those Apps are provisioned.
- Managed public target repositories run local `pr-gate.yaml` (optional), `retest.yaml`, and `label.yaml` (optional) with `GITHUB_TOKEN`, plus `automation-nudge.yaml` and `owners-review-trigger.yaml` to trigger `automation-runner`.

## Credentials And Privilege Separation

Each GitHub organization runs its own dedicated GitHub Apps. App private keys are never shared across organizations.

- `nudge-bot` (doorbell App): holds only `actions: write` (plus mandatory `metadata: read`), webhooks disabled, installed solely on that org's `automation-runner` repository. Stored in org secrets `AUTOMATION_NUDGE_CLIENT_ID` and `AUTOMATION_NUDGE_PRIVATE_KEY` with `selected` visibility limited to active public repositories enrolled in `repos.json` (never `automation-runner`, `github-admin`, `github-automation`, unenrolled repos, or private repos).
- `owners-bot`: stored only in `automation-runner`'s `main`-only `owners-bot` environment. Mints single-repository installation tokens scoped to `checks: write`, `contents: read`, `pull_requests: read`, and `merge_queues: read` (plus a read-only `metadata: read` token for listing installation repositories during sweeps).
- `merge-bot`: stored only in `automation-runner`'s `main`-only `merge-bot` environment. Mints single-repository installation tokens scoped to `contents: read`, `issues: write`, and `pull_requests: write` for `pr-hold` (`/hold` and `/hold cancel`), and `contents: write`, `merge_queues: write`, `pull_requests: write`, `issues: write`, and `checks: read` for `merge-queue`. GitHub requires `contents: write` for `enqueuePullRequest`. `merge-bot` intentionally omits `workflows: write`, so fork PRs modifying `.github/workflows/*` require a maintainer with Write access to enqueue manually.
- Local target-repository `GITHUB_TOKEN`: used by `pr-gate.yaml` (`contents: read`, `pull-requests: write`, `issues: write`, `actions: write`), `retest.yaml` (`contents: read`, `pull-requests: read`, `actions: write`), and `label.yaml` (`contents: read`, `issues: write`, `pull-requests: write`). No org or App secrets are exposed to `pr-gate`, `retest`, or `label`.
- `admin-plan-bot` and `admin-bot` (planned for `agent-substrate/github-admin` CI, not yet provisioned): isolated in `agent-substrate/github-admin` (`administration: read` for scheduled plans; `administration: write` in `production-rulesets` for manual `main`-only applies).

## Control Flow And Trust Boundaries

### Doorbell Hint Boundary

Target repositories never hold `owners-bot` or `merge-bot` credentials. When an event happens on a target repository (`pull_request_target`, `merge_group`, `workflow_run`, `issue_comment`, or `push` to active `OWNERS`), `automation-nudge.yaml` calls `nudge.yaml@v1`, which mints a short-lived `actions: write` token scoped to `automation-runner` and sends a `workflow_dispatch` hint to `reconcile.yaml` on `main`. A separate `automation-sweep-nudge.yaml` workflow runs `on: schedule` (`17 7 * * *`) and calls `nudge.yaml@v1` to check whether `sweep.yaml` already has an active or recent (<20h) `sweep (0s)` run and dispatch `sweep.yaml` (`since=0s`) if not.

`automation-runner` treats every dispatch input as untrusted:

- Both `reconcile.yaml` and `sweep.yaml` callers and every job inside `runner-reconcile.yaml` and `runner-sweep.yaml` enforce `github.ref == 'refs/heads/main' && github.run_attempt == 1`, preventing replay of old runs at stale `repos.json` or workflow commits.
- `runner-config resolve` validates the target repository and inputs against `repos.json` checked out from live `refs/heads/main`, rejecting the runner repo itself, `github-admin`, `github-automation`, and any repository not explicitly enrolled in `repos.json` before any App token is minted.
- `owners-check` and `merge-queue` call `GET /repos/{owner}/{repo}` to reject private, archived, disabled, or renamed/aliased repositories before reading pull requests, then re-derive all PR files, reviews, `OWNERS` trees (from live `refs/heads/<base_ref>`), `base_ref_changed` timelines, and merge-queue state directly from GitHub.
- `owners-check` does not publish a fail-closed Check Run until a target SHA is confirmed to belong to an open managed PR or active merge-queue entry, so forged dispatch hints cannot overwrite unrelated Check Runs.

### Release And Runner Supply-Chain Boundary

- `.github/workflows/release.yaml` validates that `github.ref` matches `refs/tags/vX.Y.Z` and that `github.sha` is an ancestor of `refs/heads/main`, checks out `github.sha` directly, builds a static `linux/amd64` binary with `-trimpath -buildvcs=false -ldflags="-s -w"`, and publishes it into an immutable GitHub Release.
- `automation-runner` pins `uses:` to a 40-character lowercase commit SHA together with `binary_tag`, `binary_sha256`, and `owners_app_id`. Runtime jobs download the release binary into a fresh directory under `RUNNER_TEMP`, check it is a regular non-symlink file matching `binary_sha256`, and `chmod 0500` it before invoking `runner-config` or minting any App token.
- `examples/caller-workflows/runner-verify.yaml` runs on PRs and pushes to `automation-runner` `main`. It rejects extra workflow files and duplicate YAML keys (including YAML 1.1 `on:` vs `"on":`), validates trigger/permission/secret/guard invariants, confirms `refs/tags/<binary_tag>` peels to the pinned SHA on `origin/main`, checks the published release asset digest, rebuilds the pinned commit from source to reproduce `binary_sha256`, and runs `runner-config validate`.

### Ruleset And Merge-Queue Boundary

- Target repositories require the `owners` Check Run pinned by numeric `integration_id` (`owners-bot`), so neither `GITHUB_TOKEN`, another GitHub App (`dco-2` also holds `checks: write`), nor a repo collaborator can forge a passing `owners` check.
- Managed branches use a `SQUASH` merge queue. On `merge_group`, `owners-check` verifies a continuous single-parent squash chain from the live base tip to `merge_group.head_sha`, maps every commit to a unique queued PR, evaluates each PR against its parent commit's `OWNERS` tree (so queued `OWNERS` edits take effect in order), and verifies every commit file is covered by the PR's evaluated paths.

## Threat Model

### Threat Actors

- Unauthenticated external users and first-time fork PR contributors: can open PRs, push commits to forks, submit reviews, and post comments on public repositories.
- Collaborators with Write or Maintain access on an enrolled target repository: can push unprotected branches in that repository, run workflows on those branches, dismiss reviews, add or remove labels, and read org secrets exposed to that repository (`AUTOMATION_NUDGE_*`).
- Subdirectory `OWNERS` approvers: trusted to approve code and `OWNERS` changes under their directory (validated for syntax and file mode before approval), but not to modify root `OWNERS`, `.github/**`, or directories outside their scope. Because slash commands and the `pr-gate` `release-*` cherry-pick exemption check membership across any `OWNERS` file on `main` (and second-person reviews on self-approved PRs check membership across active `OWNERS` files on the target branch), subdirectory approvers can also grant that membership by adding handles to their directory's `OWNERS` (matching Prow; `OWNERS` and `.github/**` paths cannot be self-approved). `/hold` and `/hold cancel` are cooperative across all `OWNERS` approvers (matching Prow); hard merge vetos rely on Write+ maintainers' native GitHub **Request changes** reviews.
- Organization owners and admins of `github-automation`, `github-admin`, and `automation-runner`: trusted control-plane operators. Compromise of an org owner or `main` on these three repositories is outside the automation's trust boundary and is mitigated via GitHub 2FA, branch/tag rulesets, `CODEOWNERS`, and Immutable Releases.

### Security Invariants

- Unapproved code cannot merge into a protected `SQUASH` merge-queue branch carrying pinned `owners` (outside break-glass org/repo Admin bypass via `RepositoryRole:5`).
- Root `OWNERS`, non-terminal `OWNERS/` directory segments, `.github`, `.github/**` (including `.github/OWNERS`), and empty PRs always require a root `OWNERS` approver. Subdirectory `OWNERS` files follow directory ownership (with root approvers always eligible even under `no_parent_owners: true`), and changed `OWNERS` files are validated at the PR head and merge-group commit before approval.
- Direct self-reviews are blocked (`review.user.id == pr.user.id`). Human `User` `approver` authors implicitly satisfy ownership on changed paths outside `OWNERS` and `.github/**` only when another human `User` member of any `OWNERS` file on the target base commit submits a valid `APPROVED` review; `OWNERS` and `.github/**` paths cannot be self-approved. Non-`User` reviews (`Bot`, `Mannequin`, `Organization`, empty `Type`) and bot comments are ignored, approvals must match `pr.head.sha` and postdate the latest `base_ref_changed` event, and `DO NOT MERGE` blocks approval and triggers dequeue.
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

Target repositories in both `agent-substrate` and `agent-substrate-plugins` reference `nudge.yaml@v1`, `pr-gate.yaml@v1`, `retest.yaml@v1`, and `label.yaml@v1` (and `pr-gate`, `retest`, and `label` build `@v1` from source). Moving `v1` in `agent-substrate/github-automation` rolls out to every enrolled repository in both organizations at once. Pair `protect-release-tags` (`refs/tags/v*`) with a branch ruleset blocking `refs/heads/v*`, keep strict admin control over `github-automation`, and SHA-pin high-sensitivity repositories if they need isolated rollouts.

### 3. `owners-bot` And `merge-bot` Installation Scope (`selected` vs `All repositories`)

Installing `owners-bot` and `merge-bot` on `selected` repositories enforces isolation at GitHub's layer so reserved infra repositories (`automation-runner`, `github-admin`, `github-automation`), unenrolled repositories, and private repositories cannot mint installation tokens at all, but requires manual UI clicks or an org-admin user token or PAT for every onboarded repository (`PUT`/`DELETE /user/installations/{id}/repositories/{repo_id}` rejects GitHub App installation tokens with `403`). Keeping both Apps on `All repositories` with `repos.json` as an explicit opt-in allowlist avoids per-repo install clicks, eliminates the private-repository name oracle (unlisted repositories fail in `runner-config resolve` before minting any token), and prevents unenrolled or renamed repositories from being swept. Under `All repositories`, `repos.json`, `runner-verify.yaml`, and strict `CODEOWNERS` and `protect-main` rulesets on the infrastructure repositories are the isolation barrier against the Apps acting on unlisted repositories.

### 4. Public Trigger Spam And Shared Rate Limits

On public repositories, any GitHub account can trigger `issue_comment` or `pull_request_review` events. Example caller workflows filter `issue_comment` slash commands to `OWNER`, `MEMBER`, and `COLLABORATOR`, and `owners-review-trigger.yaml` filters out `COMMENTED` reviews before runner allocation. `owners-review-trigger.yaml` intentionally does not filter on `github.event.review.author_association` because GitHub reports private organization members as `CONTRIBUTOR`/`NONE` on `pull_request_review`. Residual spam (such as non-member Approve reviews or first-time fork `action_required` runs) is bounded per PR by `automation-runner` concurrency groups, single-tree batched GraphQL peer `OWNERS` lookup (up to 50 blobs and 2 MiB raw bytes per GraphQL query, capped at 200 sibling files with early exit, cached by immutable blob SHA across shared-SHA PRs, `merge_group` chains, sweeps, and `merge-queue` runs, with `GetFileRaw` fallback cached by blob SHA when available and otherwise by commit and path for truncated, null-text, byte-size-mismatched, or SHA-less entries, and skipped by `merge-queue` on force-dequeue/draft/held PRs and on unqueued non-`success` PRs without an active managed `auto_merge`), sweep singleflight `OWNERS` and ref caching, `max-parallel: 4`, a `max(1000, 20% of limit)` `X-RateLimit-Remaining` sweep floor with early stop on secondary rate limits, and `Retry-After` rate-limit backoff.

### 5. Residual Fast-Forward Race On SHA-less `/ok-to-test`

Because `issue_comment` events omit the PR head SHA and GitHub emits no server-side timestamp for fast-forward pushes, `/ok-to-test` defends in depth using `pr.created_at`, `HEAD_REF_FORCE_PUSHED_EVENT` `beforeCommit` history, strict post-force-push timing, `head_branch`/`head_repository` matching, latest-run selection, post-comment `pull_request` abort, and pre-approve re-verification. A narrow multi-commit race remains theoretically possible if an attacker pushes commits `Y -> Z`, force-pushes back to `X` while `Y`'s run is created asynchronously after the force-push, and fast-forwards `X -> Y` after `/ok-to-test` before GitHub creates `Y`'s new `synchronize` run. Closing that completely requires binding approval to an explicit commit SHA (`/ok-to-test <sha>`).

### 6. Single `owners` Check Context Across Multiple Base Branches

GitHub attaches Check Runs to `(commit_sha, check_name)` instead of `(PR, base_ref)`, so a single commit SHA can only hold one `"owners"` Check Run status across the entire repository. On repositories managing multiple branches (`main` plus `release-*`), this creates two edge cases:

- Approval reuse without a merge queue: if commit `C` receives a passing `"owners"` check on one branch (for example `release-1.1`, where `OWNERS` may differ), another PR carrying the exact same commit `C` targeting `main` immediately inherits that green check in GitHub's ruleset until `owners-check` overwrites it. Requiring a `SQUASH` merge queue closes this completely, because `merge_group` builds a fresh commit on `main` and runs `owners-check` specifically against `main`'s live `OWNERS`. On repositories without a merge queue, restrict `branches` in `repos.json` to a single branch (`main`).
- Cross-branch spam griefing on multi-branch merge-queue repositories: to prevent cross-branch approval reuse, `owners-check` evaluates all open managed-base PRs sharing `head_sha` and requires every matched base branch to have an approved, unheld PR. On a multi-branch repo, an external user can push an approved `main` PR's commit `C` to their own fork and open an unapproved spam PR targeting `release-1.1`. `owners-check` sees `main` approved and `release-1.1` unapproved on `C`, flips the shared `"owners"` check back to `queued`, and delays enqueueing the `main` PR until the spam PR is closed or the legitimate PR pushes a new commit SHA. This does not affect single-branch (`main`-only) repos, because `groupByBase` only requires one approved, unheld PR per base branch.
- Mitigations: closing the spam PR (and blocking repeat abusers at the org level) or amending the legitimate PR to a new commit SHA unblocks immediately. If cross-branch griefing ever becomes an issue on multi-branch repos, we can move to per-branch check names (`owners/main`, `owners/release-1.1`) paired with per-branch `require-owners-<branch>` rulesets in [`agent-substrate/github-admin`](https://github.com/agent-substrate/github-admin), using the same pattern already used for per-branch `merge-queue-release-X.Y` rulesets.

### 7. GitHub 60-Day Scheduled Workflow Auto-Disable

On public repositories, GitHub automatically disables `on: schedule` workflows after 60 days without git commits (`disabled_inactivity`), disabling the entire workflow file (including any `workflow_dispatch` or PR triggers in that file). Both `automation-runner` and target repositories avoid this:

- `automation-runner/sweep.yaml` is `workflow_dispatch`-only (no `on: schedule`, `concurrency: { group: sweep-${{ inputs.since }}, cancel-in-progress: false }`), so it never becomes `disabled_inactivity` and burst dispatches collapse before minting tokens without cancelling `reconcile.yaml` runs.
- Daily full `0s` sweeps are driven by a separate `automation-sweep-nudge.yaml` (`17 7 * * *`) workflow on enrolled repositories, kept separate from `automation-nudge.yaml` so 60-day inactivity on a dormant repo only pauses its daily cron without disabling PR, review, comment, or `merge_group` nudges. `nudge.yaml` staggers per repo and deduplicates to one `sweep (0s)` per 20 hours, so daily sweeps stay active as long as any enrolled repository receives a commit within 60 days.
- Catch-up sweeps on PR activity are checked in `runner-reconcile.yaml`'s `resolve` job (`permissions: { actions: read }`, zero secrets, skipped when `mode == "sweep"`) and dispatched by the isolated zero-secret `sweep-fallback` job (`permissions: { actions: write }`, `concurrency: sweep-fallback`, while `pr-hold`, `owners-check`, and `merge-queue` explicitly set `permissions: {}`) when no active or recent (<30m) `sweep.yaml` run exists (`45m` for 30-40m staleness, `4h` for 40m-3.5h, `24h` for 3.5h-22h, `0s` after 22h+).

If every enrolled repository in an organization goes 60 days without a commit, daily sweeps pause until a commit arrives, while PR events on any enrolled repository continue firing `automation-nudge.yaml` and triggering catch-up sweeps via `sweep-fallback`.

### 8. Single-Maintainer Edits On Another Author's PR

Direct self-review blocking, implicit author self-approval, and the second-person review requirement key on `pr.User` and `review.user.id == pr.user.id` only (matching Kubernetes Prow's default implicit self-approval under `require_self_approval: false`, Prow `/lgtm`, and default GitHub `CODEOWNERS`). If a collaborator with `Write` access pushes commits directly onto another user's PR branch (or onto a `dependabot[bot]` PR), `owners-check` still treats the PR author as the original `pr.User`. On non-`OWNERS`, non-`.github/**` paths, implicit author self-approval therefore assumes enrolled repositories do not grant `Write` access to untrusted or non-root collaborators; `OWNERS` and `.github/**` paths are excluded from self-approval so they always require an explicit review from another eligible approver even when legacy `Write` grants exist.

We accept this intentionally for two reasons:

- Blocking based on commit authors is not a real security boundary against a malicious maintainer. Git author and committer headers are unverified metadata unless signed, and even with commit signing a maintainer who wants to bypass a commit-author check can still apply GitHub suggestions, collaborate with a second account or colleague, or have a bot commit the change.
- Checking commit authors breaks normal, productive maintainer collaboration (pushing a quick rebase, conflict resolution, lint fix, or typo fix onto a contributor's PR or a `dependabot[bot]` PR and approving it without forcing an extra review round-trip).

Direct self-review blocking and the second-person review check are guardrails against accidental unilateral merges and basic two-person accountability. Defending against a hostile repository maintainer is outside their scope.

### 9. Mutable GitHub Logins In `OWNERS`

`OWNERS` files store GitHub usernames (matching Kubernetes Prow), and `owners-check` matches reviews by lowercase login without requiring organization membership or a numeric user ID lockfile. If an approver renames or deletes their GitHub account and `OWNERS` is not updated, another user who registers the freed username would match that entry. Mitigate this by removing departed or renamed maintainers from `OWNERS` promptly; an optional user-ID lockfile or org-membership audit check can be added later if needed.
