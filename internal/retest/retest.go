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

// Package retest handles /retest and /ok-to-test slash commands on pull requests
package retest

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	gh "github.com/agent-substrate/github-automation/internal/github"
	"github.com/agent-substrate/github-automation/internal/markdown"
	"github.com/agent-substrate/github-automation/internal/owners"
)

const DefaultBranch = "main"

// DefaultExcludedWorkflows lists automation workflows that /retest must never re-run
var DefaultExcludedWorkflows = []string{
	"automation-nudge.yaml",
	"owners-review-trigger.yaml",
	"pr-gate.yaml",
	"retest.yaml",
	"label.yaml",
}

// Client is the subset of GitHub API calls used by retest and ok-to-test
type Client interface {
	owners.RepoReader
	GetPullRequest(ctx context.Context, owner, repo string, number int) (*gh.PullRequest, error)
	ListHeadRefForcePushes(ctx context.Context, owner, repo string, number int) ([]gh.HeadRefForcePush, error)
	ListWorkflowRunsForHeadSHA(ctx context.Context, owner, repo, headSHA string) ([]gh.WorkflowRun, error)
	RerunFailedJobs(ctx context.Context, owner, repo string, runID int64) error
	RerunWorkflowRun(ctx context.Context, owner, repo string, runID int64) error
	ApproveWorkflowRun(ctx context.Context, owner, repo string, runID int64) error
}

// Commands parsed from a single PR comment
type Commands struct {
	Retest   bool
	OkToTest bool
}

// Empty reports whether no recognized commands were found
func (c Commands) Empty() bool {
	return !c.Retest && !c.OkToTest
}

// ParseCommands extracts /retest and /ok-to-test lines from a comment body.
// Lines inside fenced code blocks, HTML comments, or markdown blockquotes are ignored.
func ParseCommands(body string) Commands {
	var cmds Commands
	cleaned := markdown.StripFencesAndComments(body)
	for _, rawLine := range strings.Split(cleaned, "\n") {
		line := strings.TrimSpace(rawLine)
		if strings.HasPrefix(line, ">") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		switch strings.ToLower(fields[0]) {
		case "/retest":
			if len(fields) == 1 {
				cmds.Retest = true
			}
		case "/ok-to-test":
			if len(fields) == 1 {
				cmds.OkToTest = true
			}
		}
	}
	return cmds
}

// Options configures command handling for a PR comment
type Options struct {
	Owner             string
	Repo              string
	PRNumber          int
	CommentAuthor     string
	CommentAuthorID   int64
	CommentAuthorType string
	CommentBody       string
	CommentCreatedAt  time.Time
	DefaultBranch     string
	ExcludedWorkflows []string
	CurrentRunID      int64
	DryRun            bool
}

// Result records what actions were taken
type Result struct {
	Commands     Commands
	Authorized   bool
	RerunIDs     []int64
	ApprovedIDs  []int64
	SkippedCause string
}

