# OWNERS Checks

`owners-check` verifies path-scoped `OWNERS` approvals on pull requests and `merge_group` commits and reports the pinned `owners` Check Run using `substrate-owners-bot`.

## OWNERS Format

`OWNERS` files use a strict YAML subset with no `OWNERS_ALIASES`, GitHub teams, or regex `filters`:

```yaml
approvers:
  - BenTheElder
reviewers:
  - someone
emeritus_approvers:
  - past-approver
emeritus_reviewers:
  - past-reviewer
options:
  no_parent_owners: false
```

- Only a single document is allowed per file. Duplicate keys, unknown fields (including Prow fields such as `labels` and `filters`), YAML anchors and aliases, tabs in indentation or after `-`, control/format/Unicode line-separator characters (including UTF-8 BOM), unquoted `null`/`~`, multiline flow sequences, trailing commas in flow sequences, inline `options: {no_parent_owners: true}`, and non-lowercase booleans (`True`/`yes`/`no`) are rejected.
- `emeritus_approvers` and `emeritus_reviewers` are optional documentary fields. They use the same strict username validation as `approvers` and `reviewers`, but grant no approval, slash-command, or `pr-gate` permissions (and do not satisfy root `OWNERS` or `no_parent_owners` approver requirements).
- `OWNERS_ALIASES` is not supported. Any PR adding a root `OWNERS_ALIASES` file (or any repo containing one) fails the `owners` check, preventing confusion for Prow users and stopping alias names from being treated as literal GitHub usernames.
- Usernames must be 1 to 39 characters of ASCII letters, digits, single hyphens (no `--`), or underscores, starting and ending with a letter or digit. `@mentions`, `org/team` handles, `[bot]` accounts, and surrounding whitespace fail closed.
- Handles are normalized to lowercase, deduplicated, and sorted.
- Symlinks and other non-regular git entries named `OWNERS` (`mode != 100644`) are rejected.
- The root `OWNERS` file must exist and list at least one approver.

## Path Inheritance And Root Escalation

- Eligible approvers for a file are the union of `approvers` from its directory walking up to root, stopping at the first `OWNERS` file with `options.no_parent_owners: true`.
- `options.no_parent_owners: true` requires at least one entry in that file's `approvers`. A sole approver can still land changes to normal files via implicit author self-approval with an approving review from another `OWNERS` member; edits to `OWNERS` and `.github/**` paths still require another eligible approver (root approvers remain eligible).
- Root `OWNERS`, any path beneath a non-terminal `OWNERS/` directory segment, `.github`, and any path under `.github/` (including `.github/OWNERS`) always require a root `OWNERS` approver.
- Subdirectory `OWNERS` files outside `.github/` (such as `pkg/net/OWNERS` or a newly added `pkg/net/sub/OWNERS`) follow normal directory ownership so directory approvers can approve `OWNERS` additions and edits in their subtree. Unlike Prow, root `OWNERS` approvers always remain eligible on every `OWNERS` file even under `options.no_parent_owners: true` so a directory with a sole or departed approver can still be updated without admin bypass.
- When a pull request or merge-group commit adds, modifies, or deletes an active `OWNERS` file (capped at 200 changed active `OWNERS` files per PR/commit), `owners-check` validates the changed files at the commit head (regular `100644` blob, strict `OWNERS` syntax, no root `OWNERS_ALIASES`, root `OWNERS` cannot be deleted or emptied) before approving. Small edits (up to 5 active `OWNERS` files) and cap violations are validated immediately on unapproved PRs and reported as `completed`/`failure` (`Invalid OWNERS file`) without failing org sweeps; larger edits are validated once the PR is otherwise approved.
- Vendored `OWNERS` files inside `vendor/<subdir>/...` at any depth (while still honoring `vendor/OWNERS` and `<dir>/vendor/OWNERS`) and anywhere under `node_modules/` are ignored by the `OWNERS` loader (including any `no_parent_owners` option in those files) and inherit enclosing directory ownership.
- Non-canonical paths (empty, NUL byte, backslash, leading or trailing slash, or empty, `.`, or `..` segments) fail closed.
- Pull requests with zero changed files still require a root `OWNERS` approver.
- Renames require coverage for both `filename` and `previous_filename`.
- Pull requests or merge-group commits at or above 3000 files, or where the paginated `/pulls/{n}/files` count does not match `pr.changed_files`, fail closed.
- `reviewers` does not grant independent approval, `/hold`, or `ready-for-pr`. It satisfies the second-person review requirement on an `approver`-authored pull request (for paths outside `OWNERS` and `.github/`), and grants `/retest`, `/ok-to-test`, `/enqueue`, non-sensitive `/label` and `/remove-label`, and the `release-*` cherry-pick exemption in `pr-gate`. See [docs/commands.md](commands.md) and [docs/pr-gate.md](pr-gate.md).

## Review Rules

