# Using PR Automation

This guide explains how pull request authors, reviewers, and approvers interact with repositories managed by `github-automation`. Repositories can link straight to this page from `CONTRIBUTING.md`.

For exact parsing rules and edge cases, see [pr-gate](pr-gate.md), [owners](owners.md), [merge-queue](merge-queue.md), and [commands](commands.md). If you are coming from Kubernetes Prow, see [docs/prow-comparison.md](prow-comparison.md).

## Opening A Pull Request (Authors)

1. **Link an open issue labeled `ready-for-pr` (on repositories using `pr-gate`).** `pr-gate` is opt-in per repository (used on core repositories like `substrate`, not necessarily on templates or plugin repositories). Where enabled, put a same-repo reference such as `Fixes #1234`, `Closes #1234`, or `Refs #1234` in the pull request description (outside fenced code blocks and HTML comments). Cross-repo links do not count.
   - Pull requests from root `OWNERS` approvers, pull requests from `dependabot[bot]`, pull requests carrying `skip-issue-check`, and `release-*` cherry-picks that reference a merged default-branch pull request (opened by its original author or by any `OWNERS` member) do not need a linked issue.
   - When enforcement is enabled (`dry_run: false`), pull requests without a qualifying issue are closed and their CI runs are cancelled. Non-collaborators cannot reopen a pull request closed by `github-actions[bot]`; open a new pull request once the issue has `ready-for-pr`.
2. **Wait for CI on first-time fork pull requests.** GitHub holds workflow runs in `action_required` until a reviewer posts `/ok-to-test`.
3. **Check the `owners` status check.** While approval is missing or the pull request is held, the `owners` check stays pending (`queued`). Open its **Details** page to see which changed paths still need approval, which GitHub handles can approve each path, and why any review was ignored.
4. **Keep approvals fresh.** Pushing new commits or changing the target base branch invalidates earlier approvals. Wait for an eligible approver to review the updated head commit.
5. **Merge happens through the merge queue.** Once required checks pass, `owners` is green, the pull request is not a draft, and it does not carry `DO NOT MERGE`, the merge bot adds it to GitHub's merge queue automatically. The queue re-checks `owners` against the queued commit chain before merging.

## Reviewing And Running Commands (Reviewers)

Anyone listed under `reviewers` or `approvers` in any `OWNERS` file on the repository's default branch (usually `main`) who is an organization member or repository collaborator (including `Read` access) can use slash commands in comments. Put each command on its own line (case-insensitive), outside fenced code blocks, HTML comments, and blockquotes (`>`). `/retest`, `/ok-to-test`, `/enqueue`, and `/hold cancel` ignore lines with trailing text; `/hold [reason]` accepts an optional reason, and `/label` / `/remove-label` take one label name per line.

| Command | Where | Who | Effect | Notes |
|---|---|---|---|---|
| `/ok-to-test` | PRs | Reviewers & Approvers | Approves pending first-time fork workflow runs (`pull_request` and `pull_request_review`) on the current head commit | Cannot be run by the pull request author; only approves runs created at or before the comment |
| `/retest` | PRs | Reviewers & Approvers | Reruns failed or timed-out jobs (or the full workflow if cancelled) for the latest completed `pull_request` runs on the current head commit | Skips `automation-nudge.yaml`, `owners-review-trigger.yaml`, `pr-gate.yaml`, `retest.yaml`, and `label.yaml` by default |
| `/enqueue` | PRs | Reviewers & Approvers | Asks the merge bot to re-add an already-approved, green pull request to the merge queue (for example after a CI flake evicted it) | Runs the same `owners`, draft, and hold checks as automatic enqueuing |
| `/label <name>`, `/remove-label <name>` | Issues & PRs | Reviewers & Approvers (tiered) | Adds or removes an existing repository label (one label per line, case-insensitive match) | Never creates new labels; `ready-for-pr` requires an `OWNERS` approver; `DO NOT MERGE`, `needs-dco`, `milestone-ack`, and `skip-issue-check` are always denied (requires `label.yaml` on the repo) |
| `/hold [reason]`, `/hold cancel` | PRs | Approvers only | Adds or removes `DO NOT MERGE` on an open pull request and immediately refreshes `owners` and the merge queue | `/hold cancel` must be alone on its own line and unedited; reviewer-only `OWNERS` entries cannot hold or unhold |

Listing someone in `reviewers` grants these reviewer-tier commands and the `release-*` cherry-pick issue-gate exemption. It does not satisfy `owners` approval, `/hold`, or `ready-for-pr`.

## Approving, Holding, And Special Cases (Approvers)

- **Approve with GitHub's native Review UI.** Submit an **Approve** review (there is no `/approve` or `/lgtm` slash command). Every changed file (both old and new paths on renames) must be covered by an eligible handle from `approvers` in the directory's `OWNERS` chain on the live target branch.
- **Directory `OWNERS` and root-only paths.** Approvers in a directory can approve adding or editing `OWNERS` files in their directory and subdirectories (with normal non-self review, and `owners-check` validates changed `OWNERS` files before merge). Root `OWNERS`, `.github`, and anything under `.github/` always require a root `OWNERS` approver.
- **No self-approval.** You cannot approve your own pull request.
- **Withdrawing approval.** Submit **Request changes** or dismiss your own approving review to remove your approval. There is no cross-approver veto: a **Request changes** review only withdraws that reviewer's own approval. Comment-only reviews do not change approval state.
- **Holding a pull request.** Comment `/hold` (or `/hold <reason>`, and `/hold cancel` to release) as any `OWNERS` approver, or toggle the `DO NOT MERGE` label directly if you have GitHub label permissions. Holding blocks `owners` and removes the pull request from the merge queue. If you need to pull a change out of the queue immediately without waiting for the bot, also click GitHub's **Remove from queue** button.
- **Fork pull requests editing `.github/workflows/*`.** The merge bot intentionally lacks `workflows: write`, so GitHub rejects automatic enqueuing for those pull requests. When that happens, the bot comments asking a maintainer with Write access to add the pull request to the merge queue manually.
- **Delayed refresh after a missed event or `OWNERS` edit.** Changes to `**/OWNERS` on managed branches trigger a sweep, catch-up sweeps run on PR activity whenever sweeps are over 30 minutes old, and enrolled repositories trigger a daily full sweep. Sweeps update `owners` checks and dequeue pull requests that lost approval or gained `DO NOT MERGE`, but they never enqueue pull requests automatically; comment `/enqueue` if an approved, green pull request was not queued.
