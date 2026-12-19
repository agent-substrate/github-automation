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

// Package mergequeue enqueues approved PRs into GitHub's merge queue and dequeues them on hold or revocation
package mergequeue

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"

	gh "github.com/agent-substrate/github-automation/internal/github"
	"github.com/agent-substrate/github-automation/internal/markdown"
	"github.com/agent-substrate/github-automation/internal/owners"
	"github.com/agent-substrate/github-automation/internal/ownerscheck"
)

const (
	DefaultBranch    = "main"
	DefaultCheckName = "owners"
	DefaultHoldLabel = "DO NOT MERGE"
	commentMarker    = "<!-- github-automation:merge-queue -->"
)

// CommentContext captures an issue_comment event requesting /enqueue
type CommentContext struct {
	Author     string
	AuthorType string
	Body       string
}

// HasEnqueueCommand reports whether body contains a standalone /enqueue line
// outside fenced code blocks, HTML comments, and markdown blockquotes.
func HasEnqueueCommand(body string) bool {
	cleaned := markdown.StripFencesAndComments(body)
	for _, rawLine := range strings.Split(cleaned, "\n") {
		line := strings.TrimSpace(rawLine)
		if strings.HasPrefix(line, ">") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 1 && strings.EqualFold(fields[0], "/enqueue") {
			return true
		}
	}
	return false
}

// Client is the subset of GitHub API calls used by merge-queue
type Client interface {
	ownerscheck.PRClient
	ListOpenPullRequests(ctx context.Context, owner, repo string, updatedSince time.Time) ([]gh.OpenPullRequestSummary, error)
	ListOpenPullRequestsByHeadSHA(ctx context.Context, owner, repo, headSHA string) ([]int, error)
	ListMatchingRefs(ctx context.Context, owner, repo, prefix string) ([]gh.GitRef, error)
	ListCheckRunsForRef(ctx context.Context, owner, repo, ref, checkName string, appID int64) ([]gh.CheckRun, error)
	ListMergeQueueEntries(ctx context.Context, owner, repo, branch string) ([]gh.MergeQueueEntry, error)
	EnqueuePullRequest(ctx context.Context, pullRequestNodeID, expectedHeadOID string) error
	DequeuePullRequest(ctx context.Context, pullRequestNodeID string) error
	EnablePullRequestAutoMerge(ctx context.Context, pullRequestNodeID, expectedHeadOID, mergeMethod string) error
	DisablePullRequestAutoMerge(ctx context.Context, pullRequestNodeID string) error
	ListIssueComments(ctx context.Context, owner, repo string, number int) ([]gh.IssueComment, error)
	CreateIssueComment(ctx context.Context, owner, repo string, number int, body string) (*gh.IssueComment, error)
	UpdateIssueComment(ctx context.Context, owner, repo string, commentID int64, body string) (*gh.IssueComment, error)
}

// Options configures merge-queue synchronization
type Options struct {
	Owner         string
	Repo          string
	PRNumber      int
	HeadSHA       string
	DefaultBranch string   // default branch for /enqueue OWNERS authorization (defaults to "main")
	Branches      []string // path.Match branch patterns with optional "!" exclusions (defaults to ["main"])
	CheckName     string
	OwnersAppID   int64 // required (> 0); require the owners check run to come from this GitHub App ID
	HoldLabel     string
	AutoMerge     bool   // use enablePullRequestAutoMerge / disablePullRequestAutoMerge
	MergeMethod   string // SQUASH, MERGE, or REBASE (used with AutoMerge)
	ForceDequeue  bool
	SweepQueued   bool // inspect active merge-queue entries on managed branches and dequeue ineligible PRs without enqueuing
	NoEnqueue     bool // observe-only soak mode: skip both enqueueing and dequeuing unless ForceDequeue is set
	DryRun        bool
	Comment       *CommentContext // when set, require a valid /enqueue command from a default-branch OWNERS member
}

// PRAction records what was done for one PR
type PRAction struct {
	PRNumber int
	Action   string // "enqueued", "dequeued", "noop"
	Reason   string
}