// Run parses and executes authorized /retest and /ok-to-test commands from a PR comment
func Run(ctx context.Context, client Client, opts Options) (*Result, error) {
	if opts.DefaultBranch == "" {
		opts.DefaultBranch = DefaultBranch
	}
	excluded := opts.ExcludedWorkflows
	if len(excluded) == 0 {
		excluded = DefaultExcludedWorkflows
	}

	cmds := ParseCommands(opts.CommentBody)
	if cmds.Empty() {
		return &Result{Commands: cmds, SkippedCause: "no commands found"}, nil
	}
	if strings.EqualFold(opts.CommentAuthorType, "Bot") || strings.HasSuffix(strings.ToLower(opts.CommentAuthor), "[bot]") {
		return &Result{Commands: cmds, SkippedCause: "bot comments are ignored"}, nil
	}

	pr, err := client.GetPullRequest(ctx, opts.Owner, opts.Repo, opts.PRNumber)
	if err != nil {
		return nil, fmt.Errorf("failed to get PR #%d: %w", opts.PRNumber, err)
	}
	if pr.State != "open" {
		return &Result{Commands: cmds, SkippedCause: fmt.Sprintf("PR #%d is %s", pr.Number, pr.State)}, nil
	}

	_, tree, err := owners.LoadFromBranch(ctx, client, opts.Owner, opts.Repo, opts.DefaultBranch, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to load %q OWNERS: %w", opts.DefaultBranch, err)
	}

	isMember := tree.IsAnyMember(opts.CommentAuthor)
	res := &Result{Commands: cmds}
	var (
		cachedRuns []gh.WorkflowRun
		runsLoaded bool
		errs       []error
	)
	loadRuns := func() ([]gh.WorkflowRun, error) {
		if runsLoaded {
			return cachedRuns, nil
		}
		runs, err := client.ListWorkflowRunsForHeadSHA(ctx, opts.Owner, opts.Repo, pr.Head.SHA)
		if err != nil {
			return nil, fmt.Errorf("failed to list workflow runs for %s: %w", pr.Head.SHA, err)
		}
		cachedRuns = runs
		runsLoaded = true
		return cachedRuns, nil
	}

	if cmds.OkToTest {
		if !isMember {
			res.SkippedCause = fmt.Sprintf("%q is not in %s OWNERS", opts.CommentAuthor, opts.DefaultBranch)
		} else if opts.CommentAuthorID <= 0 || pr.User.ID <= 0 {
			errs = append(errs, fmt.Errorf("invalid comment author ID %d or PR author ID %d for /ok-to-test", opts.CommentAuthorID, pr.User.ID))
		} else if opts.CommentAuthorID == pr.User.ID {
			res.SkippedCause = "PR author cannot self-approve fork workflow runs with /ok-to-test"
		} else if opts.CommentCreatedAt.IsZero() {
			errs = append(errs, errors.New("comment created_at is required for /ok-to-test"))
		} else if pr.CreatedAt.IsZero() {
			errs = append(errs, errors.New("PR created_at is required for /ok-to-test"))
		} else {
			res.Authorized = true
			forcePushes, fpErr := client.ListHeadRefForcePushes(ctx, opts.Owner, opts.Repo, pr.Number)
			lastForcePush := latestForcePushAt(forcePushes)
			if fpErr != nil {
				errs = append(errs, fmt.Errorf("failed to check force-push history for PR #%d: %w", pr.Number, fpErr))
			} else if !lastForcePush.IsZero() && !lastForcePush.Before(opts.CommentCreatedAt) {
				res.SkippedCause = "PR head was force-pushed at or after /ok-to-test comment"
			} else if hasForcePushedBeforeCommit(forcePushes, pr.Head.SHA) {
				res.SkippedCause = "PR head SHA matches a previously force-pushed commit"
			} else {
				runs, err := loadRuns()
				if err != nil {
					errs = append(errs, err)
				} else {
					postCommentPRRun := false
					latestByEventWorkflow := make(map[string]gh.WorkflowRun)
					for _, run := range runs {
						if run.ID == opts.CurrentRunID {
							continue
						}
						if run.Event != "pull_request" && run.Event != "pull_request_review" {
							continue
						}
						if !matchesPRHead(run, pr) {
							continue
						}
						if run.Event == "pull_request" && !run.CreatedAt.IsZero() && run.CreatedAt.After(opts.CommentCreatedAt) {
							postCommentPRRun = true
							break
						}
						key := run.Event + "\x00" + workflowKey(run)
						if prev, ok := latestByEventWorkflow[key]; !ok || run.ID > prev.ID {
							latestByEventWorkflow[key] = run
						}
					}
					var (
						toApprove          []int64
						skippedAtForcePush bool
					)
					if postCommentPRRun {
						res.SkippedCause = "PR had a pull_request workflow run created after /ok-to-test comment"
					} else {
						for _, run := range latestByEventWorkflow {
							if !isAwaitingApproval(run) {
								continue
							}
							if run.CreatedAt.IsZero() || run.CreatedAt.After(opts.CommentCreatedAt) || run.CreatedAt.Before(pr.CreatedAt) {
								continue
							}
							if !lastForcePush.IsZero() && !run.CreatedAt.After(lastForcePush) {
								skippedAtForcePush = true
								continue
							}
							toApprove = append(toApprove, run.ID)
						}
						if len(toApprove) == 0 && skippedAtForcePush {
							res.SkippedCause = "awaiting workflow runs were not created strictly after the latest force-push"
						}
						slices.Sort(toApprove)
					}
					if len(toApprove) > 0 {
						// re-verify head SHA and force-push timeline immediately before approving
						prNow, err := client.GetPullRequest(ctx, opts.Owner, opts.Repo, pr.Number)
						if err != nil {
							errs = append(errs, fmt.Errorf("failed to re-verify PR #%d before /ok-to-test approval: %w", pr.Number, err))
							toApprove = nil
						} else if prNow.State != "open" || !strings.EqualFold(prNow.Head.SHA, pr.Head.SHA) {
							res.SkippedCause = "PR state or head SHA changed before /ok-to-test approval"
							toApprove = nil
						} else if fpsNow, err := client.ListHeadRefForcePushes(ctx, opts.Owner, opts.Repo, pr.Number); err != nil {
							errs = append(errs, fmt.Errorf("failed to re-verify force-push history for PR #%d: %w", pr.Number, err))
							toApprove = nil
						} else if len(fpsNow) != len(forcePushes) || !latestForcePushAt(fpsNow).Equal(lastForcePush) || hasForcePushedBeforeCommit(fpsNow, pr.Head.SHA) {
							res.SkippedCause = "PR head was force-pushed before /ok-to-test approval"
							toApprove = nil
						}
					}
					for _, id := range toApprove {
						if !opts.DryRun {
							if err := client.ApproveWorkflowRun(ctx, opts.Owner, opts.Repo, id); err != nil {
								errs = append(errs, fmt.Errorf("failed to approve workflow run %d: %w", id, err))
								continue
							}
						}
						res.ApprovedIDs = append(res.ApprovedIDs, id)
					}
				}
			}
		}
	}

	if cmds.Retest {
		if !isMember {
			if res.SkippedCause == "" {
				res.SkippedCause = fmt.Sprintf("%q is not in %s OWNERS", opts.CommentAuthor, opts.DefaultBranch)
			}
			return res, errors.Join(errs...)
		}
		res.Authorized = true

		runs, err := loadRuns()
		if err != nil {
			errs = append(errs, err)
			return res, errors.Join(errs...)
		}

		// pick the latest run per workflow path/name so we don't rerun superseded attempts
		latestByWorkflow := make(map[string]gh.WorkflowRun)
		for _, run := range runs {
			if run.ID == opts.CurrentRunID || run.Event != "pull_request" || !matchesPRHead(run, pr) || isExcludedWorkflow(run, excluded) {
				continue
			}
			key := workflowKey(run)
			if prev, ok := latestByWorkflow[key]; !ok || run.ID > prev.ID {
				latestByWorkflow[key] = run
			}
		}

		var toRerun []gh.WorkflowRun
		for _, run := range latestByWorkflow {
			if run.Status != "completed" || !isRerunnableConclusion(run.Conclusion) {
				continue
			}
			toRerun = append(toRerun, run)
		}
		slices.SortFunc(toRerun, func(a, b gh.WorkflowRun) int {
			if a.ID < b.ID {
				return -1
			}
			if a.ID > b.ID {
				return 1
			}
			return 0
		})
		for _, run := range toRerun {
			if !opts.DryRun {
				var err error
				if run.Conclusion == "cancelled" {
					err = client.RerunWorkflowRun(ctx, opts.Owner, opts.Repo, run.ID)
				} else {
					err = client.RerunFailedJobs(ctx, opts.Owner, opts.Repo, run.ID)
				}
				if err != nil {
					errs = append(errs, fmt.Errorf("failed to rerun workflow run %d: %w", run.ID, err))
					continue
				}
			}
			res.RerunIDs = append(res.RerunIDs, run.ID)
		}
	}

	return res, errors.Join(errs...)
}

