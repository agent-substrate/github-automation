# Security Policy

This security policy covers the Agent Substrate GitHub automation and admin repositories (`agent-substrate/github-automation`, `agent-substrate/github-admin`, `agent-substrate/automation-runner`, and `agent-substrate-plugins/automation-runner`). For vulnerabilities in the Agent Substrate runtime itself, report them under [`agent-substrate/substrate`](https://github.com/agent-substrate/substrate/blob/main/.github/SECURITY.md).

## Reporting A Vulnerability

**Do not open a public GitHub issue or pull request for security vulnerabilities.**

Use [GitHub Private Vulnerability Reporting](https://github.com/agent-substrate/github-automation/security/advisories/new) to report security issues privately. Check first that there is no existing public issue covering the same problem.

Please keep your report concise and include:

- The affected repository, component, workflow, and tag or commit SHA.
- Who can trigger the issue (for example an unauthenticated external user, a fork PR contributor, a repository collaborator with Write access, or a subdirectory `OWNERS` approver).
- The concrete security impact.
- Reproduction steps or a proof of concept.
- Suggested mitigations if known.

## What Counts As A Vulnerability

See [Architecture And Threat Model](docs/architecture.md) for the trust boundaries, credential separation, and documented tradeoffs this policy is based on.

In scope:

- The `github-automation` CLI (`owners-check`, `merge-queue`, `pr-gate`, `retest`, `runner-config`) and reusable workflows under `.github/workflows/`.
- Central runner workflows and `repos.json` enforcement in `agent-substrate/automation-runner` and `agent-substrate-plugins/automation-runner`.
- Ruleset automation in [`agent-substrate/github-admin`](https://github.com/agent-substrate/github-admin).

Priority vulnerability classes:

- Merging code into a protected merge-queue branch without valid `OWNERS` approval, including root-escalation bypasses on root `OWNERS`, `OWNERS_ALIASES`, or `.github/**` paths, invalid `OWNERS` file bypasses, self-approval bypasses, `merge_group` verification bypasses, or stale/retargeted review reuse.
- Extracting GitHub App private keys or misusing installation tokens (`owners-bot`, `merge-bot`, and once provisioned, `admin-bot` / `admin-plan-bot`).
- Running untrusted fork workflow code with elevated credentials or bypassing `/ok-to-test` approval checks.
- Crossing repository, organization, or private-repository isolation boundaries from `automation-runner`.

### Out Of Scope

- Bugs in GitHub Actions, GitHub Apps, or GitHub Rulesets themselves; report those to GitHub.
- Compromise of an organization owner account or admin-only repository `main` branch.
- Documented scope limits and accepted tradeoffs listed in [docs/architecture.md](docs/architecture.md) at the time of your report. If you are unsure whether a finding is already covered, report it privately anyway and let a maintainer make the call.
- Dependency CVE or scanner alerts without an exploitable path through these tools.

## Triage, Disclosure, And Supported Versions

Maintainers triage reports privately on the GitHub Security Advisory thread, develop fixes on supported branches, and coordinate advisory publication.

Before `v1.0.0`, security fixes ship as new patch tags (`v0.x.y`) with updated `v1` caller tags and `automation-runner` bumps.

## Good-Faith Research

- Test only against repositories and organizations you own or are authorized to test.
- Do not access, modify, or disrupt production Agent Substrate repositories, pull requests, merge queues, or runner history.