// Run reconciles merge queue membership for a PR or every open PR matching HeadSHA
func Run(ctx context.Context, client Client, opts Options) ([]PRAction, error) {
	if opts.OwnersAppID <= 0 {
		return nil, fmt.Errorf("owners-app-id must be > 0")
	}
	if opts.CheckName == "" {
		opts.CheckName = DefaultCheckName
	}
	if opts.HoldLabel == "" {
		opts.HoldLabel = DefaultHoldLabel
	}
	if opts.DefaultBranch == "" {
		opts.DefaultBranch = DefaultBranch
	}
	if strings.IndexFunc(opts.DefaultBranch, unicode.IsSpace) >= 0 {
		return nil, fmt.Errorf("default branch %q must not contain whitespace", opts.DefaultBranch)
	}
	if len(opts.Branches) == 0 {
		opts.Branches = []string{"main"}
	}
	if err := ownerscheck.ValidateBranchPatterns(opts.Branches); err != nil {
		return nil, err
	}
	// cache immutable SHA-addressed git tree and file reads across a single Run invocation
	client = newReadCacheClient(client)
	if opts.Comment != nil {
		if opts.ForceDequeue {
			return nil, errors.New("force dequeue is not supported for comment triggers")
		}
		if opts.PRNumber <= 0 {
			return nil, errors.New("pr is required for comment triggers")
		}
		if !HasEnqueueCommand(opts.Comment.Body) {
			return []PRAction{{PRNumber: opts.PRNumber, Action: "noop", Reason: "no /enqueue command found"}}, nil
		}
		if strings.EqualFold(opts.Comment.AuthorType, "Bot") || strings.HasSuffix(strings.ToLower(opts.Comment.Author), "[bot]") {
			return []PRAction{{PRNumber: opts.PRNumber, Action: "noop", Reason: "bot comments are ignored"}}, nil
		}
		if opts.Comment.Author == "" {
			return []PRAction{{PRNumber: opts.PRNumber, Action: "noop", Reason: "comment author is empty"}}, nil
		}
		_, tree, err := owners.LoadFromBranch(ctx, client, opts.Owner, opts.Repo, opts.DefaultBranch, nil)
		if err != nil {
			return nil, fmt.Errorf("failed to load %q OWNERS: %w", opts.DefaultBranch, err)
		}
		if !tree.IsAnyMember(opts.Comment.Author) {
			return []PRAction{{PRNumber: opts.PRNumber, Action: "noop", Reason: fmt.Sprintf("%q is not in %s OWNERS", opts.Comment.Author, opts.DefaultBranch)}}, nil
		}
	}

	if opts.SweepQueued && (opts.PRNumber > 0 || opts.HeadSHA != "" || opts.Comment != nil || opts.ForceDequeue) {
		return nil, errors.New("sweep-queued cannot be combined with pr, head-sha, comment, or force-dequeue")
	}
	var (
		prNums          []int
		prefetched      map[int]*gh.PullRequest
		errs            []error
		entriesByBranch = make(map[string]map[int]bool)
	)
	switch {
	case opts.SweepQueued:
		branches, err := queuedManagedBranches(ctx, client, opts.Owner, opts.Repo, opts.Branches)
		if err != nil {
			return nil, err
		}
		for _, branch := range branches {
			entries, err := client.ListMergeQueueEntries(ctx, opts.Owner, opts.Repo, branch)
			if err != nil {
				if errors.Is(err, gh.ErrNoMergeQueue) {
					entriesByBranch[branch] = map[int]bool{}
					continue
				}
				errs = append(errs, fmt.Errorf("failed to list merge queue entries for branch %q: %w", branch, err))
				continue
			}
			m := make(map[int]bool, len(entries))
			for _, e := range entries {
				if e.PRNumber > 0 {
					m[e.PRNumber] = true
					prNums = append(prNums, e.PRNumber)
				}
			}
			entriesByBranch[branch] = m
		}
		if opts.AutoMerge {
			openPRs, err := client.ListOpenPullRequests(ctx, opts.Owner, opts.Repo, time.Time{})
			if err != nil {
				errs = append(errs, fmt.Errorf("failed to list open PRs for auto-merge sweep: %w", err))
			} else {
				for _, p := range openPRs {
					if p.AutoMergeEnabled && ownerscheck.MatchBranch(p.BaseRefName, opts.Branches) {
						prNums = append(prNums, p.Number)
					}
				}
			}
		}
		slices.Sort(prNums)
		prNums = slices.Compact(prNums)
	case opts.PRNumber > 0:
		if opts.ForceDequeue {
			prNums = []int{opts.PRNumber}
			break
		}
		seedPR, err := client.GetPullRequest(ctx, opts.Owner, opts.Repo, opts.PRNumber)
		if err != nil {
			return nil, fmt.Errorf("failed to get PR #%d: %w", opts.PRNumber, err)
		}
		prefetched = map[int]*gh.PullRequest{seedPR.Number: seedPR}
		if seedPR.Head.SHA != "" {
			siblings, err := client.ListOpenPullRequestsByHeadSHA(ctx, opts.Owner, opts.Repo, seedPR.Head.SHA)
			if err != nil {
				return nil, err
			}
			prNums = siblings
		}
		if !slices.Contains(prNums, seedPR.Number) {
			prNums = append(prNums, seedPR.Number)
		}
		slices.Sort(prNums)
		prNums = slices.Compact(prNums)
	case opts.HeadSHA != "":
		var err error
		prNums, err = client.ListOpenPullRequestsByHeadSHA(ctx, opts.Owner, opts.Repo, opts.HeadSHA)
		if err != nil {
			return nil, err
		}
		slices.Sort(prNums)
		prNums = slices.Compact(prNums)
	default:
		return nil, fmt.Errorf("one of pr or head-sha is required")
	}

	var (
		fetched            = make(map[int]*gh.PullRequest, len(prNums))
		heldByHeadBase     = make(map[string]bool)
		incompleteSiblings bool
	)
	for _, num := range prNums {
		pr, ok := prefetched[num]
		if !ok {
			var err error
			pr, err = client.GetPullRequest(ctx, opts.Owner, opts.Repo, num)
			if err != nil {
				errs = append(errs, fmt.Errorf("failed to get PR #%d: %w", num, err))
				incompleteSiblings = true
				continue
			}
		}
		fetched[num] = pr
		if !opts.ForceDequeue && pr.State == "open" && pr.HasLabel(opts.HoldLabel) {
			heldByHeadBase[headBaseKey(pr.Head.SHA, pr.Base.Ref)] = true
		}
	}

	isQueued := func(branch string, prNum int) (bool, error) {
		m, ok := entriesByBranch[branch]
		if !ok {
			entries, err := client.ListMergeQueueEntries(ctx, opts.Owner, opts.Repo, branch)
			if err != nil {
				if opts.AutoMerge && errors.Is(err, gh.ErrNoMergeQueue) {
					entriesByBranch[branch] = map[int]bool{}
					return false, nil
				}
				return false, err
			}
			m = make(map[int]bool, len(entries))
			for _, e := range entries {
				m[e.PRNumber] = true
			}
			entriesByBranch[branch] = m
		}
		return m[prNum], nil
	}

	actions := make([]PRAction, 0, len(prNums))
	for _, num := range prNums {
		if opts.Comment != nil && num != opts.PRNumber {
			continue
		}
		pr, ok := fetched[num]
		if !ok {
			continue
		}
		if pr.State != "open" {
			actions = append(actions, PRAction{PRNumber: num, Action: "noop", Reason: fmt.Sprintf("PR is %s", pr.State)})
			continue
		}
		if opts.HeadSHA != "" && !strings.EqualFold(pr.Head.SHA, opts.HeadSHA) {
			actions = append(actions, PRAction{PRNumber: num, Action: "noop", Reason: "PR head SHA moved"})
			continue
		}
		if !ownerscheck.MatchBranch(pr.Base.Ref, opts.Branches) {
			actions = append(actions, PRAction{PRNumber: num, Action: "noop", Reason: fmt.Sprintf("branch %q is not merge-queue managed", pr.Base.Ref)})
			continue
		}
		if opts.NoEnqueue && !opts.ForceDequeue {
			actions = append(actions, PRAction{PRNumber: pr.Number, Action: "noop", Reason: "merge-queue disabled by config"})
			continue
		}

		queued, err := isQueued(pr.Base.Ref, pr.Number)
		if err != nil {
			errs = append(errs, err)
			continue
		}

		shouldDequeueReason := ""
		switch {
		case opts.ForceDequeue:
			shouldDequeueReason = "explicit dequeue requested"
		case pr.Draft:
			shouldDequeueReason = "PR is draft"
		case pr.HasLabel(opts.HoldLabel):
			shouldDequeueReason = fmt.Sprintf("PR has label %q", opts.HoldLabel)
		}

		if shouldDequeueReason == "" {
			state, reason, err := ownersCheckStatus(ctx, client, opts, pr.Head.SHA)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			// unqueued PRs without armed auto-merge cannot be enqueued, dequeued, or have auto-merge disabled when owners is not passing
			if state != checkPassing && !queued && (!opts.AutoMerge || pr.AutoMerge == nil) {
				actions = append(actions, PRAction{PRNumber: pr.Number, Action: "noop", Reason: reason})
				continue
			}
			dec, evalErr := ownerscheck.EvaluatePR(ctx, client, opts.Owner, opts.Repo, pr, opts.HoldLabel)
			switch state {
			case checkPending:
				if evalErr != nil {
					errs = append(errs, fmt.Errorf("failed to evaluate OWNERS for PR #%d: %w", pr.Number, evalErr))
					continue
				}
				if dec.Held {
					shouldDequeueReason = fmt.Sprintf("PR has label %q", opts.HoldLabel)
				} else if !dec.Approved {
					shouldDequeueReason = "PR is not approved by OWNERS"
				} else {
					actions = append(actions, PRAction{PRNumber: pr.Number, Action: "noop", Reason: reason})
					continue
				}
			case checkQueued:
				switch {
				case evalErr != nil:
					shouldDequeueReason = fmt.Sprintf("%s (OWNERS evaluation failed: %v)", reason, evalErr)
				case dec.Held:
					shouldDequeueReason = fmt.Sprintf("PR has label %q", opts.HoldLabel)
				case !dec.Approved:
					shouldDequeueReason = reason
				default:
					// avoid evicting or enqueuing when the PR passes OWNERS but a shared-SHA check is queued
					actions = append(actions, PRAction{PRNumber: pr.Number, Action: "noop", Reason: fmt.Sprintf("%s (PR passes OWNERS)", reason)})
					continue
				}
			case checkFailing:
				switch {
				case evalErr != nil:
					if gh.IsTransientError(evalErr) {
						errs = append(errs, fmt.Errorf("failed to evaluate OWNERS for PR #%d: %w", pr.Number, evalErr))
						continue
					}
					shouldDequeueReason = fmt.Sprintf("%s (OWNERS evaluation failed: %v)", reason, evalErr)
				case dec.Held:
					shouldDequeueReason = fmt.Sprintf("PR has label %q", opts.HoldLabel)
				case !dec.Approved:
					shouldDequeueReason = reason
				default:
					// avoid evicting or enqueuing when the PR passes OWNERS but a shared-SHA check is not success
					actions = append(actions, PRAction{PRNumber: pr.Number, Action: "noop", Reason: fmt.Sprintf("%s (PR passes OWNERS)", reason)})
					continue
				}
			default:
				if evalErr != nil {
					errs = append(errs, fmt.Errorf("failed to evaluate OWNERS for PR #%d: %w", pr.Number, evalErr))
					continue
				}
				if !dec.Approved {
					if dec.Held {
						shouldDequeueReason = fmt.Sprintf("PR has label %q", opts.HoldLabel)
					} else {
						shouldDequeueReason = "PR is not approved by OWNERS"
					}
				}
			}
		}

		if shouldDequeueReason != "" {
			disabledAutoMerge := false
			disableFailed := false
			if opts.AutoMerge && pr.AutoMerge != nil {
				if !opts.DryRun {
					if err := client.DisablePullRequestAutoMerge(ctx, pr.NodeID); err != nil {
						errs = append(errs, fmt.Errorf("failed to disable auto-merge for PR #%d: %w", pr.Number, err))
						disableFailed = true
					} else {
						disabledAutoMerge = true
					}
				} else {
					disabledAutoMerge = true
				}
			}
			if !queued {
				if disableFailed {
					continue
				}
				action := "noop"
				if disabledAutoMerge {
					action = "auto_merge_disabled"
				}
				actions = append(actions, PRAction{PRNumber: pr.Number, Action: action, Reason: shouldDequeueReason})
				continue
			}
			if !opts.DryRun {
				if err := client.DequeuePullRequest(ctx, pr.NodeID); err != nil {
					errs = append(errs, fmt.Errorf("failed to dequeue PR #%d: %w", pr.Number, err))
					continue
				}
			}
			actions = append(actions, PRAction{PRNumber: pr.Number, Action: "dequeued", Reason: shouldDequeueReason})
			continue
		}

		if queued {
			actions = append(actions, PRAction{PRNumber: pr.Number, Action: "noop", Reason: "already in merge queue"})
			continue
		}
		if opts.SweepQueued {
			actions = append(actions, PRAction{PRNumber: pr.Number, Action: "noop", Reason: "not in merge queue"})
			continue
		}
		if !opts.ForceDequeue {
			if incompleteSiblings {
				actions = append(actions, PRAction{PRNumber: pr.Number, Action: "noop", Reason: "skipped enqueue because fetching a sibling PR failed"})
				continue
			}
			if heldByHeadBase[headBaseKey(pr.Head.SHA, pr.Base.Ref)] {
				actions = append(actions, PRAction{PRNumber: pr.Number, Action: "noop", Reason: fmt.Sprintf("sibling PR on %q with same head SHA has label %q", pr.Base.Ref, opts.HoldLabel)})
				continue
			}
		}
		if opts.AutoMerge {
			if pr.AutoMerge != nil {
				actions = append(actions, PRAction{PRNumber: pr.Number, Action: "noop", Reason: "auto-merge already enabled"})
				continue
			}
			if !opts.DryRun {
				if err := client.EnablePullRequestAutoMerge(ctx, pr.NodeID, pr.Head.SHA, opts.MergeMethod); err != nil {
					if isWorkflowPermissionError(err) {
						if err := commentManualEnqueue(ctx, client, opts.Owner, opts.Repo, pr.Number); err != nil {
							errs = append(errs, err)
							continue
						}
						actions = append(actions, PRAction{PRNumber: pr.Number, Action: "manual_enqueue_required", Reason: "blocked by missing workflows: write permission on fork workflow change"})
						continue
					}
					if isWaitingForChecksError(err) {
						actions = append(actions, PRAction{PRNumber: pr.Number, Action: "waiting_for_ci", Reason: err.Error()})
						continue
					}
					if isNotMergeableError(err) {
						actions = append(actions, PRAction{PRNumber: pr.Number, Action: "not_mergeable", Reason: err.Error()})
						continue
					}
					errs = append(errs, fmt.Errorf("failed to enable auto-merge for PR #%d at %s: %w", pr.Number, pr.Head.SHA, err))
					continue
				}
			}
			actions = append(actions, PRAction{PRNumber: pr.Number, Action: "auto_merge_enabled", Reason: fmt.Sprintf("auto-merge enabled at %s", pr.Head.SHA)})
			continue
		}
		if !opts.DryRun {
			// pin enqueue to pr.Head.SHA so a racing push cannot sneak unapproved commits into the queue
			if err := client.EnqueuePullRequest(ctx, pr.NodeID, pr.Head.SHA); err != nil {
				if isWorkflowPermissionError(err) {
					if err := commentManualEnqueue(ctx, client, opts.Owner, opts.Repo, pr.Number); err != nil {
						errs = append(errs, err)
						continue
					}
					actions = append(actions, PRAction{PRNumber: pr.Number, Action: "manual_enqueue_required", Reason: "blocked by missing workflows: write permission on fork workflow change"})
					continue
				}
				if isWaitingForChecksError(err) {
					actions = append(actions, PRAction{PRNumber: pr.Number, Action: "waiting_for_ci", Reason: err.Error()})
					continue
				}
				if isNotMergeableError(err) {
					actions = append(actions, PRAction{PRNumber: pr.Number, Action: "not_mergeable", Reason: err.Error()})
					continue
				}
				errs = append(errs, fmt.Errorf("failed to enqueue PR #%d at %s: %w", pr.Number, pr.Head.SHA, err))
				continue
			}
		}
		actions = append(actions, PRAction{PRNumber: pr.Number, Action: "enqueued", Reason: fmt.Sprintf("enqueued at %s", pr.Head.SHA)})
	}
	return actions, errors.Join(errs...)
}

