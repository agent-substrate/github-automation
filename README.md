# github-automation

Go CLI and reusable GitHub Actions workflows for PR automation across Agent Substrate repositories:

- `pr-gate`: enforces the `ready-for-pr` issue gate on open pull requests (zero secrets, `GITHUB_TOKEN` only).
- `retest`: handles `/retest` and `/ok-to-test` comments authorized via live `OWNERS` (zero secrets, `GITHUB_TOKEN` only).
- `owners-check`: evaluates path-scoped `OWNERS` approvals against live `refs/heads/<base_ref>` and reports the pinned `owners` Check Run via `substrate-owners-bot`.
- `merge-queue`: enqueues approved pull requests pinned to `expectedHeadOid`, handles `/enqueue` comments authorized via live default-branch `OWNERS`, and dequeues on `DO NOT MERGE`, draft, or revoked approval via `substrate-merge-bot`.

Admin-only repository and org settings (such as per-branch merge queue rulesets for `release-X.Y` branches) live in `agent-substrate/github-admin`.

## Documentation

- [docs/pr-gate.md](docs/pr-gate.md): issue-linking keywords, exemptions, dry-run and closing behavior.
- [docs/owners.md](docs/owners.md): `OWNERS` syntax, inheritance, review rules, Check Run states, and `merge_group` verification.
- [docs/merge-queue.md](docs/merge-queue.md): reconciliation, shared head SHAs, hold handling, and fork workflow caveats.
- [docs/commands.md](docs/commands.md): `/retest`, `/ok-to-test`, and `/enqueue` parsing and authorization.
- [docs/workflows.md](docs/workflows.md): reusable workflow pinning, environments and secrets, branch matching, triggers, sweeps, and Actions constraints.

## Local Usage

```bash
export GITHUB_TOKEN="$(gh auth token)"

# Check ready-for-pr gate without commenting or closing
go run ./cmd/github-automation pr-gate --repo agent-substrate/substrate --pr 4445 --dry-run=true --comment=false

# Evaluate OWNERS without publishing a Check Run
go run ./cmd/github-automation owners-check --repo agent-substrate/substrate --pr 4445 --dry-run=true
```

## Follow-Up Notes

- Consider an optional numeric GitHub user ID lockfile for `OWNERS`.
- Keep `DO NOT MERGE` holds without a cross-approver `CHANGES_REQUESTED` veto for now.

## Testing

```bash
./hack/verify.sh
```
