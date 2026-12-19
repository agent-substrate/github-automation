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

// Package ownerscheck evaluates OWNERS approval requirements for PRs and merge groups
package ownerscheck

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	gh "github.com/agent-substrate/github-automation/internal/github"
	"github.com/agent-substrate/github-automation/internal/owners"
)

const (
	DefaultCheckName           = "owners"
	DefaultHoldLabel           = "DO NOT MERGE"
	MergeQueueRefPrefix        = "heads/gh-readonly-queue/"
	evaluatingTitle            = "Evaluating OWNERS"
	sweepInProgressGrace       = 10 * time.Minute
	mergeGroupSweepGrace       = 5 * time.Minute
	defaultSweepRateLimitFloor = 1000
	defaultSweepRateLimitPct   = 20
	defaultSweepConcurrency    = 2
	mergeGroupLagRetries       = 2
	mergeGroupLagBaseDelay     = time.Second
	maxCheckSummaryBytes       = 60000
	summaryTruncSuffix         = "\n\n... (truncated)"
	docsGuideURL               = "https://github.com/agent-substrate/github-automation/blob/main/docs/using.md"
	docsGuideFooter            = "\nSee the [PR automation guide](" + docsGuideURL + ").\n"
)

var errFlightPanicked = errors.New("concurrent cache loader panicked")

type rateLimitReporter interface {
	RateLimitStatus() gh.RateLimitSnapshot
}

// PRClient is the minimal read interface required to evaluate one pull request
type PRClient interface {
	owners.RepoReader
	GetPullRequest(ctx context.Context, owner, repo string, number int) (*gh.PullRequest, error)
	ListPullRequestFiles(ctx context.Context, owner, repo string, number int) ([]gh.PullRequestFile, error)
	ListPullRequestReviews(ctx context.Context, owner, repo string, number int) ([]gh.Review, error)
	LatestBaseRefChangedAt(ctx context.Context, owner, repo string, number int) (time.Time, error)
}

// Client is the subset of GitHub API calls used by owners-check
type Client interface {
	PRClient
	ListOpenPullRequests(ctx context.Context, owner, repo string, updatedSince time.Time) ([]gh.OpenPullRequestSummary, error)
	ListOpenPullRequestsByHeadSHA(ctx context.Context, owner, repo, headSHA string) ([]int, error)
	ListMatchingRefs(ctx context.Context, owner, repo, prefix string) ([]gh.GitRef, error)
	ListCheckRunsForRef(ctx context.Context, owner, repo, ref, checkName string, appID int64) ([]gh.CheckRun, error)
	CreateCheckRun(ctx context.Context, owner, repo string, req gh.CheckRunRequest) (*gh.CheckRun, error)
	UpdateCheckRun(ctx context.Context, owner, repo string, checkRunID int64, req gh.CheckRunRequest) (*gh.CheckRun, error)
	CompareCommits(ctx context.Context, owner, repo, base, head string) (*gh.Comparison, error)
	GetCommitFiles(ctx context.Context, owner, repo, sha string) ([]gh.PullRequestFile, error)
	ListMergeQueueEntries(ctx context.Context, owner, repo, branch string) ([]gh.MergeQueueEntry, error)
}

// Options configures an owners-check run
type Options struct {
	Owner                          string
	Repo                           string
	CheckName                      string
	DetailsURL                     string
	OwnersAppID                    int64 // optional GitHub App ID filter used during sweep dedup/freshness checks
	HoldLabel                      string
	PRNumber                       int
	HeadSHA                        string
	BaseRef                        string
	ManagedBases                   []string // optional path.Match branch patterns with optional "!" exclusions; empty includes all open PRs at head SHA
	MergeGroupHead                 string
	LocalOwnersDir                 string // allowed only when DryRun is true
	DryRun                         bool
	MinRateLimitRemaining          int // optional floor for RunSweep; 0 defaults to max(1000, 20% of limit), < 0 disables
	SweepConcurrency               int // optional worker concurrency for RunSweep; <= 0 defaults to 2
	nowFn                          func() time.Time
	sleepFn                        func(context.Context, time.Duration) error
	skipUnapprovedOwnersValidation bool
}

// ValidApproval records an approving review that passed all checks
type ValidApproval struct {
	Login    string
	UserID   int64
	ReviewID int64
}

// SkippedReview records a review that did not count and why
type SkippedReview struct {
	Login    string
	ReviewID int64
	Reason   string
}

// UncoveredPath records a changed file lacking an eligible approver
type UncoveredPath struct {
	Path                string
	Approvers           []string
	SelfApprovalBlocked bool // true when the PR author is eligible for Path but Path is an OWNERS or .github path
}

// PRDecision holds the full OWNERS evaluation trace for one PR
type PRDecision struct {
	PRNumber          int
	BaseRef           string
	BaseSHA           string
	HeadSHA           string
	Approved          bool
	Held              bool
	SelfApprovedBy    string // PR author login when SelfApprovedPaths > 0
	SelfApprovedPaths int    // changed paths covered via implicit author self-approval
	NeedsPeerReview   bool   // true when all paths are covered via self-approval on an unheld PR but no other OWNERS member approved
	PeerLookupNote    string // optional note when sibling OWNERS peer lookup was truncated or capped
	ValidApprovals    []ValidApproval
	SkippedReviews    []SkippedReview
	Uncovered         []UncoveredPath
	PathsChecked      int
	ErrorMessage      string
}

// Result holds the outcome across one or more evaluated PRs
type Result struct {
	TargetSHA        string
	Approved         bool
	ValidationFailed bool
	Title            string
	Summary          string
	Decisions        []PRDecision
	Published        bool
	SkippedNoPR      bool
}

// Run evaluates OWNERS for a PR (across all open PRs sharing its head SHA), HeadSHA, or merge_group
func Run(ctx context.Context, client Client, opts Options) (*Result, error) {
	return runInternal(ctx, newReadCacheClient(client), opts, false, nil, time.Time{})
}

type markInProgressError struct {
	err error
}

func (e *markInProgressError) Error() string { return e.err.Error() }
func (e *markInProgressError) Unwrap() error { return e.err }

type snapshotDriftError struct {
	msg string
}

func (e *snapshotDriftError) Error() string { return e.msg }

