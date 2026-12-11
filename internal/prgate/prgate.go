// Copyright 2026 The Agent Substrate Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package prgate enforces the issue-first ready-for-pr gate on pull requests
package prgate

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	gh "github.com/agent-substrate/github-automation/internal/github"
	"github.com/agent-substrate/github-automation/internal/markdown"
	"github.com/agent-substrate/github-automation/internal/owners"
)

const (
	DefaultRequiredLabel = "ready-for-pr"
	DefaultExemptLabel   = "skip-issue-check"
	DefaultBranch        = "main"
	commentMarker        = "<!-- github-automation:pr-gate -->"
	gateBotLogin         = "github-actions[bot]"
	maxParsedRefs        = 20
)

// Client is the subset of GitHub API calls used by pr-gate
type Client interface {
	owners.RepoReader
	GetPullRequest(ctx context.Context, owner, repo string, number int) (*gh.PullRequest, error)
	GetIssue(ctx context.Context, owner, repo string, number int) (*gh.Issue, error)
	ListIssueComments(ctx context.Context, owner, repo string, number int) ([]gh.IssueComment, error)
	CreateIssueComment(ctx context.Context, owner, repo string, number int, body string) (*gh.IssueComment, error)
	UpdateIssueComment(ctx context.Context, owner, repo string, commentID int64, body string) (*gh.IssueComment, error)
	ClosePullRequest(ctx context.Context, owner, repo string, number int) error
	ListWorkflowRunsForHeadSHA(ctx context.Context, owner, repo, headSHA string) ([]gh.WorkflowRun, error)
	CancelWorkflowRun(ctx context.Context, owner, repo string, runID int64) error
}

// Options configures pr-gate execution
type Options struct {
	Owner            string
	Repo             string
	PRNumber         int
	DefaultBranch    string
	RequiredLabel    string
	ExemptLabels     []string
	ExemptRootOwners bool
	LocalOwnersDir   string // allowed only when DryRun is true
	DryRun           bool
	PostComment      bool
	CurrentRunID     int64
}

// Result summarizes the gate decision
type Result struct {
	Allowed         bool
	Reason          string
	Closed          bool
	Commented       bool
	CancelledRunIDs []int64
}

var (
	// Matches Fixes/Closes/Resolves/Addresses/Part of/Part-of/Related/Refs #123, owner/repo#123, or same-repo issue URLs.
	issueRefRE = regexp.MustCompile(`(?i)\b(?:fix(?:e[sd])?|close[sd]?|resolve[sd]?|address(?:e[sd])?|part[\s-]+of|relat(?:ed(?:\s+to)?|es\s+to)|ref(?:s|erences)?)\s*:?\s*(?:([a-zA-Z0-9_.-]+/[a-zA-Z0-9_.-]+)#(\d+)|#(\d+)|https?://github\.com/([a-zA-Z0-9_.-]+/[a-zA-Z0-9_.-]+)/issues/(\d+))`)
	// Matches explicit cherry-pick/backport PR references in release-* PR descriptions.
	prRefRE = regexp.MustCompile(`(?i)\b(?:cherry[\s-]?pick(?:ed|s|ing)?(?:\s+(?:of|from))?|backport(?:ed|s|ing)?(?:\s+(?:of|from))?|pick(?:ed)?\s+(?:of|from))(?:\s+pr)?\s*:?\s*(?:([a-zA-Z0-9_.-]+/[a-zA-Z0-9_.-]+)#(\d+)|#(\d+)|https?://github\.com/([a-zA-Z0-9_.-]+/[a-zA-Z0-9_.-]+)/pull/(\d+))`)
)

// StripHTMLComments removes fenced code blocks and HTML comments before parsing links
func StripHTMLComments(body string) string {
	return markdown.StripFencesAndComments(body)
}

