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

package mergequeue

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"testing"
	"time"

	gh "github.com/agent-substrate/github-automation/internal/github"
)

type fakeClient struct {
	branchSHAs         map[string]string
	owners             map[string]map[string][]byte
	prs                map[int]*gh.PullRequest
	files              map[int][]gh.PullRequestFile
	reviews            map[int][]gh.Review
	reviewsErr         map[int]error
	baseRefChanged     map[int]time.Time
	openPRs            []gh.OpenPullRequestSummary
	openBySHA          map[string][]int
	checks             map[string][]gh.CheckRun
	matchingRefs       []gh.GitRef
	mqEntries          map[string][]gh.MergeQueueEntry
	mqErr              error
	mqErrByBranch      map[string]error
	enqueueErr         error
	disableAutoErr     error
	updateCommentErr   error
	updateCommentErrBy map[int64]error
	enqueued           map[string]string // nodeID -> expectedHeadOID
	dequeued           []string
	autoMerged         map[string]string
	autoMergeOff       []string
	existingComments   map[int][]gh.IssueComment
	comments           []string
	updatedIDs         []int64
	listTreeCalls      int
	getFileCalls       int
}

func (f *fakeClient) GetBranchHeadSHA(_ context.Context, _, _, branch string) (string, error) {
	if sha, ok := f.branchSHAs[branch]; ok {
		return sha, nil
	}
	return "base1", nil
}
func (f *fakeClient) ListTree(_ context.Context, _, _, sha string) ([]gh.TreeEntry, bool, error) {
	f.listTreeCalls++
	m := f.owners[sha]
	if m == nil {
		return []gh.TreeEntry{{Path: "OWNERS", Type: "blob", Mode: "100644"}}, false, nil
	}
	entries := make([]gh.TreeEntry, 0, len(m))
	for p := range m {
		entries = append(entries, gh.TreeEntry{Path: p, Type: "blob", Mode: "100644"})
	}
	return entries, false, nil
}
func (f *fakeClient) ListTreeNonRecursive(context.Context, string, string, string) ([]gh.TreeEntry, bool, error) {
	return nil, false, errors.New("not implemented")
}
func (f *fakeClient) GetFileRaw(_ context.Context, _, _, ref, p string) ([]byte, error) {
	f.getFileCalls++
	if m := f.owners[ref]; m != nil {
		if b, ok := m[p]; ok {
			return b, nil
		}
		return nil, errors.New("not found")
	}
	if p == "OWNERS" {
		return []byte("approvers:\n  - rootowner\n"), nil
	}
	return nil, errors.New("not found")
}
func (f *fakeClient) IsNotFound(error) bool { return false }
func (f *fakeClient) GetPullRequest(_ context.Context, _, _ string, n int) (*gh.PullRequest, error) {
	pr, ok := f.prs[n]
	if !ok {
		return nil, errors.New("not found")
	}
	return pr, nil
}
func (f *fakeClient) ListPullRequestFiles(_ context.Context, _, _ string, n int) ([]gh.PullRequestFile, error) {
	return f.files[n], nil
}
func (f *fakeClient) ListPullRequestReviews(_ context.Context, _, _ string, n int) ([]gh.Review, error) {
	if err := f.reviewsErr[n]; err != nil {
		return nil, err
	}
	return f.reviews[n], nil
}
func (f *fakeClient) LatestBaseRefChangedAt(_ context.Context, _, _ string, n int) (time.Time, error) {
	return f.baseRefChanged[n], nil
}
func (f *fakeClient) ListOpenPullRequests(context.Context, string, string, time.Time) ([]gh.OpenPullRequestSummary, error) {
	return f.openPRs, nil
}
func (f *fakeClient) ListOpenPullRequestsByHeadSHA(_ context.Context, _, _, sha string) ([]int, error) {
	return f.openBySHA[sha], nil
}
func (f *fakeClient) ListMatchingRefs(context.Context, string, string, string) ([]gh.GitRef, error) {
	return f.matchingRefs, nil
}
func (f *fakeClient) ListCheckRunsForRef(_ context.Context, _, _, ref, _ string, _ int64) ([]gh.CheckRun, error) {
	return f.checks[ref], nil
}
func (f *fakeClient) ListMergeQueueEntries(_ context.Context, _, _, branch string) ([]gh.MergeQueueEntry, error) {
	if err := f.mqErrByBranch[branch]; err != nil {
		return nil, err
	}
	if f.mqErr != nil {
		return nil, f.mqErr
	}
	return f.mqEntries[branch], nil
}
func (f *fakeClient) EnqueuePullRequest(_ context.Context, nodeID, oid string) error {
	if f.enqueueErr != nil {
		return f.enqueueErr
	}
	if f.enqueued == nil {
		f.enqueued = map[string]string{}
	}
	f.enqueued[nodeID] = oid
	return nil
}
func (f *fakeClient) DequeuePullRequest(_ context.Context, nodeID string) error {
	f.dequeued = append(f.dequeued, nodeID)
	return nil
}
func (f *fakeClient) EnablePullRequestAutoMerge(_ context.Context, nodeID, oid, _ string) error {
	if f.enqueueErr != nil {
		return f.enqueueErr
	}
	if f.autoMerged == nil {
		f.autoMerged = map[string]string{}
	}
	f.autoMerged[nodeID] = oid
	return nil
}
func (f *fakeClient) DisablePullRequestAutoMerge(_ context.Context, nodeID string) error {
	f.autoMergeOff = append(f.autoMergeOff, nodeID)
	return f.disableAutoErr
}
func (f *fakeClient) ListIssueComments(_ context.Context, _, _ string, n int) ([]gh.IssueComment, error) {
	return f.existingComments[n], nil
}
func (f *fakeClient) CreateIssueComment(_ context.Context, _, _ string, _ int, body string) (*gh.IssueComment, error) {
	f.comments = append(f.comments, body)
	return &gh.IssueComment{ID: 1, Body: body}, nil
}
func (f *fakeClient) UpdateIssueComment(_ context.Context, _, _ string, id int64, body string) (*gh.IssueComment, error) {
	if err := f.updateCommentErrBy[id]; err != nil {
		return nil, err
	}
	if f.updateCommentErr != nil {
		return nil, f.updateCommentErr
	}
	f.updatedIDs = append(f.updatedIDs, id)
	f.comments = append(f.comments, body)
	return &gh.IssueComment{ID: id, Body: body}, nil
}