func runInternal(ctx context.Context, client Client, opts Options, skipUnchanged bool, candidatePRNums []int, evalStartedAt time.Time) (*Result, error) {
	if opts.LocalOwnersDir != "" && !opts.DryRun {
		return nil, fmt.Errorf("local-owners-dir is only allowed with --dry-run=true")
	}
	if err := validateDetailsURL(opts.DetailsURL); err != nil {
		return nil, err
	}
	if len(opts.ManagedBases) > 0 {
		if err := ValidateBranchPatterns(opts.ManagedBases); err != nil {
			return nil, err
		}
	}
	if opts.CheckName == "" {
		opts.CheckName = DefaultCheckName
	}
	if opts.HoldLabel == "" {
		opts.HoldLabel = DefaultHoldLabel
	}

	now := time.Now
	if opts.nowFn != nil {
		now = opts.nowFn
	}
	var targetSHA string
	var inProgressID int64
	markInProgress := func(sha string) error {
		if sha != "" {
			targetSHA = sha
		}
		if opts.DryRun || skipUnchanged || inProgressID != 0 || sha == "" {
			return nil
		}
		initialStatus := "queued"
		if opts.MergeGroupHead != "" {
			initialStatus = "in_progress"
		}
		cr, err := client.CreateCheckRun(ctx, opts.Owner, opts.Repo, gh.CheckRunRequest{
			Name:       opts.CheckName,
			HeadSHA:    sha,
			DetailsURL: opts.DetailsURL,
			Status:     initialStatus,
			StartedAt:  now().UTC().Format(time.RFC3339),
			Output: gh.CheckRunOutput{
				Title:   evaluatingTitle,
				Summary: "Evaluating OWNERS approvals.",
			},
		})
		if err != nil {
			return &markInProgressError{err: fmt.Errorf("failed to create initial %q check run (%s) on %s: %w", opts.CheckName, initialStatus, sha, err)}
		}
		if cr == nil || cr.ID <= 0 {
			return &markInProgressError{err: fmt.Errorf("failed to create initial %q check run (%s) on %s: empty check run ID", opts.CheckName, initialStatus, sha)}
		}
		inProgressID = cr.ID
		return nil
	}

	if skipUnchanged && evalStartedAt.IsZero() {
		evalStartedAt = now()
	}

	var (
		res *Result
		err error
	)
	switch {
	case opts.MergeGroupHead != "":
		res, err = runMergeGroupWithRetry(ctx, client, opts, markInProgress)
	case opts.PRNumber > 0:
		res, err = runFromPR(ctx, client, opts, markInProgress)
	case opts.HeadSHA != "":
		res, err = runByHeadSHA(ctx, client, opts, opts.HeadSHA, nil, candidatePRNums, markInProgress)
	default:
		return nil, fmt.Errorf("one of pr, head-sha, or merge-group-head is required")
	}

	if err != nil {
		var mpErr *markInProgressError
		if errors.As(err, &mpErr) {
			return nil, err
		}
		if !opts.DryRun && targetSHA != "" {
			// In sweep mode, avoid overwriting an existing check with fail-closed failure on transient API errors.
			if skipUnchanged && gh.IsTransientError(err) {
				return nil, err
			}
			failTitle := "OWNERS check failed closed"
			errText := err.Error()
			if len(errText) > 4096 {
				errText = truncateUTF8(errText, 4096) + "..."
			}
			failSummary := formatSummaryWithFooter(fmt.Sprintf("Failed to evaluate OWNERS: %s\n", formatInlineCode(errText)), docsGuideFooter)
			if skipUnchanged && shouldSkipSweepPublish(ctx, client, opts, targetSHA, "completed", "failure", failTitle, failSummary, evalStartedAt, now()) {
				return nil, err
			}
			pubErr := finishCheckRun(ctx, client, opts, inProgressID, gh.CheckRunRequest{
				Name:       opts.CheckName,
				HeadSHA:    targetSHA,
				DetailsURL: opts.DetailsURL,
				Status:     "completed",
				Conclusion: "failure",
				Output: gh.CheckRunOutput{
					Title:   failTitle,
					Summary: failSummary,
				},
			})
			if pubErr != nil {
				return nil, errors.Join(err, fmt.Errorf("failed to publish fail-closed %q check run on %s: %w", opts.CheckName, targetSHA, pubErr))
			}
		}
		return nil, err
	}

	if res.SkippedNoPR || opts.DryRun || res.TargetSHA == "" {
		return res, nil
	}

	status := "completed"
	conclusion := "failure"
	var startedAt string
	if res.Approved {
		conclusion = "success"
	} else if opts.MergeGroupHead == "" && !res.ValidationFailed {
		// PR-head waiting and held states stay queued so GitHub rolls them up as pending on the PR list.
		// Invalid OWNERS files finish as completed/failure so authors see syntax errors immediately
		// without failing RunSweep across the organization.
		status = "queued"
		conclusion = ""
		if inProgressID > 0 {
			startedAt = now().UTC().Format(time.RFC3339)
		}
	}
	if skipUnchanged && shouldSkipSweepPublish(ctx, client, opts, res.TargetSHA, status, conclusion, res.Title, res.Summary, evalStartedAt, now()) {
		return res, nil
	}
	err = finishCheckRun(ctx, client, opts, inProgressID, gh.CheckRunRequest{
		Name:       opts.CheckName,
		HeadSHA:    res.TargetSHA,
		DetailsURL: opts.DetailsURL,
		Status:     status,
		Conclusion: conclusion,
		StartedAt:  startedAt,
		Output: gh.CheckRunOutput{
			Title:   res.Title,
			Summary: res.Summary,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to publish %q check run on %s: %w", opts.CheckName, res.TargetSHA, err)
	}
	res.Published = true
	return res, nil
}

func finishCheckRun(ctx context.Context, client Client, opts Options, checkRunID int64, req gh.CheckRunRequest) error {
	req.Output.Summary = truncateSummary(req.Output.Summary)
	if checkRunID > 0 {
		_, err := client.UpdateCheckRun(ctx, opts.Owner, opts.Repo, checkRunID, req)
		return err
	}
	_, err := client.CreateCheckRun(ctx, opts.Owner, opts.Repo, req)
	return err
}

// IsEvaluatingCheckRun reports whether r is an in-flight OWNERS evaluation rather than a resting queued state
func IsEvaluatingCheckRun(r gh.CheckRun) bool {
	switch r.Status {
	case "in_progress", "pending", "waiting", "requested":
		return true
	case "queued":
		return r.Output.Title == evaluatingTitle
	default:
		return false
	}
}

func shouldSkipSweepPublish(ctx context.Context, client Client, opts Options, targetSHA, status, conclusion, title, summary string, evalStartedAt, now time.Time) bool {
	runs, err := client.ListCheckRunsForRef(ctx, opts.Owner, opts.Repo, targetSHA, opts.CheckName, opts.OwnersAppID)
	if err != nil {
		return false
	}
	return matchesOrSupersedesLatest(runs, opts.CheckName, opts.OwnersAppID, status, conclusion, title, truncateSummary(summary), evalStartedAt, now)
}

func matchesOrSupersedesLatest(runs []gh.CheckRun, checkName string, filterAppID int64, status, conclusion, title, summary string, evalStartedAt, now time.Time) bool {
	if filterAppID <= 0 {
		return false
	}
	var latest *gh.CheckRun
	for i := range runs {
		r := &runs[i]
		if r.Name != checkName || r.App == nil || r.App.ID != filterAppID {
			continue
		}
		if latest == nil || r.ID > latest.ID {
			latest = r
		}
	}
	if latest == nil {
		return false
	}
	if IsEvaluatingCheckRun(*latest) && !latest.StartedAt.IsZero() && now.Sub(latest.StartedAt) < sweepInProgressGrace {
		return true
	}
	if !evalStartedAt.IsZero() && (latest.StartedAt.After(evalStartedAt) || latest.CompletedAt.After(evalStartedAt)) {
		return true
	}
	return latest.Status == status &&
		latest.Conclusion == conclusion &&
		latest.Output.Title == title &&
		stripSummaryBaseSHA(latest.Output.Summary) == stripSummaryBaseSHA(summary)
}

// stripSummaryBaseSHA removes the base commit SHA from PR section headings so
// moving base branches do not trigger redundant Check Run writes during sweeps
// when status, title, approvals, and uncovered paths are unchanged.
func stripSummaryBaseSHA(s string) string {
	lines := strings.Split(s, "\n")
	changed := false
	for i, line := range lines {
		if !strings.HasPrefix(line, "### PR #") || !strings.HasSuffix(line, ")") {
			continue
		}
		headIdx := strings.LastIndex(line, ", head `")
		if headIdx < 0 || line[headIdx-1] != '`' {
			continue
		}
		atIdx := strings.LastIndex(line[:headIdx], " @ `")
		if atIdx < 0 || atIdx+4 >= headIdx-1 {
			continue
		}
		sha := line[atIdx+4 : headIdx-1]
		if strings.ContainsAny(sha, "` \t") {
			continue
		}
		lines[i] = line[:atIdx] + line[headIdx:]
		changed = true
	}
	if !changed {
		return s
	}
	return strings.Join(lines, "\n")
}

// SplitBranchPatterns splits a comma-separated branch pattern list while preserving empty elements for validation.
func SplitBranchPatterns(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	for i, p := range parts {
		parts[i] = strings.TrimSpace(p)
	}
	return parts
}

// ValidateBranchPatterns checks branch patterns using path.Match syntax.
// Entries starting with "!" exclude matching branches; "*" does not cross "/".
func ValidateBranchPatterns(patterns []string) error {
	includes := 0
	for _, raw := range patterns {
		if raw == "" {
			return fmt.Errorf("branch pattern must not be empty")
		}
		if strings.IndexFunc(raw, unicode.IsSpace) >= 0 {
			return fmt.Errorf("branch pattern %q must not contain whitespace", raw)
		}
		pat, excluded := strings.CutPrefix(raw, "!")
		if excluded {
			if pat == "" {
				return fmt.Errorf("branch exclude pattern %q must not be empty", raw)
			}
			if strings.HasPrefix(pat, "!") {
				return fmt.Errorf("branch pattern %q must not start with double '!'", raw)
			}
		}
		if _, err := path.Match(pat, ""); err != nil {
			return fmt.Errorf("invalid branch pattern %q: %w", raw, err)
		}
		if !excluded {
			includes++
		}
	}
	if includes == 0 {
		return fmt.Errorf("branch patterns must contain at least one include pattern")
	}
	return nil
}

// MatchBranch reports whether branch matches at least one include pattern and no exclude pattern.
func MatchBranch(branch string, patterns []string) bool {
	included := false
	for _, raw := range patterns {
		if raw == "" || raw == "!" || strings.HasPrefix(raw, "!!") || strings.IndexFunc(raw, unicode.IsSpace) >= 0 {
			return false
		}
		pat, excluded := strings.CutPrefix(raw, "!")
		matched, err := path.Match(pat, branch)
		if err != nil {
			return false
		}
		if excluded {
			if matched {
				return false
			}
			continue
		}
		if matched {
			included = true
		}
	}
	return included
}

func isManagedBase(baseRef string, managedBases []string) bool {
	return len(managedBases) == 0 || MatchBranch(baseRef, managedBases)
}

// RunSweep re-evaluates recently updated open PRs grouped by head SHA, skipping unchanged check runs.
// Requires opts.OwnersAppID > 0 unless opts.DryRun is true.
func RunSweep(ctx context.Context, client Client, opts Options, since time.Duration) ([]*Result, error) {
	if since < 0 {
		return nil, fmt.Errorf("since must be non-negative, got %s", since)
	}
	if !opts.DryRun && opts.OwnersAppID <= 0 {
		return nil, fmt.Errorf("owners-app-id must be > 0 when sweep is enabled without dry-run")
	}
	if err := validateDetailsURL(opts.DetailsURL); err != nil {
		return nil, err
	}
	if len(opts.ManagedBases) > 0 {
		if err := ValidateBranchPatterns(opts.ManagedBases); err != nil {
			return nil, err
		}
	}
	now := time.Now
	if opts.nowFn != nil {
		now = opts.nowFn
	}
	reads := owners.NewReadCache()
	cachedClient := newSweepCacheClient(client, reads)
	var (
		results []*Result
		errs    []error
	)

	// Backfill stalled merge_group entries first so lost merge_group dispatches recover quickly
	// even on large repositories with many open PRs.
	mgResults, mgStopped, mgErr := sweepMergeGroups(ctx, client, reads, opts, now)
	results = append(results, mgResults...)
	if mgErr != nil {
		errs = append(errs, mgErr)
	}
	if mgStopped {
		return results, errors.Join(errs...)
	}

	if err := ctx.Err(); err != nil {
		return results, errors.Join(append(errs, err)...)
	}
	if err := checkSweepRateLimit(client, opts.MinRateLimitRemaining); err != nil {
		return results, errors.Join(append(errs, err)...)
	}

	prListStartedAt := now()
	var cutoff time.Time
	if since > 0 {
		cutoff = prListStartedAt.UTC().Add(-since)
	}
	// List all open PRs once so incremental sweeps (since > 0) still know every sibling PR
	// sharing a head SHA without N+1 ListOpenPullRequestsByHeadSHA scans.
	openPRs, err := client.ListOpenPullRequests(ctx, opts.Owner, opts.Repo, time.Time{})
	if err != nil {
		return results, errors.Join(append(errs, err)...)
	}
	shaOrder := make([]string, 0, len(openPRs))
	shaQueued := make(map[string]bool, len(openPRs))
	candidatesBySHA := make(map[string][]int, len(openPRs))
	for _, p := range openPRs {
		if !isManagedBase(p.BaseRefName, opts.ManagedBases) {
			continue
		}
		key := strings.ToLower(p.HeadRefOID)
		if key == "" {
			continue
		}
		candidatesBySHA[key] = append(candidatesBySHA[key], p.Number)
		if since == 0 || p.UpdatedAt.IsZero() || !p.UpdatedAt.Before(cutoff) {
			if !shaQueued[key] {
				shaQueued[key] = true
				shaOrder = append(shaOrder, p.HeadRefOID)
			}
		}
	}
	if len(shaOrder) == 0 {
		return results, errors.Join(errs...)
	}
	workers := opts.SweepConcurrency
	if workers <= 0 {
		workers = defaultSweepConcurrency
	}
	if workers > len(shaOrder) {
		workers = len(shaOrder)
	}

	prResults := make([]*Result, len(shaOrder))
	prErrs := make([]error, len(shaOrder))
	var (
		nextIdx     atomic.Int64
		stoppedAtRL atomic.Bool
		rlErrMu     sync.Mutex
		rlErr       error
		wg          sync.WaitGroup
	)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				if stoppedAtRL.Load() {
					return
				}
				if err := ctx.Err(); err != nil {
					if stoppedAtRL.CompareAndSwap(false, true) {
						rlErrMu.Lock()
						rlErr = err
						rlErrMu.Unlock()
					}
					return
				}
				i := int(nextIdx.Add(1) - 1)
				if i >= len(shaOrder) {
					return
				}
				if err := checkSweepRateLimit(client, opts.MinRateLimitRemaining); err != nil {
					if stoppedAtRL.CompareAndSwap(false, true) {
						rem := max(0, len(shaOrder)-i)
						rlErrMu.Lock()
						rlErr = fmt.Errorf("%w (%d/%d PR head SHAs remaining)", err, rem, len(shaOrder))
						rlErrMu.Unlock()
					}
					return
				}
				headSHA := shaOrder[i]
				perOpts := opts
				perOpts.PRNumber = 0
				perOpts.HeadSHA = headSHA
				// reuse the complete open-PR snapshot from prListStartedAt for all sweeps
				candidates := candidatesBySHA[strings.ToLower(headSHA)]
				// anchor freshness at prListStartedAt for all sweeps because sweepCacheClient caches base branch heads
				res, err := runInternal(ctx, cachedClient, perOpts, true, candidates, prListStartedAt)
				if err != nil {
					prErrs[i] = fmt.Errorf("head SHA %s: %w", headSHA, err)
					if gh.IsRateLimitError(err) {
						if stoppedAtRL.CompareAndSwap(false, true) {
							rem := max(0, len(shaOrder)-int(nextIdx.Load()))
							rlErrMu.Lock()
							rlErr = fmt.Errorf("stopped sweep early after GitHub rate-limit error (%d/%d PR head SHAs remaining)", rem, len(shaOrder))
							rlErrMu.Unlock()
						}
						return
					}
					continue
				}
				prResults[i] = res
			}
		}()
	}
	wg.Wait()
	for i := range shaOrder {
		if prResults[i] != nil {
			results = append(results, prResults[i])
		}
		if prErrs[i] != nil {
			errs = append(errs, prErrs[i])
		}
	}
	if rlErr != nil {
		errs = append(errs, rlErr)
	}
	return results, errors.Join(errs...)
}