func extractRepoRefs(body, owner, repo string, re *regexp.Regexp, limit int) []int {
	cleaned := StripHTMLComments(body)
	targetRepo := strings.ToLower(owner + "/" + repo)
	matches := re.FindAllStringSubmatch(cleaned, -1)
	seen := make(map[int]struct{})
	var refs []int
	for _, m := range matches {
		var refRepo, numStr string
		switch {
		case m[2] != "":
			refRepo, numStr = m[1], m[2]
		case m[3] != "":
			numStr = m[3]
		case m[5] != "":
			refRepo, numStr = m[4], m[5]
		}
		if refRepo != "" && strings.ToLower(refRepo) != targetRepo {
			continue
		}
		n, err := strconv.Atoi(numStr)
		if err != nil || n <= 0 {
			continue
		}
		if _, ok := seen[n]; ok {
			continue
		}
		seen[n] = struct{}{}
		refs = append(refs, n)
		if limit > 0 && len(refs) >= limit {
			break
		}
	}
	return refs
}

// ParseIssueRefs extracts up to 20 unique same-repo issue numbers referenced via linking keywords
func ParseIssueRefs(body, owner, repo string) []int {
	return extractRepoRefs(body, owner, repo, issueRefRE, maxParsedRefs)
}

// ParseCherryPickPRRefs extracts up to 20 unique same-repo PR numbers referenced via cherry-pick keywords
func ParseCherryPickPRRefs(body, owner, repo string) []int {
	return extractRepoRefs(body, owner, repo, prRefRE, maxParsedRefs)
}