func seedApprovedPR(fc *fakeClient, num int, nodeID, sha string, ownersApp *struct {
	ID   int64  `json:"id"`
	Slug string `json:"slug"`
}) {
	if fc.prs == nil {
		fc.prs = map[int]*gh.PullRequest{}
	}
	if fc.files == nil {
		fc.files = map[int][]gh.PullRequestFile{}
	}
	if fc.reviews == nil {
		fc.reviews = map[int][]gh.Review{}
	}
	if fc.checks == nil {
		fc.checks = map[string][]gh.CheckRun{}
	}
	if fc.mqEntries == nil {
		fc.mqEntries = map[string][]gh.MergeQueueEntry{"main": {}}
	}
	fc.prs[num] = &gh.PullRequest{
		Number: num, NodeID: nodeID, State: "open",
		User:         gh.User{ID: 10, Login: "author"},
		Base:         gh.PullRequestRef{Ref: "main", SHA: "base1"},
		Head:         gh.PullRequestRef{SHA: sha},
		Commits:      1,
		ChangedFiles: 1,
	}
	fc.files[num] = []gh.PullRequestFile{{Filename: "README.md"}}
	fc.reviews[num] = []gh.Review{{ID: int64(100 + num), User: gh.User{ID: 20, Login: "rootowner", Type: "User"}, State: "APPROVED", CommitID: sha}}
	fc.checks[sha] = []gh.CheckRun{{ID: 10, Name: "owners", Status: "completed", Conclusion: "success", App: ownersApp}}
}