func effectiveSweepRateLimitFloor(configured, observedLimit int) int {
	if configured > 0 {
		return configured
	}
	floor := defaultSweepRateLimitFloor
	if observedLimit > 0 {
		if pct := observedLimit * defaultSweepRateLimitPct / 100; pct > floor {
			floor = pct
		}
	}
	return floor
}

func checkSweepRateLimit(client Client, configuredFloor int) error {
	if configuredFloor < 0 {
		return nil
	}
	rl, ok := client.(rateLimitReporter)
	if !ok {
		return nil
	}
	st := rl.RateLimitStatus()
	if st.CoreRemaining >= 0 {
		floor := effectiveSweepRateLimitFloor(configuredFloor, st.CoreLimit)
		if st.CoreRemaining < floor {
			return fmt.Errorf("stopped sweep early: GitHub core API rate limit remaining (%d) below %d floor", st.CoreRemaining, floor)
		}
	}
	if st.GraphQLRemaining >= 0 {
		floor := effectiveSweepRateLimitFloor(configuredFloor, st.GraphQLLimit)
		if st.GraphQLRemaining < floor {
			return fmt.Errorf("stopped sweep early: GitHub graphql API rate limit remaining (%d) below %d floor", st.GraphQLRemaining, floor)
		}
	}
	return nil
}

type hasReadCache interface {
	readCache() *owners.ReadCache
}

// readCacheClient shares immutable SHA-addressed git tree, file, and blob caches via owners.ReadCache
// without caching mutable GetBranchHeadSHA calls.
type readCacheClient struct {
	Client
	reads *owners.ReadCache
}

func (c *readCacheClient) readCache() *owners.ReadCache { return c.reads }

type readCacheBlobClient struct {
	*readCacheClient
	blobs owners.BlobBatchReader
}

func (c *readCacheBlobClient) GetBlobsBySHA(ctx context.Context, owner, repo string, shas []string) (map[string]gh.BlobObject, error) {
	return c.reads.GetBlobsBySHA(ctx, c.blobs, owner, repo, shas)
}

func newReadCacheClient(base Client) Client {
	if _, ok := base.(hasReadCache); ok {
		return base
	}
	return newReadCacheClientWith(base, owners.NewReadCache())
}

func newReadCacheClientWith(base Client, reads *owners.ReadCache) Client {
	rc := &readCacheClient{Client: base, reads: reads}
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
	_ owners.BlobBatchReader = (*gh.Client)(nil)
	_ owners.BlobBatchReader = (*readCacheBlobClient)(nil)
	_ owners.BlobFileReader  = (*readCacheClient)(nil)
	_ owners.BlobBatchReader = (*sweepCacheBlobClient)(nil)
	_ owners.BlobFileReader  = (*sweepCacheClient)(nil)
)

func (c *readCacheClient) GetFileRaw(ctx context.Context, owner, repo, ref, filePath string) ([]byte, error) {
	return c.reads.GetFileRaw(ctx, c.Client, owner, repo, ref, filePath)
}

func (c *readCacheClient) GetFileRawByBlob(ctx context.Context, owner, repo, ref, filePath, blobSHA string) ([]byte, error) {
	return c.reads.GetFileRawByBlob(ctx, c.Client, owner, repo, ref, filePath, blobSHA)
}

func sweepMergeGroups(ctx context.Context, client Client, reads *owners.ReadCache, opts Options, now func() time.Time) ([]*Result, bool, error) {
	refs, err := client.ListMatchingRefs(ctx, opts.Owner, opts.Repo, MergeQueueRefPrefix)
	if err != nil {
		return nil, gh.IsRateLimitError(err) || ctx.Err() != nil, fmt.Errorf("failed to list active merge queue refs: %w", err)
	}
	if len(refs) == 0 {
		return nil, false, nil
	}
	wantPrefix := "refs/" + MergeQueueRefPrefix
	branchSet := make(map[string]struct{})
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
		if isManagedBase(branch, opts.ManagedBases) {
			branchSet[branch] = struct{}{}
		}
	}
	if len(branchSet) == 0 {
		return nil, false, nil
	}
	branches := make([]string, 0, len(branchSet))
	for b := range branchSet {
		branches = append(branches, b)
	}
	slices.Sort(branches)

	checkName := opts.CheckName
	if checkName == "" {
		checkName = DefaultCheckName
	}
	mgClient := newReadCacheClientWith(client, reads)
	mgStartedAt := now()
	seenHeads := make(map[string]struct{})
	var (
		results []*Result
		errs    []error
	)
	for _, branch := range branches {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			return results, true, errors.Join(errs...)
		}
		if err := checkSweepRateLimit(client, opts.MinRateLimitRemaining); err != nil {
			errs = append(errs, err)
			return results, true, errors.Join(errs...)
		}
		entries, err := client.ListMergeQueueEntries(ctx, opts.Owner, opts.Repo, branch)
		if err != nil {
			if errors.Is(err, gh.ErrNoMergeQueue) {
				continue
			}
			errs = append(errs, fmt.Errorf("merge queue %q: %w", branch, err))
			if gh.IsRateLimitError(err) {
				return results, true, errors.Join(errs...)
			}
			continue
		}
		for _, entry := range entries {
			if entry.State != "AWAITING_CHECKS" || entry.HeadCommitOID == "" {
				continue
			}
			headKey := strings.ToLower(entry.HeadCommitOID)
			if _, dup := seenHeads[headKey]; dup {
				continue
			}
			seenHeads[headKey] = struct{}{}

			if err := ctx.Err(); err != nil {
				errs = append(errs, err)
				return results, true, errors.Join(errs...)
			}
			if err := checkSweepRateLimit(client, opts.MinRateLimitRemaining); err != nil {
				errs = append(errs, err)
				return results, true, errors.Join(errs...)
			}
			needsBackfill, checkErr := mergeGroupNeedsBackfill(ctx, client, opts, checkName, entry, now())
			if checkErr != nil {
				errs = append(errs, fmt.Errorf("merge group %s (%s): %w", entry.HeadCommitOID, branch, checkErr))
				if gh.IsRateLimitError(checkErr) {
					return results, true, errors.Join(errs...)
				}
				continue
			}
			if !needsBackfill {
				continue
			}

			perOpts := opts
			perOpts.PRNumber = 0
			perOpts.HeadSHA = ""
			perOpts.BaseRef = branch
			perOpts.MergeGroupHead = entry.HeadCommitOID
			res, err := runInternal(ctx, mgClient, perOpts, true, nil, mgStartedAt)
			if err != nil {
				errs = append(errs, fmt.Errorf("merge group %s (%s): %w", entry.HeadCommitOID, branch, err))
				if gh.IsRateLimitError(err) {
					return results, true, errors.Join(errs...)
				}
				continue
			}
			results = append(results, res)
		}
	}
	return results, false, errors.Join(errs...)
}