// Run evaluates and optionally enforces the ready-for-pr gate on a single pull request
func Run(ctx context.Context, client Client, opts Options) (*Result, error) {
	if opts.LocalOwnersDir != "" && !opts.DryRun {
		return nil, fmt.Errorf("local-owners-dir is only allowed with --dry-run=true")
	}
	if opts.DefaultBranch == "" {
		opts.DefaultBranch = DefaultBranch
	}
	if opts.RequiredLabel == "" {
		opts.RequiredLabel = DefaultRequiredLabel
	}
	if len(opts.ExemptLabels) == 0 {
		opts.ExemptLabels = []string{DefaultExemptLabel}
	}

	pr, err := client.GetPullRequest(ctx, opts.Owner, opts.Repo, opts.PRNumber)
	if err != nil {
		return nil, fmt.Errorf("failed to get PR #%d: %w", opts.PRNumber, err)
	}
	if pr.State != "open" {
		return &Result{Allowed: true, Reason: fmt.Sprintf("PR #%d is %s", pr.Number, pr.State)}, nil
	}

	// exemption 1: dependabot[bot]
	if strings.EqualFold(pr.User.Login, "dependabot[bot]") && strings.EqualFold(pr.User.Type, "Bot") {
		return &Result{Allowed: true, Reason: "exempt: dependabot[bot]"}, nil
	}

	// exemption 2: maintainer/triage escape-hatch label on PR
	for _, label := range opts.ExemptLabels {
		if pr.HasLabel(label) {
			return &Result{Allowed: true, Reason: fmt.Sprintf("exempt: PR has label %q", label)}, nil
		}
	}

	var cherryPickRefs []int
	if strings.HasPrefix(pr.Base.Ref, "release-") {
		cherryPickRefs = ParseCherryPickPRRefs(pr.Body, opts.Owner, opts.Repo)
	}
	var (
		rootOwners *owners.Tree
		fullOwners *owners.Tree
	)
	getRootOwners := func() (*owners.Tree, error) {
		if rootOwners != nil {
			return rootOwners, nil
		}
		tree, err := loadOwnersTree(ctx, client, opts, []string{"OWNERS"})
		if err != nil {
			return nil, err
		}
		rootOwners = tree
		return rootOwners, nil
	}
	getFullOwners := func() (*owners.Tree, error) {
		if fullOwners != nil {
			return fullOwners, nil
		}
		tree, err := loadOwnersTree(ctx, client, opts, nil)
		if err != nil {
			return nil, err
		}
		fullOwners = tree
		return fullOwners, nil
	}

	// exemption 3: root OWNERS approver
	if opts.ExemptRootOwners {
		tree, err := getRootOwners()
		if err != nil {
			return nil, fmt.Errorf("failed to load %q OWNERS for root exemption check: %w", opts.DefaultBranch, err)
		}
		if tree.IsRootApprover(pr.User.Login) {
			return &Result{Allowed: true, Reason: fmt.Sprintf("exempt: root OWNERS approver %q", pr.User.Login)}, nil
		}
	}

	// exemption 4: release-* cherry-pick referencing a merged PR on default branch,
	// opened by the original PR author or a member in live default-branch OWNERS
	if len(cherryPickRefs) > 0 {
		ok, reason, err := checkReleaseCherryPick(ctx, client, opts, pr, cherryPickRefs, getFullOwners)
		if err != nil {
			return nil, err
		}
		if ok {
			return &Result{Allowed: true, Reason: reason}, nil
		}
	}

	// standard check: linked open same-repo issue with required label
	issueNums := ParseIssueRefs(pr.Body, opts.Owner, opts.Repo)
	var problems []string
	for _, num := range issueNums {
		issue, err := client.GetIssue(ctx, opts.Owner, opts.Repo, num)
		if err != nil {
			if client.IsNotFound(err) {
				problems = append(problems, fmt.Sprintf("#%d does not exist", num))
				continue
			}
			return nil, fmt.Errorf("failed to fetch linked issue #%d: %w", num, err)
		}
		if issue.IsPullRequest() {
			problems = append(problems, fmt.Sprintf("#%d is a pull request, not an issue", num))
			continue
		}
		if issue.State != "open" {
			problems = append(problems, fmt.Sprintf("#%d is %s", num, issue.State))
			continue
		}
		if !issue.HasLabel(opts.RequiredLabel) {
			problems = append(problems, fmt.Sprintf("#%d is missing label `%s`", num, opts.RequiredLabel))
			continue
		}
		return &Result{
			Allowed: true,
			Reason:  fmt.Sprintf("linked to open issue #%d with label %q", num, opts.RequiredLabel),
		}, nil
	}

	reason := fmt.Sprintf("PR does not reference an open issue labeled %q", opts.RequiredLabel)
	if len(problems) > 0 {
		reason = fmt.Sprintf("linked issues did not satisfy gate (%s)", strings.Join(problems, "; "))
	}

	res := &Result{Allowed: false, Reason: reason}
	if opts.PostComment {
		body := formatGateComment(opts, problems)
		if err := upsertGateComment(ctx, client, opts.Owner, opts.Repo, pr.Number, body); err != nil {
			return nil, err
		}
		res.Commented = true
	}

	if opts.DryRun {
		return res, nil
	}

	if err := client.ClosePullRequest(ctx, opts.Owner, opts.Repo, pr.Number); err != nil {
		return nil, fmt.Errorf("failed to close PR #%d: %w", pr.Number, err)
	}
	res.Closed = true

	runs, err := client.ListWorkflowRunsForHeadSHA(ctx, opts.Owner, opts.Repo, pr.Head.SHA)
	if err != nil {
		return nil, fmt.Errorf("failed to list workflow runs for %s: %w", pr.Head.SHA, err)
	}
	for _, run := range runs {
		if run.ID == opts.CurrentRunID {
			continue
		}
		if !isCancellableStatus(run.Status) || !matchesPRWorkflowRun(run, pr) {
			continue
		}
		if err := client.CancelWorkflowRun(ctx, opts.Owner, opts.Repo, run.ID); err != nil {
			// don't fail the whole gate if a run finished between list and cancel
			if !isConflictOrGone(err) {
				return nil, fmt.Errorf("failed to cancel workflow run %d: %w", run.ID, err)
			}
			continue
		}
		res.CancelledRunIDs = append(res.CancelledRunIDs, run.ID)
	}
	slices.Sort(res.CancelledRunIDs)
	return res, nil
}

func checkReleaseCherryPick(ctx context.Context, client Client, opts Options, pr *gh.PullRequest, refs []int, getOwners func() (*owners.Tree, error)) (bool, string, error) {
	for _, num := range refs {
		if num == pr.Number {
			continue
		}
		orig, err := client.GetPullRequest(ctx, opts.Owner, opts.Repo, num)
		if err != nil {
			if client.IsNotFound(err) {
				continue
			}
			return false, "", fmt.Errorf("failed to inspect referenced PR #%d: %w", num, err)
		}
		if !orig.Merged || orig.Base.Ref != opts.DefaultBranch {
			continue
		}
		if pr.User.ID != 0 && pr.User.ID == orig.User.ID {
			return true, fmt.Sprintf("exempt: release cherry-pick of merged %s PR #%d by original author", opts.DefaultBranch, orig.Number), nil
		}
		tree, err := getOwners()
		if err != nil {
			return false, "", fmt.Errorf("failed to load %q OWNERS for cherry-pick check: %w", opts.DefaultBranch, err)
		}
		if tree.IsAnyMember(pr.User.Login) {
			return true, fmt.Sprintf("exempt: release cherry-pick of merged %s PR #%d by OWNERS member %q", opts.DefaultBranch, orig.Number, pr.User.Login), nil
		}
	}
	return false, "", nil
}