func workflowKey(run gh.WorkflowRun) string {
	if run.Path != "" {
		return run.Path
	}
	if run.Name != "" {
		return run.Name
	}
	return strconv.FormatInt(run.ID, 10)
}

func latestForcePushAt(fps []gh.HeadRefForcePush) time.Time {
	var latest time.Time
	for _, fp := range fps {
		if fp.CreatedAt.After(latest) {
			latest = fp.CreatedAt
		}
	}
	return latest
}

func hasForcePushedBeforeCommit(fps []gh.HeadRefForcePush, headSHA string) bool {
	for _, fp := range fps {
		if fp.BeforeCommitOID != "" && strings.EqualFold(fp.BeforeCommitOID, headSHA) {
			return true
		}
	}
	return false
}

func matchesPRHead(run gh.WorkflowRun, pr *gh.PullRequest) bool {
	if pr.Head.Ref == "" || run.HeadBranch != pr.Head.Ref {
		return false
	}
	if run.HeadRepository == nil || pr.Head.Repo == nil || pr.Head.Repo.FullName == "" || !strings.EqualFold(run.HeadRepository.FullName, pr.Head.Repo.FullName) {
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

func trimWorkflowExt(s string) string {
	if trimmed, ok := strings.CutSuffix(s, ".yaml"); ok {
		return trimmed
	}
	return strings.TrimSuffix(s, ".yml")
}

func isExcludedWorkflow(run gh.WorkflowRun, excluded []string) bool {
	base := strings.ToLower(path.Base(run.Path))
	baseStem := trimWorkflowExt(base)
	name := strings.ToLower(run.Name)
	for _, ex := range excluded {
		exLower := strings.ToLower(ex)
		if base == exLower || name == exLower || (run.Path != "" && baseStem == trimWorkflowExt(exLower)) {
			return true
		}
	}
	return false
}

func isAwaitingApproval(run gh.WorkflowRun) bool {
	return run.Status == "action_required" || (run.Status == "completed" && run.Conclusion == "action_required")
}

func isRerunnableConclusion(conclusion string) bool {
	switch conclusion {
	case "failure", "timed_out", "cancelled":
		return true
	default:
		return false
	}
}