func mergeGroupNeedsBackfill(ctx context.Context, client Client, opts Options, checkName string, entry gh.MergeQueueEntry, now time.Time) (bool, error) {
	runs, err := client.ListCheckRunsForRef(ctx, opts.Owner, opts.Repo, entry.HeadCommitOID, checkName, opts.OwnersAppID)
	if err != nil {
		return false, err
	}
	var latest *gh.CheckRun
	for i := range runs {
		r := &runs[i]
		if r.Name != checkName {
			continue
		}
		if opts.OwnersAppID > 0 && (r.App == nil || r.App.ID != opts.OwnersAppID) {
			continue
		}
		if latest == nil || r.ID > latest.ID {
			latest = r
		}
	}
	if latest != nil {
		if latest.Status == "completed" {
			return false, nil
		}
		if IsEvaluatingCheckRun(*latest) && !latest.StartedAt.IsZero() && now.Sub(latest.StartedAt) < sweepInProgressGrace {
			return false, nil
		}
		return true, nil
	}
	// Start from EnqueuedAt and advance to HeadCommitCommittedAt only when it reflects a newer
	// rebuild commit that is not implausibly far in the future.
	readyAt := entry.EnqueuedAt
	if !entry.HeadCommitCommittedAt.IsZero() &&
		(readyAt.IsZero() || entry.HeadCommitCommittedAt.After(readyAt)) &&
		!entry.HeadCommitCommittedAt.After(now.Add(time.Minute)) {
		readyAt = entry.HeadCommitCommittedAt
	}
	if !readyAt.IsZero() && now.Sub(readyAt) < mergeGroupSweepGrace {
		return false, nil
	}
	return true, nil
}

type flightCall[T any] struct {
	done           chan struct{}
	val            T
	err            error
	leaderCanceled bool
}

type flightCache[T any] struct {
	mu     sync.Mutex
	values map[string]T
	flight map[string]*flightCall[T]
}

func newFlightCache[T any]() *flightCache[T] {
	return &flightCache[T]{
		values: make(map[string]T),
		flight: make(map[string]*flightCall[T]),
	}
}

func (fc *flightCache[T]) do(ctx context.Context, key string, fn func() (T, error), clone func(T) T) (T, error) {
	for {
		fc.mu.Lock()
		if v, ok := fc.values[key]; ok {
			fc.mu.Unlock()
			return clone(v), nil
		}
		if call, ok := fc.flight[key]; ok {
			fc.mu.Unlock()
			select {
			case <-ctx.Done():
				var zero T
				return zero, ctx.Err()
			case <-call.done:
				if call.err != nil {
					if call.leaderCanceled {
						if ctx.Err() == nil {
							continue
						}
						var zero T
						return zero, ctx.Err()
					}
					var zero T
					return zero, call.err
				}
				return clone(call.val), nil
			}
		}
		call := &flightCall[T]{done: make(chan struct{})}
		fc.flight[key] = call
		fc.mu.Unlock()

		var (
			val       T
			err       error
			completed bool
		)
		defer func() {
			if !completed {
				call.err = errFlightPanicked
			}
			fc.mu.Lock()
			delete(fc.flight, key)
			if completed && err == nil {
				fc.values[key] = clone(val)
			}
			fc.mu.Unlock()
			close(call.done)
		}()

		val, err = fn()
		call.val = val
		call.err = err
		call.leaderCanceled = err != nil && ctx.Err() != nil && errors.Is(err, ctx.Err())
		completed = true

		if err != nil {
			var zero T
			return zero, err
		}
		return clone(val), nil
	}
}

// sweepCacheClient memoizes base-branch head SHAs, active merge-queue refs, and immutable git tree/file reads
// across one RunSweep invocation so large repos do not refetch OWNERS trees or merge-queue refs per PR.
type sweepCacheClient struct {
	Client
	reads        *owners.ReadCache
	branchSHAs   *flightCache[string]
	matchingRefs *flightCache[[]gh.GitRef]
}

func (c *sweepCacheClient) readCache() *owners.ReadCache { return c.reads }

type sweepCacheBlobClient struct {
	*sweepCacheClient
	blobs owners.BlobBatchReader
}

func (c *sweepCacheBlobClient) GetBlobsBySHA(ctx context.Context, owner, repo string, shas []string) (map[string]gh.BlobObject, error) {
	return c.reads.GetBlobsBySHA(ctx, c.blobs, owner, repo, shas)
}

func newSweepCacheClient(base Client, reads *owners.ReadCache) Client {
	sc := &sweepCacheClient{
		Client:       base,
		reads:        reads,
		branchSHAs:   newFlightCache[string](),
		matchingRefs: newFlightCache[[]gh.GitRef](),
	}
	if br, ok := base.(owners.BlobBatchReader); ok {
		return &sweepCacheBlobClient{sweepCacheClient: sc, blobs: br}
	}
	return sc
}

func (c *sweepCacheClient) GetBranchHeadSHA(ctx context.Context, owner, repo, branch string) (string, error) {
	key := owner + "/" + repo + ":" + branch
	return c.branchSHAs.do(ctx, key, func() (string, error) {
		sha, err := c.Client.GetBranchHeadSHA(ctx, owner, repo, branch)
		if err == nil && sha == "" {
			return "", fmt.Errorf("branch %q resolved to empty sha", branch)
		}
		return sha, err
	}, func(s string) string { return s })
}

// ListMatchingRefs caches active merge-queue refs for the PR sweep only (readCacheClient
// bypasses this method). PR head SHAs come from the prListStartedAt open-PR snapshot, so caching
// refs for isActiveMergeQueueHead cannot miss a merge-group head created after the snapshot.
func (c *sweepCacheClient) ListMatchingRefs(ctx context.Context, owner, repo, prefix string) ([]gh.GitRef, error) {
	key := owner + "/" + repo + ":" + prefix
	return c.matchingRefs.do(ctx, key, func() ([]gh.GitRef, error) {
		return c.Client.ListMatchingRefs(ctx, owner, repo, prefix)
	}, slices.Clone[[]gh.GitRef])
}

func (c *sweepCacheClient) ListTree(ctx context.Context, owner, repo, sha string) ([]gh.TreeEntry, bool, error) {
	return c.reads.ListTree(ctx, c.Client, owner, repo, sha)
}

func (c *sweepCacheClient) ListTreeNonRecursive(ctx context.Context, owner, repo, treeSHA string) ([]gh.TreeEntry, bool, error) {
	return c.reads.ListTreeNonRecursive(ctx, c.Client, owner, repo, treeSHA)
}

func (c *sweepCacheClient) GetFileRaw(ctx context.Context, owner, repo, ref, filePath string) ([]byte, error) {
	return c.reads.GetFileRaw(ctx, c.Client, owner, repo, ref, filePath)
}

func (c *sweepCacheClient) GetFileRawByBlob(ctx context.Context, owner, repo, ref, filePath, blobSHA string) ([]byte, error) {
	return c.reads.GetFileRawByBlob(ctx, c.Client, owner, repo, ref, filePath, blobSHA)
}

func runFromPR(ctx context.Context, client Client, opts Options, markInProgress func(string) error) (*Result, error) {
	pr, err := client.GetPullRequest(ctx, opts.Owner, opts.Repo, opts.PRNumber)
	if err != nil {
		return nil, fmt.Errorf("failed to get PR #%d: %w", opts.PRNumber, err)
	}
	if opts.HeadSHA != "" && !strings.EqualFold(pr.Head.SHA, opts.HeadSHA) {
		return &Result{
			TargetSHA:   opts.HeadSHA,
			SkippedNoPR: true,
			Title:       fmt.Sprintf("PR #%d head SHA moved from %s to %s", pr.Number, shortSHA(opts.HeadSHA), shortSHA(pr.Head.SHA)),
		}, nil
	}
	var seed *gh.PullRequest
	if pr.State == "open" && isManagedBase(pr.Base.Ref, opts.ManagedBases) {
		seed = pr
	}
	return runByHeadSHA(ctx, client, opts, pr.Head.SHA, seed, nil, markInProgress)
}

func isActiveMergeQueueHead(ctx context.Context, client Client, owner, repo, headSHA string) (bool, error) {
	return isActiveMergeQueueHeadPrefix(ctx, client, owner, repo, MergeQueueRefPrefix, headSHA, false)
}

func isActiveMergeQueueHeadPrefix(ctx context.Context, client Client, owner, repo, prefix, headSHA string, singleSegment bool) (bool, error) {
	refs, err := client.ListMatchingRefs(ctx, owner, repo, prefix)
	if err != nil {
		return false, err
	}
	wantPrefix := "refs/" + prefix
	for _, ref := range refs {
		rest, ok := strings.CutPrefix(ref.Ref, wantPrefix)
		if !ok || rest == "" || (singleSegment && strings.Contains(rest, "/")) {
			continue
		}
		if ref.Object.SHA != "" && strings.EqualFold(ref.Object.SHA, headSHA) {
			return true, nil
		}
	}
	return false, nil
}

func hasMergeQueueEntry(entries []gh.MergeQueueEntry, headSHA string) bool {
	for _, e := range entries {
		if e.HeadCommitOID != "" && strings.EqualFold(e.HeadCommitOID, headSHA) {
			return true
		}
	}
	return false
}