// readCacheClient caches immutable SHA-addressed tree, file, and blob reads within one Run call
// via owners.ReadCache so --sweep-queued and shared-SHA multi-PR reconciles do not refetch OWNERS per PR.
type readCacheClient struct {
	Client
	reads *owners.ReadCache
}

type readCacheBlobClient struct {
	*readCacheClient
	blobs owners.BlobBatchReader
}

func (c *readCacheBlobClient) GetBlobsBySHA(ctx context.Context, owner, repo string, shas []string) (map[string]gh.BlobObject, error) {
	return c.reads.GetBlobsBySHA(ctx, c.blobs, owner, repo, shas)
}

func newReadCacheClient(base Client) Client {
	rc := &readCacheClient{
		Client: base,
		reads:  owners.NewReadCache(),
	}
	if br, ok := base.(owners.BlobBatchReader); ok {
		return &readCacheBlobClient{readCacheClient: rc, blobs: br}
	}
	return rc
}

func (c *readCacheClient) ListTree(ctx context.Context, owner, repo, sha string) ([]gh.TreeEntry, bool, error) {
	return c.reads.ListTree(ctx, c.Client, owner, repo, sha)
}

func (c *readCacheClient) ListTreeNonRecursive(ctx context.Context, owner, repo, treeSHA string) ([]gh.TreeEntry, bool, error) {
	return c.reads.ListTreeNonRecursive(ctx, c.Client, owner, repo, treeSHA)
}

