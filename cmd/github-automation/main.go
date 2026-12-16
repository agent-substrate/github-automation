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

// Command github-automation runs PR gate, /retest, OWNERS check, and merge-queue automation
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	gh "github.com/agent-substrate/github-automation/internal/github"
	"github.com/agent-substrate/github-automation/internal/label"
	"github.com/agent-substrate/github-automation/internal/mergequeue"
	"github.com/agent-substrate/github-automation/internal/ownerscheck"
	"github.com/agent-substrate/github-automation/internal/prgate"
	"github.com/agent-substrate/github-automation/internal/retest"
	"github.com/agent-substrate/github-automation/internal/runnerconfig"
)

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "Failed: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		printUsage(stderr)
		return errors.New("missing subcommand")
	}
	switch args[0] {
	case "pr-gate":
		return runPRGate(ctx, args[1:], stdout, stderr)
	case "retest":
		return runRetest(ctx, args[1:], stdout, stderr)
	case "label":
		return runLabel(ctx, args[1:], stdout, stderr)
	case "hold":
		return runHold(ctx, args[1:], stdout, stderr)
	case "owners-check":
		return runOwnersCheck(ctx, args[1:], stdout, stderr)
	case "merge-queue":
		return runMergeQueue(ctx, args[1:], stdout, stderr)
	case "runner-config":
		return runRunnerConfig(ctx, args[1:], stdout, stderr)
	case "-h", "--help", "help":
		printUsage(stdout)
		return nil
	default:
		printUsage(stderr)
		return fmt.Errorf("unknown subcommand %q", args[0])
	}
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: github-automation <subcommand> [flags]")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Subcommands:")
	fmt.Fprintln(w, "  pr-gate       enforce ready-for-pr issue gate on a pull request")
	fmt.Fprintln(w, "  retest        handle /retest and /ok-to-test slash commands on a PR comment")
	fmt.Fprintln(w, "  label         handle /label and /remove-label slash commands on an issue or PR comment")
	fmt.Fprintln(w, "  hold          handle /hold and /hold cancel slash commands on a PR comment")
	fmt.Fprintln(w, "  owners-check  evaluate OWNERS approvals for a PR, head SHA, or merge group")
	fmt.Fprintln(w, "  merge-queue    enqueue approved PRs, handle /enqueue comments, or dequeue held/unapproved PRs")
	fmt.Fprintln(w, "  runner-config  validate repos.json and resolve automation-runner workflow inputs")
}

// eventPayload captures the subset of GitHub Actions webhook payloads we read from GITHUB_EVENT_PATH.
// Reading directly from the event file avoids passing untrusted comment/PR text through a shell.
type eventPayload struct {
	Action      string `json:"action"`
	Before      string `json:"before"`
	PullRequest *struct {
		Number int `json:"number"`
		Head   struct {
			SHA string `json:"sha"`
		} `json:"head"`
		Base struct {
			Ref string `json:"ref"`
		} `json:"base"`
	} `json:"pull_request"`
	Issue *struct {
		Number      int             `json:"number"`
		PullRequest json.RawMessage `json:"pull_request"`
	} `json:"issue"`
	Comment *struct {
		ID        int64   `json:"id"`
		Body      string  `json:"body"`
		CreatedAt string  `json:"created_at"`
		UpdatedAt string  `json:"updated_at"`
		User      gh.User `json:"user"`
	} `json:"comment"`
	WorkflowRun *struct {
		HeadSHA string `json:"head_sha"`
	} `json:"workflow_run"`
	MergeGroup *struct {
		BaseRef string `json:"base_ref"`
		HeadSHA string `json:"head_sha"`
	} `json:"merge_group"`
}

func loadEventPayload(path string) (*eventPayload, error) {
	if path == "" {
		return &eventPayload{}, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read event file %q: %w", path, err)
	}
	var ev eventPayload
	if err := json.Unmarshal(b, &ev); err != nil {
		return nil, fmt.Errorf("failed to parse event file %q: %w", path, err)
	}
	return &ev, nil
}

func splitRepo(repo string) (string, string, error) {
	owner, name, ok := strings.Cut(strings.TrimSpace(repo), "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return "", "", fmt.Errorf("invalid repo %q, expected owner/repo", repo)
	}
	return owner, name, nil
}

func envRunID() int64 {
	v := strings.TrimSpace(os.Getenv("GITHUB_RUN_ID"))
	if v == "" {
		return 0
	}
	id, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0
	}
	return id
}