- Pull-request evaluations load `OWNERS` from the live tip of `refs/heads/<base_ref>`, not from the pull request head or stale `pr.base.sha`.
- Reviews are sorted by `submitted_at` (tie-broken by numeric review ID). Only `APPROVED`, `CHANGES_REQUESTED`, and `DISMISSED` affect a reviewer's latest decision; comment-only reviews are ignored.
- Each reviewer's latest decision must be `APPROVED`. A later `CHANGES_REQUESTED` or `DISMISSED` from the same reviewer withdraws their approval, and there is no cross-approver `CHANGES_REQUESTED` veto.
- Organization membership and repository `author_association` are not required. Any listed human GitHub `User` account matches; non-`User` accounts (`Bot`, `Mannequin`, `Organization`, empty `Type`) and `[bot]` logins are ignored.
- Bot reviews (`user.type == "Bot"` or login ending in `[bot]`) are ignored.
- Human `User` authors (non-bot, non-`Mannequin`, non-`Organization`) listed in `approvers` for a changed path outside `OWNERS` and `.github/**` implicitly satisfy ownership for that file, provided the pull request also has a valid `APPROVED` review (`review.user.id != pr.user.id`) from another human `User` listed in `approvers` or `reviewers` in any active `OWNERS` file on the target base commit. Changes to `OWNERS` files (root `OWNERS`, active subdirectory `OWNERS`, `OWNERS_ALIASES`, non-terminal `OWNERS/` segments), `.github` / `.github/**`, and empty pull requests cannot be self-approved and still require another eligible `approver`. Direct self-reviews (`review.user.id == pr.user.id`) are always ignored.
- Peer `OWNERS` membership lookup checks root and ancestor `OWNERS` files first without extra API calls, then lazily fetches remaining active `100644` sibling `OWNERS` files up to 1 MiB in GraphQL blob batches (up to 50 blobs and 2 MiB raw bytes per query, shallowest first, capped at 200 files, cached by immutable blob SHA across shared-SHA PRs, `merge_group` chains, sweeps, and `merge-queue` runs, and falling back to `GetFileRaw`, cached by blob SHA when available and otherwise by commit and path, for truncated, null-text, byte-size-mismatched, or SHA-less entries) without re-listing the git tree, stopping on the first match. On truncated git trees or past the 200-file cap, lookup fails closed to already-checked files (root and ancestors remain eligible) and records a note in the Check Run summary; unrelated malformed, binary, oversized, or non-`100644` sibling `OWNERS` files are skipped so they grant no membership without breaking directory isolation.
- `review.commit_id` must match `pr.head.sha`.
- Approvals submitted at or before the pull request's latest `base_ref_changed` event are ignored as stale. The timestamp is read through a single GraphQL `timelineItems(itemTypes: [BASE_REF_CHANGED_EVENT], last: 1)` query, failing closed on missing or null `nodes`, multiple nodes, unexpected `__typename`, or invalid timestamps.
- The PR snapshot (state, head SHA, base ref, author, changed-file count, commit count, and hold label) is re-fetched after reading reviews and timeline state. If it drifted while state, head SHA, and base ref stayed the same, evaluation retries once; otherwise it fails closed.
- The `DO NOT MERGE` label (configured via `hold_label` or `--hold-label`) blocks approval.

## Check Run Lifecycle

- Pull-request runs start in `queued` status with title `"Evaluating OWNERS"` and patch in place. Approved runs finish as `completed`/`success`. Unapproved or held runs remain `queued` (with a refreshed `started_at`) so GitHub rolls them up as `PENDING` instead of `FAILURE` on the pull request list.
- Evaluation errors after a target SHA is confirmed, and `merge_group` rejections on confirmed queue entries, finish as `completed`/`failure`. `merge_group` runs start in `in_progress`. Pre-confirmation lookup errors return non-zero without publishing a Check Run so an error on an unverified SHA cannot overwrite an unrelated Check Run.
- Unqueued `merge_group_head` values (neither in `repository.mergeQueue(branch).entries` nor a direct single-segment ref under `refs/heads/gh-readonly-queue/<base>/`) and unmanaged base branches are skipped without publishing a Check Run.
- When multiple open pull requests on managed base branches share one `head_sha`, all of them are evaluated together and approval is grouped per base branch. Each matched base branch needs at least one approved, unheld pull request and no held pull request on that SHA. If a sibling pull request closes, moves to another head SHA, or retargets to an unmanaged branch mid-evaluation, it is dropped instead of failing the remaining open pull requests on that SHA.
- On `synchronize`, the CLI also re-evaluates `event.before` when invoked directly with a `pull_request` event payload; `nudge.yaml` instead sends a separate `reconcile` dispatch for `event.before`.
- Sweep mode (`--sweep`) requires `--owners-app-id > 0` unless `--dry-run` is true and rejects negative `--since`. It skips publishing while an active evaluation (`in_progress`, `pending`, `waiting`, `requested`, or `queued` titled `"Evaluating OWNERS"`) has a non-zero `started_at` less than 10 minutes old, skips when the latest check run's `started_at` or `completed_at` is newer than the sweep start (anchored before listing open pull requests because base-branch heads are cached across the sweep), skips fail-closed writes on transient API or transport errors, and skips unchanged `status`, `conclusion`, `title`, and `summary` (ignoring base-branch SHA drift in the PR section heading).

## Merge Group Verification

On `merge_group`, `owners-check` compares the live tip of the target branch against `merge_group.head_sha` using GraphQL `repository.mergeQueue(branch).entries`:

- Every commit in the range must form a continuous single-parent squash chain, mapped to a unique open queued pull request whose head SHA and base branch match the queue entry.
- Each queued pull request is evaluated against the `OWNERS` tree at its parent commit so `OWNERS` changes queued ahead in the same batch take effect for pull requests behind them.
- Every file changed by each merge-group commit must appear in that pull request's evaluated paths (and remain under 3000 files).
- If a non-tip ancestor pull request merges mid-evaluation, verification retries once against the updated base branch.
- The Check Run summary records the base SHA, valid approvals, up to 30 uncovered paths, and ignored reviews (truncated at 60,000 bytes).

## Local Dry Runs

Outside `--dry-run=true`, `--branches` is required and cannot be blank. Under `--dry-run=true`, `--branches` may be omitted (passing an explicit empty `--branches=` still fails) and `--local-owners-dir` may point to a local checkout.

See [docs/workflows.md](workflows.md) for environment secret isolation, branch matching patterns, and sweep triggers, and [docs/prow-comparison.md](prow-comparison.md) for a usage comparison with Kubernetes Prow.
