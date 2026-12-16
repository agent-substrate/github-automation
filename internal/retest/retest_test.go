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

package retest

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	gh "github.com/agent-substrate/github-automation/internal/github"
)

func TestParseCommands(t *testing.T) {
	tests := []struct {
		name string
		body string
		want Commands
	}{
		{
			name: "retest alone",
			body: "/retest\n",
			want: Commands{Retest: true},
		},
		{
			name: "ok-to-test alone",
			body: "/ok-to-test",
			want: Commands{OkToTest: true},
		},
		{
			name: "ignores quotes and code fences",
			body: "> /retest\n```\n/ok-to-test\n```\nnormal text",
			want: Commands{},
		},
		{
			name: "ignores /retest with extra args",
			body: "/retest-something",
			want: Commands{},
		},
		{
			name: "ignores html comments and mismatched code fences",
			body: "<!-- /retest -->\n````\n```\n/ok-to-test\n````\n```\n~~~\n/retest\n```\n<!--\n/ok-to-test\n-->",
			want: Commands{},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseCommands(tc.body)
			if got != tc.want {
				t.Errorf("expected %+v, but got %+v", tc.want, got)
			}
		})
	}
}

type fakeClient struct {
	pr             *gh.PullRequest
	prSeq          []*gh.PullRequest
	prCalls        int
	forcePushes    []gh.HeadRefForcePush
	forcePushSeq   [][]gh.HeadRefForcePush
	forcePushCalls int
	forcePushErr   error
	runs           []gh.WorkflowRun
	owners         map[string][]byte
	rerunErrs      map[int64]error
	reran          []int64
	reranAll       []int64
	approved       []int64
}

func (f *fakeClient) GetBranchHeadSHA(context.Context, string, string, string) (string, error) {
	return "mainsha", nil
}
func (f *fakeClient) ListTree(context.Context, string, string, string) ([]gh.TreeEntry, bool, error) {
	entries := make([]gh.TreeEntry, 0, len(f.owners))
	for p := range f.owners {
		entries = append(entries, gh.TreeEntry{Path: p, Type: "blob", Mode: "100644"})
	}
	return entries, false, nil
}
func (f *fakeClient) ListTreeNonRecursive(context.Context, string, string, string) ([]gh.TreeEntry, bool, error) {
	return nil, false, errors.New("not implemented")
}
func (f *fakeClient) GetFileRaw(_ context.Context, _, _, _, p string) ([]byte, error) {
	b, ok := f.owners[p]
	if !ok {
		return nil, errors.New("not found")
	}
	return b, nil
}
func (f *fakeClient) IsNotFound(error) bool { return false }
func (f *fakeClient) GetPullRequest(context.Context, string, string, int) (*gh.PullRequest, error) {
	if len(f.prSeq) > 0 {
		idx := f.prCalls
		f.prCalls++
		if idx >= len(f.prSeq) {
			idx = len(f.prSeq) - 1
		}
		return f.prSeq[idx], nil
	}
	return f.pr, nil
}
func (f *fakeClient) ListHeadRefForcePushes(context.Context, string, string, int) ([]gh.HeadRefForcePush, error) {
	if f.forcePushErr != nil {
		return nil, f.forcePushErr
	}
	if len(f.forcePushSeq) > 0 {
		idx := f.forcePushCalls
		f.forcePushCalls++
		if idx >= len(f.forcePushSeq) {
			idx = len(f.forcePushSeq) - 1
		}
		return f.forcePushSeq[idx], nil
	}
	return f.forcePushes, nil
}
func (f *fakeClient) ListWorkflowRunsForHeadSHA(context.Context, string, string, string) ([]gh.WorkflowRun, error) {
	return f.runs, nil
}
func (f *fakeClient) RerunFailedJobs(_ context.Context, _, _ string, id int64) error {
	if err := f.rerunErrs[id]; err != nil {
		return err
	}
	f.reran = append(f.reran, id)
	return nil
}
func (f *fakeClient) RerunWorkflowRun(_ context.Context, _, _ string, id int64) error {
	if err := f.rerunErrs[id]; err != nil {
		return err
	}
	f.reranAll = append(f.reranAll, id)
	return nil
}
func (f *fakeClient) ApproveWorkflowRun(_ context.Context, _, _ string, id int64) error {
	f.approved = append(f.approved, id)
	return nil
}

