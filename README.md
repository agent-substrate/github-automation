# github-automation

Go CLI and reusable GitHub Actions workflows for PR automation across Agent Substrate repositories:

- `pr-gate`: enforces the `ready-for-pr` issue gate on open pull requests (`GITHUB_TOKEN` only, no extra secrets).
- `retest`: handles `/retest` and `/ok-to-test` comments authorized via live `OWNERS` (`GITHUB_TOKEN` only, no extra secrets).
- `label`: handles `/label <name>` and `/remove-label <name>` comments on issues and pull requests with tiered `OWNERS` authorization (`GITHUB_TOKEN` only, no extra secrets).
- `hold`: handles `/hold` and `/hold cancel` comments on pull requests for `OWNERS` approvers inside `automation-runner` (`substrate-merge-bot`), triggering immediate `owners-check` and `merge-queue` reconciliation.
- `owners-check`: evaluates path-scoped `OWNERS` approvals against live `refs/heads/<base_ref>` and reports the pinned `owners` Check Run via `substrate-owners-bot`.
- `merge-queue`: enqueues approved pull requests pinned to `expectedHeadOid`, handles `/enqueue` comments fetched live by comment ID and authorized via default-branch `OWNERS`, and dequeues on `DO NOT MERGE`, draft, or revoked approval via `substrate-merge-bot`.
- `runner-config`: validates `automation-runner`'s opt-in `repos.json`, selects enrolled active public repositories, and resolves untrusted `workflow_dispatch` inputs.

`owners-check` and `merge-queue` run exclusively from an org-admin-only `automation-runner` repository ([`agent-substrate/automation-runner`](https://github.com/agent-substrate/automation-runner) and [`agent-substrate-plugins/automation-runner`](https://github.com/agent-substrate-plugins/automation-runner)) holding the `owners-bot` and `merge-bot` keys. Managed repositories only call `nudge.yaml` with an `actions:write`-only doorbell App installed on `automation-runner`.

Admin-only repository and org settings (such as per-branch merge queue rulesets for `release-X.Y` branches) live in [`agent-substrate/github-admin`](https://github.com/agent-substrate/github-admin).

## Documentation

- [docs/using.md](docs/using.md): contributor, reviewer, and approver guide for pull requests, reviews, holds, and slash commands.
- [docs/prow-comparison.md](docs/prow-comparison.md): quick usage comparison for contributors coming from Kubernetes Prow.
- [docs/architecture.md](docs/architecture.md): system architecture, trust boundaries, credential separation, threat model, and documented tradeoffs.
- [docs/onboarding.md](docs/onboarding.md): repository onboarding and offboarding checklist.
- [docs/pr-gate.md](docs/pr-gate.md): issue-linking keywords, exemptions, dry-run and closing behavior.
- [docs/owners.md](docs/owners.md): `OWNERS` syntax, inheritance, review rules, Check Run states, and `merge_group` verification.
- [docs/merge-queue.md](docs/merge-queue.md): reconciliation, shared head SHAs, queued sweeps, hold handling, and fork workflow caveats.
- [docs/commands.md](docs/commands.md): `/retest`, `/ok-to-test`, `/label`, `/remove-label`, `/hold`, and `/enqueue` parsing and authorization.
- [docs/workflows.md](docs/workflows.md): doorbell architecture, pinning, release verification, releasing and upgrading, environments and secrets, `repos.json`, sweeps, and Actions constraints.
- [SECURITY.md](SECURITY.md): vulnerability reporting policy for Agent Substrate GitHub automation and admin repositories.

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
