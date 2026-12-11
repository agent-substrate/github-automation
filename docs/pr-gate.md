# PR Gate

`pr-gate` checks that open pull requests link to an open, labeled issue before CI consumes runner time. It runs with `GITHUB_TOKEN` and requires no App secrets.

## Linking Rules

`pr-gate` strips fenced code blocks and HTML comments before scanning the pull request body. It collects up to 20 unique same-repo references (`#N`, `owner/repo#N`, or `http(s)://github.com/<owner>/<repo>/issues/N`) preceded by one of these case-insensitive keywords (with an optional trailing `:`):

- `fix`, `fixes`, `fixed`
- `close`, `closes`, `closed`
- `resolve`, `resolves`, `resolved`
- `address`, `addresses`, `addressed`
- `part of`, `part-of`
- `related`, `related to`, `relates to`
- `ref`, `refs`, `references`

Cross-repo references are ignored. At least one matched reference must point to an existing, open issue (not a pull request) carrying the required label (`ready-for-pr` by default, configured via `required_label` or `--required-label`).

## Exemptions

Closed and merged pull requests are skipped as allowed. Open pull requests pass without a linked issue when any of the following match, checked in order:

1. The author login is `dependabot[bot]` (case-insensitive) with user type `Bot`.
2. The pull request carries any exempt label (`skip-issue-check` by default, configured via comma-separated `exempt_labels` or `--exempt-labels`).
3. The author is a root `OWNERS` approver on `default_branch` (`main` by default), unless `--exempt-root-owners=false` is passed on the CLI.
4. The pull request targets a `release-*` branch and its body references a merged pull request whose base branch matches `default_branch`, using a same-repo cherry-pick keyword (`cherry pick`, `backport`, `pick of`, or `pick from`, with optional hyphens, inflection, `of`/`from`, `pr`, and `:`, followed by `#N`, `owner/repo#N`, or `http(s)://github.com/<owner>/<repo>/pull/N`, up to 20 unique refs, ignoring self-references). The pull request author must be either the original pull request author (matched by numeric user ID) or any member (`approver` or `reviewer`) in live `default_branch` `OWNERS`.

## Failure Handling

- When `comment` is true (default), `pr-gate` creates or updates a single `github-actions[bot]` comment marked with `<!-- github-automation:pr-gate -->` listing why checked references did not qualify. It skips the update when the body is unchanged.
- When `dry_run` is true (default in both the CLI and reusable workflow), `pr-gate` leaves the pull request open and leaves workflow runs alone.
- When `dry_run` is false, `pr-gate` closes the pull request and cancels active (`queued`, `in_progress`, `requested`, `waiting`, `pending`) `pull_request` workflow runs matching the PR head SHA, head branch, head repository, and PR number (when present on the run payload). It skips the current run and ignores HTTP 404 and 409 responses when a run ends before cancellation.

> **NOTE**: Non-collaborator authors cannot reopen a pull request closed by `github-actions[bot]` (GitHub returns HTTP 422). The closing comment asks contributors to open a fresh pull request once the required label is applied.

## Local Dry Runs

Pass `--local-owners-dir` with `--dry-run=true` to test against checked-out `OWNERS` files instead of reading them from GitHub. The CLI rejects `--local-owners-dir` when `--dry-run` is false.

See [docs/workflows.md](workflows.md) for reusable workflow pinning, permissions, and caller setup.