func TestRunRetest(t *testing.T) {
	ownersFiles := map[string][]byte{
		"OWNERS":     []byte("approvers:\n  - root\n"),
		"pkg/OWNERS": []byte("reviewers:\n  - area-rev\n"),
	}
	headRepo := &gh.Repository{FullName: "fork/r"}
	commentTime := time.Date(2026, 12, 9, 2, 0, 0, 0, time.UTC)
	pr := &gh.PullRequest{
		Number: 12, State: "open", Commits: 1,
		CreatedAt: commentTime.Add(-10 * time.Minute),
		User:      gh.User{ID: 5, Login: "author"},
		Head:      gh.PullRequestRef{Ref: "feat", SHA: "abc", Repo: headRepo},
	}
	runs := []gh.WorkflowRun{
		{ID: 1, Name: "pr-workflow", Path: ".github/workflows/pr-workflow.yaml", Event: "pull_request", HeadBranch: "feat", HeadRepository: headRepo, Status: "completed", Conclusion: "failure"},
		{ID: 2, Name: "pr-workflow", Path: ".github/workflows/pr-workflow.yaml", Event: "pull_request", HeadBranch: "feat", HeadRepository: headRepo, Status: "completed", Conclusion: "failure"},
		{ID: 3, Name: "automation-nudge", Path: ".github/workflows/automation-nudge.yml", Event: "pull_request", HeadBranch: "feat", HeadRepository: headRepo, Status: "completed", Conclusion: "failure"},
		{ID: 4, Name: "verify", Path: ".github/workflows/verify.yaml", Event: "pull_request", HeadBranch: "feat", HeadRepository: headRepo, Status: "completed", Conclusion: "success"},
		{ID: 5, Name: "e2e", Path: ".github/workflows/e2e.yaml", Event: "pull_request", HeadBranch: "feat", HeadRepository: headRepo, Status: "completed", Conclusion: "timed_out"},
		{ID: 6, Name: "broken-yaml", Path: ".github/workflows/broken.yaml", Event: "pull_request", HeadBranch: "feat", HeadRepository: headRepo, Status: "completed", Conclusion: "startup_failure"},
		{ID: 7, Name: "postsubmit", Path: ".github/workflows/pr-workflow.yaml", Event: "push", HeadBranch: "feat", HeadRepository: headRepo, Status: "completed", Conclusion: "success"},
		{ID: 8, Name: "other-branch", Path: ".github/workflows/other.yaml", Event: "pull_request", HeadBranch: "other", HeadRepository: headRepo, Status: "completed", Conclusion: "failure"},
		{ID: 9, Name: "cancelled-job", Path: ".github/workflows/cancelled.yaml", Event: "pull_request", HeadBranch: "feat", HeadRepository: headRepo, Status: "completed", Conclusion: "cancelled"},
		{ID: 10, Name: "label", Path: ".github/workflows/label.yaml", Event: "pull_request", HeadBranch: "feat", HeadRepository: headRepo, Status: "completed", Conclusion: "failure"},
	}

	t.Run("authorized area reviewer reruns only latest failed non-bot workflows", func(t *testing.T) {
		fc := &fakeClient{pr: pr, runs: runs, owners: ownersFiles}
		res, err := Run(context.Background(), fc, Options{
			Owner: "o", Repo: "r", PRNumber: 12,
			CommentAuthor: "area-rev", CommentAuthorID: 10, CommentBody: "/retest",
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := []int64{2, 5, 9}
		if !slices.Equal(res.RerunIDs, want) || !slices.Equal(fc.reran, []int64{2, 5}) || !slices.Equal(fc.reranAll, []int64{9}) {
			t.Errorf("expected rerun IDs %v (failed=[2 5], full=[9]), got res=%v failed=%v full=%v", want, res.RerunIDs, fc.reran, fc.reranAll)
		}
	})

	t.Run("PR author cannot /retest without OWNERS", func(t *testing.T) {
		fc := &fakeClient{pr: pr, runs: runs, owners: ownersFiles}
		res, err := Run(context.Background(), fc, Options{
			Owner: "o", Repo: "r", PRNumber: 12,
			CommentAuthor: "author", CommentAuthorID: 5, CommentBody: "/retest",
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Authorized || len(fc.reran) != 0 {
			t.Errorf("expected unauthorized /retest to no-op, got res=%+v reran=%v", res, fc.reran)
		}
	})

	t.Run("retest collects per-run errors without aborting remaining reruns", func(t *testing.T) {
		boom := errors.New("rerun 2 failed")
		fc := &fakeClient{pr: pr, runs: runs, owners: ownersFiles, rerunErrs: map[int64]error{2: boom}}
		res, err := Run(context.Background(), fc, Options{
			Owner: "o", Repo: "r", PRNumber: 12,
			CommentAuthor: "area-rev", CommentAuthorID: 10, CommentBody: "/retest",
		})
		if !errors.Is(err, boom) {
			t.Fatalf("expected joined rerun error, got %v", err)
		}
		if !slices.Equal(res.RerunIDs, []int64{5, 9}) {
			t.Fatalf("expected runs 5 and 9 still reran, got %v", res.RerunIDs)
		}
	})

	t.Run("ok-to-test approves eligible action_required runs and blocks self/commit authors and newer runs", func(t *testing.T) {
		forkRuns := []gh.WorkflowRun{
			{ID: 9, Name: "pr-workflow", Path: ".github/workflows/pr-workflow.yaml", Event: "pull_request", HeadBranch: "feat", HeadRepository: headRepo, Status: "action_required", CreatedAt: commentTime.Add(-2 * time.Minute)},
			{ID: 10, Name: "pr-workflow", Path: ".github/workflows/pr-workflow.yaml", Event: "pull_request", HeadBranch: "feat", HeadRepository: headRepo, Status: "action_required", CreatedAt: commentTime.Add(-time.Minute)},
			{ID: 11, Name: "owners-review-trigger", Path: ".github/workflows/owners-review-trigger.yaml", Event: "pull_request_review", HeadBranch: "feat", HeadRepository: headRepo, Status: "action_required", CreatedAt: commentTime},
			{ID: 12, Name: "verify", Path: ".github/workflows/verify.yaml", Event: "pull_request", HeadBranch: "feat", HeadRepository: headRepo, Status: "completed", Conclusion: "action_required", CreatedAt: commentTime.Add(-time.Minute)},
			{ID: 16, Name: "passed", Path: ".github/workflows/passed.yaml", Event: "pull_request", HeadBranch: "feat", HeadRepository: headRepo, Status: "completed", Conclusion: "success", CreatedAt: commentTime.Add(-time.Minute)},
			{ID: 14, Name: "push-run", Event: "push", HeadBranch: "feat", HeadRepository: headRepo, Status: "action_required", CreatedAt: commentTime.Add(-time.Minute)},
			{ID: 15, Name: "wrong-repo", Event: "pull_request", HeadBranch: "feat", HeadRepository: &gh.Repository{FullName: "other/r"}, Status: "action_required", CreatedAt: commentTime.Add(-time.Minute)},
			// deleted-fork pull_request_review run (nil HeadRepository) must be rejected
			{ID: 17, Name: "deleted-fork-review", Path: ".github/workflows/deleted-fork.yaml", Event: "pull_request_review", HeadBranch: "feat", Status: "action_required", CreatedAt: commentTime.Add(-time.Minute)},
			// post-comment pull_request_review run is not approved itself but does not abort pre-comment pull_request approvals
			{ID: 18, Name: "late-review", Path: ".github/workflows/late-review.yaml", Event: "pull_request_review", HeadBranch: "feat", HeadRepository: headRepo, Status: "action_required", CreatedAt: commentTime.Add(time.Second)},
		}
		fc := &fakeClient{pr: pr, runs: forkRuns, owners: ownersFiles}
		res, err := Run(context.Background(), fc, Options{
			Owner: "o", Repo: "r", PRNumber: 12,
			CommentAuthor: "area-rev", CommentAuthorID: 10, CommentBody: "/ok-to-test", CommentCreatedAt: commentTime,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := []int64{10, 11, 12}
		if !slices.Equal(res.ApprovedIDs, want) || !slices.Equal(fc.approved, want) {
			t.Errorf("expected approved runs %v, but got res=%v calls=%v", want, res.ApprovedIDs, fc.approved)
		}

		// a matching pull_request run created after /ok-to-test aborts approving older runs completely
		postCommentRuns := append(slices.Clone(forkRuns), gh.WorkflowRun{
			ID: 19, Name: "post-comment", Path: ".github/workflows/post-comment.yaml", Event: "pull_request", HeadBranch: "feat", HeadRepository: headRepo, Status: "action_required", CreatedAt: commentTime.Add(time.Second),
		})
		fcPost := &fakeClient{pr: pr, runs: postCommentRuns, owners: ownersFiles}
		resPost, err := Run(context.Background(), fcPost, Options{
			Owner: "o", Repo: "r", PRNumber: 12,
			CommentAuthor: "area-rev", CommentAuthorID: 10, CommentBody: "/ok-to-test", CommentCreatedAt: commentTime,
		})
		if err != nil || len(resPost.ApprovedIDs) != 0 || len(fcPost.approved) != 0 || resPost.SkippedCause == "" {
			t.Fatalf("expected post-comment pull_request run to abort approval, res=%+v approved=%v err=%v", resPost, fcPost.approved, err)
		}

		// unset CommentCreatedAt fails closed
		if _, err := Run(context.Background(), fc, Options{
			Owner: "o", Repo: "r", PRNumber: 12,
			CommentAuthor: "area-rev", CommentAuthorID: 10, CommentBody: "/ok-to-test",
		}); err == nil {
			t.Fatal("expected error when CommentCreatedAt is zero")
		}

		// missing comment author ID or PR author ID fails closed
		if _, err := Run(context.Background(), fc, Options{
			Owner: "o", Repo: "r", PRNumber: 12,
			CommentAuthor: "area-rev", CommentAuthorID: 0, CommentBody: "/ok-to-test", CommentCreatedAt: commentTime,
		}); err == nil {
			t.Fatal("expected error when CommentAuthorID <= 0")
		}
		noAuthorPR := *pr
		noAuthorPR.User.ID = 0
		fcNoAuthor := &fakeClient{pr: &noAuthorPR, runs: forkRuns, owners: ownersFiles}
		if _, err := Run(context.Background(), fcNoAuthor, Options{
			Owner: "o", Repo: "r", PRNumber: 12,
			CommentAuthor: "area-rev", CommentAuthorID: 10, CommentBody: "/ok-to-test", CommentCreatedAt: commentTime,
		}); err == nil {
			t.Fatal("expected error when pr.User.ID <= 0")
		}

		// PR author cannot self-approve /ok-to-test
		ownPR := *pr
		ownPR.User = gh.User{ID: 10, Login: "area-rev"}
		fcOwn := &fakeClient{pr: &ownPR, runs: forkRuns, owners: ownersFiles}
		res2, err := Run(context.Background(), fcOwn, Options{
			Owner: "o", Repo: "r", PRNumber: 12,
			CommentAuthor: "area-rev", CommentAuthorID: 10, CommentBody: "/ok-to-test", CommentCreatedAt: commentTime,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res2.Authorized || len(fcOwn.approved) != 0 || res2.SkippedCause != "PR author cannot self-approve fork workflow runs with /ok-to-test" {
			t.Errorf("expected PR author /ok-to-test to be rejected, got res=%+v approved=%v", res2, fcOwn.approved)
		}

		// pre-seeded run from before PR creation is rejected
		prePRRuns := []gh.WorkflowRun{
			{ID: 20, Name: "pr-workflow", Event: "pull_request", HeadBranch: "feat", HeadRepository: headRepo, Status: "action_required", CreatedAt: pr.CreatedAt.Add(-time.Second)},
		}
		fcPrePR := &fakeClient{pr: pr, runs: prePRRuns, owners: ownersFiles}
		resPre, err := Run(context.Background(), fcPrePR, Options{
			Owner: "o", Repo: "r", PRNumber: 12,
			CommentAuthor: "area-rev", CommentAuthorID: 10, CommentBody: "/ok-to-test", CommentCreatedAt: commentTime,
		})
		if err != nil || len(resPre.ApprovedIDs) != 0 || len(fcPrePR.approved) != 0 {
			t.Fatalf("expected run created before PR to be skipped, res=%+v err=%v", resPre, err)
		}

		// force-push at or after comment skips /ok-to-test completely
		fcAfterFP := &fakeClient{pr: pr, runs: forkRuns, owners: ownersFiles, forcePushes: []gh.HeadRefForcePush{{CreatedAt: commentTime, BeforeCommitOID: "oldsha"}}}
		resFP, err := Run(context.Background(), fcAfterFP, Options{
			Owner: "o", Repo: "r", PRNumber: 12,
			CommentAuthor: "area-rev", CommentAuthorID: 10, CommentBody: "/ok-to-test", CommentCreatedAt: commentTime,
		})
		if err != nil || len(resFP.ApprovedIDs) != 0 || resFP.SkippedCause == "" {
			t.Fatalf("expected force-push at/after comment to skip approval, res=%+v err=%v", resFP, err)
		}

		// run at or before an earlier force-push is skipped, while strictly newer run is approved
		fpTime := commentTime.Add(-30 * time.Second)
		fpRuns := []gh.WorkflowRun{
			{ID: 21, Name: "stale-pre-fp", Event: "pull_request", HeadBranch: "feat", HeadRepository: headRepo, Status: "action_required", CreatedAt: fpTime.Add(-time.Second)},
			{ID: 22, Name: "same-sec-fp", Event: "pull_request", HeadBranch: "feat", HeadRepository: headRepo, Status: "action_required", CreatedAt: fpTime},
			{ID: 23, Name: "fresh-post-fp", Event: "pull_request", HeadBranch: "feat", HeadRepository: headRepo, Status: "action_required", CreatedAt: fpTime.Add(time.Second)},
		}
		fcPreFP := &fakeClient{pr: pr, runs: fpRuns, owners: ownersFiles, forcePushes: []gh.HeadRefForcePush{{CreatedAt: fpTime, BeforeCommitOID: "other"}}}
		resPreFP, err := Run(context.Background(), fcPreFP, Options{
			Owner: "o", Repo: "r", PRNumber: 12,
			CommentAuthor: "area-rev", CommentAuthorID: 10, CommentBody: "/ok-to-test", CommentCreatedAt: commentTime,
		})
		if err != nil || !slices.Equal(resPreFP.ApprovedIDs, []int64{23}) {
			t.Fatalf("expected only run 23 strictly after force-push to be approved, res=%+v err=%v", resPreFP, err)
		}
		fcSameSecOnly := &fakeClient{pr: pr, runs: fpRuns[:2], owners: ownersFiles, forcePushes: []gh.HeadRefForcePush{{CreatedAt: fpTime, BeforeCommitOID: "other"}}}
		resSameSec, err := Run(context.Background(), fcSameSecOnly, Options{
			Owner: "o", Repo: "r", PRNumber: 12,
			CommentAuthor: "area-rev", CommentAuthorID: 10, CommentBody: "/ok-to-test", CommentCreatedAt: commentTime,
		})
		if err != nil || len(resSameSec.ApprovedIDs) != 0 || resSameSec.SkippedCause == "" {
			t.Fatalf("expected same-second-only force-push skip to report SkippedCause, res=%+v err=%v", resSameSec, err)
		}

		// replaying a commit previously force-pushed away (fast-forward swap back) is rejected
		fcBeforeOID := &fakeClient{pr: pr, runs: fpRuns, owners: ownersFiles, forcePushes: []gh.HeadRefForcePush{{CreatedAt: fpTime, BeforeCommitOID: "ABC"}}}
		resBeforeOID, err := Run(context.Background(), fcBeforeOID, Options{
			Owner: "o", Repo: "r", PRNumber: 12,
			CommentAuthor: "area-rev", CommentAuthorID: 10, CommentBody: "/ok-to-test", CommentCreatedAt: commentTime,
		})
		if err != nil || len(resBeforeOID.ApprovedIDs) != 0 || resBeforeOID.SkippedCause == "" {
			t.Fatalf("expected head SHA matching prior force-push beforeCommit to skip approval, res=%+v err=%v", resBeforeOID, err)
		}

		// head SHA swap between initial fetch and pre-approve re-check aborts approval
		movedPR := *pr
		movedPR.Head.SHA = "evilsha"
		fcRace := &fakeClient{prSeq: []*gh.PullRequest{pr, &movedPR}, runs: forkRuns, owners: ownersFiles}
		resRace, err := Run(context.Background(), fcRace, Options{
			Owner: "o", Repo: "r", PRNumber: 12,
			CommentAuthor: "area-rev", CommentAuthorID: 10, CommentBody: "/ok-to-test", CommentCreatedAt: commentTime,
		})
		if err != nil || len(resRace.ApprovedIDs) != 0 || len(fcRace.approved) != 0 {
			t.Fatalf("expected head SHA swap before approval to abort, res=%+v err=%v", resRace, err)
		}

		// missing PR CreatedAt fails closed
		noCreatedPR := *pr
		noCreatedPR.CreatedAt = time.Time{}
		fcNoCreated := &fakeClient{pr: &noCreatedPR, runs: forkRuns, owners: ownersFiles}
		if _, err := Run(context.Background(), fcNoCreated, Options{
			Owner: "o", Repo: "r", PRNumber: 12,
			CommentAuthor: "area-rev", CommentAuthorID: 10, CommentBody: "/ok-to-test", CommentCreatedAt: commentTime,
		}); err == nil {
			t.Fatal("expected error when pr.CreatedAt is zero")
		}
	})
}