func TestMergeQueueSync(t *testing.T) {
	ownersApp := &struct {
		ID   int64  `json:"id"`
		Slug string `json:"slug"`
	}{ID: 777, Slug: "substrate-owners-bot"}
	actionsApp := &struct {
		ID   int64  `json:"id"`
		Slug string `json:"slug"`
	}{ID: 15368, Slug: "github-actions"}

	t.Run("requires owners-app-id > 0", func(t *testing.T) {
		fc := &fakeClient{}
		for _, id := range []int64{0, -5} {
			if _, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 1, OwnersAppID: id}); err == nil {
				t.Errorf("expected error for OwnersAppID=%d", id)
			}
		}
	})

	t.Run("enqueues approved PR pinned to head SHA", func(t *testing.T) {
		fc := &fakeClient{}
		seedApprovedPR(fc, 1, "PR_1", "sha1", ownersApp)
		acts, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 1, OwnersAppID: 777})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(acts) != 1 || acts[0].Action != "enqueued" || fc.enqueued["PR_1"] != "sha1" {
			t.Fatalf("expected enqueue pinned to sha1, got acts=%+v enqueued=%+v", acts, fc.enqueued)
		}
	})

	t.Run("blocks enqueue when check run passes but per-PR OWNERS evaluation fails", func(t *testing.T) {
		fc := &fakeClient{}
		seedApprovedPR(fc, 1, "PR_1", "sha1", ownersApp)
		fc.reviews[1] = nil
		acts, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 1, OwnersAppID: 777})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(acts) != 1 || acts[0].Action != "noop" || len(fc.enqueued) != 0 {
			t.Fatalf("expected unapproved PR not to enqueue, got acts=%+v enqueued=%+v", acts, fc.enqueued)
		}
	})

	t.Run("ignores spoofed check run from wrong App ID", func(t *testing.T) {
		fc := &fakeClient{
			prs: map[int]*gh.PullRequest{
				1: {Number: 1, NodeID: "PR_1", State: "open", Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "sha1"}},
			},
			checks: map[string][]gh.CheckRun{
				"sha1": {{ID: 10, Name: "owners", Status: "completed", Conclusion: "success", App: actionsApp}},
			},
			mqEntries: map[string][]gh.MergeQueueEntry{"main": {}},
		}
		acts, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 1, OwnersAppID: 777})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(acts) != 1 || acts[0].Action != "noop" || len(fc.enqueued) != 0 {
			t.Fatalf("expected spoofed check run not to enqueue, got acts=%+v enqueued=%+v", acts, fc.enqueued)
		}
	})

	t.Run("does not dequeue queued approved PR while owners check is evaluating", func(t *testing.T) {
		runs := []gh.CheckRun{
			{ID: 11, Name: "owners", Status: "queued", Output: gh.CheckRunOutput{Title: "Evaluating OWNERS"}, App: ownersApp},
			{ID: 11, Name: "owners", Status: "in_progress", App: ownersApp},
			{ID: 11, Name: "owners", Status: "pending", App: ownersApp},
			{ID: 11, Name: "owners", Status: "waiting", App: ownersApp},
			{ID: 11, Name: "owners", Status: "requested", App: ownersApp},
		}
		for _, cr := range runs {
			fc := &fakeClient{}
			seedApprovedPR(fc, 2, "PR_2", "sha2", ownersApp)
			fc.checks["sha2"] = []gh.CheckRun{cr}
			fc.mqEntries["main"] = []gh.MergeQueueEntry{{PRNumber: 2, PRNodeID: "PR_2"}}
			acts, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 2, OwnersAppID: 777})
			if err != nil {
				t.Fatalf("status %q returned unexpected error: %v", cr.Status, err)
			}
			if len(acts) != 1 || acts[0].Action != "noop" || len(fc.dequeued) != 0 {
				t.Fatalf("status %q should noop without dequeue, got acts=%+v dequeued=%v", cr.Status, acts, fc.dequeued)
			}
		}
	})

	t.Run("dequeues queued unapproved PR during evaluating and resting queued owners check", func(t *testing.T) {
		for _, title := range []string{"Evaluating OWNERS", "Waiting for OWNERS approval"} {
			fc := &fakeClient{}
			seedApprovedPR(fc, 2, "PR_2", "sha2", ownersApp)
			fc.reviews[2] = nil
			fc.checks["sha2"] = []gh.CheckRun{{ID: 11, Name: "owners", Status: "queued", Output: gh.CheckRunOutput{Title: title}, App: ownersApp}}
			fc.mqEntries["main"] = []gh.MergeQueueEntry{{PRNumber: 2, PRNodeID: "PR_2"}}
			acts, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 2, OwnersAppID: 777})
			if err != nil {
				t.Fatalf("title %q returned unexpected error: %v", title, err)
			}
			if len(acts) != 1 || acts[0].Action != "dequeued" || len(fc.dequeued) != 1 {
				t.Fatalf("title %q should dequeue unapproved PR, got acts=%+v dequeued=%v", title, acts, fc.dequeued)
			}
		}

		// evaluation error while owners check is actively evaluating returns an error without dequeuing
		fcErr := &fakeClient{}
		seedApprovedPR(fcErr, 2, "PR_2", "sha2", ownersApp)
		fcErr.owners = map[string]map[string][]byte{"base1": {}}
		fcErr.checks["sha2"] = []gh.CheckRun{{ID: 11, Name: "owners", Status: "queued", Output: gh.CheckRunOutput{Title: "Evaluating OWNERS"}, App: ownersApp}}
		fcErr.mqEntries["main"] = []gh.MergeQueueEntry{{PRNumber: 2, PRNodeID: "PR_2"}}
		acts, err := Run(context.Background(), fcErr, Options{Owner: "o", Repo: "r", PRNumber: 2, OwnersAppID: 777})
		if err == nil || len(acts) != 0 || len(fcErr.dequeued) != 0 {
			t.Fatalf("expected error without dequeue when EvaluatePR fails during evaluation, acts=%+v dequeued=%v err=%v", acts, fcErr.dequeued, err)
		}
	})

	t.Run("does not dequeue or enqueue when shared owners check is not success but PR passes EvaluatePR", func(t *testing.T) {
		checks := []gh.CheckRun{
			{ID: 12, Name: "owners", Status: "completed", Conclusion: "failure", App: ownersApp},
			{ID: 12, Name: "owners", Status: "queued", Output: gh.CheckRunOutput{Title: "Waiting for OWNERS approval"}, App: ownersApp},
		}
		for _, cr := range checks {
			fc := &fakeClient{}
			seedApprovedPR(fc, 2, "PR_2", "sha2", ownersApp)
			fc.checks["sha2"] = []gh.CheckRun{cr}
			fc.mqEntries["main"] = []gh.MergeQueueEntry{{PRNumber: 2, PRNodeID: "PR_2"}}
			acts, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 2, OwnersAppID: 777})
			if err != nil || len(acts) != 1 || acts[0].Action != "noop" || len(fc.dequeued) != 0 {
				t.Fatalf("check %+v: expected queued approved PR kept on non-success shared check, acts=%+v dequeued=%v err=%v", cr, acts, fc.dequeued, err)
			}
			// unqueued approved PR also returns noop while shared check is non-success
			fc.mqEntries["main"] = nil
			acts, err = Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 2, OwnersAppID: 777})
			if err != nil || len(acts) != 1 || acts[0].Action != "noop" || len(fc.enqueued) != 0 {
				t.Fatalf("check %+v: expected unqueued approved PR not enqueued on non-success shared check, acts=%+v enqueued=%v err=%v", cr, acts, fc.enqueued, err)
			}
		}
	})

	t.Run("reconciles sibling open PRs sharing head SHA on PRNumber event", func(t *testing.T) {
		fc := &fakeClient{openBySHA: map[string][]int{"shared": {1, 2}}}
		seedApprovedPR(fc, 1, "PR_1", "shared", ownersApp)
		seedApprovedPR(fc, 2, "PR_2", "shared", ownersApp)
		fc.prs[2].Labels = []gh.Label{{Name: DefaultHoldLabel}}
		fc.mqEntries["main"] = []gh.MergeQueueEntry{{PRNumber: 1, PRNodeID: "PR_1"}, {PRNumber: 2, PRNodeID: "PR_2"}}
		acts, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 1, OwnersAppID: 777})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(acts) != 2 || len(fc.dequeued) != 1 || fc.dequeued[0] != "PR_2" {
			t.Fatalf("expected sibling PR_2 dequeued alongside PR_1, acts=%+v dequeued=%v", acts, fc.dequeued)
		}
	})

	t.Run("dequeues queued PR when hold label is present", func(t *testing.T) {
		fc := &fakeClient{
			prs: map[int]*gh.PullRequest{
				2: {
					Number: 2, NodeID: "PR_2", State: "open",
					Base:   gh.PullRequestRef{Ref: "main"},
					Head:   gh.PullRequestRef{SHA: "sha2"},
					Labels: []gh.Label{{Name: DefaultHoldLabel}},
				},
			},
			mqEntries: map[string][]gh.MergeQueueEntry{"main": {{PRNumber: 2, PRNodeID: "PR_2"}}},
		}
		acts, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 2, OwnersAppID: 777})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(acts) != 1 || acts[0].Action != "dequeued" || len(fc.dequeued) != 1 || fc.dequeued[0] != "PR_2" {
			t.Fatalf("expected dequeue on hold, got acts=%+v dequeued=%+v", acts, fc.dequeued)
		}
	})

	t.Run("comments for manual enqueue on 403 workflow permission error and never edits human comment", func(t *testing.T) {
		fc := &fakeClient{
			enqueueErr: &gh.APIError{StatusCode: 403, Message: "refusing to allow a GitHub App to create or update workflow without workflows permission"},
			existingComments: map[int][]gh.IssueComment{
				4: {{ID: 99, Body: commentMarker + " spoof", User: gh.User{ID: 50, Login: "human", Type: "User"}}},
			},
		}
		seedApprovedPR(fc, 4, "PR_4", "sha4", ownersApp)
		acts, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 4, OwnersAppID: 777})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(acts) != 1 || acts[0].Action != "manual_enqueue_required" || len(fc.comments) != 1 || len(fc.updatedIDs) != 0 {
			t.Fatalf("expected new manual_enqueue comment without editing human comment, got acts=%+v updated=%v", acts, fc.updatedIDs)
		}
		fc.existingComments[4] = append(fc.existingComments[4], gh.IssueComment{ID: 100, Body: commentMarker + " old", User: gh.User{ID: 60, Login: "substrate-merge-bot[bot]", Type: "Bot"}})
		if _, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 4, OwnersAppID: 777}); err != nil {
			t.Fatalf("unexpected error updating bot comment: %v", err)
		}
		if len(fc.updatedIDs) != 1 || fc.updatedIDs[0] != 100 {
			t.Fatalf("expected bot comment 100 to be updated, got %v", fc.updatedIDs)
		}
	})

	t.Run("does not misclassify generic 403 and skips non-CI merge blockers cleanly", func(t *testing.T) {
		fc := &fakeClient{enqueueErr: &gh.APIError{StatusCode: 403, Message: "secondary rate limit"}}
		seedApprovedPR(fc, 4, "PR_4", "sha4", ownersApp)
		if _, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 4, OwnersAppID: 777}); err == nil {
			t.Fatal("expected generic 403 to return an error")
		}
		if len(fc.comments) != 0 {
			t.Fatalf("expected no workflow-permission comment on generic 403, got %v", fc.comments)
		}

		fc.enqueueErr = errors.New("github graphql error: Pull request is not mergeable due to merge conflicts")
		acts, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 4, OwnersAppID: 777})
		if err != nil || len(acts) != 1 || acts[0].Action != "not_mergeable" {
			t.Fatalf("expected merge conflict to return not_mergeable without error, got acts=%+v err=%v", acts, err)
		}

		// Unrelated GraphQL errors mentioning "cannot be merged" / "merge state status" should not be swallowed.
		fc.enqueueErr = errors.New("github graphql error: field merge state status unavailable")
		if _, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 4, OwnersAppID: 777}); err == nil {
			t.Fatal("expected unrelated GraphQL error not to be misclassified as not_mergeable")
		}
	})

	t.Run("NoEnqueue is observe-only and skips both enqueue and dequeue unless ForceDequeue is set", func(t *testing.T) {
		fc := &fakeClient{}
		seedApprovedPR(fc, 8, "PR_8", "sha8", ownersApp)
		acts, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 8, OwnersAppID: 777, NoEnqueue: true})
		if err != nil || len(acts) != 1 || acts[0].Action != "noop" || len(fc.enqueued) != 0 {
			t.Fatalf("expected NoEnqueue to skip enqueue, got acts=%+v enqueued=%v err=%v", acts, fc.enqueued, err)
		}
		fc.mqEntries = map[string][]gh.MergeQueueEntry{"main": {{PRNumber: 8}}}
		fc.prs[8].Labels = []gh.Label{{Name: DefaultHoldLabel}}
		acts, err = Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 8, OwnersAppID: 777, NoEnqueue: true})
		if err != nil || len(acts) != 1 || acts[0].Action != "noop" || len(fc.dequeued) != 0 {
			t.Fatalf("expected NoEnqueue to skip dequeue during soak, got acts=%+v dequeued=%v err=%v", acts, fc.dequeued, err)
		}
		acts, err = Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 8, OwnersAppID: 777, NoEnqueue: true, ForceDequeue: true})
		if err != nil || len(acts) != 1 || acts[0].Action != "dequeued" || len(fc.dequeued) != 1 {
			t.Fatalf("expected explicit ForceDequeue to still dequeue when NoEnqueue=true, got acts=%+v dequeued=%v err=%v", acts, fc.dequeued, err)
		}
	})

	t.Run("treats waiting-for-checks error as waiting_for_ci instead of failing", func(t *testing.T) {
		fc := &fakeClient{
			enqueueErr: errors.New("github graphql error: Required status checks are expected"),
		}
		seedApprovedPR(fc, 5, "PR_5", "sha5", ownersApp)
		acts, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 5, OwnersAppID: 777})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(acts) != 1 || acts[0].Action != "waiting_for_ci" {
			t.Fatalf("expected waiting_for_ci, got %+v", acts)
		}
	})

	t.Run("auto-merge handles missing merge queue, avoids redundant enable, and surfaces disable error", func(t *testing.T) {
		fc := &fakeClient{mqErr: fmt.Errorf("%w %q", gh.ErrNoMergeQueue, "main")}
		seedApprovedPR(fc, 6, "PR_6", "sha6", ownersApp)
		acts, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 6, OwnersAppID: 777, AutoMerge: true})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(acts) != 1 || acts[0].Action != "auto_merge_enabled" || fc.autoMerged["PR_6"] != "sha6" {
			t.Fatalf("expected auto_merge_enabled at sha6, got acts=%+v autoMerged=%+v", acts, fc.autoMerged)
		}

		// already enabled -> noop
		fc.prs[6].AutoMerge = &gh.AutoMerge{MergeMethod: "SQUASH"}
		acts, err = Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 6, OwnersAppID: 777, AutoMerge: true})
		if err != nil || len(acts) != 1 || acts[0].Action != "noop" {
			t.Fatalf("expected noop when auto-merge already enabled, got acts=%+v err=%v", acts, err)
		}

		// held with auto-merge enabled returns disable error
		disableErr := errors.New("disable failed")
		fc.disableAutoErr = disableErr
		fc.prs[6].Labels = []gh.Label{{Name: DefaultHoldLabel}}
		if _, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 6, OwnersAppID: 777, AutoMerge: true}); !errors.Is(err, disableErr) {
			t.Fatalf("expected disable auto-merge error, got %v", err)
		}
	})

	t.Run("skips enqueue when sibling on same head SHA and base has hold label", func(t *testing.T) {
		fc := &fakeClient{openBySHA: map[string][]int{"shared": {1, 2}}}
		seedApprovedPR(fc, 1, "PR_1", "shared", ownersApp)
		seedApprovedPR(fc, 2, "PR_2", "shared", ownersApp)
		fc.prs[2].Labels = []gh.Label{{Name: DefaultHoldLabel}}
		acts, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 1, OwnersAppID: 777})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(acts) != 2 || len(fc.enqueued) != 0 || acts[0].Action != "noop" {
			t.Fatalf("expected enqueue skipped due to held sibling, acts=%+v enqueued=%v", acts, fc.enqueued)
		}
		// auto-merge is also skipped
		if _, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 1, OwnersAppID: 777, AutoMerge: true}); err != nil {
			t.Fatalf("unexpected auto-merge error: %v", err)
		}
		if len(fc.autoMerged) != 0 {
			t.Fatalf("expected auto-merge skipped due to held sibling, got %v", fc.autoMerged)
		}
		// held sibling on a different base branch does not block enqueue on main
		fc.prs[2].Base.Ref = "release-1.1"
		acts, err = Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 1, OwnersAppID: 777, Branches: []string{"main", "release-*", "!release-1.0"}})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if fc.enqueued["PR_1"] != "shared" {
			t.Fatalf("expected PR_1 enqueued when held sibling targets different base, acts=%+v enqueued=%v", acts, fc.enqueued)
		}
	})

	t.Run("validates branch patterns and keeps ErrNoMergeQueue fatal without auto-merge", func(t *testing.T) {
		fc := &fakeClient{}
		if _, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 1, OwnersAppID: 777, Branches: []string{"!release-1.0"}}); err == nil {
			t.Fatal("expected exclude-only branch pattern error")
		}
		fc.mqErr = fmt.Errorf("%w %q", gh.ErrNoMergeQueue, "release-1.2")
		seedApprovedPR(fc, 9, "PR_9", "sha9", ownersApp)
		fc.prs[9].Base.Ref = "release-1.2"
		if _, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 9, OwnersAppID: 777, Branches: []string{"main", "release-*", "!release-0.*", "!release-1.0"}}); !errors.Is(err, gh.ErrNoMergeQueue) {
			t.Fatalf("expected ErrNoMergeQueue without auto-merge, got %v", err)
		}
	})

	t.Run("refuses enqueue when sibling PR fetch fails while still dequeuing held siblings", func(t *testing.T) {
		fc := &fakeClient{openBySHA: map[string][]int{"shared": {1, 2}}}
		seedApprovedPR(fc, 2, "PR_2", "shared", ownersApp)
		acts, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", HeadSHA: "shared", OwnersAppID: 777})
		if err == nil {
			t.Fatal("expected error for missing PR #1")
		}
		if len(fc.enqueued) != 0 || len(acts) != 1 || acts[0].Action != "noop" {
			t.Fatalf("expected PR #2 not enqueued with incomplete siblings, acts=%+v enqueued=%v", acts, fc.enqueued)
		}
		fc.prs[2].Labels = []gh.Label{{Name: DefaultHoldLabel}}
		fc.mqEntries["main"] = []gh.MergeQueueEntry{{PRNumber: 2, PRNodeID: "PR_2"}}
		acts, err = Run(context.Background(), fc, Options{Owner: "o", Repo: "r", HeadSHA: "shared", OwnersAppID: 777})
		if err == nil {
			t.Fatal("expected error for missing PR #1")
		}
		if len(acts) != 1 || acts[0].Action != "dequeued" {
			t.Fatalf("expected held PR #2 still dequeued despite missing sibling, got %+v", acts)
		}
	})

	t.Run("skips branches without merge queue", func(t *testing.T) {
		fc := &fakeClient{
			prs: map[int]*gh.PullRequest{
				3: {Number: 3, NodeID: "PR_3", State: "open", Base: gh.PullRequestRef{Ref: "release-1.1"}, Head: gh.PullRequestRef{SHA: "sha3"}},
			},
		}
		acts, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 3, OwnersAppID: 777})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(acts) != 1 || acts[0].Action != "noop" {
			t.Fatalf("expected noop on unmanaged branch, got %+v", acts)
		}
	})

	t.Run("enqueue comment command parsing and authorization", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body string
			want bool
		}{
			{name: "exact", body: "/enqueue", want: true},
			{name: "case insensitive with whitespace", body: "  /EnQueue  \n", want: true},
			{name: "extra argument rejected", body: "/enqueue now", want: false},
			{name: "blockquote ignored", body: "> /enqueue", want: false},
			{name: "fenced block ignored", body: "```\n/enqueue\n```", want: false},
			{name: "html comment ignored", body: "<!--\n/enqueue\n-->", want: false},
		} {
			if got := HasEnqueueCommand(tc.body); got != tc.want {
				t.Errorf("%s: HasEnqueueCommand(%q)=%v, want %v", tc.name, tc.body, got, tc.want)
			}
		}

		// reviewer in default-branch OWNERS can enqueue target PR without enqueueing sibling
		fc := &fakeClient{openBySHA: map[string][]int{"shared": {1, 2}}}
		seedApprovedPR(fc, 1, "PR_1", "shared", ownersApp)
		seedApprovedPR(fc, 2, "PR_2", "shared", ownersApp)
		fc.owners = map[string]map[string][]byte{
			"base1": {"OWNERS": []byte("approvers:\n  - rootowner\nreviewers:\n  - rev\n")},
		}
		acts, err := Run(context.Background(), fc, Options{
			Owner: "o", Repo: "r", PRNumber: 1, OwnersAppID: 777,
			Comment: &CommentContext{Author: "rev", AuthorType: "User", Body: "/enqueue"},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(acts) != 1 || acts[0].PRNumber != 1 || acts[0].Action != "enqueued" || len(fc.enqueued) != 1 || fc.enqueued["PR_1"] != "shared" {
			t.Fatalf("expected only PR_1 enqueued, acts=%+v enqueued=%v", acts, fc.enqueued)
		}

		// held sibling on same base still blocks /enqueue
		fc.enqueued = nil
		fc.prs[2].Labels = []gh.Label{{Name: DefaultHoldLabel}}
		acts, err = Run(context.Background(), fc, Options{
			Owner: "o", Repo: "r", PRNumber: 1, OwnersAppID: 777,
			Comment: &CommentContext{Author: "rev", AuthorType: "User", Body: "/enqueue"},
		})
		if err != nil || len(acts) != 1 || acts[0].Action != "noop" || len(fc.enqueued) != 0 {
			t.Fatalf("expected held sibling to block /enqueue, acts=%+v enqueued=%v err=%v", acts, fc.enqueued, err)
		}

		// non-member and bot comments return noop without enqueueing
		fc.prs[2].Labels = nil
		for _, comment := range []*CommentContext{
			{Author: "outsider", AuthorType: "User", Body: "/enqueue"},
			{Author: "rev", AuthorType: "Bot", Body: "/enqueue"},
			{Author: "some-app[bot]", AuthorType: "User", Body: "/enqueue"},
			{Author: "", AuthorType: "User", Body: "/enqueue"},
			{Author: "rev", AuthorType: "User", Body: "> /enqueue"},
		} {
			acts, err = Run(context.Background(), fc, Options{
				Owner: "o", Repo: "r", PRNumber: 1, OwnersAppID: 777,
				Comment: comment,
			})
			if err != nil || len(acts) != 1 || acts[0].Action != "noop" || len(fc.enqueued) != 0 {
				t.Fatalf("comment %+v: expected noop, acts=%+v enqueued=%v err=%v", comment, acts, fc.enqueued, err)
			}
		}

		// force dequeue and whitespace default branch fail closed
		if _, err := Run(context.Background(), fc, Options{
			Owner: "o", Repo: "r", PRNumber: 1, OwnersAppID: 777, ForceDequeue: true,
			Comment: &CommentContext{Author: "rev", AuthorType: "User", Body: "/enqueue"},
		}); err == nil {
			t.Fatal("expected ForceDequeue with Comment to fail")
		}
		if _, err := Run(context.Background(), fc, Options{
			Owner: "o", Repo: "r", PRNumber: 1, OwnersAppID: 777, DefaultBranch: "main branch",
		}); err == nil {
			t.Fatal("expected whitespace DefaultBranch to fail")
		}
	})

	t.Run("sweep-queued dequeues revoked or held queued PRs across managed branches without enqueuing", func(t *testing.T) {
		var relRef, excludedRef gh.GitRef
		relRef.Ref = "refs/heads/gh-readonly-queue/release-1.1/pr-2-abc"
		relRef.Object.SHA = "mq2"
		excludedRef.Ref = "refs/heads/gh-readonly-queue/release-1.0/pr-3-def"
		excludedRef.Object.SHA = "mq3"
		fc := &fakeClient{
			matchingRefs: []gh.GitRef{relRef, excludedRef},
			prs: map[int]*gh.PullRequest{
				1: {Number: 1, NodeID: "PR_1", State: "open", Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "sha1"}, User: gh.User{ID: 10, Type: "User"}, Commits: 1, ChangedFiles: 1},
				2: {Number: 2, NodeID: "PR_2", State: "open", Base: gh.PullRequestRef{Ref: "release-1.1"}, Head: gh.PullRequestRef{SHA: "sha2"}, User: gh.User{ID: 10, Type: "User"}, Commits: 1, ChangedFiles: 1, Labels: []gh.Label{{Name: "DO NOT MERGE"}}},
				3: {Number: 3, NodeID: "PR_3", State: "open", Base: gh.PullRequestRef{Ref: "release-1.0"}, Head: gh.PullRequestRef{SHA: "sha3"}, User: gh.User{ID: 10, Type: "User"}, Commits: 1, ChangedFiles: 1},
				4: {Number: 4, NodeID: "PR_4", State: "open", Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "sha4"}, User: gh.User{ID: 10, Type: "User"}, Commits: 1, ChangedFiles: 1},
			},
			files: map[int][]gh.PullRequestFile{
				1: {{Filename: "a.go"}},
				2: {{Filename: "b.go"}},
				3: {{Filename: "c.go"}},
				4: {{Filename: "d.go"}},
			},
			reviews: map[int][]gh.Review{
				4: {{ID: 1, User: gh.User{ID: 20, Login: "rootowner", Type: "User"}, State: "APPROVED", CommitID: "sha4"}},
			},
			checks: map[string][]gh.CheckRun{
				"sha1": {{ID: 1, Name: "owners", Status: "queued", App: ownersApp}},
				"sha4": {{ID: 4, Name: "owners", Status: "completed", Conclusion: "success", App: ownersApp}},
			},
			mqEntries: map[string][]gh.MergeQueueEntry{
				"main":        {{PRNumber: 1}, {PRNumber: 4}},
				"release-1.1": {{PRNumber: 2}},
				"release-1.0": {{PRNumber: 3}},
			},
			enqueued: map[string]string{},
		}
		acts, err := Run(context.Background(), fc, Options{
			Owner: "o", Repo: "r", OwnersAppID: ownersApp.ID,
			Branches:    []string{"main", "release-*", "!release-1.0"},
			SweepQueued: true,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(fc.dequeued) != 2 || fc.dequeued[0] != "PR_1" || fc.dequeued[1] != "PR_2" {
			t.Fatalf("expected PR_1 and PR_2 dequeued, got dequeued=%v acts=%+v", fc.dequeued, acts)
		}
		if len(fc.enqueued) != 0 {
			t.Fatalf("expected sweep-queued never to enqueue, got %v", fc.enqueued)
		}
		if _, err := Run(context.Background(), fc, Options{
			Owner: "o", Repo: "r", OwnersAppID: 777, PRNumber: 1, SweepQueued: true,
		}); err == nil {
			t.Fatal("expected SweepQueued with PRNumber to fail")
		}

		// ErrNoMergeQueue on a literal branch is ignored unconditionally even when AutoMerge is false
		fc.dequeued = nil
		fc.mqErrByBranch = map[string]error{"no-queue": gh.ErrNoMergeQueue}
		if _, err := Run(context.Background(), fc, Options{
			Owner: "o", Repo: "r", OwnersAppID: ownersApp.ID,
			Branches:    []string{"main", "no-queue", "release-*", "!release-1.0"},
			SweepQueued: true,
		}); err != nil {
			t.Fatalf("expected ErrNoMergeQueue branch to be skipped without error, got %v", err)
		}
		if len(fc.dequeued) != 2 || fc.dequeued[0] != "PR_1" || fc.dequeued[1] != "PR_2" {
			t.Fatalf("expected PR_1 and PR_2 dequeued despite ErrNoMergeQueue branch, got %v", fc.dequeued)
		}

		// transient error on one branch is returned while still dequeuing other branches
		fc.dequeued = nil
		fc.mqErrByBranch = map[string]error{"broken": errors.New("boom")}
		if _, err := Run(context.Background(), fc, Options{
			Owner: "o", Repo: "r", OwnersAppID: ownersApp.ID,
			Branches:    []string{"broken", "main", "release-*", "!release-1.0"},
			SweepQueued: true,
		}); err == nil {
			t.Fatal("expected joined error for failing branch")
		}
		if len(fc.dequeued) != 2 || fc.dequeued[0] != "PR_1" || fc.dequeued[1] != "PR_2" {
			t.Fatalf("expected PR_1 and PR_2 dequeued despite failing branch, got %v", fc.dequeued)
		}

		// SweepQueued with AutoMerge also disables auto-merge on armed unqueued PRs
		fcAM := &fakeClient{
			prs: map[int]*gh.PullRequest{
				10: {Number: 10, NodeID: "PR_10", State: "open", AutoMerge: &gh.AutoMerge{MergeMethod: "SQUASH"}, User: gh.User{ID: 1, Type: "User"}, Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "sha10"}, Labels: []gh.Label{{Name: "DO NOT MERGE"}}, ChangedFiles: 1, Commits: 1},
			},
			openPRs: []gh.OpenPullRequestSummary{
				{Number: 10, HeadRefOID: "sha10", BaseRefName: "main", AutoMergeEnabled: true},
			},
			mqErrByBranch: map[string]error{"main": gh.ErrNoMergeQueue},
		}
		amActs, err := Run(context.Background(), fcAM, Options{
			Owner: "o", Repo: "r", OwnersAppID: ownersApp.ID,
			Branches: []string{"main"}, AutoMerge: true, SweepQueued: true,
		})
		if err != nil || len(fcAM.autoMergeOff) != 1 || fcAM.autoMergeOff[0] != "PR_10" || len(amActs) != 1 || amActs[0].Action != "auto_merge_disabled" {
			t.Fatalf("expected auto-merge disabled on held unqueued PR, off=%v acts=%+v err=%v", fcAM.autoMergeOff, amActs, err)
		}

		// transient evalErr on checkFailing must not dequeue queued PR
		fcTrans := &fakeClient{
			prs: map[int]*gh.PullRequest{
				11: {Number: 11, NodeID: "PR_11", State: "open", User: gh.User{ID: 1, Type: "User"}, Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "sha11"}, ChangedFiles: 1, Commits: 1},
			},
			files:      map[int][]gh.PullRequestFile{11: {{Filename: "a.go"}}},
			reviewsErr: map[int]error{11: &gh.APIError{StatusCode: 503, Message: "service unavailable"}},
			checks: map[string][]gh.CheckRun{
				"sha11": {{ID: 1, Name: "owners", Status: "completed", Conclusion: "failure", App: ownersApp}},
			},
			mqEntries: map[string][]gh.MergeQueueEntry{"main": {{PRNumber: 11}}},
		}
		if _, err := Run(context.Background(), fcTrans, Options{
			Owner: "o", Repo: "r", OwnersAppID: ownersApp.ID, Branches: []string{"main"}, SweepQueued: true,
		}); err == nil {
			t.Fatal("expected transient evalErr returned")
		}
		if len(fcTrans.dequeued) != 0 {
			t.Fatalf("expected transient evalErr not to dequeue PR_11, dequeued=%v", fcTrans.dequeued)
		}

		// authoritative resting queued check still dequeues even on transient evalErr
		fcQueuedTrans := &fakeClient{
			prs: map[int]*gh.PullRequest{
				11: {Number: 11, NodeID: "PR_11", State: "open", User: gh.User{ID: 1, Type: "User"}, Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "sha11"}, ChangedFiles: 1, Commits: 1},
			},
			files:      map[int][]gh.PullRequestFile{11: {{Filename: "a.go"}}},
			reviewsErr: map[int]error{11: &gh.APIError{StatusCode: 503, Message: "service unavailable"}},
			checks: map[string][]gh.CheckRun{
				"sha11": {{ID: 1, Name: "owners", Status: "queued", Output: gh.CheckRunOutput{Title: "Waiting for OWNERS approval"}, App: ownersApp}},
			},
			mqEntries: map[string][]gh.MergeQueueEntry{"main": {{PRNumber: 11}}},
		}
		if _, err := Run(context.Background(), fcQueuedTrans, Options{
			Owner: "o", Repo: "r", OwnersAppID: ownersApp.ID, Branches: []string{"main"}, SweepQueued: true,
		}); err != nil {
			t.Fatalf("expected authoritative resting queued check to dequeue cleanly, got %v", err)
		}
		if len(fcQueuedTrans.dequeued) != 1 || fcQueuedTrans.dequeued[0] != "PR_11" {
			t.Fatalf("expected PR_11 dequeued on resting queued check, dequeued=%v", fcQueuedTrans.dequeued)
		}

		// upsertComment continues past another bot's 403 marker comment to update our own, avoids duplicates on identical body, and does not swallow rate-limit 403
		fcComment := &fakeClient{
			existingComments: map[int][]gh.IssueComment{
				12: {
					{ID: 77, User: gh.User{Login: "other[bot]", Type: "Bot"}, Body: commentMarker + "\nother"},
					{ID: 78, User: gh.User{Login: "merge[bot]", Type: "Bot"}, Body: commentMarker + "\nold"},
				},
			},
			updateCommentErrBy: map[int64]error{
				77: &gh.APIError{StatusCode: 403, Message: "cannot edit other app comment"},
			},
		}
		if err := upsertComment(context.Background(), fcComment, "o", "r", 12, commentMarker+"\nnew"); err != nil {
			t.Fatalf("expected 403 continue to update own comment, got %v", err)
		}
		if len(fcComment.updatedIDs) != 1 || fcComment.updatedIDs[0] != 78 || len(fcComment.comments) != 1 {
			t.Fatalf("expected update on comment 78 without creating duplicate, updatedIDs=%v comments=%v", fcComment.updatedIDs, fcComment.comments)
		}
		fcComment.existingComments[12][1].Body = commentMarker + "\nnew"
		fcComment.updatedIDs = nil
		fcComment.comments = nil
		if err := upsertComment(context.Background(), fcComment, "o", "r", 12, commentMarker+"\nnew"); err != nil {
			t.Fatalf("expected identical own comment to no-op, got %v", err)
		}
		if len(fcComment.updatedIDs) != 0 || len(fcComment.comments) != 0 {
			t.Fatalf("expected no writes when matching comment already exists, updatedIDs=%v comments=%v", fcComment.updatedIDs, fcComment.comments)
		}
		fcCommentCreate := &fakeClient{
			existingComments: map[int][]gh.IssueComment{
				12: {{ID: 77, User: gh.User{Login: "other[bot]", Type: "Bot"}, Body: commentMarker + "\nold"}},
			},
			updateCommentErr: &gh.APIError{StatusCode: 403, Message: "cannot edit other app comment"},
		}
		if err := upsertComment(context.Background(), fcCommentCreate, "o", "r", 12, commentMarker+"\nnew"); err != nil {
			t.Fatalf("expected 403 fallback to create comment when no own comment exists, got %v", err)
		}
		if len(fcCommentCreate.comments) != 1 || fcCommentCreate.comments[0] != commentMarker+"\nnew" {
			t.Fatalf("expected fallback CreateIssueComment, comments=%v", fcCommentCreate.comments)
		}
		fcCommentRL := &fakeClient{
			existingComments: map[int][]gh.IssueComment{
				12: {{ID: 77, User: gh.User{Login: "merge[bot]", Type: "Bot"}, Body: commentMarker + "\nold"}},
			},
			updateCommentErr: &gh.APIError{StatusCode: 403, Message: "You have exceeded a secondary rate limit", RetryAfter: "60"},
		}
		if err := upsertComment(context.Background(), fcCommentRL, "o", "r", 12, commentMarker+"\nnew"); err == nil {
			t.Fatal("expected rate-limit 403 not to fall through to CreateIssueComment")
		}
		if len(fcCommentRL.comments) != 0 {
			t.Fatalf("expected no duplicate CreateIssueComment on rate-limit 403, comments=%v", fcCommentRL.comments)
		}
	})

	t.Run("self-approved PR enqueues with sibling OWNERS member, dequeues when removed, skips EvaluatePR on unqueued non-passing checks, and caches reads across sweep", func(t *testing.T) {
		fc := &fakeClient{
			branchSHAs: map[string]string{"main": "base1"},
			owners: map[string]map[string][]byte{
				"base1": {
					"OWNERS":             []byte("approvers:\n  - rootowner\n"),
					"pkg/net/OWNERS":     []byte("approvers:\n  - netowner\n"),
					"pkg/storage/OWNERS": []byte("reviewers:\n  - storagerev\n"),
				},
			},
			prs: map[int]*gh.PullRequest{
				5: {
					Number: 5, NodeID: "PR_5", State: "open",
					User: gh.User{ID: 20, Login: "netowner", Type: "User"},
					Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "sha5"},
					ChangedFiles: 1, Commits: 1,
				},
			},
			files:   map[int][]gh.PullRequestFile{5: {{Filename: "pkg/net/dial.go"}}},
			reviews: map[int][]gh.Review{5: {{ID: 1, User: gh.User{ID: 31, Login: "storagerev", Type: "User"}, State: "APPROVED", CommitID: "sha5"}}},
			checks:  map[string][]gh.CheckRun{"sha5": {{ID: 1, Name: "owners", Status: "completed", Conclusion: "success", App: ownersApp}}},
		}
		acts, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 5, OwnersAppID: ownersApp.ID})
		if err != nil || len(acts) != 1 || acts[0].Action != "enqueued" {
			t.Fatalf("expected self-approved PR with sibling OWNERS member to enqueue, acts=%+v err=%v", acts, err)
		}

		// Removing storagerev from pkg/storage/OWNERS dequeues the queued PR even if owners check hasn't updated yet.
		fc.owners["base1"]["pkg/storage/OWNERS"] = []byte("approvers:\n  - storageowner\n")
		fc.mqEntries = map[string][]gh.MergeQueueEntry{"main": {{PRNumber: 5, PRNodeID: "PR_5"}}}
		acts, err = Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 5, OwnersAppID: ownersApp.ID})
		if err != nil || len(acts) != 1 || acts[0].Action != "dequeued" {
			t.Fatalf("expected queued self-approved PR to dequeue after sibling reviewer removed, acts=%+v err=%v", acts, err)
		}

		// Unqueued PR with non-passing owners check (queued, evaluating, failing) skips EvaluatePR unless AutoMerge is enabled AND armed.
		fc.mqEntries = nil
		for _, cr := range []gh.CheckRun{
			{ID: 2, Name: "owners", Status: "queued", Output: gh.CheckRunOutput{Title: "Waiting for OWNERS approval"}, App: ownersApp},
			{ID: 3, Name: "owners", Status: "queued", Output: gh.CheckRunOutput{Title: "Evaluating OWNERS"}, App: ownersApp},
			{ID: 4, Name: "owners", Status: "completed", Conclusion: "failure", App: ownersApp},
		} {
			fc.checks["sha5"] = []gh.CheckRun{cr}
			// AutoMerge: true with pr.AutoMerge == nil -> still skips.
			fc.prs[5].AutoMerge = nil
			fc.listTreeCalls = 0
			acts, err = Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 5, OwnersAppID: ownersApp.ID, AutoMerge: true})
			if err != nil || len(acts) != 1 || acts[0].Action != "noop" || fc.listTreeCalls != 0 {
				t.Fatalf("status=%s/%s AutoMerge=true,nil: expected noop without EvaluatePR, acts=%+v listTreeCalls=%d err=%v", cr.Status, cr.Conclusion, acts, fc.listTreeCalls, err)
			}
			// AutoMerge: false with pr.AutoMerge != nil -> still skips.
			fc.prs[5].AutoMerge = &gh.AutoMerge{MergeMethod: "SQUASH"}
			fc.listTreeCalls = 0
			acts, err = Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 5, OwnersAppID: ownersApp.ID, AutoMerge: false})
			if err != nil || len(acts) != 1 || acts[0].Action != "noop" || fc.listTreeCalls != 0 {
				t.Fatalf("status=%s/%s AutoMerge=false,non-nil: expected noop without EvaluatePR, acts=%+v listTreeCalls=%d err=%v", cr.Status, cr.Conclusion, acts, fc.listTreeCalls, err)
			}
		}

		// Unqueued PR with resting queued owners check AND AutoMerge enabled+armed must still run EvaluatePR and disable auto-merge.
		fc.checks["sha5"] = []gh.CheckRun{{ID: 2, Name: "owners", Status: "queued", Output: gh.CheckRunOutput{Title: "Waiting for OWNERS approval"}, App: ownersApp}}
		fc.prs[5].AutoMerge = &gh.AutoMerge{MergeMethod: "SQUASH"}
		fc.listTreeCalls = 0
		acts, err = Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 5, OwnersAppID: ownersApp.ID, AutoMerge: true})
		if err != nil || len(acts) != 1 || acts[0].Action != "auto_merge_disabled" || len(fc.autoMergeOff) != 1 || fc.listTreeCalls != 1 {
			t.Fatalf("expected unqueued auto-merge PR with resting queued owners check to evaluate and disable auto-merge, acts=%+v off=%v listTreeCalls=%d err=%v", acts, fc.autoMergeOff, fc.listTreeCalls, err)
		}

		// --sweep-queued caches immutable tree and sibling OWNERS reads across multiple queued PRs on the same base SHA.
		fcSweep := &fakeClient{
			branchSHAs: map[string]string{"main": "base1"},
			owners: map[string]map[string][]byte{
				"base1": {
					"OWNERS":             []byte("approvers:\n  - rootowner\n"),
					"pkg/net/OWNERS":     []byte("approvers:\n  - netowner\n"),
					"pkg/storage/OWNERS": []byte("reviewers:\n  - storagerev\n"),
				},
			},
			prs: map[int]*gh.PullRequest{
				10: {Number: 10, NodeID: "PR_10", State: "open", User: gh.User{ID: 20, Login: "netowner", Type: "User"}, Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "sha10"}, ChangedFiles: 1, Commits: 1},
				11: {Number: 11, NodeID: "PR_11", State: "open", User: gh.User{ID: 20, Login: "netowner", Type: "User"}, Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "sha11"}, ChangedFiles: 1, Commits: 1},
			},
			files: map[int][]gh.PullRequestFile{
				10: {{Filename: "pkg/net/dial.go"}},
				11: {{Filename: "pkg/net/dial.go"}},
			},
			reviews: map[int][]gh.Review{
				10: {{ID: 1, User: gh.User{ID: 31, Login: "storagerev", Type: "User"}, State: "APPROVED", CommitID: "sha10"}},
				11: {{ID: 2, User: gh.User{ID: 31, Login: "storagerev", Type: "User"}, State: "APPROVED", CommitID: "sha11"}},
			},
			checks: map[string][]gh.CheckRun{
				"sha10": {{ID: 1, Name: "owners", Status: "completed", Conclusion: "success", App: ownersApp}},
				"sha11": {{ID: 2, Name: "owners", Status: "completed", Conclusion: "success", App: ownersApp}},
			},
			mqEntries: map[string][]gh.MergeQueueEntry{"main": {{PRNumber: 10, PRNodeID: "PR_10"}, {PRNumber: 11, PRNodeID: "PR_11"}}},
		}
		acts, err = Run(context.Background(), fcSweep, Options{Owner: "o", Repo: "r", OwnersAppID: ownersApp.ID, Branches: []string{"main"}, SweepQueued: true})
		if err != nil || len(acts) != 2 || len(fcSweep.dequeued) != 0 {
			t.Fatalf("expected both queued self-approved PRs to stay queued, acts=%+v dequeued=%v err=%v", acts, fcSweep.dequeued, err)
		}
		if fcSweep.listTreeCalls != 1 || fcSweep.getFileCalls != 3 {
			t.Fatalf("expected cached sweep reads (1 ListTree, 3 GetFileRaw), got listTreeCalls=%d getFileCalls=%d", fcSweep.listTreeCalls, fcSweep.getFileCalls)
		}

		// When the underlying client implements BlobBatchReader, merge-queue wires it through ReadCache.
		fcSweep.listTreeCalls = 0
		fcSweep.getFileCalls = 0
		bcSweep := newBatchBlobFakeClient(fcSweep)
		acts, err = Run(context.Background(), bcSweep, Options{Owner: "o", Repo: "r", OwnersAppID: ownersApp.ID, Branches: []string{"main"}, SweepQueued: true})
		if err != nil || len(acts) != 2 || len(fcSweep.dequeued) != 0 {
			t.Fatalf("expected batched sweep queued PRs to stay queued, acts=%+v dequeued=%v err=%v", acts, fcSweep.dequeued, err)
		}
		if bcSweep.blobBatchCalls != 1 || fcSweep.listTreeCalls != 1 || fcSweep.getFileCalls != 2 {
			t.Fatalf("expected 1 GetBlobsBySHA, 1 ListTree, and 2 ancestor GetFileRaw calls (0 sibling REST reads), got batch=%d tree=%d file=%d", bcSweep.blobBatchCalls, fcSweep.listTreeCalls, fcSweep.getFileCalls)
		}
	})
}