var (
	_ owners.BlobBatchReader = (*readCacheBlobClient)(nil)
	_ owners.BlobFileReader  = (*readCacheClient)(nil)
)

func (c *readCacheClient) GetFileRaw(ctx context.Context, owner, repo, ref, filePath string) ([]byte, error) {
	return c.reads.GetFileRaw(ctx, c.Client, owner, repo, ref, filePath)
}

func (c *readCacheClient) GetFileRawByBlob(ctx context.Context, owner, repo, ref, filePath, blobSHA string) ([]byte, error) {
	return c.reads.GetFileRawByBlob(ctx, c.Client, owner, repo, ref, filePath, blobSHA)
}

type checkState int

func headBaseKey(headSHA, baseRef string) string {
	return strings.ToLower(headSHA) + "\x00" + baseRef
}

const (
	checkFailing checkState = iota
	checkQueued
	checkPassing
	checkPending
)

func ownersCheckStatus(ctx context.Context, client Client, opts Options, headSHA string) (checkState, string, error) {
	runs, err := client.ListCheckRunsForRef(ctx, opts.Owner, opts.Repo, headSHA, opts.CheckName, opts.OwnersAppID)
	if err != nil {
		return checkFailing, "", fmt.Errorf("failed to list %q check runs for %s: %w", opts.CheckName, headSHA, err)
	}
	var latest *gh.CheckRun
	for i := range runs {
		r := &runs[i]
		if r.Name != opts.CheckName {
			continue
		}
		if r.App == nil || r.App.ID != opts.OwnersAppID {
			continue
		}
		if latest == nil || r.ID > latest.ID {
			latest = r
		}
	}
	if latest == nil {
		return checkFailing, fmt.Sprintf("no %q check run found", opts.CheckName), nil
	}
	switch {
	case latest.Status == "completed":
		if latest.Conclusion == "success" {
			return checkPassing, "", nil
		}
		return checkFailing, fmt.Sprintf("%q check run is %s/%s", opts.CheckName, latest.Status, latest.Conclusion), nil
	case ownerscheck.IsEvaluatingCheckRun(*latest):
		return checkPending, fmt.Sprintf("%q check run is evaluating (%s)", opts.CheckName, latest.Status), nil
	case latest.Status == "queued":
		return checkQueued, fmt.Sprintf("%q check run is queued (%s)", opts.CheckName, latest.Output.Title), nil
	default:
		return checkFailing, fmt.Sprintf("%q check run is %s/%s", opts.CheckName, latest.Status, latest.Conclusion), nil
	}
}