func runByHeadSHA(ctx context.Context, client Client, opts Options, headSHA string, seedPR *gh.PullRequest, candidatePRNums []int, markInProgress func(string) error) (*Result, error) {
	var (
		prNums []int
		err    error
	)
	if candidatePRNums != nil {
		prNums = slices.Clone(candidatePRNums)
	} else {
		prNums, err = client.ListOpenPullRequestsByHeadSHA(ctx, opts.Owner, opts.Repo, headSHA)
		if err != nil {
			return nil, err
		}
	}
	if seedPR != nil && !slices.Contains(prNums, seedPR.Number) {
		prNums = append(prNums, seedPR.Number)
	}
	if len(prNums) == 0 {
		return &Result{TargetSHA: headSHA, SkippedNoPR: true, Title: "No open PRs match head SHA"}, nil
	}
	slices.Sort(prNums)
	prNums = slices.Compact(prNums)

	matched := make([]*gh.PullRequest, 0, len(prNums))
	for _, num := range prNums {
		var pr *gh.PullRequest
		if seedPR != nil && num == seedPR.Number {
			pr = seedPR
		} else {
			pr, err = client.GetPullRequest(ctx, opts.Owner, opts.Repo, num)
			if err != nil {
				return nil, fmt.Errorf("failed to get PR #%d: %w", num, err)
			}
		}
		if pr.State != "open" || !strings.EqualFold(pr.Head.SHA, headSHA) {
			continue
		}
		if !isManagedBase(pr.Base.Ref, opts.ManagedBases) {
			continue
		}
		matched = append(matched, pr)
	}
	if len(matched) == 0 {
		return &Result{TargetSHA: headSHA, SkippedNoPR: true, Title: "No open PRs match head SHA"}, nil
	}
	if !opts.DryRun {
		active, err := isActiveMergeQueueHead(ctx, client, opts.Owner, opts.Repo, headSHA)
		if err != nil {
			return nil, err
		}
		if active {
			return &Result{TargetSHA: headSHA, SkippedNoPR: true, Title: "Head SHA is an active merge queue entry"}, nil
		}
	}
	if err := markInProgress(headSHA); err != nil {
		return nil, err
	}

	isNoLongerMatching := func(p *gh.PullRequest) bool {
		return p.State != "open" || !strings.EqualFold(p.Head.SHA, headSHA) || !isManagedBase(p.Base.Ref, opts.ManagedBases)
	}

	decisions := make([]PRDecision, 0, len(matched))
	snapshots := make([]*gh.PullRequest, 0, len(matched))
	var lastDriftErr error
	for _, pr := range matched {
		dec, _, snap, err := evaluatePRWithRetry(ctx, client, opts, pr, "")
		if err != nil {
			var driftErr *snapshotDriftError
			if len(matched) > 1 && errors.As(err, &driftErr) {
				if fresh, fetchErr := client.GetPullRequest(ctx, opts.Owner, opts.Repo, pr.Number); fetchErr == nil && isNoLongerMatching(fresh) {
					lastDriftErr = err
					continue
				}
			}
			return nil, err
		}
		decisions = append(decisions, dec)
		snapshots = append(snapshots, snap)
	}
	if len(snapshots) > 1 {
		keptDecisions := make([]PRDecision, 0, len(decisions))
		for i, before := range snapshots {
			after, err := client.GetPullRequest(ctx, opts.Owner, opts.Repo, before.Number)
			if err != nil {
				return nil, fmt.Errorf("failed to re-fetch PR #%d: %w", before.Number, err)
			}
			if err := verifyPRSnapshot(before, after, opts.HoldLabel); err != nil {
				if isNoLongerMatching(after) {
					lastDriftErr = err
					continue
				}
				return nil, err
			}
			keptDecisions = append(keptDecisions, decisions[i])
		}
		decisions = keptDecisions
	}
	if len(decisions) == 0 {
		if lastDriftErr != nil {
			return nil, lastDriftErr
		}
		return nil, fmt.Errorf("all matched PRs on %s drifted during evaluation", headSHA)
	}
	return buildResult(headSHA, opts.HoldLabel, decisions, true), nil
}

func runMergeGroupWithRetry(ctx context.Context, client Client, opts Options, markInProgress func(string) error) (*Result, error) {
	if opts.BaseRef == "" {
		return nil, fmt.Errorf("base-ref is required for merge_group evaluation")
	}
	baseBranch := strings.TrimPrefix(opts.BaseRef, "refs/heads/")
	if !isManagedBase(baseBranch, opts.ManagedBases) {
		return &Result{
			TargetSHA:   opts.MergeGroupHead,
			SkippedNoPR: true,
			Title:       fmt.Sprintf("Branch %q is not OWNERS-managed", baseBranch),
		}, nil
	}
	sleep := opts.sleepFn
	if sleep == nil {
		sleep = sleepContext
	}
	confirmed := false
	for attempt := 0; attempt < 2; attempt++ {
		res, liveBaseSHA, ancestorMerged, err := runMergeGroup(ctx, client, opts, baseBranch, &confirmed, markInProgress)
		if err == nil {
			return res, nil
		}
		if attempt == 0 && ancestorMerged {
			// When an ancestor PR merges, refs/heads/<base> can lag 1-2s behind GraphQL queue removal.
			advanced := false
			for poll := 0; poll < 3; poll++ {
				if poll > 0 {
					if sleepErr := sleep(ctx, mergeGroupLagBaseDelay); sleepErr != nil {
						return nil, sleepErr
					}
				}
				newBaseSHA, baseErr := client.GetBranchHeadSHA(ctx, opts.Owner, opts.Repo, baseBranch)
				if baseErr == nil && newBaseSHA != "" && !strings.EqualFold(newBaseSHA, liveBaseSHA) {
					advanced = true
					break
				}
			}
			if advanced {
				continue
			}
		}
		return nil, err
	}
	return nil, fmt.Errorf("merge group evaluation exhausted retries")
}