type batchBlobFakeClient struct {
	*fakeClient
	blobBatchCalls int
	blobsBySHA     map[string]gh.BlobObject
}

func newBatchBlobFakeClient(fc *fakeClient) *batchBlobFakeClient {
	return &batchBlobFakeClient{
		fakeClient: fc,
		blobsBySHA: make(map[string]gh.BlobObject),
	}
}

func (b *batchBlobFakeClient) ListTree(ctx context.Context, owner, repo, sha string) ([]gh.TreeEntry, bool, error) {
	entries, truncated, err := b.fakeClient.ListTree(ctx, owner, repo, sha)
	if err != nil {
		return nil, false, err
	}
	m := b.owners[sha]
	for i := range entries {
		if data, ok := m[entries[i].Path]; ok {
			sum := sha256.Sum256(data)
			blobSHA := fmt.Sprintf("%x", sum[:20])
			entries[i].SHA = blobSHA
			entries[i].Size = int64(len(data))
			b.blobsBySHA[blobSHA] = gh.BlobObject{
				ByteSize: int64(len(data)),
				Text:     string(data),
				HasText:  true,
			}
		}
	}
	return entries, truncated, nil
}

func (b *batchBlobFakeClient) GetBlobsBySHA(_ context.Context, _, _ string, shas []string) (map[string]gh.BlobObject, error) {
	b.blobBatchCalls++
	out := make(map[string]gh.BlobObject, len(shas))
	for _, s := range shas {
		if blob, ok := b.blobsBySHA[s]; ok {
			out[s] = blob
		}
	}
	return out, nil
}