func isWorkflowPermissionError(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "refusing to allow") && strings.Contains(msg, "workflow") && strings.Contains(msg, "permission")
}

func isWaitingForChecksError(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "required status check")
}

// isNotMergeableError matches expected non-CI GitHub mergeability blockers (merge conflicts,
// unknown mergeability, out-of-date branch) so merge-queue skips them cleanly instead of failing red.
func isNotMergeableError(err error) bool {
	msg := strings.ToLower(err.Error())
	for _, sub := range []string{
		"merge conflict",
		"not mergeable",
		"pull request is in unstable status",
		"pull request is in dirty status",
		"pull request is in unknown status",
		"out-of-date",
		"out of date",
	} {
		if strings.Contains(msg, sub) {
			return true
		}
	}
	return false
}

func commentManualEnqueue(ctx context.Context, client Client, owner, repo string, prNumber int) error {
	body := commentMarker + "\nThis PR is approved by OWNERS, but touches `.github/workflows/*` from a fork and the merge bot intentionally lacks `workflows: write`. A maintainer with Write access needs to add it to the merge queue manually."
	if err := upsertComment(ctx, client, owner, repo, prNumber, body); err != nil {
		return fmt.Errorf("failed to comment on workflow-permission 403 for PR #%d: %w", prNumber, err)
	}
	return nil
}