func prIsMerged(ctx context.Context, client PRClient, owner, repo string, number int) bool {
	pr, err := client.GetPullRequest(ctx, owner, repo, number)
	return err == nil && pr.State != "open" && pr.Merged
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func runMergeGroup(ctx context.Context, client Client, opts Options, baseBranch string, confirmed *bool, markInProgress func(string) error) (*Result, string, bool, error) {
	sleep := opts.sleepFn
	if sleep == nil {
		sleep = sleepContext
	}
	// list queue entries before resolving branch head so an entry merging mid-check drops out of compare
	entries, err := client.ListMergeQueueEntries(ctx, opts.Owner, opts.Repo, baseBranch)
	if err != nil {
		return nil, "", false, err
	}
	if !*confirmed {
		if !hasMergeQueueEntry(entries, opts.MergeGroupHead) {
			active, err := isActiveMergeQueueHeadPrefix(ctx, client, opts.Owner, opts.Repo, MergeQueueRefPrefix+baseBranch+"/", opts.MergeGroupHead, true)
			if err != nil {
				return nil, "", false, err
			}
			if !active {
				return &Result{
					TargetSHA:   opts.MergeGroupHead,
					SkippedNoPR: true,
					Title:       "Head SHA is not an active merge queue entry",
				}, "", false, nil
			}
			// GraphQL mergeQueue.entries can lag 1-2s behind merge_group ref creation; re-fetch before failing closed.
			for retry := 0; retry < mergeGroupLagRetries && !hasMergeQueueEntry(entries, opts.MergeGroupHead); retry++ {
				if err := sleep(ctx, mergeGroupLagBaseDelay<<retry); err != nil {
					return nil, "", false, err
				}
				entries, err = client.ListMergeQueueEntries(ctx, opts.Owner, opts.Repo, baseBranch)
				if err != nil {
					return nil, "", false, err
				}
			}
			// If the ref was evicted during the retry sleep, skip without publishing a stale failure.
			if !hasMergeQueueEntry(entries, opts.MergeGroupHead) {
				stillActive, err := isActiveMergeQueueHeadPrefix(ctx, client, opts.Owner, opts.Repo, MergeQueueRefPrefix+baseBranch+"/", opts.MergeGroupHead, true)
				if err != nil {
					return nil, "", false, err
				}
				if !stillActive {
					return &Result{
						TargetSHA:   opts.MergeGroupHead,
						SkippedNoPR: true,
						Title:       "Head SHA is no longer an active merge queue entry",
					}, "", false, nil
				}
			}
		}
		if err := markInProgress(opts.MergeGroupHead); err != nil {
			return nil, "", false, err
		}
		*confirmed = true
	}
	liveBaseSHA, err := client.GetBranchHeadSHA(ctx, opts.Owner, opts.Repo, baseBranch)
	if err != nil {
		return nil, "", false, fmt.Errorf("failed to resolve branch %q head: %w", baseBranch, err)
	}
	if liveBaseSHA == "" {
		return nil, "", false, fmt.Errorf("branch %q resolved to empty sha", baseBranch)
	}

	cmp, err := client.CompareCommits(ctx, opts.Owner, opts.Repo, liveBaseSHA, opts.MergeGroupHead)
	if err != nil {
		return nil, liveBaseSHA, false, fmt.Errorf("failed to compare merge group %s...%s: %w", liveBaseSHA, opts.MergeGroupHead, err)
	}
	if cmp.Status != "ahead" || len(cmp.Commits) == 0 {
		return nil, liveBaseSHA, false, fmt.Errorf("unexpected merge group comparison status %q with %d commits", cmp.Status, len(cmp.Commits))
	}
	if cmp.TotalCommits != len(cmp.Commits) {
		return nil, liveBaseSHA, false, fmt.Errorf("merge group has %d commits but compare returned %d; failing closed", cmp.TotalCommits, len(cmp.Commits))
	}
	tipSHA := cmp.Commits[len(cmp.Commits)-1].SHA
	if !strings.EqualFold(tipSHA, opts.MergeGroupHead) {
		return nil, liveBaseSHA, false, fmt.Errorf("merge group compare tip %s does not match head %s; failing closed", tipSHA, opts.MergeGroupHead)
	}

	byHeadCommit := make(map[string]gh.MergeQueueEntry, len(entries))
	for _, e := range entries {
		if e.HeadCommitOID == "" {
			continue
		}
		key := strings.ToLower(e.HeadCommitOID)
		if prev, exists := byHeadCommit[key]; exists && prev.PRNumber != e.PRNumber {
			return nil, liveBaseSHA, false, fmt.Errorf("duplicate merge queue head commit %s for PRs #%d and #%d; failing closed", e.HeadCommitOID, prev.PRNumber, e.PRNumber)
		}
		byHeadCommit[key] = e
	}

	seenPRs := make(map[int]struct{}, len(cmp.Commits))
	decisions := make([]PRDecision, 0, len(cmp.Commits))
	snapshots := make([]*gh.PullRequest, 0, len(cmp.Commits))
	expectedParent := liveBaseSHA
	for _, commit := range cmp.Commits {
		isTip := strings.EqualFold(commit.SHA, opts.MergeGroupHead)
		entry, ok := byHeadCommit[strings.ToLower(commit.SHA)]
		if !ok || entry.PRNumber == 0 {
			// If an ancestor PR dropped from GraphQL entries just before GetBranchHeadSHA advanced,
			// allow runMergeGroupWithRetry to retry once if the base branch head actually moved.
			return nil, liveBaseSHA, !isTip, fmt.Errorf("unmapped commit %s in merge group %s...%s; failing closed", commit.SHA, liveBaseSHA, opts.MergeGroupHead)
		}
		if len(commit.Parents) != 1 || commit.Parents[0].SHA == "" {
			return nil, liveBaseSHA, false, fmt.Errorf("merge group commit %s has %d parents, expected 1 squash parent; failing closed", commit.SHA, len(commit.Parents))
		}
		parentSHA := commit.Parents[0].SHA
		if !strings.EqualFold(parentSHA, expectedParent) {
			return nil, liveBaseSHA, false, fmt.Errorf("merge group commit %s parent %s does not match expected parent %s; failing closed", commit.SHA, parentSHA, expectedParent)
		}
		expectedParent = commit.SHA
		if _, dup := seenPRs[entry.PRNumber]; dup {
			return nil, liveBaseSHA, false, fmt.Errorf("queued PR #%d appeared on multiple merge group commits; failing closed", entry.PRNumber)
		}
		seenPRs[entry.PRNumber] = struct{}{}

		pr, err := client.GetPullRequest(ctx, opts.Owner, opts.Repo, entry.PRNumber)
		if err != nil {
			return nil, liveBaseSHA, false, fmt.Errorf("failed to get queued PR #%d: %w", entry.PRNumber, err)
		}
		if pr.State != "open" {
			return nil, liveBaseSHA, !isTip && pr.Merged, fmt.Errorf("queued PR #%d is %s, expected open", pr.Number, pr.State)
		}
		if !strings.EqualFold(pr.Head.SHA, entry.PRHeadRefOID) {
			return nil, liveBaseSHA, false, fmt.Errorf("queued PR #%d head SHA %s does not match merge queue entry %s", pr.Number, pr.Head.SHA, entry.PRHeadRefOID)
		}
		if pr.Base.Ref != baseBranch {
			return nil, liveBaseSHA, false, fmt.Errorf("queued PR #%d base %q does not match merge group branch %q", pr.Number, pr.Base.Ref, baseBranch)
		}

		dec, evaluatedPaths, snap, err := evaluatePRWithRetry(ctx, client, opts, pr, parentSHA)
		if err != nil {
			var driftErr *snapshotDriftError
			mergedAncestor := !isTip && errors.As(err, &driftErr) && prIsMerged(ctx, client, opts.Owner, opts.Repo, pr.Number)
			return nil, liveBaseSHA, mergedAncestor, err
		}
		commitFiles := commit.Files
		if commitFiles == nil {
			commitFiles, err = client.GetCommitFiles(ctx, opts.Owner, opts.Repo, commit.SHA)
			if err != nil {
				return nil, liveBaseSHA, false, fmt.Errorf("failed to list files for merge group commit %s: %w", commit.SHA, err)
			}
		}
		if len(commitFiles) >= gh.MaxPRFiles {
			return nil, liveBaseSHA, false, fmt.Errorf("merge group commit %s touches %d files (at or above %d cap); failing closed", commit.SHA, len(commitFiles), gh.MaxPRFiles)
		}
		commitPaths, _, err := collectValidatedPaths(commitFiles)
		if err != nil {
			return nil, liveBaseSHA, false, fmt.Errorf("invalid file path in merge group commit %s: %w", commit.SHA, err)
		}
		for _, p := range commitPaths {
			if _, ok := evaluatedPaths[p]; !ok {
				return nil, liveBaseSHA, false, fmt.Errorf("merge group commit %s for PR #%d modifies %q outside evaluated PR paths; failing closed", commit.SHA, pr.Number, p)
			}
		}
		if opts.LocalOwnersDir == "" {
			if err := owners.ValidateChangedOwners(ctx, client, opts.Owner, opts.Repo, commit.SHA, commitPaths); err != nil {
				return nil, liveBaseSHA, false, fmt.Errorf("merge group commit %s for PR #%d failed OWNERS validation: %w", commit.SHA, pr.Number, err)
			}
		}

		decisions = append(decisions, dec)
		snapshots = append(snapshots, snap)
	}

	if len(snapshots) > 1 {
		for i, before := range snapshots {
			after, err := client.GetPullRequest(ctx, opts.Owner, opts.Repo, before.Number)
			if err != nil {
				return nil, liveBaseSHA, false, fmt.Errorf("failed to re-fetch PR #%d: %w", before.Number, err)
			}
			if err := verifyPRSnapshot(before, after, opts.HoldLabel); err != nil {
				isTip := i == len(snapshots)-1
				return nil, liveBaseSHA, !isTip && after.State != "open" && after.Merged, err
			}
		}
	}

	return buildResult(opts.MergeGroupHead, opts.HoldLabel, decisions, false), liveBaseSHA, false, nil
}

func collectValidatedPaths(files []gh.PullRequestFile) ([]string, map[string]struct{}, error) {
	pathSet := make(map[string]struct{}, len(files))
	for _, f := range files {
		if f.Filename == "" {
			return nil, nil, fmt.Errorf("file entry has empty filename")
		}
		clean, err := owners.CleanPath(f.Filename)
		if err != nil {
			return nil, nil, err
		}
		pathSet[clean] = struct{}{}
		// require OWNERS coverage on both old and new paths for renames
		if f.PreviousFilename != "" {
			prev, err := owners.CleanPath(f.PreviousFilename)
			if err != nil {
				return nil, nil, err
			}
			pathSet[prev] = struct{}{}
		}
	}
	paths := make([]string, 0, len(pathSet))
	for p := range pathSet {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	return paths, pathSet, nil
}

func verifyPRSnapshot(before, after *gh.PullRequest, holdLabel string) error {
	switch {
	case after.State != before.State:
		return &snapshotDriftError{msg: fmt.Sprintf("PR #%d state changed from %q to %q during evaluation", before.Number, before.State, after.State)}
	case !strings.EqualFold(after.Head.SHA, before.Head.SHA):
		return &snapshotDriftError{msg: fmt.Sprintf("PR #%d head SHA changed from %s to %s during evaluation", before.Number, before.Head.SHA, after.Head.SHA)}
	case after.Base.Ref != before.Base.Ref:
		return &snapshotDriftError{msg: fmt.Sprintf("PR #%d base ref changed from %q to %q during evaluation", before.Number, before.Base.Ref, after.Base.Ref)}
	case after.User.ID != before.User.ID || !strings.EqualFold(after.User.Login, before.User.Login) || !strings.EqualFold(after.User.Type, before.User.Type):
		return &snapshotDriftError{msg: fmt.Sprintf("PR #%d author changed from %q (id=%d, type=%q) to %q (id=%d, type=%q) during evaluation",
			before.Number, before.User.Login, before.User.ID, before.User.Type, after.User.Login, after.User.ID, after.User.Type)}
	case after.ChangedFiles != before.ChangedFiles:
		return &snapshotDriftError{msg: fmt.Sprintf("PR #%d changed file count changed from %d to %d during evaluation", before.Number, before.ChangedFiles, after.ChangedFiles)}
	case after.Commits != before.Commits:
		return &snapshotDriftError{msg: fmt.Sprintf("PR #%d commit count changed from %d to %d during evaluation", before.Number, before.Commits, after.Commits)}
	case holdLabel != "" && after.HasLabel(holdLabel) != before.HasLabel(holdLabel):
		return &snapshotDriftError{msg: fmt.Sprintf("PR #%d hold label %q changed during evaluation", before.Number, holdLabel)}
	}
	return nil
}

func evaluatePRWithRetry(ctx context.Context, client PRClient, opts Options, pr *gh.PullRequest, ownersSHA string) (PRDecision, map[string]struct{}, *gh.PullRequest, error) {
	dec, pathSet, err := evaluatePRWithOpts(ctx, client, opts, pr, ownersSHA)
	var driftErr *snapshotDriftError
	if err == nil || !errors.As(err, &driftErr) {
		return dec, pathSet, pr, err
	}
	fresh, fetchErr := client.GetPullRequest(ctx, opts.Owner, opts.Repo, pr.Number)
	if fetchErr != nil {
		return dec, nil, pr, fmt.Errorf("failed to re-fetch PR #%d after drift: %w", pr.Number, fetchErr)
	}
	if fresh.State != "open" || !strings.EqualFold(fresh.Head.SHA, pr.Head.SHA) || fresh.Base.Ref != pr.Base.Ref {
		return dec, nil, pr, err
	}
	dec, pathSet, err = evaluatePRWithOpts(ctx, client, opts, fresh, ownersSHA)
	return dec, pathSet, fresh, err
}

// EvaluatePR evaluates OWNERS coverage for one open pull request against live base_ref OWNERS
func EvaluatePR(ctx context.Context, client PRClient, owner, repo string, pr *gh.PullRequest, holdLabel string) (PRDecision, error) {
	dec, _, _, err := evaluatePRWithRetry(ctx, client, Options{
		Owner:                          owner,
		Repo:                           repo,
		HoldLabel:                      holdLabel,
		skipUnapprovedOwnersValidation: true,
	}, pr, "")
	return dec, err
}

const (
	maxUnapprovedOwnersValidate      = 5
	maxUnapprovedOwnersValidateDepth = 32
)

func exceedsOwnersValidationCaps(targets []string) bool {
	if len(targets) > owners.MaxValidateChangedOwners {
		return true
	}
	for _, p := range targets {
		if strings.Count(p, "/") > owners.MaxValidateChangedOwnersDepth {
			return true
		}
	}
	return false
}

func withinUnapprovedOwnersBudget(targets []string) bool {
	if len(targets) > maxUnapprovedOwnersValidate {
		return false
	}
	totalDepth := 0
	for _, p := range targets {
		totalDepth += strings.Count(p, "/") + 1
	}
	return totalDepth <= maxUnapprovedOwnersValidateDepth
}

func evaluatePRWithOpts(ctx context.Context, client PRClient, opts Options, pr *gh.PullRequest, ownersSHA string) (PRDecision, map[string]struct{}, error) {
	owner, repo, holdLabel := opts.Owner, opts.Repo, opts.HoldLabel
	dec := PRDecision{
		PRNumber: pr.Number,
		BaseRef:  pr.Base.Ref,
		HeadSHA:  pr.Head.SHA,
	}

	if pr.User.ID <= 0 {
		return dec, nil, fmt.Errorf("PR #%d has invalid author ID %d; failing closed", pr.Number, pr.User.ID)
	}
	if pr.ChangedFiles >= gh.MaxPRFiles {
		return dec, nil, fmt.Errorf("PR #%d reports %d changed files (at or above %d cap); failing closed", pr.Number, pr.ChangedFiles, gh.MaxPRFiles)
	}
	files, err := client.ListPullRequestFiles(ctx, owner, repo, pr.Number)
	if err != nil {
		return dec, nil, fmt.Errorf("failed to list files for PR #%d: %w", pr.Number, err)
	}
	if len(files) >= gh.MaxPRFiles {
		return dec, nil, fmt.Errorf("PR #%d returned %d files (at or above %d cap); failing closed", pr.Number, len(files), gh.MaxPRFiles)
	}
	if len(files) != pr.ChangedFiles {
		return dec, nil, &snapshotDriftError{msg: fmt.Sprintf("PR #%d reports %d changed files but API returned %d; failing closed", pr.Number, pr.ChangedFiles, len(files))}
	}

	paths, pathSet, err := collectValidatedPaths(files)
	if err != nil {
		return dec, nil, fmt.Errorf("PR #%d contains invalid file path: %w", pr.Number, err)
	}
	dec.PathsChecked = len(paths)
	// if a PR has zero changed files, still require a root OWNERS approval
	checkPaths := paths
	if len(checkPaths) == 0 {
		checkPaths = []string{"OWNERS"}
	}

	var (
		baseSHA string
		tree    *owners.Tree
	)
	switch {
	case opts.LocalOwnersDir != "":
		tree, err = owners.LoadFromLocalDir(opts.LocalOwnersDir)
		baseSHA = "local"
	case ownersSHA != "":
		tree, err = owners.LoadFromSHA(ctx, client, owner, repo, ownersSHA, checkPaths)
		baseSHA = ownersSHA
	default:
		baseSHA, tree, err = owners.LoadFromBranch(ctx, client, owner, repo, pr.Base.Ref, checkPaths)
	}
	if err != nil {
		return dec, nil, fmt.Errorf("failed to load OWNERS for branch %q: %w", pr.Base.Ref, err)
	}
	dec.BaseSHA = baseSHA

	reviews, err := client.ListPullRequestReviews(ctx, owner, repo, pr.Number)
	if err != nil {
		return dec, nil, fmt.Errorf("failed to list reviews for PR #%d: %w", pr.Number, err)
	}

	// Only query base_ref_changed timeline events when at least one non-bot, non-self approval matches head SHA.
	prelimValid, _ := evaluateReviews(reviews, pr.Head.SHA, pr.User.ID, time.Time{})
	var lastBaseRefChanged time.Time
	if len(prelimValid) > 0 {
		lastBaseRefChanged, err = client.LatestBaseRefChangedAt(ctx, owner, repo, pr.Number)
		if err != nil {
			return dec, nil, fmt.Errorf("failed to get latest base_ref_changed event for PR #%d: %w", pr.Number, err)
		}
	}

	after, err := client.GetPullRequest(ctx, owner, repo, pr.Number)
	if err != nil {
		return dec, nil, fmt.Errorf("failed to re-fetch PR #%d: %w", pr.Number, err)
	}
	if err := verifyPRSnapshot(pr, after, holdLabel); err != nil {
		return dec, nil, err
	}

	dec.ValidApprovals, dec.SkippedReviews = evaluateReviews(reviews, pr.Head.SHA, pr.User.ID, lastBaseRefChanged)

	if holdLabel != "" && pr.HasLabel(holdLabel) {
		dec.Held = true
	}

	approverSet := make(map[string]struct{}, len(dec.ValidApprovals))
	for _, a := range dec.ValidApprovals {
		approverSet[strings.ToLower(a.Login)] = struct{}{}
	}

	authorCanSelfApprove := isHumanUser(pr.User)
	authorLower := strings.ToLower(pr.User.Login)

	for _, p := range checkPaths {
		eligible := tree.ApproversForPath(p)
		covered := false
		for _, candidate := range eligible {
			if _, ok := approverSet[candidate]; ok {
				covered = true
				break
			}
		}
		selfBlocked := false
		if !covered && authorCanSelfApprove && slices.Contains(eligible, authorLower) {
			if owners.IsOwnersPath(p) || owners.IsRootOnlyPath(p) {
				selfBlocked = true
			} else {
				covered = true
				dec.SelfApprovedPaths++
			}
		}
		if !covered {
			dec.Uncovered = append(dec.Uncovered, UncoveredPath{
				Path:                p,
				Approvers:           eligible,
				SelfApprovalBlocked: selfBlocked,
			})
		}
	}

	if dec.SelfApprovedPaths > 0 {
		dec.SelfApprovedBy = pr.User.Login
		if !dec.Held && len(dec.Uncovered) == 0 {
			// author self-approval still requires an approving review from another OWNERS member
			peerLogins := peerApprovalLogins(dec.ValidApprovals)
			lookup, err := tree.LookupAnyMember(ctx, client, peerLogins)
			if err != nil {
				return dec, nil, fmt.Errorf("failed to check peer OWNERS membership for branch %q: %w", pr.Base.Ref, err)
			}
			dec.NeedsPeerReview = !lookup.Matched
			if !lookup.Matched {
				dec.PeerLookupNote = formatPeerLookupNote(lookup)
			}
		}
	}

	dec.Approved = !dec.Held && len(dec.Uncovered) == 0 && !dec.NeedsPeerReview
	if opts.LocalOwnersDir == "" {
		changedOwners, err := owners.ChangedOwnersPaths(paths)
		if err != nil {
			return dec, nil, fmt.Errorf("PR #%d contains invalid OWNERS path: %w", pr.Number, err)
		}
		if len(changedOwners) > 0 {
			// Always validate when the PR would otherwise pass approval or violates static caps (zero API calls).
			// For unapproved PRs, validate proactively only within small file-count and total-depth budgets
			// so an unapproved fork PR cannot exhaust the shared installation rate limit.
			shouldValidate := dec.Approved ||
				exceedsOwnersValidationCaps(changedOwners) ||
				(!opts.skipUnapprovedOwnersValidation && withinUnapprovedOwnersBudget(changedOwners))
			if shouldValidate {
				if err := owners.ValidateChangedOwners(ctx, client, owner, repo, pr.Head.SHA, changedOwners); err != nil {
					var valErr *owners.ValidationError
					if errors.As(err, &valErr) {
						dec.Approved = false
						dec.ErrorMessage = valErr.Error()
						return dec, pathSet, nil
					}
					return dec, nil, fmt.Errorf("PR #%d failed OWNERS validation at %s: %w", pr.Number, pr.Head.SHA, err)
				}
			}
		}
	}
	return dec, pathSet, nil
}

func formatPeerLookupNote(r owners.MemberLookupResult) string {
	switch {
	case r.Truncated:
		return "git tree was truncated; only root and ancestor OWNERS files were checked"
	case r.Capped:
		return fmt.Sprintf("sibling OWNERS scan reached the %d-file cap; only root, ancestor, and the first %d sibling OWNERS files were checked", r.Limit, r.Limit)
	default:
		return ""
	}
}

func isHumanUser(u gh.User) bool {
	return u.Login != "" && strings.EqualFold(u.Type, "User") && !strings.HasSuffix(strings.ToLower(u.Login), "[bot]")
}

func isBotUser(u gh.User) bool {
	return strings.EqualFold(u.Type, "Bot") || strings.HasSuffix(strings.ToLower(u.Login), "[bot]")
}

func peerApprovalLogins(approvals []ValidApproval) []string {
	out := make([]string, 0, len(approvals))
	for _, a := range approvals {
		if a.Login != "" {
			out = append(out, a.Login)
		}
	}
	return out
}

func evaluateReviews(reviews []gh.Review, headSHA string, prAuthorID int64, lastBaseRefChanged time.Time) ([]ValidApproval, []SkippedReview) {
	sorted := slices.Clone(reviews)
	slices.SortFunc(sorted, func(a, b gh.Review) int {
		if c := strings.Compare(a.SubmittedAt, b.SubmittedAt); c != 0 {
			return c
		}
		if a.ID < b.ID {
			return -1
		}
		if a.ID > b.ID {
			return 1
		}
		return 0
	})

	// track each reviewer's latest meaningful state (COMMENTED/PENDING don't override)
	latestByUser := make(map[int64]gh.Review)
	var userOrder []int64
	for _, rev := range sorted {
		if rev.User.ID == 0 {
			continue
		}
		switch strings.ToUpper(rev.State) {
		case "APPROVED", "CHANGES_REQUESTED", "DISMISSED":
			if _, seen := latestByUser[rev.User.ID]; !seen {
				userOrder = append(userOrder, rev.User.ID)
			}
			latestByUser[rev.User.ID] = rev
		}
	}

	var valid []ValidApproval
	var skipped []SkippedReview
	for _, uid := range userOrder {
		rev := latestByUser[uid]
		state := strings.ToUpper(rev.State)
		if state != "APPROVED" {
			skipped = append(skipped, SkippedReview{
				Login:    rev.User.Login,
				ReviewID: rev.ID,
				Reason:   fmt.Sprintf("latest review state is %s", state),
			})
			continue
		}
		if !isHumanUser(rev.User) {
			var reason string
			switch {
			case isBotUser(rev.User):
				reason = "bot reviews are not counted"
			case rev.User.Login == "":
				reason = "reviewer login is empty"
			default:
				reason = fmt.Sprintf("non-user reviews (%q) are not counted", rev.User.Type)
			}
			skipped = append(skipped, SkippedReview{
				Login:    rev.User.Login,
				ReviewID: rev.ID,
				Reason:   reason,
			})
			continue
		}
		if rev.User.ID == prAuthorID {
			skipped = append(skipped, SkippedReview{
				Login:    rev.User.Login,
				ReviewID: rev.ID,
				Reason:   "self-review ignored (PR author)",
			})
			continue
		}
		if !strings.EqualFold(rev.CommitID, headSHA) {
			skipped = append(skipped, SkippedReview{
				Login:    rev.User.Login,
				ReviewID: rev.ID,
				Reason:   fmt.Sprintf("stale approval on %s (head is %s)", shortSHA(rev.CommitID), shortSHA(headSHA)),
			})
			continue
		}
		if !lastBaseRefChanged.IsZero() {
			submittedAt, err := time.Parse(time.RFC3339, rev.SubmittedAt)
			if err != nil || !submittedAt.After(lastBaseRefChanged) {
				skipped = append(skipped, SkippedReview{
					Login:    rev.User.Login,
					ReviewID: rev.ID,
					Reason:   "stale approval before base branch change",
				})
				continue
			}
		}
		valid = append(valid, ValidApproval{
			Login:    rev.User.Login,
			UserID:   rev.User.ID,
			ReviewID: rev.ID,
		})
	}
	return valid, skipped
}

func buildResult(targetSHA, holdLabel string, decisions []PRDecision, groupByBase bool) *Result {
	allApproved := len(decisions) > 0
	anyValidationFailed := false
	var (
		approvedByBase map[string]bool
		heldByBase     map[string]bool
		failedByBase   map[string]bool
	)
	if groupByBase {
		approvedByBase = make(map[string]bool, len(decisions))
		heldByBase = make(map[string]bool, len(decisions))
		failedByBase = make(map[string]bool, len(decisions))
	}
	var b strings.Builder
	for i, d := range decisions {
		if d.ErrorMessage != "" {
			anyValidationFailed = true
		}
		if groupByBase {
			if d.Held {
				heldByBase[d.BaseRef] = true
			}
			if d.ErrorMessage != "" {
				failedByBase[d.BaseRef] = true
			}
			if d.Approved && !d.Held && d.ErrorMessage == "" {
				approvedByBase[d.BaseRef] = true
			} else if _, exists := approvedByBase[d.BaseRef]; !exists {
				approvedByBase[d.BaseRef] = false
			}
		} else if !d.Approved || d.Held || d.ErrorMessage != "" {
			allApproved = false
		}
		if i > 0 {
			b.WriteString("\n---\n\n")
		}
		fmt.Fprintf(&b, "### PR #%d (%s @ `%s`, head `%s`)\n\n", d.PRNumber, formatInlineCode(d.BaseRef), shortSHA(d.BaseSHA), shortSHA(d.HeadSHA))
		if d.ErrorMessage != "" {
			fmt.Fprintf(&b, "- Status: **invalid OWNERS file** (%s)\n", formatInlineCode(d.ErrorMessage))
		} else if d.Held {
			fmt.Fprintf(&b, "- Status: **held** (%s label present)\n", formatInlineCode(holdLabel))
		} else if d.Approved {
			if d.SelfApprovedPaths > 0 {
				fmt.Fprintf(&b, "- Status: **approved** (%d paths covered, %d self-approved by author %s)\n", d.PathsChecked, d.SelfApprovedPaths, formatInlineCode(d.SelfApprovedBy))
			} else {
				fmt.Fprintf(&b, "- Status: **approved** (%d paths covered)\n", d.PathsChecked)
			}
		} else if len(d.Uncovered) == 0 && d.NeedsPeerReview {
			fmt.Fprintf(&b, "- Status: **waiting for OWNERS approval** (author %s self-approved %d of %d paths; requires an approving review from another OWNERS member)\n", formatInlineCode(d.SelfApprovedBy), d.SelfApprovedPaths, d.PathsChecked)
			if d.PeerLookupNote != "" {
				fmt.Fprintf(&b, "- Note: %s\n", d.PeerLookupNote)
			}
		} else if d.SelfApprovedPaths > 0 {
			fmt.Fprintf(&b, "- Status: **waiting for OWNERS approval** (%d of %d paths uncovered, %d self-approved by author %s)\n", len(d.Uncovered), d.PathsChecked, d.SelfApprovedPaths, formatInlineCode(d.SelfApprovedBy))
		} else {
			fmt.Fprintf(&b, "- Status: **waiting for OWNERS approval** (%d of %d paths uncovered)\n", len(d.Uncovered), d.PathsChecked)
		}

		if len(d.ValidApprovals) > 0 {
			parts := make([]string, 0, len(d.ValidApprovals))
			for _, a := range d.ValidApprovals {
				parts = append(parts, fmt.Sprintf("`%s` (review %d)", a.Login, a.ReviewID))
			}
			fmt.Fprintf(&b, "- Valid approvals: %s\n", strings.Join(parts, ", "))
		} else {
			b.WriteString("- Valid approvals: none\n")
		}

		if len(d.Uncovered) > 0 {
			b.WriteString("\nUncovered paths:\n")
			limit := len(d.Uncovered)
			if limit > 30 {
				limit = 30
			}
			for _, u := range d.Uncovered[:limit] {
				if u.SelfApprovalBlocked {
					fmt.Fprintf(&b, "- %s: requires one of %s (OWNERS and .github/ paths cannot be self-approved)\n", formatInlineCode(u.Path), formatHandles(u.Approvers))
				} else {
					fmt.Fprintf(&b, "- %s: requires one of %s\n", formatInlineCode(u.Path), formatHandles(u.Approvers))
				}
			}
			if len(d.Uncovered) > limit {
				fmt.Fprintf(&b, "- ... and %d more uncovered paths\n", len(d.Uncovered)-limit)
			}
		}

		if len(d.SkippedReviews) > 0 {
			b.WriteString("\nIgnored reviews:\n")
			for _, s := range d.SkippedReviews {
				fmt.Fprintf(&b, "- `%s` (review %d): %s\n", s.Login, s.ReviewID, s.Reason)
			}
		}
	}

	if groupByBase {
		for base, ok := range approvedByBase {
			if !ok || heldByBase[base] || failedByBase[base] {
				allApproved = false
				break
			}
		}
	}

	title := "All changed paths approved by OWNERS"
	if !allApproved {
		title = "Waiting for OWNERS approval"
		if anyValidationFailed {
			title = "Invalid OWNERS file"
		} else if len(decisions) == 1 && decisions[0].Held {
			title = "Blocked by hold label"
		}
	}
	return &Result{
		TargetSHA:        targetSHA,
		Approved:         allApproved,
		ValidationFailed: anyValidationFailed,
		Title:            title,
		Summary:          formatSummaryWithFooter(b.String(), docsGuideFooter),
		Decisions:        decisions,
	}
}

func validateDetailsURL(raw string) error {
	if raw == "" {
		return nil
	}
	for _, r := range raw {
		if unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return fmt.Errorf("invalid details-url %q: must not contain whitespace or control characters", raw)
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return fmt.Errorf("invalid details-url %q: must be an https URL without userinfo", raw)
	}
	return nil
}

func formatSummaryWithFooter(body, footer string) string {
	if footer == "" {
		return truncateSummary(body)
	}
	if len(body)+len(footer) <= maxCheckSummaryBytes {
		return body + footer
	}
	suffix := summaryTruncSuffix + "\n" + footer
	limit := maxCheckSummaryBytes - len(suffix)
	if limit < 0 {
		return truncateSummary(body)
	}
	cut := 0
	for i := range body {
		if i > limit {
			break
		}
		cut = i
	}
	return body[:cut] + suffix
}

func truncateSummary(s string) string {
	if len(s) <= maxCheckSummaryBytes {
		return s
	}
	return truncateUTF8(s, maxCheckSummaryBytes-len(summaryTruncSuffix)) + summaryTruncSuffix
}

func truncateUTF8(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if len(s) <= limit {
		return s
	}
	cut := 0
	for i := range s {
		if i > limit {
			break
		}
		cut = i
	}
	return s[:cut]
}

func formatHandles(handles []string) string {
	if len(handles) == 0 {
		return "(none)"
	}
	out := make([]string, len(handles))
	for i, h := range handles {
		out[i] = "`" + h + "`"
	}
	return strings.Join(out, ", ")
}

// formatInlineCode renders s as a single-line CommonMark code span safe against backtick,
// newline, and bidi/control character injection.
func formatInlineCode(s string) string {
	var clean strings.Builder
	clean.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\n':
			clean.WriteString(`\n`)
		case r == '\r':
			clean.WriteString(`\r`)
		case r == '\t':
			clean.WriteString(`\t`)
		case unicode.IsControl(r) || unicode.Is(unicode.Cf, r):
			fmt.Fprintf(&clean, `\u%04x`, r)
		default:
			clean.WriteRune(r)
		}
	}
	sanitized := clean.String()
	maxTicks, curTicks := 0, 0
	for _, r := range sanitized {
		if r == '`' {
			curTicks++
			if curTicks > maxTicks {
				maxTicks = curTicks
			}
		} else {
			curTicks = 0
		}
	}
	fence := strings.Repeat("`", maxTicks+1)
	if len(sanitized) > 0 && (sanitized[0] == '`' || sanitized[len(sanitized)-1] == '`' || (sanitized[0] == ' ' && sanitized[len(sanitized)-1] == ' ')) {
		return fence + " " + sanitized + " " + fence
	}
	return fence + sanitized + fence
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