func splitCSV(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	var out []string
	for _, p := range strings.Split(s, ",") {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func splitCSVOrEmpty(s string) []string {
	out := splitCSV(s)
	if out == nil {
		return []string{}
	}
	return out
}

func newGitHubClient() (*gh.Client, error) {
	var opts []gh.Option
	if u := strings.TrimSpace(os.Getenv("GITHUB_API_URL")); u != "" {
		if err := gh.ValidateEndpointURL(u); err != nil {
			return nil, fmt.Errorf("invalid GITHUB_API_URL: %w", err)
		}
		opts = append(opts, gh.WithBaseURL(u))
	}
	if u := strings.TrimSpace(os.Getenv("GITHUB_GRAPHQL_URL")); u != "" {
		if err := gh.ValidateEndpointURL(u); err != nil {
			return nil, fmt.Errorf("invalid GITHUB_GRAPHQL_URL: %w", err)
		}
		opts = append(opts, gh.WithGraphQLURL(u))
	}
	return gh.NewClient(os.Getenv("GITHUB_TOKEN"), opts...), nil
}

func runPRGate(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("pr-gate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	repoFlag := fs.String("repo", os.Getenv("GITHUB_REPOSITORY"), "target owner/repo")
	eventPath := fs.String("event-path", os.Getenv("GITHUB_EVENT_PATH"), "path to GitHub Actions event JSON")
	prNum := fs.Int("pr", 0, "pull request number")
	defaultBranch := fs.String("default-branch", prgate.DefaultBranch, "default branch for OWNERS and cherry-pick validation")
	requiredLabel := fs.String("required-label", prgate.DefaultRequiredLabel, "label required on linked open issue")
	exemptLabels := fs.String("exempt-labels", prgate.DefaultExemptLabel, "comma-separated PR labels exempt from issue gate")
	exemptRootOwners := fs.Bool("exempt-root-owners", true, "exempt root OWNERS approvers from issue gate")
	localOwnersDir := fs.String("local-owners-dir", "", "local directory with OWNERS files (allowed only with --dry-run=true)")
	dryRun := fs.Bool("dry-run", true, "report without closing PR or cancelling CI")
	postComment := fs.Bool("comment", true, "post or update explanatory comment on failing PR")
	runID := fs.Int64("current-run-id", envRunID(), "current Actions run ID to exclude from cancellation")
	if err := fs.Parse(args); err != nil {
		return err
	}

	owner, repo, err := splitRepo(*repoFlag)
	if err != nil {
		return err
	}
	ev, err := loadEventPayload(*eventPath)
	if err != nil {
		return err
	}
	if *prNum == 0 && ev.PullRequest != nil {
		*prNum = ev.PullRequest.Number
	}
	if *prNum <= 0 {
		return errors.New("pull request number is required via --pr or event payload")
	}

	client, err := newGitHubClient()
	if err != nil {
		return err
	}
	res, err := prgate.Run(ctx, client, prgate.Options{
		Owner:            owner,
		Repo:             repo,
		PRNumber:         *prNum,
		DefaultBranch:    *defaultBranch,
		RequiredLabel:    *requiredLabel,
		ExemptLabels:     splitCSV(*exemptLabels),
		ExemptRootOwners: *exemptRootOwners,
		LocalOwnersDir:   *localOwnersDir,
		DryRun:           *dryRun,
		PostComment:      *postComment,
		CurrentRunID:     *runID,
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "PR #%d: allowed=%v closed=%v commented=%v cancelled=%v (%s)\n",
		*prNum, res.Allowed, res.Closed, res.Commented, res.CancelledRunIDs, res.Reason)
	return nil
}

func runRetest(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("retest", flag.ContinueOnError)
	fs.SetOutput(stderr)
	repoFlag := fs.String("repo", os.Getenv("GITHUB_REPOSITORY"), "target owner/repo")
	eventPath := fs.String("event-path", os.Getenv("GITHUB_EVENT_PATH"), "path to GitHub Actions event JSON")
	prNum := fs.Int("pr", 0, "pull request number")
	commentAuthor := fs.String("author", "", "comment author login")
	commentAuthorID := fs.Int64("author-id", 0, "comment author numeric user ID")
	commentBody := fs.String("body", "", "comment body text")
	commentCreatedAt := fs.String("comment-created-at", "", "RFC3339 timestamp when the comment was created")
	defaultBranch := fs.String("default-branch", retest.DefaultBranch, "default branch for OWNERS lookup")
	excluded := fs.String("exclude-workflows", strings.Join(retest.DefaultExcludedWorkflows, ","), "comma-separated workflow filenames/names to never rerun")
	dryRun := fs.Bool("dry-run", false, "evaluate without rerunning or approving jobs")
	runID := fs.Int64("current-run-id", envRunID(), "current Actions run ID to exclude from rerun")
	if err := fs.Parse(args); err != nil {
		return err
	}

	owner, repo, err := splitRepo(*repoFlag)
	if err != nil {
		return err
	}
	ev, err := loadEventPayload(*eventPath)
	if err != nil {
		return err
	}
	if ev.Comment != nil || ev.Issue != nil || strings.EqualFold(os.Getenv("GITHUB_EVENT_NAME"), "issue_comment") {
		if ev.Action != "" && ev.Action != "created" {
			fmt.Fprintf(stdout, "Ignoring issue_comment action %q.\n", ev.Action)
			return nil
		}
	}
	var authorType string
	if *prNum == 0 && ev.Issue != nil {
		trimmed := strings.TrimSpace(string(ev.Issue.PullRequest))
		if trimmed == "" || trimmed == "null" {
			fmt.Fprintln(stdout, "Ignoring issue comment (not a pull request).")
			return nil
		}
		*prNum = ev.Issue.Number
	}
	if ev.Comment != nil {
		if *commentAuthor == "" {
			*commentAuthor = ev.Comment.User.Login
		}
		if *commentAuthorID == 0 {
			*commentAuthorID = ev.Comment.User.ID
		}
		authorType = ev.Comment.User.Type
		if *commentBody == "" {
			*commentBody = ev.Comment.Body
		}
		if *commentCreatedAt == "" {
			*commentCreatedAt = ev.Comment.CreatedAt
		}
	}
	if *prNum <= 0 {
		return errors.New("pull request number is required via --pr or issue_comment event")
	}
	var parsedCreatedAt time.Time
	if strings.TrimSpace(*commentCreatedAt) != "" {
		parsedCreatedAt, err = time.Parse(time.RFC3339Nano, strings.TrimSpace(*commentCreatedAt))
		if err != nil {
			return fmt.Errorf("invalid comment-created-at %q: %w", *commentCreatedAt, err)
		}
	}

	client, err := newGitHubClient()
	if err != nil {
		return err
	}
	res, err := retest.Run(ctx, client, retest.Options{
		Owner:             owner,
		Repo:              repo,
		PRNumber:          *prNum,
		CommentAuthor:     *commentAuthor,
		CommentAuthorID:   *commentAuthorID,
		CommentAuthorType: authorType,
		CommentBody:       *commentBody,
		CommentCreatedAt:  parsedCreatedAt,
		DefaultBranch:     *defaultBranch,
		ExcludedWorkflows: splitCSV(*excluded),
		CurrentRunID:      *runID,
		DryRun:            *dryRun,
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "PR #%d: authorized=%v rerun=%v approved=%v skipped=%q\n",
		*prNum, res.Authorized, res.RerunIDs, res.ApprovedIDs, res.SkippedCause)
	return nil
}

func runLabel(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("label", flag.ContinueOnError)
	fs.SetOutput(stderr)
	repoFlag := fs.String("repo", os.Getenv("GITHUB_REPOSITORY"), "target owner/repo")
	eventPath := fs.String("event-path", os.Getenv("GITHUB_EVENT_PATH"), "path to GitHub Actions event JSON")
	issueNum := fs.Int("issue", 0, "issue or pull request number")
	commentAuthor := fs.String("author", "", "comment author login")
	commentBody := fs.String("body", "", "comment body text")
	defaultBranch := fs.String("default-branch", label.DefaultBranch, "default branch for OWNERS lookup")
	extraDeniedLabels := fs.String("extra-denied-labels", "", "comma-separated extra labels never allowed via /label (added to built-in denied labels)")
	approverLabels := fs.String("approver-labels", strings.Join(label.DefaultApproverLabels, ","), "comma-separated labels requiring an OWNERS approver")
	rootOwnerLabels := fs.String("root-owner-labels", "", "comma-separated labels requiring a root OWNERS approver")
	dryRun := fs.Bool("dry-run", false, "evaluate without adding or removing labels")
	if err := fs.Parse(args); err != nil {
		return err
	}

	owner, repo, err := splitRepo(*repoFlag)
	if err != nil {
		return err
	}
	ev, err := loadEventPayload(*eventPath)
	if err != nil {
		return err
	}
	if ev.Comment != nil || ev.Issue != nil || strings.EqualFold(os.Getenv("GITHUB_EVENT_NAME"), "issue_comment") {
		if ev.Action != "" && ev.Action != "created" {
			fmt.Fprintf(stdout, "Ignoring issue_comment action %q.\n", ev.Action)
			return nil
		}
	}
	var authorType string
	if *issueNum == 0 && ev.Issue != nil {
		*issueNum = ev.Issue.Number
	}
	if ev.Comment != nil {
		if *commentAuthor == "" {
			*commentAuthor = ev.Comment.User.Login
		}
		authorType = ev.Comment.User.Type
		if *commentBody == "" {
			*commentBody = ev.Comment.Body
		}
	}
	if *issueNum <= 0 {
		return errors.New("issue number is required via --issue or issue_comment event")
	}

	client, err := newGitHubClient()
	if err != nil {
		return err
	}
	res, err := label.Run(ctx, client, label.Options{
		Owner:             owner,
		Repo:              repo,
		IssueNumber:       *issueNum,
		CommentAuthor:     *commentAuthor,
		CommentAuthorType: authorType,
		CommentBody:       *commentBody,
		DefaultBranch:     *defaultBranch,
		ExtraDeniedLabels: splitCSVOrEmpty(*extraDeniedLabels),
		ApproverLabels:    splitCSVOrEmpty(*approverLabels),
		RootOwnerLabels:   splitCSVOrEmpty(*rootOwnerLabels),
		DryRun:            *dryRun,
	})
	if res != nil {
		fmt.Fprintf(stdout, "#%d: authorized=%v added=%v removed=%v denied=%v unknown=%v skipped=%q\n",
			*issueNum, res.Authorized, res.Added, res.Removed, res.Denied, res.Unknown, res.SkippedCause)
	}
	if err != nil {
		return err
	}
	return nil
}

func runHold(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("hold", flag.ContinueOnError)
	fs.SetOutput(stderr)
	repoFlag := fs.String("repo", os.Getenv("GITHUB_REPOSITORY"), "target owner/repo")
	eventPath := fs.String("event-path", os.Getenv("GITHUB_EVENT_PATH"), "path to GitHub Actions event JSON")
	prNum := fs.Int("pr", 0, "pull request number")
	commentID := fs.Int64("comment-id", 0, "issue comment ID to fetch live (requires --pr)")
	defaultBranch := fs.String("default-branch", label.DefaultBranch, "default branch for OWNERS lookup")
	holdLabel := fs.String("hold-label", label.DefaultHoldLabel, "label toggled by /hold and /hold cancel")
	maxHoldAge := fs.Duration("max-hold-age", label.DefaultMaxHoldAge, "maximum comment age accepted for /hold")
	maxCancelAge := fs.Duration("max-cancel-age", label.DefaultMaxHoldCancelAge, "maximum comment age accepted for /hold cancel")
	ghOutput := fs.String("github-output", "", "optional path to append GITHUB_OUTPUT lines")
	dryRun := fs.Bool("dry-run", false, "evaluate without adding or removing the hold label")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*defaultBranch) == "" {
		return errors.New("default-branch must not be empty")
	}
	if *commentID < 0 {
		return errors.New("comment-id must be positive")
	}
	if *maxHoldAge <= 0 {
		return errors.New("max-hold-age must be positive")
	}
	if *maxCancelAge <= 0 {
		return errors.New("max-cancel-age must be positive")
	}

	owner, repo, err := splitRepo(*repoFlag)
	if err != nil {
		return err
	}
	ev, err := loadEventPayload(*eventPath)
	if err != nil {
		return err
	}
	eventName := strings.TrimSpace(os.Getenv("GITHUB_EVENT_NAME"))
	if *commentID > 0 {
		if *prNum <= 0 {
			return errors.New("comment-id requires --pr")
		}
		if eventName == "issue_comment" || ev.Comment != nil {
			return errors.New("comment-id cannot be combined with an issue_comment event payload")
		}
	}

	var (
		resolvedID   int64
		author       string
		authorType   string
		body         string
		rawCreatedAt string
		rawUpdatedAt string
	)
	if *commentID == 0 {
		if ev.Issue == nil {
			return errors.New("issue_comment event payload is missing issue")
		}
		trimmed := strings.TrimSpace(string(ev.Issue.PullRequest))
		if trimmed == "" || trimmed == "null" {
			fmt.Fprintln(stdout, "Ignoring issue comment (not a pull request).")
			return nil
		}
		if ev.Comment == nil {
			return errors.New("issue_comment event payload is missing comment")
		}
		if ev.Action != "" && ev.Action != "created" {
			fmt.Fprintf(stdout, "Ignoring issue_comment action %q.\n", ev.Action)
			return nil
		}
		if *prNum == 0 {
			*prNum = ev.Issue.Number
		}
		resolvedID = ev.Comment.ID
		author = ev.Comment.User.Login
		authorType = ev.Comment.User.Type
		body = ev.Comment.Body
		rawCreatedAt = ev.Comment.CreatedAt
		rawUpdatedAt = ev.Comment.UpdatedAt
	}

	client, err := newGitHubClient()
	if err != nil {
		return err
	}
	if *commentID > 0 {
		if err := verifyTargetRepo(ctx, client, owner, repo); err != nil {
			return err
		}
		cm, err := client.GetIssueComment(ctx, owner, repo, *commentID)
		if err != nil {
			return fmt.Errorf("failed to fetch comment %d: %w", *commentID, err)
		}
		if !commentMatchesIssue(cm.IssueURL, owner, repo, *prNum) {
			return fmt.Errorf("comment %d issue_url %q does not match %s/%s#%d", *commentID, cm.IssueURL, owner, repo, *prNum)
		}
		resolvedID = cm.ID
		author = cm.User.Login
		authorType = cm.User.Type
		body = cm.Body
		rawCreatedAt = cm.CreatedAt
		rawUpdatedAt = cm.UpdatedAt
	}
	if *prNum <= 0 {
		return errors.New("pull request number is required via --pr or issue_comment event")
	}

	var parsedCreatedAt, parsedUpdatedAt time.Time
	if strings.TrimSpace(rawCreatedAt) != "" {
		parsedCreatedAt, err = time.Parse(time.RFC3339Nano, strings.TrimSpace(rawCreatedAt))
		if err != nil {
			return fmt.Errorf("invalid comment created_at %q: %w", rawCreatedAt, err)
		}
	}
	if strings.TrimSpace(rawUpdatedAt) != "" {
		parsedUpdatedAt, err = time.Parse(time.RFC3339Nano, strings.TrimSpace(rawUpdatedAt))
		if err != nil {
			return fmt.Errorf("invalid comment updated_at %q: %w", rawUpdatedAt, err)
		}
	}

	res, err := label.RunHold(ctx, client, label.HoldOptions{
		Owner:             owner,
		Repo:              repo,
		PRNumber:          *prNum,
		CommentID:         resolvedID,
		CommentAuthor:     author,
		CommentAuthorType: authorType,
		CommentBody:       body,
		CommentCreatedAt:  parsedCreatedAt,
		CommentUpdatedAt:  parsedUpdatedAt,
		MaxHoldAge:        *maxHoldAge,
		MaxCancelAge:      *maxCancelAge,
		DefaultBranch:     *defaultBranch,
		HoldLabel:         *holdLabel,
		DryRun:            *dryRun,
	})
	if err != nil {
		return err
	}
	hasEnqueue := mergequeue.HasEnqueueCommand(body) &&
		!strings.EqualFold(authorType, "Bot") &&
		!strings.HasSuffix(strings.ToLower(author), "[bot]")
	outSHA := ""
	outConcKey := ""
	if res.Reconcile && res.HeadSHA != "" {
		outSHA = res.HeadSHA
		outConcKey = strings.ToLower(repo) + "-" + strings.ToLower(res.HeadSHA)
	}
	fmt.Fprintf(stdout, "PR #%d: action=%q authorized=%v changed=%v reconcile=%v head_sha=%q has_enqueue=%v skipped=%q\n",
		*prNum, res.Action, res.Authorized, res.Changed, res.Reconcile, outSHA, hasEnqueue, res.SkippedCause)
	if *ghOutput != "" {
		if err := writeOutputPairs(*ghOutput, stdout, [][2]string{
			{"changed", strconv.FormatBool(res.Changed)},
			{"reconcile", strconv.FormatBool(res.Reconcile)},
			{"head_sha", outSHA},
			{"concurrency_key", outConcKey},
			{"has_enqueue", strconv.FormatBool(hasEnqueue)},
		}); err != nil {
			return err
		}
	}
	return nil
}

func runOwnersCheck(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("owners-check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	repoFlag := fs.String("repo", os.Getenv("GITHUB_REPOSITORY"), "target owner/repo")
	eventPath := fs.String("event-path", os.Getenv("GITHUB_EVENT_PATH"), "path to GitHub Actions event JSON")
	prNum := fs.Int("pr", 0, "pull request number")
	headSHA := fs.String("head-sha", "", "PR head commit SHA (resolves all matching open PRs)")
	baseRef := fs.String("base-ref", "", "merge group target branch ref")
	branches := fs.String("branches", "", "comma-separated path.Match branch patterns with optional ! exclusions (* does not cross /); required unless --dry-run is true")
	mgHead := fs.String("merge-group-head", "", "merge_group head SHA")
	sweep := fs.Bool("sweep", false, "re-evaluate recently updated open PRs")
	sweepSince := fs.Duration("since", 30*time.Minute, "lookback window for --sweep")
	localOwnersDir := fs.String("local-owners-dir", "", "local directory with OWNERS files (allowed only with --dry-run=true)")
	checkName := fs.String("check-name", ownerscheck.DefaultCheckName, "GitHub Check Run context name")
	detailsURL := fs.String("details-url", "", "optional https URL attached to published Check Runs as details_url")
	ownersAppID := fs.Int64("owners-app-id", 0, "GitHub App ID of substrate-owners-bot (required with --sweep unless --dry-run is true)")
	holdLabel := fs.String("hold-label", ownerscheck.DefaultHoldLabel, "label that blocks OWNERS approval")
	dryRun := fs.Bool("dry-run", false, "evaluate without publishing a Check Run")
	if err := fs.Parse(args); err != nil {
		return err
	}
	branchesSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "branches" {
			branchesSet = true
		}
	})
	if (!*dryRun || branchesSet) && strings.TrimSpace(*branches) == "" {
		return errors.New("branches must not be empty")
	}

	owner, repo, err := splitRepo(*repoFlag)
	if err != nil {
		return err
	}
	client, err := newGitHubClient()
	if err != nil {
		return err
	}
	if err := verifyTargetRepo(ctx, client, owner, repo); err != nil {
		return err
	}
	opts := ownerscheck.Options{
		Owner:          owner,
		Repo:           repo,
		CheckName:      *checkName,
		DetailsURL:     strings.TrimSpace(*detailsURL),
		OwnersAppID:    *ownersAppID,
		HoldLabel:      *holdLabel,
		ManagedBases:   ownerscheck.SplitBranchPatterns(*branches),
		LocalOwnersDir: *localOwnersDir,
		DryRun:         *dryRun,
	}

	if *sweep {
		results, err := ownerscheck.RunSweep(ctx, client, opts, *sweepSince)
		for _, res := range results {
			fmt.Fprintf(stdout, "SHA %s: approved=%v published=%v (%s)\n", res.TargetSHA, res.Approved, res.Published, res.Title)
		}
		return err
	}

	ev, err := loadEventPayload(*eventPath)
	if err != nil {
		return err
	}
	if *mgHead == "" && ev.MergeGroup != nil {
		*mgHead = ev.MergeGroup.HeadSHA
		if *baseRef == "" {
			*baseRef = ev.MergeGroup.BaseRef
		}
	}
	if *mgHead == "" && *prNum == 0 && *headSHA == "" {
		switch {
		case ev.PullRequest != nil && ev.PullRequest.Number > 0:
			*prNum = ev.PullRequest.Number
			*headSHA = ev.PullRequest.Head.SHA
		case ev.WorkflowRun != nil && ev.WorkflowRun.HeadSHA != "":
			*headSHA = ev.WorkflowRun.HeadSHA
		}
	}

	opts.PRNumber = *prNum
	opts.HeadSHA = *headSHA
	opts.BaseRef = *baseRef
	opts.MergeGroupHead = *mgHead

	printOwnersResult := func(res *ownerscheck.Result) {
		if res.SkippedNoPR {
			fmt.Fprintf(stdout, "Skipped (%s)\n", res.Title)
			return
		}
		fmt.Fprintf(stdout, "SHA %s: approved=%v published=%v (%s)\n\n%s", res.TargetSHA, res.Approved, res.Published, res.Title, res.Summary)
	}

	res, err := ownerscheck.Run(ctx, client, opts)
	if err == nil {
		printOwnersResult(res)
	}
	// re-evaluate the prior head SHA on synchronize so open siblings sharing it are updated
	if *mgHead == "" && ev.PullRequest != nil && ev.Action == "synchronize" && ev.Before != "" && !strings.EqualFold(ev.Before, *headSHA) {
		prevOpts := opts
		prevOpts.PRNumber = 0
		prevOpts.HeadSHA = ev.Before
		prevRes, prevErr := ownerscheck.Run(ctx, client, prevOpts)
		if prevErr == nil {
			printOwnersResult(prevRes)
		}
		err = errors.Join(err, prevErr)
	}
	return err
}

func runMergeQueue(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("merge-queue", flag.ContinueOnError)
	fs.SetOutput(stderr)
	repoFlag := fs.String("repo", os.Getenv("GITHUB_REPOSITORY"), "target owner/repo")
	eventPath := fs.String("event-path", os.Getenv("GITHUB_EVENT_PATH"), "path to GitHub Actions event JSON")
	prNum := fs.Int("pr", 0, "pull request number")
	commentID := fs.Int64("comment-id", 0, "issue comment ID to fetch live for /enqueue authorization (requires --pr)")
	headSHA := fs.String("head-sha", "", "PR head commit SHA (resolves all matching open PRs)")
	defaultBranch := fs.String("default-branch", mergequeue.DefaultBranch, "default branch for /enqueue OWNERS authorization")
	branches := fs.String("branches", "main", "comma-separated path.Match branch patterns with optional ! exclusions (* does not cross /)")
	checkName := fs.String("check-name", mergequeue.DefaultCheckName, "OWNERS Check Run name required before enqueuing")
	ownersAppID := fs.Int64("owners-app-id", 0, "GitHub App ID of substrate-owners-bot (required, must be > 0)")
	holdLabel := fs.String("hold-label", mergequeue.DefaultHoldLabel, "label that dequeues PRs")
	autoMerge := fs.Bool("auto-merge", false, "use enablePullRequestAutoMerge instead of direct enqueuePullRequest")
	mergeMethod := fs.String("merge-method", "SQUASH", "merge method for --auto-merge (SQUASH, MERGE, REBASE)")
	forceDequeue := fs.Bool("dequeue", false, "force dequeue regardless of check state")
	sweepQueued := fs.Bool("sweep-queued", false, "dequeue ineligible PRs currently in managed merge queues without enqueuing")
	enqueue := fs.Bool("enqueue", true, "enable merge-queue automation (set false for observe-only soak mode, skipping enqueue and dequeue unless --dequeue is set)")
	dryRun := fs.Bool("dry-run", false, "evaluate without calling enqueuePullRequest/dequeuePullRequest")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*defaultBranch) == "" {
		return errors.New("default-branch must not be empty")
	}
	if strings.TrimSpace(*branches) == "" {
		return errors.New("branches must not be empty")
	}

	owner, repo, err := splitRepo(*repoFlag)
	if err != nil {
		return err
	}
	ev, err := loadEventPayload(*eventPath)
	if err != nil {
		return err
	}
	var commentCtx *mergequeue.CommentContext
	eventName := strings.TrimSpace(os.Getenv("GITHUB_EVENT_NAME"))
	if *commentID < 0 {
		return errors.New("comment-id must be positive")
	}
	if *sweepQueued && (*prNum != 0 || *headSHA != "" || *commentID != 0 || *forceDequeue || eventName == "issue_comment" || ev.Comment != nil) {
		return errors.New("sweep-queued cannot be combined with pr, head-sha, comment-id, dequeue, or an issue_comment event payload")
	}
	if *commentID > 0 {
		if *prNum <= 0 {
			return errors.New("comment-id requires --pr")
		}
		if *headSHA != "" {
			return errors.New("comment-id cannot be combined with --head-sha")
		}
		if *forceDequeue {
			return errors.New("comment-id cannot be combined with --dequeue")
		}
		if eventName == "issue_comment" || ev.Comment != nil {
			return errors.New("comment-id cannot be combined with an issue_comment event payload")
		}
	}
	if *commentID == 0 && (eventName == "issue_comment" || ev.Comment != nil) {
		if ev.Issue == nil {
			return errors.New("issue_comment event payload is missing issue")
		}
		trimmed := strings.TrimSpace(string(ev.Issue.PullRequest))
		if trimmed == "" || trimmed == "null" {
			fmt.Fprintln(stdout, "Ignoring issue comment (not a pull request).")
			return nil
		}
		if ev.Comment == nil {
			return errors.New("issue_comment event payload is missing comment")
		}
		if ev.Action != "created" {
			fmt.Fprintf(stdout, "Ignoring issue_comment action %q.\n", ev.Action)
			return nil
		}
		if *prNum == 0 {
			*prNum = ev.Issue.Number
		}
		commentCtx = &mergequeue.CommentContext{
			Author:     ev.Comment.User.Login,
			AuthorType: ev.Comment.User.Type,
			Body:       ev.Comment.Body,
		}
	}
	if !*sweepQueued && *prNum == 0 && *headSHA == "" {
		switch {
		case ev.PullRequest != nil && ev.PullRequest.Number > 0:
			*prNum = ev.PullRequest.Number
		case ev.WorkflowRun != nil && ev.WorkflowRun.HeadSHA != "":
			*headSHA = ev.WorkflowRun.HeadSHA
		}
	}

	client, err := newGitHubClient()
	if err != nil {
		return err
	}
	if err := verifyTargetRepo(ctx, client, owner, repo); err != nil {
		return err
	}
	if *commentID > 0 {
		cm, err := client.GetIssueComment(ctx, owner, repo, *commentID)
		if err != nil {
			return fmt.Errorf("failed to fetch comment %d: %w", *commentID, err)
		}
		if !commentMatchesIssue(cm.IssueURL, owner, repo, *prNum) {
			return fmt.Errorf("comment %d issue_url %q does not match %s/%s#%d", *commentID, cm.IssueURL, owner, repo, *prNum)
		}
		commentCtx = &mergequeue.CommentContext{
			Author:     cm.User.Login,
			AuthorType: cm.User.Type,
			Body:       cm.Body,
		}
	}
	actions, err := mergequeue.Run(ctx, client, mergequeue.Options{
		Owner:         owner,
		Repo:          repo,
		PRNumber:      *prNum,
		HeadSHA:       *headSHA,
		DefaultBranch: *defaultBranch,
		Branches:      ownerscheck.SplitBranchPatterns(*branches),
		CheckName:     *checkName,
		OwnersAppID:   *ownersAppID,
		HoldLabel:     *holdLabel,
		AutoMerge:     *autoMerge,
		MergeMethod:   *mergeMethod,
		ForceDequeue:  *forceDequeue,
		SweepQueued:   *sweepQueued,
		NoEnqueue:     !*enqueue,
		DryRun:        *dryRun,
		Comment:       commentCtx,
	})
	for _, a := range actions {
		fmt.Fprintf(stdout, "PR #%d: %s (%s)\n", a.PRNumber, a.Action, a.Reason)
	}
	return err
}

func verifyTargetRepo(ctx context.Context, client *gh.Client, owner, repo string) error {
	meta, err := client.GetRepository(ctx, owner, repo)
	if err != nil {
		return fmt.Errorf("fetch repository metadata for %s/%s: %w", owner, repo, err)
	}
	if !strings.EqualFold(meta.Owner.Login, owner) || meta.Name != repo {
		return fmt.Errorf("repository %s/%s resolved to %s/%s", owner, repo, meta.Owner.Login, meta.Name)
	}
	if meta.Private {
		return fmt.Errorf("refusing private repository %s/%s", owner, repo)
	}
	if meta.Archived || meta.Disabled {
		return fmt.Errorf("refusing inactive repository %s/%s", owner, repo)
	}
	return nil
}

func commentMatchesIssue(issueURL, owner, repo string, prNum int) bool {
	u, err := url.Parse(strings.TrimSpace(issueURL))
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	want := fmt.Sprintf("/repos/%s/%s/issues/%d", url.PathEscape(owner), url.PathEscape(repo), prNum)
	return strings.EqualFold(u.EscapedPath(), want)
}

func runRunnerConfig(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("runner-config requires a subcommand: validate, resolve, or list")
	}
	switch args[0] {
	case "validate":
		fs := flag.NewFlagSet("runner-config validate", flag.ContinueOnError)
		fs.SetOutput(stderr)
		file := fs.String("file", "repos.json", "path to repos.json")
		selfRepo := fs.String("self-repo", "", "bare name of the automation-runner repository")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 0 {
			return errors.New("unexpected positional arguments")
		}
		_, err := runnerconfig.LoadFile(*file, *selfRepo)
		return err
	case "resolve":
		fs := flag.NewFlagSet("runner-config resolve", flag.ContinueOnError)
		fs.SetOutput(stderr)
		file := fs.String("file", "repos.json", "path to repos.json")
		selfRepo := fs.String("self-repo", "", "bare name of the automation-runner repository")
		mode := fs.String("mode", "", "dispatch mode")
		repo := fs.String("repo", "", "target bare repository name")
		headSHA := fs.String("head-sha", "", "pull request head SHA")
		pr := fs.String("pr", "", "pull request number")
		commentID := fs.String("comment-id", "", "issue comment ID")
		baseRef := fs.String("base-ref", "", "merge_group base ref")
		mgHead := fs.String("merge-group-head", "", "merge_group head SHA")
		ghOutput := fs.String("github-output", "", "path to append GITHUB_OUTPUT lines (defaults to stdout)")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 0 {
			return errors.New("unexpected positional arguments")
		}
		cfg, err := runnerconfig.LoadFile(*file, *selfRepo)
		if err != nil {
			return err
		}
		resolved, err := runnerconfig.Resolve(cfg, *selfRepo, runnerconfig.DispatchInput{
			Mode:           *mode,
			Repo:           *repo,
			HeadSHA:        *headSHA,
			PR:             *pr,
			CommentID:      *commentID,
			BaseRef:        *baseRef,
			MergeGroupHead: *mgHead,
		})
		if err != nil {
			return err
		}
		return writeOutputPairs(*ghOutput, stdout, resolved.OutputPairs())
	case "list":
		fs := flag.NewFlagSet("runner-config list", flag.ContinueOnError)
		fs.SetOutput(stderr)
		file := fs.String("file", "repos.json", "path to repos.json")
		selfRepo := fs.String("self-repo", "", "bare name of the automation-runner repository")
		owner := fs.String("owner", "", "GitHub organization owning the repositories")
		source := fs.String("source", "installation", "repository discovery source: installation or org")
		since := fs.String("since", "45m", "sweep lookback duration")
		ghOutput := fs.String("github-output", "", "path to append GITHUB_OUTPUT lines (defaults to stdout)")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 0 {
			return errors.New("unexpected positional arguments")
		}
		if err := runnerconfig.ValidateBareName(*owner); err != nil {
			return fmt.Errorf("invalid owner %q: %w", *owner, err)
		}
		if err := runnerconfig.ValidateSince(*since); err != nil {
			return fmt.Errorf("invalid since: %w", err)
		}
		cfg, err := runnerconfig.LoadFile(*file, *selfRepo)
		if err != nil {
			return err
		}
		client, err := newGitHubClient()
		if err != nil {
			return err
		}
		var discovered []gh.Repository
		switch *source {
		case "installation":
			discovered, err = client.ListInstallationRepositories(ctx, *owner)
		case "org":
			discovered, err = client.ListOrgRepositories(ctx, *owner)
		default:
			return fmt.Errorf("invalid source %q: expected installation or org", *source)
		}
		if err != nil {
			return err
		}
		candidates := make([]string, 0, len(discovered))
		idByName := make(map[string]int64, len(discovered))
		for _, r := range discovered {
			candidates = append(candidates, r.Name)
			idByName[r.Name] = r.ID
		}
		selected, err := runnerconfig.SelectRepos(cfg, *selfRepo, candidates)
		if err != nil {
			return err
		}
		if *source == "org" {
			if err := runnerconfig.VerifyConfiguredReposPresent(cfg, candidates); err != nil {
				return err
			}
		}
		ids := make([]int64, 0, len(selected))
		for _, name := range selected {
			id := idByName[name]
			if id <= 0 {
				return fmt.Errorf("repository %q is missing a positive numeric ID", name)
			}
			ids = append(ids, id)
		}
		encodedRepos, err := json.Marshal(selected)
		if err != nil {
			return err
		}
		encodedIDs, err := json.Marshal(ids)
		if err != nil {
			return err
		}
		return writeOutputPairs(*ghOutput, stdout, [][2]string{
			{"repos", string(encodedRepos)},
			{"repo_ids", string(encodedIDs)},
			{"since", *since},
		})
	default:
		return fmt.Errorf("unknown runner-config subcommand %q", args[0])
	}
}

func writeOutputPairs(path string, stdout io.Writer, pairs [][2]string) error {
	if path == "" {
		return runnerconfig.WriteGitHubOutput(stdout, pairs)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("open github-output %q: %w", path, err)
	}
	writeErr := runnerconfig.WriteGitHubOutput(f, pairs)
	closeErr := f.Close()
	return errors.Join(writeErr, closeErr)
}