func queuedManagedBranches(ctx context.Context, client Client, owner, repo string, patterns []string) ([]string, error) {
	seen := make(map[string]struct{})
	for _, p := range patterns {
		if p == "" || strings.HasPrefix(p, "!") || strings.ContainsAny(p, "*?[\\") {
			continue
		}
		if ownerscheck.MatchBranch(p, patterns) {
			seen[p] = struct{}{}
		}
	}
	refs, err := client.ListMatchingRefs(ctx, owner, repo, ownerscheck.MergeQueueRefPrefix)
	if err != nil {
		return nil, err
	}
	wantPrefix := "refs/" + ownerscheck.MergeQueueRefPrefix
	for _, ref := range refs {
		rest, ok := strings.CutPrefix(ref.Ref, wantPrefix)
		if !ok {
			continue
		}
		idx := strings.LastIndex(rest, "/")
		if idx <= 0 {
			continue
		}
		branch := rest[:idx]
		if ownerscheck.MatchBranch(branch, patterns) {
			seen[branch] = struct{}{}
		}
	}
	out := make([]string, 0, len(seen))
	for b := range seen {
		out = append(out, b)
	}
	slices.Sort(out)
	return out, nil
}

func isBotComment(u gh.User) bool {
	return strings.EqualFold(u.Type, "Bot") && strings.HasSuffix(strings.ToLower(u.Login), "[bot]")
}

func upsertComment(ctx context.Context, client Client, owner, repo string, prNumber int, body string) error {
	comments, err := client.ListIssueComments(ctx, owner, repo, prNumber)
	if err != nil {
		return err
	}
	var candidates []gh.IssueComment
	for _, c := range comments {
		if isBotComment(c.User) && strings.Contains(c.Body, commentMarker) {
			if c.Body == body {
				return nil
			}
			candidates = append(candidates, c)
		}
	}
	for _, c := range candidates {
		_, err := client.UpdateIssueComment(ctx, owner, repo, c.ID, body)
		if err == nil {
			return nil
		}
		var apiErr *gh.APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusForbidden && !gh.IsTransientError(err) {
			continue
		}
		return err
	}
	_, err = client.CreateIssueComment(ctx, owner, repo, prNumber, body)
	return err
}