func loadOwnersTree(ctx context.Context, client Client, opts Options, changedPaths []string) (*owners.Tree, error) {
	if opts.LocalOwnersDir != "" {
		return owners.LoadFromLocalDir(opts.LocalOwnersDir)
	}
	_, tree, err := owners.LoadFromBranch(ctx, client, opts.Owner, opts.Repo, opts.DefaultBranch, changedPaths)
	return tree, err
}

func formatGateComment(opts Options, problems []string) string {
	var b strings.Builder
	b.WriteString(commentMarker + "\n")
	if opts.DryRun {
		fmt.Fprintf(&b, "**[dry-run]** This PR would be closed because it does not link to an open issue with the `%s` label.\n\n", opts.RequiredLabel)
	} else {
		fmt.Fprintf(&b, "Closing this PR because it does not link to an open issue with the `%s` label.\n\n", opts.RequiredLabel)
	}
	if len(problems) > 0 {
		b.WriteString("Checked references:\n")
		for _, p := range problems {
			fmt.Fprintf(&b, "- %s\n", p)
		}
		b.WriteString("\n")
	}
	if opts.DryRun {
		fmt.Fprintf(&b, "Please open or discuss an issue first, wait for a maintainer to add `%s`, and link it in the PR description (for example `Fixes #1234`).\n", opts.RequiredLabel)
	} else {
		fmt.Fprintf(&b, "Please open or discuss an issue first, wait for a maintainer to add `%s`, and link it in the PR description (for example `Fixes #1234`). Non-collaborator authors cannot reopen a bot-closed PR, so open a fresh PR once `%s` is granted.\n", opts.RequiredLabel, opts.RequiredLabel)
	}
	return b.String()
}

func isGateBotComment(u gh.User) bool {
	return strings.EqualFold(u.Type, "Bot") && strings.EqualFold(u.Login, gateBotLogin)
}

func upsertGateComment(ctx context.Context, client Client, owner, repo string, prNumber int, body string) error {
	comments, err := client.ListIssueComments(ctx, owner, repo, prNumber)
	if err != nil {
		return fmt.Errorf("failed to list comments on PR #%d: %w", prNumber, err)
	}
	for _, c := range comments {
		if isGateBotComment(c.User) && strings.Contains(c.Body, commentMarker) {
			if c.Body == body {
				return nil
			}
			_, err := client.UpdateIssueComment(ctx, owner, repo, c.ID, body)
			return err
		}
	}
	_, err = client.CreateIssueComment(ctx, owner, repo, prNumber, body)
	return err
}

func matchesPRWorkflowRun(run gh.WorkflowRun, pr *gh.PullRequest) bool {
	if run.Event != "pull_request" {
		return false
	}
	if pr.Head.Ref == "" || run.HeadBranch != pr.Head.Ref {
		return false
	}
	if pr.Head.Repo == nil || pr.Head.Repo.FullName == "" || run.HeadRepository == nil || run.HeadRepository.FullName == "" {
		return false
	}
	if !strings.EqualFold(run.HeadRepository.FullName, pr.Head.Repo.FullName) {
		return false
	}
	if len(run.PullRequests) > 0 {
		for _, linked := range run.PullRequests {
			if linked.Number == pr.Number {
				return true
			}
		}
		return false
	}
	return true
}

func isCancellableStatus(status string) bool {
	switch status {
	case "queued", "in_progress", "requested", "waiting", "pending":
		return true
	default:
		return false
	}
}

func isConflictOrGone(err error) bool {
	if gh.IsNotFound(err) {
		return true
	}
	var apiErr *gh.APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusConflict
}
