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

package ownerscheck

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	gh "github.com/agent-substrate/github-automation/internal/github"
	"github.com/agent-substrate/github-automation/internal/owners"
)

type fakeClient struct {
	mu                    sync.Mutex
	branchSHAs            map[string]string
	branchSHASeq          map[string][]string
	branchSHACalls        map[string]int
	owners                map[string]map[string][]byte // sha -> path -> content
	prs                   map[int]*gh.PullRequest
	prSeq                 map[int][]*gh.PullRequest
	prCalls               map[int]int
	openPRs               []gh.OpenPullRequestSummary
	openBySHA             map[string][]int
	openBySHAErr          error
	openBySHACalls        int
	matchingRefs          []gh.GitRef
	matchingRefsSeq       [][]gh.GitRef
	matchingRefsCalls     int
	matchingRefsErr       error
	lastMatchingRefPrefix string
	listTreeNonRecCalls   int
	files                 map[int][]gh.PullRequestFile
	reviews               map[int][]gh.Review
	baseRefChanged        map[int]time.Time
	baseRefChangedErr     map[int]error
	checkRuns             map[string][]gh.CheckRun
	lastCheckAppID        int64
	cmp                   *gh.Comparison
	cmpByBase             map[string]*gh.Comparison
	lastCmpBase           string
	lastCmpHead           string
	commitFiles           map[string][]gh.PullRequestFile
	mqEntries             []gh.MergeQueueEntry
	callOrder             []string
	createCheckErr        error
	failCompleted         error
	created               []gh.CheckRunRequest
	updated               []gh.CheckRunRequest
	listTreeCalls         int
	getFileCalls          int
	branchHeadCalls       int
	reviewsErrByPR        map[int]error
	updatedIDs            []int64
	coreRem               int
	coreLimit             int
	coreRemKnown          bool
	gqlRem                int
	gqlLimit              int
	gqlRemKnown           bool
	mqEntriesByBranch     map[string][]gh.MergeQueueEntry
	mqEntriesSeq          [][]gh.MergeQueueEntry
	mqEntriesCalls        int
	filesSeq              map[int][][]gh.PullRequestFile
	filesCalls            map[int]int
	treeTruncated         bool
	ownerModes            map[string]string
	getFileErrByPath      map[string]error
}

func (f *fakeClient) RateLimitStatus() gh.RateLimitSnapshot {
	st := gh.RateLimitSnapshot{
		CoreRemaining:    -1,
		CoreLimit:        -1,
		GraphQLRemaining: -1,
		GraphQLLimit:     -1,
	}
	if f.coreRemKnown {
		st.CoreRemaining = f.coreRem
		if f.coreLimit > 0 {
			st.CoreLimit = f.coreLimit
		}
	}
	if f.gqlRemKnown {
		st.GraphQLRemaining = f.gqlRem
		if f.gqlLimit > 0 {
			st.GraphQLLimit = f.gqlLimit
		}
	}
	return st
}

func (f *fakeClient) GetBranchHeadSHA(_ context.Context, _, _, branch string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.branchHeadCalls++
	f.callOrder = append(f.callOrder, "GetBranchHeadSHA:"+branch)
	if seq := f.branchSHASeq[branch]; len(seq) > 0 {
		if f.branchSHACalls == nil {
			f.branchSHACalls = map[string]int{}
		}
		idx := f.branchSHACalls[branch]
		f.branchSHACalls[branch]++
		if idx >= len(seq) {
			idx = len(seq) - 1
		}
		return seq[idx], nil
	}
	sha, ok := f.branchSHAs[branch]
	if !ok {
		return "", errors.New("branch not found")
	}
	return sha, nil
}
func (f *fakeClient) ListTree(_ context.Context, _, _, sha string) ([]gh.TreeEntry, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listTreeCalls++
	m := f.owners[sha]
	entries := make([]gh.TreeEntry, 0, len(m))
	for p := range m {
		mode := "100644"
		if custom := f.ownerModes[p]; custom != "" {
			mode = custom
		}
		entries = append(entries, gh.TreeEntry{Path: p, Type: "blob", Mode: mode})
	}
	return entries, f.treeTruncated, nil
}
func (f *fakeClient) ListTreeNonRecursive(_ context.Context, _, _, treeSHA string) ([]gh.TreeEntry, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listTreeNonRecCalls++
	// Derive non-recursive directory listing from f.owners[sha] using synthetic tree SHAs "<sha>:<dir>".
	rootSHA, dir, hasDir := strings.Cut(treeSHA, ":")
	m, ok := f.owners[rootSHA]
	if !ok {
		return nil, false, nil
	}
	prefix := ""
	if hasDir && dir != "" {
		prefix = dir + "/"
	}
	seen := make(map[string]gh.TreeEntry)
	for p := range m {
		if !strings.HasPrefix(p, prefix) {
			continue
		}
		rest := strings.TrimPrefix(p, prefix)
		if rest == "" {
			continue
		}
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			sub := rest[:slash]
			if _, exists := seen[sub]; !exists {
				subDir := sub
				if prefix != "" {
					subDir = prefix + sub
				}
				seen[sub] = gh.TreeEntry{Path: sub, Type: "tree", Mode: "040000", SHA: rootSHA + ":" + subDir}
			}
			continue
		}
		seen[rest] = gh.TreeEntry{Path: rest, Type: "blob", Mode: "100644", SHA: rootSHA + ":" + p}
	}
	out := make([]gh.TreeEntry, 0, len(seen))
	for _, e := range seen {
		out = append(out, e)
	}
	return out, false, nil
}
func (f *fakeClient) GetFileRaw(_ context.Context, _, _, ref, p string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getFileCalls++
	if err := f.getFileErrByPath[p]; err != nil {
		return nil, err
	}
	b, ok := f.owners[ref][p]
	if !ok {
		return nil, errors.New("not found")
	}
	return b, nil
}
func (f *fakeClient) IsNotFound(error) bool { return false }
func (f *fakeClient) GetPullRequest(_ context.Context, _, _ string, n int) (*gh.PullRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if seq := f.prSeq[n]; len(seq) > 0 {
		if f.prCalls == nil {
			f.prCalls = map[int]int{}
		}
		idx := f.prCalls[n]
		f.prCalls[n]++
		if idx >= len(seq) {
			idx = len(seq) - 1
		}
		return seq[idx], nil
	}
	pr, ok := f.prs[n]
	if !ok {
		return nil, errors.New("pr not found")
	}
	return pr, nil
}
func (f *fakeClient) ListOpenPullRequests(context.Context, string, string, time.Time) ([]gh.OpenPullRequestSummary, error) {
	return f.openPRs, nil
}
func (f *fakeClient) ListOpenPullRequestsByHeadSHA(_ context.Context, _, _, sha string) ([]int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.openBySHACalls++
	if f.openBySHAErr != nil {
		return nil, f.openBySHAErr
	}
	return f.openBySHA[sha], nil
}
func (f *fakeClient) ListMatchingRefs(_ context.Context, _, _, prefix string) ([]gh.GitRef, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastMatchingRefPrefix = prefix
	if f.matchingRefsErr != nil {
		return nil, f.matchingRefsErr
	}
	if len(f.matchingRefsSeq) > 0 {
		idx := f.matchingRefsCalls
		f.matchingRefsCalls++
		if idx >= len(f.matchingRefsSeq) {
			idx = len(f.matchingRefsSeq) - 1
		}
		return slices.Clone(f.matchingRefsSeq[idx]), nil
	}
	return slices.Clone(f.matchingRefs), nil
}
func (f *fakeClient) ListPullRequestFiles(_ context.Context, _, _ string, n int) ([]gh.PullRequestFile, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if seq := f.filesSeq[n]; len(seq) > 0 {
		if f.filesCalls == nil {
			f.filesCalls = map[int]int{}
		}
		idx := f.filesCalls[n]
		f.filesCalls[n]++
		if idx >= len(seq) {
			idx = len(seq) - 1
		}
		return seq[idx], nil
	}
	return f.files[n], nil
}
func (f *fakeClient) ListPullRequestReviews(_ context.Context, _, _ string, n int) ([]gh.Review, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.reviewsErrByPR[n]; err != nil {
		return nil, err
	}
	return f.reviews[n], nil
}
func (f *fakeClient) LatestBaseRefChangedAt(_ context.Context, _, _ string, n int) (time.Time, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.baseRefChangedErr[n]; err != nil {
		return time.Time{}, err
	}
	return f.baseRefChanged[n], nil
}
func (f *fakeClient) ListCheckRunsForRef(_ context.Context, _, _, ref, _ string, appID int64) ([]gh.CheckRun, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastCheckAppID = appID
	return slices.Clone(f.checkRuns[ref]), nil
}
func (f *fakeClient) CreateCheckRun(_ context.Context, _, _ string, req gh.CheckRunRequest) (*gh.CheckRun, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.created = append(f.created, req)
	if f.createCheckErr != nil {
		return nil, f.createCheckErr
	}
	if req.Status == "completed" && f.failCompleted != nil {
		return nil, f.failCompleted
	}
	return &gh.CheckRun{ID: int64(len(f.created)), Name: req.Name, Status: req.Status, Conclusion: req.Conclusion}, nil
}
func (f *fakeClient) UpdateCheckRun(_ context.Context, _, _ string, id int64, req gh.CheckRunRequest) (*gh.CheckRun, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updatedIDs = append(f.updatedIDs, id)
	f.updated = append(f.updated, req)
	if req.Status == "completed" && f.failCompleted != nil {
		return nil, f.failCompleted
	}
	return &gh.CheckRun{ID: id, Name: req.Name, Status: req.Status, Conclusion: req.Conclusion}, nil
}
func (f *fakeClient) CompareCommits(_ context.Context, _, _, base, head string) (*gh.Comparison, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastCmpBase = base
	f.lastCmpHead = head
	if c, ok := f.cmpByBase[base]; ok {
		return c, nil
	}
	return f.cmp, nil
}
func (f *fakeClient) GetCommitFiles(_ context.Context, _, _, sha string) ([]gh.PullRequestFile, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	files, ok := f.commitFiles[sha]
	if !ok {
		return nil, errors.New("commit files not found")
	}
	return files, nil
}
func (f *fakeClient) ListMergeQueueEntries(_ context.Context, _, _, branch string) ([]gh.MergeQueueEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.callOrder = append(f.callOrder, "ListMergeQueueEntries:"+branch)
	if len(f.mqEntriesSeq) > 0 {
		idx := f.mqEntriesCalls
		f.mqEntriesCalls++
		if idx >= len(f.mqEntriesSeq) {
			idx = len(f.mqEntriesSeq) - 1
		}
		return f.mqEntriesSeq[idx], nil
	}
	if entries, ok := f.mqEntriesByBranch[branch]; ok {
		return entries, nil
	}
	return f.mqEntries, nil
}

func baseFixture() *fakeClient {
	return &fakeClient{
		branchSHAs: map[string]string{"main": "livebase111"},
		owners: map[string]map[string][]byte{
			"livebase111": {
				"OWNERS":         []byte("approvers:\n  - rootowner\n"),
				"pkg/net/OWNERS": []byte("approvers:\n  - netowner\n"),
				"pkg/api/OWNERS": []byte("approvers:\n  - apiowner\n"),
			},
		},
		prs:               map[int]*gh.PullRequest{},
		openBySHA:         map[string][]int{},
		files:             map[int][]gh.PullRequestFile{},
		reviews:           map[int][]gh.Review{},
		baseRefChanged:    map[int]time.Time{},
		baseRefChangedErr: map[int]error{},
	}
}

func TestOwnersCheckRules(t *testing.T) {
	t.Run("area owner approves area path", func(t *testing.T) {
		fc := baseFixture()
		fc.prs[1] = &gh.PullRequest{
			Number: 1, State: "open", User: gh.User{ID: 10, Login: "author", Type: "User"},
			Base: gh.PullRequestRef{Ref: "main", SHA: "stalebase"}, Head: gh.PullRequestRef{SHA: "head1"},
			Commits: 1, ChangedFiles: 1,
		}
		fc.files[1] = []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}}
		fc.reviews[1] = []gh.Review{{ID: 100, User: gh.User{ID: 20, Login: "NetOwner", Type: "User"}, State: "APPROVED", CommitID: "head1", SubmittedAt: "2026-12-09T01:00:00Z"}}

		fixedNow := time.Date(2026, 12, 10, 4, 30, 0, 0, time.UTC)
		res, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 1, nowFn: func() time.Time { return fixedNow }})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !res.Approved || len(fc.created) != 1 || fc.created[0].Status != "queued" || fc.created[0].Output.Title != evaluatingTitle || fc.created[0].StartedAt != "2026-12-10T04:30:00Z" || len(fc.updated) != 1 || fc.updatedIDs[0] != 1 || fc.updated[0].Status != "completed" || fc.updated[0].Conclusion != "success" {
			t.Fatalf("expected queued evaluation create with started_at patched to success, got res=%+v created=%+v updated=%+v", res, fc.created, fc.updated)
		}
	})

	t.Run("self-approval blocked for PR author only and invalid author ID fails closed", func(t *testing.T) {
		fc := baseFixture()
		fc.prs[2] = &gh.PullRequest{
			Number: 2, State: "open", User: gh.User{ID: 20, Login: "netowner", Type: "User"},
			Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "head2"},
			Commits: 1, ChangedFiles: 1,
		}
		fc.files[2] = []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}}
		fc.reviews[2] = []gh.Review{{ID: 101, User: gh.User{ID: 20, Login: "netowner", Type: "User"}, State: "APPROVED", CommitID: "head2", SubmittedAt: "2026-12-09T01:00:00Z"}}

		res, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 2})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Approved {
			t.Fatal("expected PR author self-approval to be blocked")
		}
		if !strings.Contains(res.Summary, "self-review ignored (PR author)") {
			t.Errorf("expected summary to explain PR author self-review ignore, got:\n%s", res.Summary)
		}

		// PR with invalid author ID <= 0 fails closed with failure conclusion
		fc.prs[2].User.ID = 0
		if _, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 2}); err == nil {
			t.Fatal("expected error for PR author ID <= 0")
		}
		lastErrCheck := fc.updated[len(fc.updated)-1]
		if lastErrCheck.Status != "completed" || lastErrCheck.Conclusion != "failure" {
			t.Fatalf("expected PR evaluation error to publish completed/failure, got %+v", lastErrCheck)
		}
	})

	t.Run("invalidates approvals at or before latest base_ref_changed timeline event", func(t *testing.T) {
		mkPR := func(submittedAt string, changedAt time.Time, changedErr error) *fakeClient {
			fc := baseFixture()
			fc.prs[2] = &gh.PullRequest{
				Number: 2, State: "open", User: gh.User{ID: 10, Login: "author", Type: "User"},
				Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "head2"},
				Commits: 1, ChangedFiles: 1,
			}
			fc.files[2] = []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}}
			fc.reviews[2] = []gh.Review{{ID: 1, User: gh.User{ID: 20, Login: "netowner", Type: "User"}, State: "APPROVED", CommitID: "head2", SubmittedAt: submittedAt}}
			fc.baseRefChanged[2] = changedAt
			fc.baseRefChangedErr[2] = changedErr
			return fc
		}
		changedAt := time.Date(2026, 12, 9, 2, 0, 0, 0, time.UTC)
		for _, ts := range []string{"2026-12-09T01:30:00Z", "2026-12-09T02:00:00Z", "", "not-rfc3339"} {
			res, err := Run(context.Background(), mkPR(ts, changedAt, nil), Options{Owner: "o", Repo: "r", PRNumber: 2})
			if err != nil {
				t.Fatalf("submitted_at=%q unexpected error: %v", ts, err)
			}
			if res.Approved || !strings.Contains(res.Summary, "stale approval before base branch change") {
				t.Errorf("submitted_at=%q expected stale base branch rejection, got res=%+v", ts, res)
			}
		}
		res, err := Run(context.Background(), mkPR("2026-12-09T02:00:01Z", changedAt, nil), Options{Owner: "o", Repo: "r", PRNumber: 2})
		if err != nil || !res.Approved {
			t.Fatalf("expected approval after base_ref_changed to pass, res=%+v err=%v", res, err)
		}
		if _, err := Run(context.Background(), mkPR("2026-12-09T02:00:01Z", time.Time{}, errors.New("bad timestamp")), Options{Owner: "o", Repo: "r", PRNumber: 2}); err == nil {
			t.Error("expected fail-closed error when LatestBaseRefChangedAt returns an error")
		}
	})

	t.Run("later CHANGES_REQUESTED revokes prior APPROVED, COMMENTED does not", func(t *testing.T) {
		fc := baseFixture()
		fc.prs[3] = &gh.PullRequest{
			Number: 3, State: "open", User: gh.User{ID: 10, Login: "author", Type: "User"},
			Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "head3"},
			Commits: 1, ChangedFiles: 1,
		}
		fc.files[3] = []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}}
		fc.reviews[3] = []gh.Review{
			{ID: 1, User: gh.User{ID: 20, Login: "netowner", Type: "User"}, State: "APPROVED", CommitID: "head3", SubmittedAt: "2026-12-09T01:00:00Z"},
			{ID: 2, User: gh.User{ID: 20, Login: "netowner", Type: "User"}, State: "CHANGES_REQUESTED", CommitID: "head3", SubmittedAt: "2026-12-09T01:05:00Z"},
			{ID: 3, User: gh.User{ID: 20, Login: "netowner", Type: "User"}, State: "COMMENTED", CommitID: "head3", SubmittedAt: "2026-12-09T01:06:00Z"},
		}

		res, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 3})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Approved {
			t.Fatal("expected CHANGES_REQUESTED to revoke approval")
		}
	})

	t.Run("rename requires coverage for both old and new paths", func(t *testing.T) {
		fc := baseFixture()
		fc.prs[4] = &gh.PullRequest{
			Number: 4, State: "open", User: gh.User{ID: 10, Login: "author", Type: "User"},
			Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "head4"},
			Commits: 1, ChangedFiles: 1,
		}
		fc.files[4] = []gh.PullRequestFile{{Filename: "pkg/net/moved.go", PreviousFilename: "pkg/api/old.go", Status: "renamed"}}
		fc.reviews[4] = []gh.Review{{ID: 1, User: gh.User{ID: 20, Login: "netowner", Type: "User"}, State: "APPROVED", CommitID: "head4", SubmittedAt: "2026-12-09T01:00:00Z"}}

		res, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 4})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Approved {
			t.Fatal("expected rename without previous_filename owner approval to fail")
		}
		if !strings.Contains(res.Summary, "pkg/api/old.go") {
			t.Errorf("expected uncovered previous path in summary, got:\n%s", res.Summary)
		}
	})

	t.Run("subdirectory OWNERS allow directory approvers while root OWNERS and .github require root approver", func(t *testing.T) {
		// .github/OWNERS and workflows still require root approver even when netowner approves
		fc := baseFixture()
		fc.prs[5] = &gh.PullRequest{
			Number: 5, State: "open", User: gh.User{ID: 10, Login: "author", Type: "User"},
			Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "head5"},
			Commits: 1, ChangedFiles: 1,
		}
		fc.files[5] = []gh.PullRequestFile{{Filename: ".github/OWNERS"}}
		fc.owners["head5"] = map[string][]byte{".github/OWNERS": []byte("approvers:\n  - netowner\n")}
		fc.reviews[5] = []gh.Review{{ID: 1, User: gh.User{ID: 20, Login: "netowner", Type: "User"}, State: "APPROVED", CommitID: "head5", SubmittedAt: "2026-12-09T01:00:00Z"}}

		res, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 5})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Approved {
			t.Fatal("expected .github/OWNERS edit to require root approver")
		}
		if len(fc.created) != 1 || fc.created[0].Status != "queued" || fc.created[0].Output.Title != evaluatingTitle {
			t.Fatalf("expected PR head check to start queued as %q, got %+v", evaluatingTitle, fc.created)
		}
		if len(fc.updated) != 1 || fc.updated[0].Status != "queued" || fc.updated[0].Conclusion != "" || fc.updated[0].StartedAt == "" {
			t.Fatalf("expected unapproved PR to stay queued with refreshed started_at, got %+v", fc.updated)
		}

		// valid subdirectory OWNERS addition/edit can be approved by directory approver (netowner)
		fcSub := baseFixture()
		fcSub.prs[6] = &gh.PullRequest{
			Number: 6, State: "open", User: gh.User{ID: 10, Login: "author", Type: "User"},
			Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "head6"},
			Commits: 1, ChangedFiles: 1,
		}
		fcSub.files[6] = []gh.PullRequestFile{{Filename: "pkg/net/sub/OWNERS"}}
		fcSub.owners["head6"] = map[string][]byte{"pkg/net/sub/OWNERS": []byte("approvers:\n  - subowner\n")}
		fcSub.reviews[6] = []gh.Review{{ID: 1, User: gh.User{ID: 20, Login: "netowner", Type: "User"}, State: "APPROVED", CommitID: "head6", SubmittedAt: "2026-12-09T01:00:00Z"}}

		resSub, err := Run(context.Background(), fcSub, Options{Owner: "o", Repo: "r", PRNumber: 6})
		if err != nil || !resSub.Approved {
			t.Fatalf("expected valid subdirectory OWNERS edit approved by directory approver, res=%+v err=%v", resSub, err)
		}

		// invalid subdirectory OWNERS syntax at PR head publishes completed/failure without failing Run/RunSweep
		fcBad := baseFixture()
		fcBad.prs[7] = &gh.PullRequest{
			Number: 7, State: "open", User: gh.User{ID: 10, Login: "author", Type: "User"},
			Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "head7"},
			Commits: 1, ChangedFiles: 1,
		}
		fcBad.files[7] = []gh.PullRequestFile{{Filename: "pkg/net/OWNERS"}}
		fcBad.owners["head7"] = map[string][]byte{"pkg/net/OWNERS": []byte("labels:\n  - area/net\n")}
		fcBad.reviews[7] = []gh.Review{{ID: 1, User: gh.User{ID: 20, Login: "netowner", Type: "User"}, State: "APPROVED", CommitID: "head7", SubmittedAt: "2026-12-09T01:00:00Z"}}

		resBad, err := Run(context.Background(), fcBad, Options{Owner: "o", Repo: "r", PRNumber: 7})
		if err != nil {
			t.Fatalf("expected deterministic invalid OWNERS to return nil error (avoiding sweep failure), got %v", err)
		}
		if resBad.Approved || !resBad.ValidationFailed {
			t.Fatalf("expected invalid OWNERS to block approval with ValidationFailed=true, got %+v", resBad)
		}
		if len(fcBad.updated) != 1 || fcBad.updated[0].Status != "completed" || fcBad.updated[0].Conclusion != "failure" || fcBad.updated[0].Output.Title != "Invalid OWNERS file" {
			t.Fatalf("expected invalid OWNERS check run to finish completed/failure, got %+v", fcBad.updated)
		}
	})

	t.Run("hold label blocks approval", func(t *testing.T) {
		fc := baseFixture()
		fc.prs[6] = &gh.PullRequest{
			Number: 6, State: "open", User: gh.User{ID: 10, Login: "author", Type: "User"},
			Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "head6"},
			Labels:  []gh.Label{{Name: DefaultHoldLabel}},
			Commits: 1, ChangedFiles: 1,
		}
		fc.files[6] = []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}}
		fc.reviews[6] = []gh.Review{{ID: 1, User: gh.User{ID: 20, Login: "netowner", Type: "User"}, State: "APPROVED", CommitID: "head6", SubmittedAt: "2026-12-09T01:00:00Z"}}

		res, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 6})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Approved || !res.Decisions[0].Held {
			t.Fatalf("expected hold label to block approval, got %+v", res)
		}
		if len(fc.updated) != 1 || fc.updated[0].Status != "queued" || fc.updated[0].Conclusion != "" || fc.updated[0].Output.Title != "Blocked by hold label" {
			t.Fatalf("expected held PR to stay queued with hold title, got %+v", fc.updated)
		}
	})

	t.Run("head_sha lookup evaluates every matching open PR", func(t *testing.T) {
		fc := baseFixture()
		fc.branchSHAs["release-1.1"] = "livebase111"
		fc.openBySHA["sharedsha"] = []int{10, 11}
		fc.prs[10] = &gh.PullRequest{
			Number: 10, State: "open", User: gh.User{ID: 1, Login: "a", Type: "User"},
			Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "sharedsha"},
			Commits: 1, ChangedFiles: 1,
		}
		fc.prs[11] = &gh.PullRequest{
			Number: 11, State: "open", User: gh.User{ID: 1, Login: "a", Type: "User"},
			Base: gh.PullRequestRef{Ref: "release-1.1"}, Head: gh.PullRequestRef{SHA: "sharedsha"},
			Commits: 1, ChangedFiles: 1,
		}
		fc.files[10] = []gh.PullRequestFile{{Filename: "pkg/net/a.go"}}
		fc.files[11] = []gh.PullRequestFile{{Filename: "pkg/net/a.go"}}
		// only PR #10 is approved; PR #11 is not
		fc.reviews[10] = []gh.Review{{ID: 1, User: gh.User{ID: 20, Login: "netowner", Type: "User"}, State: "APPROVED", CommitID: "sharedsha"}}

		res, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", HeadSHA: "sharedsha"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Approved || len(res.Decisions) != 2 {
			t.Fatalf("expected both PRs evaluated and overall unapproved, got %+v", res)
		}
		if len(fc.updated) != 1 || fc.updated[0].Status != "queued" || fc.updated[0].Conclusion != "" {
			t.Fatalf("expected multi-PR unapproved head to stay queued, got %+v", fc.updated)
		}
	})

	t.Run("PR event skips moved head without publishing", func(t *testing.T) {
		fc := baseFixture()
		fc.prs[10] = &gh.PullRequest{
			Number: 10, State: "open", User: gh.User{ID: 1, Login: "a", Type: "User"},
			Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "newsha"},
			Commits: 1, ChangedFiles: 1,
		}
		res, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 10, HeadSHA: "oldsha"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !res.SkippedNoPR || len(fc.created) != 0 || len(fc.updated) != 0 {
			t.Fatalf("expected skip with no check run, got res=%+v created=%+v updated=%+v", res, fc.created, fc.updated)
		}
	})

	t.Run("closed or retargeted PR re-evaluates remaining open managed siblings", func(t *testing.T) {
		mkShared := func() *fakeClient {
			fc := baseFixture()
			fc.openBySHA["shared"] = []int{10, 12}
			fc.prs[10] = &gh.PullRequest{
				Number: 10, State: "open", User: gh.User{ID: 1, Login: "a", Type: "User"},
				Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "shared"},
				Commits: 1, ChangedFiles: 1,
			}
			fc.files[10] = []gh.PullRequestFile{{Filename: "pkg/net/a.go"}}
			fc.reviews[10] = []gh.Review{{ID: 1, User: gh.User{ID: 20, Login: "netowner", Type: "User"}, State: "APPROVED", CommitID: "shared"}}
			fc.prs[12] = &gh.PullRequest{
				Number: 12, State: "closed", User: gh.User{ID: 2, Login: "b", Type: "User"},
				Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "shared"},
				Labels: []gh.Label{{Name: DefaultHoldLabel}}, Commits: 1, ChangedFiles: 1,
			}
			return fc
		}

		// closed held twin unblocks open approved sibling
		fcClosed := mkShared()
		res, err := Run(context.Background(), fcClosed, Options{Owner: "o", Repo: "r", PRNumber: 12, HeadSHA: "shared", ManagedBases: []string{"main"}})
		if err != nil || !res.Approved || !res.Published {
			t.Fatalf("expected closed held twin to unblock open sibling, res=%+v err=%v", res, err)
		}

		// open held twin retargeted to an unmanaged branch unblocks open managed sibling
		fcRetarget := mkShared()
		fcRetarget.prs[12].State = "open"
		fcRetarget.prs[12].Base.Ref = "unmanaged"
		res, err = Run(context.Background(), fcRetarget, Options{Owner: "o", Repo: "r", PRNumber: 12, HeadSHA: "shared", ManagedBases: []string{"main"}})
		if err != nil || !res.Approved || !res.Published {
			t.Fatalf("expected retargeted PR to unblock open managed sibling, res=%+v err=%v", res, err)
		}

		// closed PR with no open sibling returns SkippedNoPR without publishing
		fcAlone := baseFixture()
		fcAlone.prs[12] = &gh.PullRequest{
			Number: 12, State: "closed", User: gh.User{ID: 2, Login: "b", Type: "User"},
			Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "alone"},
		}
		res, err = Run(context.Background(), fcAlone, Options{Owner: "o", Repo: "r", PRNumber: 12, HeadSHA: "alone", ManagedBases: []string{"main"}})
		if err != nil || !res.SkippedNoPR || len(fcAlone.created) != 0 || len(fcAlone.updated) != 0 {
			t.Fatalf("expected SkippedNoPR with no publish, res=%+v created=%+v updated=%+v err=%v", res, fcAlone.created, fcAlone.updated, err)
		}
	})

	t.Run("PR event evaluates all open PRs sharing head SHA", func(t *testing.T) {
		fc := baseFixture()
		fc.branchSHAs["release-1.1"] = "livebase111"
		fc.openBySHA["sharedsha"] = []int{10, 11}
		fc.prs[10] = &gh.PullRequest{
			Number: 10, State: "open", User: gh.User{ID: 1, Login: "a", Type: "User"},
			Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "sharedsha"},
			Commits: 1, ChangedFiles: 1,
		}
		fc.prs[11] = &gh.PullRequest{
			Number: 11, State: "open", User: gh.User{ID: 1, Login: "a", Type: "User"},
			Base: gh.PullRequestRef{Ref: "release-1.1"}, Head: gh.PullRequestRef{SHA: "sharedsha"},
			Commits: 1, ChangedFiles: 1,
		}
		fc.files[10] = []gh.PullRequestFile{{Filename: "pkg/net/a.go"}}
		fc.files[11] = []gh.PullRequestFile{{Filename: "pkg/net/a.go"}}
		fc.reviews[10] = []gh.Review{{ID: 1, User: gh.User{ID: 20, Login: "netowner", Type: "User"}, State: "APPROVED", CommitID: "sharedsha"}}

		res, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 10, HeadSHA: "sharedsha"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Approved || len(res.Decisions) != 2 {
			t.Fatalf("expected sibling PR to be evaluated and block approval, got %+v", res)
		}

		// unmanaged sibling base does not veto when ManagedBases is configured (case-sensitive)
		res2, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 10, HeadSHA: "sharedsha", ManagedBases: []string{"main"}})
		if err != nil {
			t.Fatalf("unexpected error with ManagedBases: %v", err)
		}
		if !res2.Approved || len(res2.Decisions) != 1 || res2.Decisions[0].PRNumber != 10 {
			t.Fatalf("expected only managed PR #10 approved, got %+v", res2)
		}
		// duplicate unapproved PR on the same managed base does not veto approved PR #10
		fc.openBySHA["sharedsha"] = []int{10, 12}
		fc.prs[12] = &gh.PullRequest{
			Number: 12, State: "open", User: gh.User{ID: 2, Login: "b", Type: "User"},
			Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "sharedsha"},
			Commits: 1, ChangedFiles: 1,
		}
		fc.files[12] = []gh.PullRequestFile{{Filename: "pkg/net/a.go"}}
		res3, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 10, HeadSHA: "sharedsha"})
		if err != nil {
			t.Fatalf("unexpected error with same-base sibling: %v", err)
		}
		if !res3.Approved {
			t.Fatalf("expected approved PR #10 to satisfy base main despite unapproved sibling PR #12, got %+v", res3)
		}
		// held sibling on the same base fails the base group even when twin PR #10 is approved
		fc.prs[12].Labels = []gh.Label{{Name: DefaultHoldLabel}}
		resHeld, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 10, HeadSHA: "sharedsha"})
		if err != nil {
			t.Fatalf("unexpected error with held same-base sibling: %v", err)
		}
		if resHeld.Approved {
			t.Fatalf("expected held sibling PR #12 to block base group main, got %+v", resHeld)
		}
		fc.prs[12].Labels = nil
		// active gh-readonly-queue ref on any branch skips publishing without creating a check run
		fc.created = nil
		fc.updated = nil
		var qRef gh.GitRef
		qRef.Ref = "refs/heads/gh-readonly-queue/other-branch/pr-99"
		qRef.Object.SHA = "sharedsha"
		fc.matchingRefs = []gh.GitRef{qRef}
		res4, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 10, HeadSHA: "sharedsha"})
		if err != nil || !res4.SkippedNoPR || len(fc.created) != 0 || len(fc.updated) != 0 {
			t.Fatalf("expected skip for active merge queue ref SHA, got res=%+v created=%+v updated=%+v err=%v", res4, fc.created, fc.updated, err)
		}
	})

	t.Run("markInProgress failure in HeadSHA mode does not issue redundant CreateCheckRun", func(t *testing.T) {
		fc := baseFixture()
		fc.openBySHA["h1"] = []int{1}
		fc.prs[1] = &gh.PullRequest{Number: 1, State: "open", Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "h1"}, Commits: 1, ChangedFiles: 1}
		fc.createCheckErr = errors.New("boom")
		if _, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", HeadSHA: "h1"}); err == nil {
			t.Fatal("expected markInProgress error")
		}
		if len(fc.created) != 1 || len(fc.updated) != 0 {
			t.Fatalf("expected single CreateCheckRun attempt, got created=%d updated=%d", len(fc.created), len(fc.updated))
		}
	})

	t.Run("snapshot consistency checks fail closed", func(t *testing.T) {
		mkBase := func() *fakeClient {
			fc := baseFixture()
			fc.prs[1] = &gh.PullRequest{
				Number: 1, State: "open", User: gh.User{ID: 10, Type: "User"},
				Base: gh.PullRequestRef{Ref: "main", SHA: "b1"}, Head: gh.PullRequestRef{SHA: "h1"},
				Commits: 1, ChangedFiles: 1,
			}
			fc.files[1] = []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}}
			fc.reviews[1] = []gh.Review{{ID: 1, User: gh.User{ID: 20, Login: "netowner", Type: "User"}, State: "APPROVED", CommitID: "h1"}}
			return fc
		}
		cases := []struct {
			name   string
			mutate func(*fakeClient)
		}{
			{"file count mismatch", func(fc *fakeClient) { fc.prs[1].ChangedFiles = 2 }},
			{"commit count changed on refetch", func(fc *fakeClient) {
				after := *fc.prs[1]
				after.Commits = 2
				fc.prSeq = map[int][]*gh.PullRequest{1: {fc.prs[1], &after, &after, fc.prs[1]}}
			}},
			{"invalid backslash path", func(fc *fakeClient) { fc.files[1] = []gh.PullRequestFile{{Filename: `pkg\net\dial.go`}} }},
			{"head changed on refetch", func(fc *fakeClient) {
				after := *fc.prs[1]
				after.Head.SHA = "h2"
				fc.prSeq = map[int][]*gh.PullRequest{1: {fc.prs[1], &after}}
			}},
			{"base ref changed on refetch", func(fc *fakeClient) {
				after := *fc.prs[1]
				after.Base.Ref = "release-1.0"
				fc.prSeq = map[int][]*gh.PullRequest{1: {fc.prs[1], &after}}
			}},
			{"repeated hold label drift fails closed", func(fc *fakeClient) {
				held := *fc.prs[1]
				held.Labels = []gh.Label{{Name: DefaultHoldLabel}}
				fc.prSeq = map[int][]*gh.PullRequest{1: {fc.prs[1], &held, &held, fc.prs[1]}}
			}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				fc := mkBase()
				tc.mutate(fc)
				if _, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 1, HeadSHA: "h1"}); err == nil {
					t.Fatalf("expected error for %s", tc.name)
				}
			})
		}

		t.Run("ignores Base.SHA advance during evaluation", func(t *testing.T) {
			fc := mkBase()
			after := *fc.prs[1]
			after.Base.SHA = "b2"
			fc.prSeq = map[int][]*gh.PullRequest{1: {fc.prs[1], &after}}
			res, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 1, HeadSHA: "h1"})
			if err != nil || !res.Approved {
				t.Fatalf("expected approval despite Base.SHA advance, res=%+v err=%v", res, err)
			}
		})

		t.Run("retries once when hold label drifts and stabilizes", func(t *testing.T) {
			fc := mkBase()
			held := *fc.prs[1]
			held.Labels = []gh.Label{{Name: DefaultHoldLabel}}
			fc.prSeq = map[int][]*gh.PullRequest{1: {fc.prs[1], &held, &held, &held}}
			res, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 1, HeadSHA: "h1"})
			if err != nil {
				t.Fatalf("expected single drift retry to succeed, got %v", err)
			}
			if res.Approved || !res.Decisions[0].Held {
				t.Fatalf("expected held decision after retry, got %+v", res)
			}
		})
	})

	t.Run("joins fail-closed publish error", func(t *testing.T) {
		fc := baseFixture()
		pubErr := errors.New("check run api down")
		fc.failCompleted = pubErr
		fc.prs[1] = &gh.PullRequest{
			Number: 1, State: "open", User: gh.User{ID: 10, Type: "User"}, Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "h1"},
			Commits: 1, ChangedFiles: 2,
		}
		fc.files[1] = []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}}

		_, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 1, HeadSHA: "h1"})
		if !errors.Is(err, pubErr) {
			t.Fatalf("expected joined publish error, got %v", err)
		}
	})

	t.Run("RunSweep continues past errors and skips unchanged check runs", func(t *testing.T) {
		fc := baseFixture()
		fc.openPRs = []gh.OpenPullRequestSummary{
			{Number: 1, HeadRefOID: "badsha", BaseRefName: "main"},
			{Number: 2, HeadRefOID: "goodsha", BaseRefName: "main"},
		}
		fc.openBySHA["badsha"] = []int{1}
		fc.openBySHA["goodsha"] = []int{2}
		fc.prs[1] = &gh.PullRequest{Number: 1, State: "open", Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "badsha"}, ChangedFiles: 2, Commits: 1}
		fc.prs[2] = &gh.PullRequest{Number: 2, State: "open", User: gh.User{ID: 10, Type: "User"}, Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "goodsha"}, ChangedFiles: 1, Commits: 1}
		fc.files[2] = []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}}
		fc.reviews[2] = []gh.Review{{ID: 1, User: gh.User{ID: 20, Login: "netowner", Type: "User"}, State: "APPROVED", CommitID: "goodsha"}}

		dry, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", HeadSHA: "goodsha", DryRun: true})
		if err != nil {
			t.Fatalf("dry run failed: %v", err)
		}
		fc.checkRuns = map[string][]gh.CheckRun{
			"goodsha": {{
				ID:         9,
				Name:       DefaultCheckName,
				Status:     "completed",
				Conclusion: "success",
				Output:     gh.CheckRunOutput{Title: dry.Title, Summary: dry.Summary},
				App: &struct {
					ID   int64  `json:"id"`
					Slug string `json:"slug"`
				}{ID: 777, Slug: "substrate-owners-bot"},
			}},
		}
		fc.openBySHACalls = 0
		results, err := RunSweep(context.Background(), fc, Options{Owner: "o", Repo: "r", OwnersAppID: 777}, 0)
		if err == nil {
			t.Fatal("expected joined error from badsha")
		}
		if len(results) != 1 || results[0].TargetSHA != "goodsha" || results[0].Published {
			t.Fatalf("expected goodsha evaluated and dedup-skipped, got %+v", results)
		}
		if fc.openBySHACalls != 0 {
			t.Fatalf("expected full sweep (since=0) to reuse ListOpenPullRequests without calling ListOpenPullRequestsByHeadSHA, got %d calls", fc.openBySHACalls)
		}

		// incremental sweep (since > 0) reuses the full open-PR snapshot without N+1 ListOpenPullRequestsByHeadSHA calls
		if _, err := RunSweep(context.Background(), fc, Options{Owner: "o", Repo: "r", OwnersAppID: 777}, 30*time.Minute); err == nil {
			t.Fatal("expected joined error from badsha on incremental sweep")
		}
		if fc.openBySHACalls != 0 {
			t.Fatalf("expected incremental sweep (since>0) to reuse ListOpenPullRequests with 0 ListOpenPullRequestsByHeadSHA calls, got %d", fc.openBySHACalls)
		}

		// non-dry-run sweep requires OwnersAppID > 0; dry-run allows 0
		if _, err := RunSweep(context.Background(), fc, Options{Owner: "o", Repo: "r"}, 0); err == nil {
			t.Fatal("expected RunSweep without OwnersAppID to fail when DryRun is false")
		}
		fcDry := baseFixture()
		fcDry.openPRs = []gh.OpenPullRequestSummary{{Number: 2, HeadRefOID: "goodsha", BaseRefName: "main"}}
		fcDry.prs[2] = fc.prs[2]
		fcDry.files[2] = fc.files[2]
		fcDry.reviews[2] = fc.reviews[2]
		if res, err := RunSweep(context.Background(), fcDry, Options{Owner: "o", Repo: "r", DryRun: true}, 0); err != nil || len(res) != 1 {
			t.Fatalf("expected dry-run sweep with OwnersAppID=0 to succeed, res=%+v err=%v", res, err)
		}
	})

	t.Run("RunSweep respects OwnersAppID, skips young pending or newer runs, recovers stale pending, and dedups error runs", func(t *testing.T) {
		baseTime := time.Date(2026, 12, 10, 4, 0, 0, 0, time.UTC)
		ownersApp := &struct {
			ID   int64  `json:"id"`
			Slug string `json:"slug"`
		}{ID: 777, Slug: "substrate-owners-bot"}
		otherApp := &struct {
			ID   int64  `json:"id"`
			Slug string `json:"slug"`
		}{ID: 999, Slug: "other-bot"}

		mkSweepClient := func(runs []gh.CheckRun) *fakeClient {
			fc := baseFixture()
			fc.openPRs = []gh.OpenPullRequestSummary{{Number: 2, HeadRefOID: "goodsha", BaseRefName: "main"}}
			fc.openBySHA["goodsha"] = []int{2}
			fc.prs[2] = &gh.PullRequest{Number: 2, State: "open", User: gh.User{ID: 10, Type: "User"}, Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "goodsha"}, ChangedFiles: 1, Commits: 1}
			fc.files[2] = []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}}
			fc.reviews[2] = []gh.Review{{ID: 1, User: gh.User{ID: 20, Login: "netowner", Type: "User"}, State: "APPROVED", CommitID: "goodsha"}}
			fc.checkRuns = map[string][]gh.CheckRun{"goodsha": runs}
			return fc
		}
		opts := Options{Owner: "o", Repo: "r", OwnersAppID: 777, nowFn: func() time.Time { return baseTime }}

		// young in_progress run for owners app -> skip
		fcYoung := mkSweepClient([]gh.CheckRun{
			{ID: 10, Name: DefaultCheckName, Status: "in_progress", StartedAt: baseTime.Add(-2 * time.Minute), App: ownersApp},
			{ID: 99, Name: DefaultCheckName, Status: "completed", Conclusion: "failure", App: otherApp},
		})
		res, err := RunSweep(context.Background(), fcYoung, opts, 0)
		if err != nil || len(res) != 1 || res[0].Published || fcYoung.lastCheckAppID != 777 {
			t.Fatalf("expected young in_progress skipped with appID=777, res=%+v appID=%d err=%v", res, fcYoung.lastCheckAppID, err)
		}

		// young queued evaluation run for owners app -> skip
		fcYoungQueuedEval := mkSweepClient([]gh.CheckRun{
			{ID: 10, Name: DefaultCheckName, Status: "queued", StartedAt: baseTime.Add(-2 * time.Minute), Output: gh.CheckRunOutput{Title: evaluatingTitle}, App: ownersApp},
		})
		res, err = RunSweep(context.Background(), fcYoungQueuedEval, opts, 0)
		if err != nil || len(res) != 1 || res[0].Published {
			t.Fatalf("expected young queued evaluation skipped, res=%+v err=%v", res, err)
		}

		// young resting queued run -> do not wait for grace window once PR is approved
		fcRestingQueued := mkSweepClient([]gh.CheckRun{
			{ID: 10, Name: DefaultCheckName, Status: "queued", StartedAt: baseTime.Add(-2 * time.Minute), Output: gh.CheckRunOutput{Title: "Waiting for OWNERS approval"}, App: ownersApp},
		})
		res, err = RunSweep(context.Background(), fcRestingQueued, opts, 0)
		if err != nil || len(res) != 1 || !res[0].Published {
			t.Fatalf("expected resting queued run updated immediately once approved, res=%+v err=%v", res, err)
		}

		// identical resting queued run -> deduplicated without republish
		fcSameQueued := mkSweepClient(nil)
		fcSameQueued.reviews[2] = nil
		firstRes, err := RunSweep(context.Background(), fcSameQueued, opts, 0)
		if err != nil || len(firstRes) != 1 || !firstRes[0].Published || len(fcSameQueued.created) != 1 || fcSameQueued.created[0].Status != "queued" {
			t.Fatalf("expected initial unapproved sweep to publish queued check, res=%+v created=%+v err=%v", firstRes, fcSameQueued.created, err)
		}
		fcSameQueued.checkRuns["goodsha"] = []gh.CheckRun{{
			ID:        11,
			Name:      DefaultCheckName,
			Status:    "queued",
			StartedAt: baseTime.Add(-2 * time.Minute),
			Output:    fcSameQueued.created[0].Output,
			App:       ownersApp,
		}}
		secondRes, err := RunSweep(context.Background(), fcSameQueued, opts, 0)
		if err != nil || len(secondRes) != 1 || secondRes[0].Published {
			t.Fatalf("expected identical resting queued run skipped, res=%+v err=%v", secondRes, err)
		}

		// stale in_progress run (>= 10m) -> republish
		fcStale := mkSweepClient([]gh.CheckRun{
			{ID: 10, Name: DefaultCheckName, Status: "in_progress", StartedAt: baseTime.Add(-11 * time.Minute), App: ownersApp},
		})
		res, err = RunSweep(context.Background(), fcStale, opts, 0)
		if err != nil || len(res) != 1 || !res[0].Published {
			t.Fatalf("expected stale in_progress republished, res=%+v err=%v", res, err)
		}

		// pending run with zero StartedAt is treated as stale -> republish
		fcZeroStart := mkSweepClient([]gh.CheckRun{
			{ID: 10, Name: DefaultCheckName, Status: "in_progress", App: ownersApp},
		})
		res, err = RunSweep(context.Background(), fcZeroStart, opts, 0)
		if err != nil || len(res) != 1 || !res[0].Published {
			t.Fatalf("expected zero-StartedAt pending run treated as stale and republished, res=%+v err=%v", res, err)
		}

		// completed run newer than evalStartedAt -> skip
		fcNewer := mkSweepClient([]gh.CheckRun{
			{ID: 10, Name: DefaultCheckName, Status: "completed", Conclusion: "failure", CompletedAt: baseTime.Add(time.Second), App: ownersApp},
		})
		res, err = RunSweep(context.Background(), fcNewer, opts, 0)
		if err != nil || len(res) != 1 || res[0].Published {
			t.Fatalf("expected newer completed run skipped, res=%+v err=%v", res, err)
		}

		// full sweep anchors freshness at ListOpenPullRequests start, before per-SHA evaluation
		tick := 0
		advancingOpts := Options{
			Owner: "o", Repo: "r", OwnersAppID: 777,
			nowFn: func() time.Time {
				tick++
				if tick == 1 {
					return baseTime
				}
				return baseTime.Add(30 * time.Second)
			},
		}
		fcAfterList := mkSweepClient([]gh.CheckRun{
			{ID: 10, Name: DefaultCheckName, Status: "completed", Conclusion: "failure", CompletedAt: baseTime.Add(10 * time.Second), App: ownersApp},
		})
		res, err = RunSweep(context.Background(), fcAfterList, advancingOpts, 0)
		if err != nil || len(res) != 1 || res[0].Published {
			t.Fatalf("expected run completed after ListOpenPullRequests start to skip publish on full sweep, res=%+v err=%v", res, err)
		}

		// fail-closed error run deduped when matching latest failure
		fcErr := baseFixture()
		fcErr.openPRs = []gh.OpenPullRequestSummary{{Number: 1, HeadRefOID: "badsha", BaseRefName: "main"}}
		fcErr.openBySHA["badsha"] = []int{1}
		fcErr.prs[1] = &gh.PullRequest{Number: 1, State: "open", Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "badsha"}, ChangedFiles: 2, Commits: 1}
		if _, err := RunSweep(context.Background(), fcErr, opts, 0); err == nil {
			t.Fatal("expected error from badsha")
		}
		if len(fcErr.created) != 1 {
			t.Fatalf("expected 1 fail-closed check run on first sweep, got %d", len(fcErr.created))
		}
		fcErr.checkRuns = map[string][]gh.CheckRun{
			"badsha": {{ID: 20, Name: DefaultCheckName, Status: "completed", Conclusion: "failure", Output: fcErr.created[0].Output, App: ownersApp}},
		}
		if _, err := RunSweep(context.Background(), fcErr, opts, 0); err == nil {
			t.Fatal("expected error still returned on deduped fail-closed sweep")
		}
		if len(fcErr.created) != 1 {
			t.Fatalf("expected duplicate fail-closed check run skipped, got %d", len(fcErr.created))
		}
	})

	t.Run("truncateSummary keeps valid utf8 below GitHub limit", func(t *testing.T) {
		long := strings.Repeat("é", 40000)
		got := truncateSummary(long)
		if len(got) > maxCheckSummaryBytes || !utf8.ValidString(got) || !strings.HasSuffix(got, summaryTruncSuffix) {
			t.Fatalf("unexpected truncated summary: len=%d valid=%v", len(got), utf8.ValidString(got))
		}
	})
}

func TestMergeGroupVerification(t *testing.T) {
	t.Run("maps commits via mergeQueue entries and passes when all PRs approved", func(t *testing.T) {
		fc := baseFixture()
		fc.prs[7] = &gh.PullRequest{
			Number: 7, State: "open", User: gh.User{ID: 10, Login: "author", Type: "User"},
			Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "prhead7"},
			Commits: 1, ChangedFiles: 1,
		}
		fc.files[7] = []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}}
		fc.reviews[7] = []gh.Review{{ID: 1, User: gh.User{ID: 20, Login: "netowner", Type: "User"}, State: "APPROVED", CommitID: "prhead7"}}
		fc.cmp = &gh.Comparison{
			Status:       "ahead",
			TotalCommits: 1,
			Commits:      []gh.Commit{{SHA: "mqsquash7", Parents: []gh.CommitRef{{SHA: "livebase111"}}}},
		}
		fc.commitFiles = map[string][]gh.PullRequestFile{
			"mqsquash7": {{Filename: "pkg/net/dial.go"}},
		}
		fc.mqEntries = []gh.MergeQueueEntry{{HeadCommitOID: "mqsquash7", PRNumber: 7, PRHeadRefOID: "prhead7", PRState: "OPEN"}}

		res, err := Run(context.Background(), fc, Options{
			Owner: "o", Repo: "r", BaseRef: "refs/heads/main",
			MergeGroupHead: "mqsquash7",
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if fc.lastCmpBase != "livebase111" {
			t.Fatalf("expected compare against live base livebase111, got %q", fc.lastCmpBase)
		}
		if len(fc.callOrder) < 2 || fc.callOrder[0] != "ListMergeQueueEntries:main" || fc.callOrder[1] != "GetBranchHeadSHA:main" {
			t.Fatalf("expected ListMergeQueueEntries before GetBranchHeadSHA, got %v", fc.callOrder)
		}
		if !res.Approved || len(fc.created) != 1 || fc.created[0].Status != "in_progress" || len(fc.updated) != 1 || fc.updated[0].HeadSHA != "mqsquash7" || fc.updated[0].Conclusion != "success" {
			t.Fatalf("expected in_progress patched to success on mqsquash7, got res=%+v created=%+v updated=%+v", res, fc.created, fc.updated)
		}
	})

	t.Run("loads OWNERS at squash parent SHA and enforces commit file subset and case-sensitive base", func(t *testing.T) {
		fc := baseFixture()
		fc.owners["mqsquash1"] = map[string][]byte{
			"OWNERS":         []byte("approvers:\n  - rootowner\n"),
			"pkg/net/OWNERS": []byte("approvers:\n  - newnetowner\n"),
		}
		fc.prs[1] = &gh.PullRequest{
			Number: 1, State: "open", User: gh.User{ID: 10, Type: "User"},
			Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "pr1"},
			Commits: 1, ChangedFiles: 1,
		}
		fc.files[1] = []gh.PullRequestFile{{Filename: "pkg/net/OWNERS"}}
		fc.owners["pr1"] = map[string][]byte{"pkg/net/OWNERS": []byte("approvers:\n  - newnetowner\n")}
		fc.reviews[1] = []gh.Review{{ID: 1, User: gh.User{ID: 30, Login: "rootowner", Type: "User"}, State: "APPROVED", CommitID: "pr1"}}

		fc.prs[2] = &gh.PullRequest{
			Number: 2, State: "open", User: gh.User{ID: 10, Type: "User"},
			Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "pr2"},
			Commits: 1, ChangedFiles: 1,
		}
		fc.files[2] = []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}}
		// old netowner was removed by PR #1 queued ahead
		fc.reviews[2] = []gh.Review{{ID: 2, User: gh.User{ID: 20, Login: "netowner", Type: "User"}, State: "APPROVED", CommitID: "pr2"}}

		fc.cmp = &gh.Comparison{
			Status:       "ahead",
			TotalCommits: 2,
			Commits: []gh.Commit{
				{SHA: "mqsquash1", Parents: []gh.CommitRef{{SHA: "livebase111"}}},
				{SHA: "mqsquash2", Parents: []gh.CommitRef{{SHA: "mqsquash1"}}},
			},
		}
		fc.commitFiles = map[string][]gh.PullRequestFile{
			"mqsquash1": {{Filename: "pkg/net/OWNERS"}},
			"mqsquash2": {{Filename: "pkg/net/dial.go"}},
		}
		fc.mqEntries = []gh.MergeQueueEntry{
			{HeadCommitOID: "mqsquash1", PRNumber: 1, PRHeadRefOID: "pr1"},
			{HeadCommitOID: "mqsquash2", PRNumber: 2, PRHeadRefOID: "pr2"},
		}
		res, err := Run(context.Background(), fc, Options{
			Owner: "o", Repo: "r", BaseRef: "refs/heads/main",
			MergeGroupHead: "mqsquash2",
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Approved {
			t.Fatal("expected PR #2 to fail against updated OWNERS from queued parent mqsquash1")
		}
		if len(fc.updated) != 1 || fc.updated[0].Status != "completed" || fc.updated[0].Conclusion != "failure" {
			t.Fatalf("expected unapproved merge_group to publish completed/failure, got %+v", fc.updated)
		}

		// broken parent chain fails closed
		fc.cmp.Commits[1].Parents = []gh.CommitRef{{SHA: "livebase111"}}
		if _, err := Run(context.Background(), fc, Options{
			Owner: "o", Repo: "r", BaseRef: "refs/heads/main",
			MergeGroupHead: "mqsquash2",
		}); err == nil {
			t.Fatal("expected discontinuous merge-group parent chain to fail")
		}
		fc.cmp.Commits[1].Parents = []gh.CommitRef{{SHA: "mqsquash1"}}

		// extra file in merge-group squash commit fails closed
		fc.commitFiles["mqsquash2"] = []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}, {Filename: "pkg/api/sneaky.go"}}
		if _, err := Run(context.Background(), fc, Options{
			Owner: "o", Repo: "r", BaseRef: "refs/heads/main",
			MergeGroupHead: "mqsquash2",
		}); err == nil {
			t.Fatal("expected error when merge-group commit modifies file outside PR paths")
		}

		// branch comparison is case-sensitive
		fc.commitFiles["mqsquash2"] = []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}}
		fc.prs[2].Base.Ref = "Main"
		if _, err := Run(context.Background(), fc, Options{
			Owner: "o", Repo: "r", BaseRef: "refs/heads/main",
			MergeGroupHead: "mqsquash2",
		}); err == nil {
			t.Fatal("expected case-mismatched base branch to fail")
		}
	})

	t.Run("fails closed on unmapped active merge queue ref and patches failure check run", func(t *testing.T) {
		fc := baseFixture()
		fc.cmp = &gh.Comparison{Status: "ahead", TotalCommits: 1, Commits: []gh.Commit{{SHA: "mystery"}}}
		fc.mqEntries = nil
		var qRef gh.GitRef
		qRef.Ref = "refs/heads/gh-readonly-queue/main/pr-1-abc"
		qRef.Object.SHA = "mystery"
		fc.matchingRefs = []gh.GitRef{qRef}

		_, err := Run(context.Background(), fc, Options{
			Owner: "o", Repo: "r", BaseRef: "main",
			MergeGroupHead: "mystery",
			sleepFn:        func(context.Context, time.Duration) error { return nil },
		})
		if err == nil {
			t.Fatal("expected error on unmapped merge_group commit")
		}
		if fc.lastMatchingRefPrefix != "heads/gh-readonly-queue/main/" {
			t.Fatalf("expected matching-refs prefix heads/gh-readonly-queue/main/, got %q", fc.lastMatchingRefPrefix)
		}
		if len(fc.created) != 1 || fc.created[0].Status != "in_progress" || len(fc.updated) != 1 || fc.updated[0].Status != "completed" || fc.updated[0].Conclusion != "failure" {
			t.Fatalf("expected in_progress patched to completed/failure check run, got created=%+v updated=%+v", fc.created, fc.updated)
		}
	})

	t.Run("skips non-queue SHA, sub-branch queue ref prefix, and unmanaged base without writing a check run", func(t *testing.T) {
		fc := baseFixture()
		fc.mqEntries = nil
		fc.matchingRefs = nil

		res, err := Run(context.Background(), fc, Options{
			Owner: "o", Repo: "r", BaseRef: "refs/heads/main",
			ManagedBases:   []string{"main"},
			MergeGroupHead: "prhead123",
		})
		if err != nil || !res.SkippedNoPR {
			t.Fatalf("expected unqueued merge_group SHA to skip cleanly, got res=%+v err=%v", res, err)
		}
		if len(fc.created) != 0 || len(fc.updated) != 0 {
			t.Fatalf("expected no check run writes for unqueued SHA, got created=%+v updated=%+v", fc.created, fc.updated)
		}

		// queue ref on release/v1 must not confirm base branch release
		var subRef gh.GitRef
		subRef.Ref = "refs/heads/gh-readonly-queue/release/v1/pr-9-abc"
		subRef.Object.SHA = "subbranchsha"
		fc.matchingRefs = []gh.GitRef{subRef}
		res, err = Run(context.Background(), fc, Options{
			Owner: "o", Repo: "r", BaseRef: "refs/heads/release",
			ManagedBases:   []string{"release", "release/*"},
			MergeGroupHead: "subbranchsha",
		})
		if err != nil || !res.SkippedNoPR || len(fc.created) != 0 || len(fc.updated) != 0 {
			t.Fatalf("expected sub-branch queue ref to skip without check run writes, got res=%+v err=%v created=%+v updated=%+v", res, err, fc.created, fc.updated)
		}
		if fc.lastMatchingRefPrefix != "heads/gh-readonly-queue/release/" {
			t.Fatalf("expected prefix heads/gh-readonly-queue/release/, got %q", fc.lastMatchingRefPrefix)
		}

		res, err = Run(context.Background(), fc, Options{
			Owner: "o", Repo: "r", BaseRef: "refs/heads/release-1.0",
			ManagedBases:   []string{"main", "release-*", "!release-1.0"},
			MergeGroupHead: "mqrelease10",
		})
		if err != nil || !res.SkippedNoPR {
			t.Fatalf("expected unmanaged merge_group base to skip cleanly, got res=%+v err=%v", res, err)
		}
		if len(fc.created) != 0 || len(fc.updated) != 0 {
			t.Fatalf("expected no check run writes for unmanaged base, got created=%+v updated=%+v", fc.created, fc.updated)
		}
	})

	t.Run("does not write fail-closed check run before confirming target SHA", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			setup func(*fakeClient)
			opts  Options
		}{
			{
				name:  "ListOpenPullRequestsByHeadSHA error",
				setup: func(fc *fakeClient) { fc.openBySHAErr = errors.New("graphql rate limit") },
				opts:  Options{Owner: "o", Repo: "r", HeadSHA: "unverifiedsha"},
			},
			{
				name:  "runByHeadSHA GetPullRequest error",
				setup: func(fc *fakeClient) { fc.openBySHA = map[string][]int{"unverifiedsha": {999}} },
				opts:  Options{Owner: "o", Repo: "r", HeadSHA: "unverifiedsha"},
			},
			{
				name: "isActiveMergeQueueHead error",
				setup: func(fc *fakeClient) {
					fc.openBySHA = map[string][]int{"unverifiedsha": {7}}
					fc.prs[7] = &gh.PullRequest{Number: 7, State: "open", Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "unverifiedsha"}}
					fc.matchingRefsErr = errors.New("refs failure")
				},
				opts: Options{Owner: "o", Repo: "r", HeadSHA: "unverifiedsha"},
			},
			{
				name:  "runFromPR GetPullRequest error",
				setup: func(*fakeClient) {},
				opts:  Options{Owner: "o", Repo: "r", PRNumber: 999, HeadSHA: "unverifiedsha"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				fc := baseFixture()
				tc.setup(fc)
				if _, err := Run(context.Background(), fc, tc.opts); err == nil {
					t.Fatal("expected error")
				}
				if len(fc.created) != 0 || len(fc.updated) != 0 {
					t.Fatalf("expected no check run writes before confirmation, got created=%+v updated=%+v", fc.created, fc.updated)
				}
			})
		}
	})

	t.Run("RunSweep rejects negative since", func(t *testing.T) {
		fc := baseFixture()
		if _, err := RunSweep(context.Background(), fc, Options{Owner: "o", Repo: "r", OwnersAppID: 1}, -time.Second); err == nil {
			t.Fatal("expected negative since to fail")
		}
	})

	t.Run("retries once when non-tip ancestor merges mid-evaluation and base advances", func(t *testing.T) {
		fc := baseFixture()
		fc.branchSHASeq = map[string][]string{"main": {"livebase111", "mqsquash1", "mqsquash1"}}
		fc.owners["mqsquash1"] = fc.owners["livebase111"]
		fc.prs[1] = &gh.PullRequest{
			Number: 1, State: "closed", Merged: true,
			Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "pr1"},
			Commits: 1, ChangedFiles: 1,
		}
		fc.prs[2] = &gh.PullRequest{
			Number: 2, State: "open", User: gh.User{ID: 10, Type: "User"},
			Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "pr2"},
			Commits: 1, ChangedFiles: 1,
		}
		fc.files[2] = []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}}
		fc.reviews[2] = []gh.Review{{ID: 2, User: gh.User{ID: 20, Login: "netowner", Type: "User"}, State: "APPROVED", CommitID: "pr2"}}
		fc.cmpByBase = map[string]*gh.Comparison{
			"livebase111": {
				Status: "ahead", TotalCommits: 2,
				Commits: []gh.Commit{
					{SHA: "mqsquash1", Parents: []gh.CommitRef{{SHA: "livebase111"}}},
					{SHA: "mqsquash2", Parents: []gh.CommitRef{{SHA: "mqsquash1"}}},
				},
			},
			"mqsquash1": {
				Status: "ahead", TotalCommits: 1,
				Commits: []gh.Commit{
					{SHA: "mqsquash2", Parents: []gh.CommitRef{{SHA: "mqsquash1"}}},
				},
			},
		}
		fc.commitFiles = map[string][]gh.PullRequestFile{"mqsquash2": {{Filename: "pkg/net/dial.go"}}}
		fc.mqEntries = []gh.MergeQueueEntry{
			{HeadCommitOID: "mqsquash1", PRNumber: 1, PRHeadRefOID: "pr1"},
			{HeadCommitOID: "mqsquash2", PRNumber: 2, PRHeadRefOID: "pr2"},
		}
		res, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", BaseRef: "refs/heads/main", MergeGroupHead: "mqsquash2"})
		if err != nil || !res.Approved {
			t.Fatalf("expected merge_group retry after ancestor merge to succeed, res=%+v err=%v", res, err)
		}
	})
}

func TestBranchPatterns(t *testing.T) {
	invalid := [][]string{
		nil,
		{""},
		{"main", ""},
		{"!"},
		{"!!release-1.0"},
		{"main", "[unclosed"},
		{"!release-1.0"},
		{" main"},
		{"! release-1.0"},
		{"release 1.0"},
		{"release-\t1.0"},
	}
	for _, pats := range invalid {
		if err := ValidateBranchPatterns(pats); err == nil {
			t.Errorf("expected ValidateBranchPatterns(%v) to fail", pats)
		}
	}
	if MatchBranch("release-1.0", []string{"main", "release-*", "! release-1.0"}) {
		t.Error("expected MatchBranch to fail closed when an exclude pattern contains whitespace after '!'")
	}
	if MatchBranch("release 1.0", []string{"release 1.0"}) {
		t.Error("expected MatchBranch to fail closed when an include pattern contains internal whitespace")
	}

	pats := []string{"main", "release-*", "!release-0.*", "!release-1.0"}
	if err := ValidateBranchPatterns(pats); err != nil {
		t.Fatalf("unexpected validation error: %v", err)
	}
	cases := []struct {
		branch string
		want   bool
	}{
		{"main", true},
		{"Main", false},
		{"release-1.1", true},
		{"release-2.0", true},
		{"release-0.9", false},
		{"release-1.0", false},
		{"release-1.1/backport", false},
		{"feature", false},
	}
	for _, tc := range cases {
		if got := MatchBranch(tc.branch, pats); got != tc.want {
			t.Errorf("MatchBranch(%q, %v) = %v, want %v", tc.branch, pats, got, tc.want)
		}
	}

	fc := baseFixture()
	if _, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", HeadSHA: "abc", ManagedBases: []string{"!release-1.0"}}); err == nil {
		t.Fatal("expected Run to reject invalid ManagedBases")
	}
	if _, err := RunSweep(context.Background(), fc, Options{Owner: "o", Repo: "r", OwnersAppID: 777, ManagedBases: []string{"["}}, 0); err == nil {
		t.Fatal("expected RunSweep to reject invalid ManagedBases")
	}
}

func TestDetailsURLAndDocsFooter(t *testing.T) {
	const runURL = "https://github.com/o/automation-runner/actions/runs/42"
	fc := baseFixture()
	fc.prs[1] = &gh.PullRequest{
		Number:       1,
		State:        "open",
		User:         gh.User{ID: 10},
		Base:         gh.PullRequestRef{Ref: "main", SHA: "base1234567890"},
		Head:         gh.PullRequestRef{SHA: "head1234567890"},
		ChangedFiles: 1,
		Commits:      1,
	}
	fc.openBySHA["head1234567890"] = []int{1}
	fc.files[1] = []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}}

	res, err := Run(context.Background(), fc, Options{
		Owner:      "o",
		Repo:       "r",
		HeadSHA:    "head1234567890",
		DetailsURL: runURL,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(res.Summary, docsGuideURL) {
		t.Fatalf("expected summary to link docs guide %q, got:\n%s", docsGuideURL, res.Summary)
	}
	if len(fc.created) != 1 || fc.created[0].DetailsURL != runURL {
		t.Fatalf("expected created check run DetailsURL=%q, got %+v", runURL, fc.created)
	}
	if len(fc.updated) != 1 || fc.updated[0].DetailsURL != runURL {
		t.Fatalf("expected updated check run DetailsURL=%q, got %+v", runURL, fc.updated)
	}

	// changing DetailsURL across sweep runs does not republish when status and summary match
	fc.openPRs = []gh.OpenPullRequestSummary{{Number: 1, HeadRefOID: "head1234567890", BaseRefName: "main"}}
	fc.checkRuns = map[string][]gh.CheckRun{
		"head1234567890": {{
			ID:     9,
			Name:   DefaultCheckName,
			Status: "queued",
			Output: fc.updated[0].Output,
			App: &struct {
				ID   int64  `json:"id"`
				Slug string `json:"slug"`
			}{ID: 777, Slug: "substrate-owners-bot"},
		}},
	}
	sweepRes, err := RunSweep(context.Background(), fc, Options{
		Owner:       "o",
		Repo:        "r",
		OwnersAppID: 777,
		DetailsURL:  "https://github.com/o/automation-runner/actions/runs/99",
	}, 0)
	if err != nil || len(sweepRes) != 1 || sweepRes[0].Published {
		t.Fatalf("expected sweep dedup skip despite newer DetailsURL, res=%+v err=%v", sweepRes, err)
	}

	for _, bad := range []string{
		"http://github.com/o/r/actions/runs/1",
		"javascript:alert(1)",
		"https://",
		"https://:443/x",
		"https://user:pass@github.com/o/r",
		"https://github.com@evil.example/x",
		"https://github.com/o/r\u202e",
		"https://github.com/o/r with space",
		"https://github.com/o/r\n",
	} {
		if _, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", HeadSHA: "head1234567890", DetailsURL: bad}); err == nil {
			t.Errorf("Run accepted invalid DetailsURL %q", bad)
		}
		if _, err := RunSweep(context.Background(), fc, Options{Owner: "o", Repo: "r", OwnersAppID: 777, DetailsURL: bad}, 0); err == nil {
			t.Errorf("RunSweep accepted invalid DetailsURL %q", bad)
		}
	}

	// truncated summaries keep the docs footer intact within the byte limit
	longBody := strings.Repeat("é", 35000) + "\n"
	got := formatSummaryWithFooter(longBody, docsGuideFooter)
	if len(got) > maxCheckSummaryBytes || !utf8.ValidString(got) || !strings.Contains(got, summaryTruncSuffix) || !strings.HasSuffix(got, docsGuideFooter) {
		t.Fatalf("unexpected truncated summary with footer: len=%d valid=%v hasTrunc=%v hasFooter=%v", len(got), utf8.ValidString(got), strings.Contains(got, summaryTruncSuffix), strings.HasSuffix(got, docsGuideFooter))
	}
}

func TestSweepCachesOwnersTreeAndSkipsTransientFailClosed(t *testing.T) {
	fc := baseFixture()
	fc.openPRs = []gh.OpenPullRequestSummary{
		{Number: 1, HeadRefOID: "sha1", BaseRefName: "main"},
		{Number: 2, HeadRefOID: "sha2", BaseRefName: "main"},
	}
	fc.prs[1] = &gh.PullRequest{Number: 1, State: "open", User: gh.User{ID: 10, Type: "User"}, Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "sha1"}, ChangedFiles: 1, Commits: 1}
	fc.prs[2] = &gh.PullRequest{Number: 2, State: "open", User: gh.User{ID: 11, Type: "User"}, Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "sha2"}, ChangedFiles: 1, Commits: 1}
	fc.files[1] = []gh.PullRequestFile{{Filename: "pkg/net/a.go"}}
	fc.files[2] = []gh.PullRequestFile{{Filename: "pkg/net/b.go"}}
	fc.reviews[1] = []gh.Review{{ID: 1, User: gh.User{ID: 20, Login: "netowner", Type: "User"}, State: "APPROVED", CommitID: "sha1"}}
	fc.reviews[2] = []gh.Review{{ID: 2, User: gh.User{ID: 20, Login: "netowner", Type: "User"}, State: "APPROVED", CommitID: "sha2"}}

	res, err := RunSweep(context.Background(), fc, Options{Owner: "o", Repo: "r", OwnersAppID: 777}, 0)
	if err != nil || len(res) != 2 {
		t.Fatalf("unexpected sweep result: res=%+v err=%v", res, err)
	}
	if fc.branchHeadCalls != 1 || fc.listTreeCalls != 1 || fc.getFileCalls != 2 {
		t.Fatalf("expected cached OWNERS lookups (branch=1 tree=1 files=2), got branch=%d tree=%d files=%d", fc.branchHeadCalls, fc.listTreeCalls, fc.getFileCalls)
	}

	// transient API error during sweep must not publish a fail-closed failure overwriting existing checks
	fcTrans := baseFixture()
	fcTrans.openPRs = []gh.OpenPullRequestSummary{{Number: 1, HeadRefOID: "sha1", BaseRefName: "main"}}
	fcTrans.prs[1] = fc.prs[1]
	fcTrans.files[1] = fc.files[1]
	fcTrans.reviewsErrByPR = map[int]error{1: &gh.APIError{StatusCode: 503, Message: "service unavailable"}}
	if _, err := RunSweep(context.Background(), fcTrans, Options{Owner: "o", Repo: "r", OwnersAppID: 777}, 0); err == nil {
		t.Fatal("expected sweep to return transient error")
	}
	if len(fcTrans.created) != 0 || len(fcTrans.updated) != 0 {
		t.Fatalf("expected transient sweep error not to publish fail-closed check run, created=%+v updated=%+v", fcTrans.created, fcTrans.updated)
	}

	// incremental sweep (since > 0) anchors freshness at listStartedAt so cached baseSHA cannot overwrite a newer queued revocation
	t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	var nowCalls atomic.Int64
	fcInc := baseFixture()
	fcInc.openPRs = []gh.OpenPullRequestSummary{
		{Number: 1, HeadRefOID: "sha1", BaseRefName: "main"},
		{Number: 2, HeadRefOID: "sha2", BaseRefName: "main"},
	}
	fcInc.openBySHA["sha1"] = []int{1}
	fcInc.openBySHA["sha2"] = []int{2}
	fcInc.prs[1] = fc.prs[1]
	fcInc.prs[2] = fc.prs[2]
	fcInc.files[1] = fc.files[1]
	fcInc.files[2] = fc.files[2]
	fcInc.reviews[1] = fc.reviews[1]
	fcInc.reviews[2] = fc.reviews[2]
	fcInc.checkRuns = map[string][]gh.CheckRun{
		"sha2": {{
			ID:        20,
			Name:      DefaultCheckName,
			Status:    "queued",
			StartedAt: t0.Add(2 * time.Second),
			Output:    gh.CheckRunOutput{Title: "Waiting for OWNERS approval", Summary: "revoked"},
			App: &struct {
				ID   int64  `json:"id"`
				Slug string `json:"slug"`
			}{ID: 777, Slug: "substrate-owners-bot"},
		}},
	}
	incRes, err := RunSweep(context.Background(), fcInc, Options{
		Owner: "o", Repo: "r", OwnersAppID: 777,
		nowFn: func() time.Time {
			n := nowCalls.Add(1)
			return t0.Add(time.Duration(n-1) * 5 * time.Second)
		},
	}, 45*time.Minute)
	if err != nil || len(incRes) != 2 {
		t.Fatalf("unexpected incremental sweep result: res=%+v err=%v", incRes, err)
	}
	if !incRes[0].Published || incRes[1].Published || len(fcInc.created) != 1 || fcInc.created[0].HeadSHA != "sha1" {
		t.Fatalf("expected incremental sweep to skip newer queued sha2, res=%+v created=%+v", incRes, fcInc.created)
	}

	// sweep dedup ignores base-branch SHA drift in the summary heading when the decision is unchanged
	var sha1Created gh.CheckRunRequest
	for _, cr := range fc.created {
		if cr.HeadSHA == "sha1" {
			sha1Created = cr
			break
		}
	}
	fcBaseMove := baseFixture()
	fcBaseMove.branchSHAs["main"] = "newbase222222"
	fcBaseMove.owners["newbase222222"] = fcBaseMove.owners["livebase111"]
	fcBaseMove.openPRs = []gh.OpenPullRequestSummary{{Number: 1, HeadRefOID: "sha1", BaseRefName: "main"}}
	fcBaseMove.prs[1] = fc.prs[1]
	fcBaseMove.files[1] = fc.files[1]
	fcBaseMove.reviews[1] = fc.reviews[1]
	fcBaseMove.checkRuns = map[string][]gh.CheckRun{
		"sha1": {{
			ID:         30,
			Name:       DefaultCheckName,
			Status:     "completed",
			Conclusion: "success",
			StartedAt:  t0.Add(-time.Minute),
			Output:     gh.CheckRunOutput{Title: sha1Created.Output.Title, Summary: sha1Created.Output.Summary},
			App: &struct {
				ID   int64  `json:"id"`
				Slug string `json:"slug"`
			}{ID: 777, Slug: "substrate-owners-bot"},
		}},
	}
	bmRes, err := RunSweep(context.Background(), fcBaseMove, Options{
		Owner: "o", Repo: "r", OwnersAppID: 777,
		nowFn: func() time.Time { return t0 },
	}, 0)
	if err != nil || len(bmRes) != 1 || bmRes[0].Published || len(fcBaseMove.created) != 0 {
		t.Fatalf("expected sweep dedup to skip when only BaseSHA moved, res=%+v created=%+v err=%v", bmRes, fcBaseMove.created, err)
	}
}

func TestFailClosedSummaryEscapesMarkdown(t *testing.T) {
	fc := baseFixture()
	fc.prs[1] = &gh.PullRequest{
		Number: 1, State: "open", User: gh.User{ID: 10, Login: "author", Type: "User"},
		Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "head1"},
		Commits: 1, ChangedFiles: 1,
	}
	fc.files[1] = []gh.PullRequestFile{{Filename: `a\[click](https://evil.example)`}}
	if _, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 1}); err == nil {
		t.Fatal("expected invalid backslash filename to fail closed")
	}
	if len(fc.updated) != 1 {
		t.Fatalf("expected fail-closed check run update, got %+v", fc.updated)
	}
	summary := fc.updated[0].Output.Summary
	if !strings.Contains(summary, "Failed to evaluate OWNERS: `") || !strings.HasSuffix(summary, docsGuideFooter) {
		t.Fatalf("expected fail-closed error wrapped in inline code with docs footer, got:\n%s", summary)
	}
}

func TestStripSummaryBaseSHA(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "strips normal base SHA",
			in:   "### PR #1 (`main` @ `abc123def456`, head `fedcba987654`)\n\n- Status: ok\n",
			want: "### PR #1 (`main`, head `fedcba987654`)\n\n- Status: ok\n",
		},
		{
			name: "shared backtick does not panic",
			in:   "### PR #9 (x @ `, head `z)",
			want: "### PR #9 (x @ `, head `z)",
		},
		{
			name: "empty SHA does not strip",
			in:   "### PR #9 (x @ ``, head `z`)",
			want: "### PR #9 (x @ ``, head `z`)",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := stripSummaryBaseSHA(tc.in); got != tc.want {
				t.Errorf("stripSummaryBaseSHA(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestFormatInlineCodeEscapesMarkdownAndControls(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{in: "pkg/net/dial.go", want: "`pkg/net/dial.go`"},
		{in: "a`[click](https://evil.example)`", want: "`` a`[click](https://evil.example)` ``"},
		{in: "a``b", want: "```a``b```"},
		{in: "line1\n# heading\r\t\u202e", want: "`line1\\n# heading\\r\\t\\u202e`"},
	}
	for _, tc := range cases {
		if got := formatInlineCode(tc.in); got != tc.want {
			t.Errorf("formatInlineCode(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func mkGitRef(ref, sha string) gh.GitRef {
	var r gh.GitRef
	r.Ref = ref
	r.Object.SHA = sha
	return r
}

func mkCheckRun(id int64, name, status, conclusion string, startedAt time.Time, appID int64) gh.CheckRun {
	cr := gh.CheckRun{
		ID:         id,
		Name:       name,
		Status:     status,
		Conclusion: conclusion,
		StartedAt:  startedAt,
	}
	cr.App = &struct {
		ID   int64  `json:"id"`
		Slug string `json:"slug"`
	}{ID: appID}
	return cr
}

func TestRunSweepMergeGroupBackfill(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	fc := &fakeClient{
		branchSHAs: map[string]string{"main": "base1"},
		owners: map[string]map[string][]byte{
			"base1": {"OWNERS": []byte("approvers:\n  - alice\n")},
		},
		matchingRefs: []gh.GitRef{
			mkGitRef("refs/heads/gh-readonly-queue/main/pr-1-mgstale", "mgstale"),
			mkGitRef("refs/heads/gh-readonly-queue/main/pr-2-mgfresh", "mgfresh"),
			mkGitRef("refs/heads/gh-readonly-queue/main/pr-3-mgdone", "mgdone"),
			mkGitRef("refs/heads/gh-readonly-queue/main/pr-4-mgstuck", "mgstuck"),
			mkGitRef("refs/heads/gh-readonly-queue/main/pr-6-mgpreserved", "mgpreserved"),
			mkGitRef("refs/heads/gh-readonly-queue/main/pr-7-mgfuture", "mgfuture"),
			mkGitRef("refs/heads/gh-readonly-queue/release-1.0/pr-5-mgunmanaged", "mgunmanaged"),
		},
		mqEntries: []gh.MergeQueueEntry{
			{
				Position:              1,
				State:                 "AWAITING_CHECKS",
				EnqueuedAt:            now.Add(-10 * time.Minute),
				HeadCommitOID:         "mgstale",
				HeadCommitCommittedAt: now.Add(-6 * time.Minute), // older than 5m grace
				PRNumber:              1,
				PRHeadRefOID:          "prhead1",
				PRState:               "OPEN",
			},
			{
				Position:              2,
				State:                 "AWAITING_CHECKS",
				EnqueuedAt:            now.Add(-10 * time.Minute),
				HeadCommitOID:         "mgfresh",
				HeadCommitCommittedAt: now.Add(-2 * time.Minute), // within 5m grace
				PRNumber:              2,
				PRHeadRefOID:          "prhead2",
				PRState:               "OPEN",
			},
			{
				Position:              3,
				State:                 "AWAITING_CHECKS",
				EnqueuedAt:            now.Add(-10 * time.Minute),
				HeadCommitOID:         "mgdone",
				HeadCommitCommittedAt: now.Add(-6 * time.Minute),
				PRNumber:              3,
				PRHeadRefOID:          "prhead3",
				PRState:               "OPEN",
			},
			{
				Position:              4,
				State:                 "AWAITING_CHECKS",
				EnqueuedAt:            now.Add(-20 * time.Minute),
				HeadCommitOID:         "mgstuck",
				HeadCommitCommittedAt: now.Add(-15 * time.Minute),
				PRNumber:              4,
				PRHeadRefOID:          "prhead4",
				PRState:               "OPEN",
			},
			{
				Position:              5,
				State:                 "QUEUED",
				EnqueuedAt:            now.Add(-20 * time.Minute),
				HeadCommitOID:         "mgqueued",
				HeadCommitCommittedAt: now.Add(-15 * time.Minute),
				PRNumber:              5,
				PRHeadRefOID:          "prhead5",
				PRState:               "OPEN",
			},
			{
				Position:              6,
				State:                 "AWAITING_CHECKS",
				EnqueuedAt:            now.Add(-2 * time.Minute), // enqueued recently
				HeadCommitOID:         "mgpreserved",
				HeadCommitCommittedAt: now.Add(-30 * time.Minute), // preserved old commit date must not skip grace
				PRNumber:              6,
				PRHeadRefOID:          "prhead6",
				PRState:               "OPEN",
			},
			{
				Position:              7,
				State:                 "AWAITING_CHECKS",
				EnqueuedAt:            now.Add(-10 * time.Minute), // older than 5m grace
				HeadCommitOID:         "mgfuture",
				HeadCommitCommittedAt: now.Add(2 * time.Hour), // forged future commit date must not suppress backfill
				PRNumber:              7,
				PRHeadRefOID:          "prhead7",
				PRState:               "OPEN",
			},
		},
		checkRuns: map[string][]gh.CheckRun{
			"mgdone":  {mkCheckRun(10, "owners", "completed", "success", now.Add(-4*time.Minute), 999)},
			"mgstuck": {mkCheckRun(11, "owners", "in_progress", "", now.Add(-15*time.Minute), 999)},
		},
		prs: map[int]*gh.PullRequest{
			1: {Number: 1, State: "open", User: gh.User{ID: 10, Login: "author", Type: "User"}, Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "prhead1"}, Commits: 1, ChangedFiles: 1},
			4: {Number: 4, State: "open", User: gh.User{ID: 10, Login: "author", Type: "User"}, Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "prhead4"}, Commits: 1, ChangedFiles: 1},
			7: {Number: 7, State: "open", User: gh.User{ID: 10, Login: "author", Type: "User"}, Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "prhead7"}, Commits: 1, ChangedFiles: 1},
		},
		files: map[int][]gh.PullRequestFile{
			1: {{Filename: "a.go"}},
			4: {{Filename: "d.go"}},
			7: {{Filename: "g.go"}},
		},
		reviews: map[int][]gh.Review{
			1: {{ID: 1, State: "APPROVED", CommitID: "prhead1", User: gh.User{ID: 20, Login: "alice", Type: "User"}, SubmittedAt: now.Add(-12 * time.Minute).Format(time.RFC3339)}},
			4: {{ID: 2, State: "APPROVED", CommitID: "prhead4", User: gh.User{ID: 20, Login: "alice", Type: "User"}, SubmittedAt: now.Add(-22 * time.Minute).Format(time.RFC3339)}},
			7: {{ID: 3, State: "APPROVED", CommitID: "prhead7", User: gh.User{ID: 20, Login: "alice", Type: "User"}, SubmittedAt: now.Add(-12 * time.Minute).Format(time.RFC3339)}},
		},
		commitFiles: map[string][]gh.PullRequestFile{
			"mgstale":  {{Filename: "a.go"}},
			"mgstuck":  {{Filename: "d.go"}},
			"mgfuture": {{Filename: "g.go"}},
		},
	}
	wrapper := &mgCompareFake{
		fakeClient: fc,
		cmpByHead: map[string]*gh.Comparison{
			"mgstale": {
				Status:       "ahead",
				TotalCommits: 1,
				Commits:      []gh.Commit{{SHA: "mgstale", Parents: []gh.CommitRef{{SHA: "base1"}}, Files: []gh.PullRequestFile{{Filename: "a.go"}}}},
			},
			"mgstuck": {
				Status:       "ahead",
				TotalCommits: 1,
				Commits:      []gh.Commit{{SHA: "mgstuck", Parents: []gh.CommitRef{{SHA: "base1"}}, Files: []gh.PullRequestFile{{Filename: "d.go"}}}},
			},
			"mgfuture": {
				Status:       "ahead",
				TotalCommits: 1,
				Commits:      []gh.Commit{{SHA: "mgfuture", Parents: []gh.CommitRef{{SHA: "base1"}}, Files: []gh.PullRequestFile{{Filename: "g.go"}}}},
			},
		},
	}

	results, err := RunSweep(context.Background(), wrapper, Options{
		Owner:        "o",
		Repo:         "r",
		ManagedBases: []string{"main"},
		OwnersAppID:  999,
		nowFn:        func() time.Time { return now },
	}, 30*time.Minute)
	if err != nil {
		t.Fatalf("RunSweep failed: %v", err)
	}
	if len(results) != 3 {
		t.Fatalf("expected 3 backfilled merge group results (mgstale + mgstuck + mgfuture), got %d: %+v", len(results), results)
	}
	if len(fc.created) != 3 {
		t.Fatalf("expected 3 published check runs, got %+v", fc.created)
	}
	for _, cr := range fc.created {
		if cr.Status != "completed" || cr.Conclusion != "success" {
			t.Errorf("expected completed/success check run, got %+v", cr)
		}
		if cr.HeadSHA != "mgstale" && cr.HeadSHA != "mgstuck" && cr.HeadSHA != "mgfuture" {
			t.Errorf("unexpected backfilled head SHA %q", cr.HeadSHA)
		}
	}
}

type mgCompareFake struct {
	*fakeClient
	cmpByHead map[string]*gh.Comparison
}

func (m *mgCompareFake) CompareCommits(ctx context.Context, owner, repo, base, head string) (*gh.Comparison, error) {
	if c, ok := m.cmpByHead[head]; ok {
		return c, nil
	}
	return m.fakeClient.CompareCommits(ctx, owner, repo, base, head)
}

func TestRunSweepRateLimitGuard(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	t.Run("dynamic 20 percent floor scales with limit", func(t *testing.T) {
		fc := &fakeClient{
			branchSHAs: map[string]string{"main": "base1"},
			owners: map[string]map[string][]byte{
				"base1": {"OWNERS": []byte("approvers:\n  - alice\n")},
			},
			openPRs: []gh.OpenPullRequestSummary{
				{Number: 1, HeadRefOID: "head1", BaseRefName: "main", UpdatedAt: now},
			},
			coreRem:      2500,
			coreLimit:    15000, // 20% = 3000 > 2500
			coreRemKnown: true,
		}
		_, err := RunSweep(context.Background(), fc, Options{
			Owner:        "o",
			Repo:         "r",
			ManagedBases: []string{"main"},
			OwnersAppID:  999,
			DryRun:       true,
			nowFn:        func() time.Time { return now },
		}, 0)
		if err == nil || !strings.Contains(err.Error(), "rate limit remaining (2500) below 3000 floor") {
			t.Fatalf("expected dynamic 3000 floor error, got %v", err)
		}
	})

	t.Run("secondary 429 rate-limit error stops remaining PRs early", func(t *testing.T) {
		fc := &fakeClient{
			branchSHAs: map[string]string{"main": "base1"},
			owners: map[string]map[string][]byte{
				"base1": {"OWNERS": []byte("approvers:\n  - alice\n")},
			},
			openPRs: []gh.OpenPullRequestSummary{
				{Number: 1, HeadRefOID: "head1", BaseRefName: "main", UpdatedAt: now},
				{Number: 2, HeadRefOID: "head2", BaseRefName: "main", UpdatedAt: now},
				{Number: 3, HeadRefOID: "head3", BaseRefName: "main", UpdatedAt: now},
			},
			prs: map[int]*gh.PullRequest{
				1: {Number: 1, State: "open", User: gh.User{ID: 10, Login: "author", Type: "User"}, Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "head1"}, Commits: 1, ChangedFiles: 1},
				2: {Number: 2, State: "open", User: gh.User{ID: 10, Login: "author", Type: "User"}, Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "head2"}, Commits: 1, ChangedFiles: 1},
				3: {Number: 3, State: "open", User: gh.User{ID: 10, Login: "author", Type: "User"}, Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "head3"}, Commits: 1, ChangedFiles: 1},
			},
			files: map[int][]gh.PullRequestFile{
				1: {{Filename: "a.go"}},
				2: {{Filename: "b.go"}},
				3: {{Filename: "c.go"}},
			},
			reviewsErrByPR: map[int]error{
				1: &gh.APIError{StatusCode: 429, Method: "GET", URL: "/reviews", Message: "secondary rate limit", RetryAfter: "60"},
			},
			coreRem:      4500,
			coreLimit:    5000,
			coreRemKnown: true,
		}
		_, err := RunSweep(context.Background(), fc, Options{
			Owner:            "o",
			Repo:             "r",
			ManagedBases:     []string{"main"},
			OwnersAppID:      999,
			SweepConcurrency: 1,
			DryRun:           true,
			nowFn:            func() time.Time { return now },
		}, 0)
		if err == nil || !strings.Contains(err.Error(), "stopped sweep early after GitHub rate-limit error (2/3 PR head SHAs remaining)") {
			t.Fatalf("expected early stop after secondary rate limit, got %v", err)
		}
	})

	t.Run("flightCache leader panic unblocks waiters cleanly", func(t *testing.T) {
		fc := newFlightCache[string]()
		started := make(chan struct{})
		release := make(chan struct{})
		leaderDone := make(chan struct{})
		go func() {
			defer func() {
				_ = recover()
				close(leaderDone)
			}()
			_, _ = fc.do(context.Background(), "k", func() (string, error) {
				close(started)
				<-release
				panic("boom")
			}, func(s string) string { return s })
		}()
		<-started
		fc.mu.Lock()
		call := fc.flight["k"]
		fc.mu.Unlock()
		if call == nil {
			t.Fatal("expected in-flight call entry while leader is running")
		}
		close(release)
		<-leaderDone
		select {
		case <-call.done:
		default:
			t.Fatal("in-flight call.done was not closed after leader panic")
		}
		if !errors.Is(call.err, errFlightPanicked) {
			t.Fatalf("expected errFlightPanicked, got %v", call.err)
		}
		// Subsequent caller must succeed cleanly after panic cleanup.
		v, err := fc.do(context.Background(), "k", func() (string, error) { return "ok", nil }, func(s string) string { return s })
		if err != nil || v != "ok" {
			t.Fatalf("expected clean retry after panic, got v=%q err=%v", v, err)
		}
	})
}

func TestV015ReliabilityFixes(t *testing.T) {
	t.Run("runMergeGroup retries when GraphQL mergeQueue entries lag behind git ref", func(t *testing.T) {
		fc := baseFixture()
		fc.prs[1] = &gh.PullRequest{
			Number: 1, State: "open", User: gh.User{ID: 10, Type: "User"},
			Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "pr1"},
			Commits: 1, ChangedFiles: 1,
		}
		fc.files[1] = []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}}
		fc.reviews[1] = []gh.Review{{ID: 1, User: gh.User{ID: 20, Login: "netowner", Type: "User"}, State: "APPROVED", CommitID: "pr1"}}
		fc.cmp = &gh.Comparison{
			Status: "ahead", TotalCommits: 1,
			Commits: []gh.Commit{{SHA: "mg1", Parents: []gh.CommitRef{{SHA: "livebase111"}}}},
		}
		fc.commitFiles = map[string][]gh.PullRequestFile{"mg1": {{Filename: "pkg/net/dial.go"}}}
		fc.matchingRefs = []gh.GitRef{mkGitRef("refs/heads/gh-readonly-queue/main/pr-1-mg1", "mg1")}
		fc.mqEntriesSeq = [][]gh.MergeQueueEntry{
			nil, // initial GraphQL lag
			{{HeadCommitOID: "mg1", PRNumber: 1, PRHeadRefOID: "pr1"}},
		}
		res, err := Run(context.Background(), fc, Options{
			Owner: "o", Repo: "r", BaseRef: "main", MergeGroupHead: "mg1",
			sleepFn: func(context.Context, time.Duration) error { return nil },
		})
		if err != nil || !res.Approved {
			t.Fatalf("expected lagged merge group to recover on retry, res=%+v err=%v", res, err)
		}
	})

	t.Run("ChangedFiles mismatch retries via evaluatePRWithRetry", func(t *testing.T) {
		fc := baseFixture()
		fc.prs[1] = &gh.PullRequest{
			Number: 1, State: "open", User: gh.User{ID: 10, Type: "User"},
			Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "pr1"},
			Commits: 1, ChangedFiles: 1,
		}
		fc.filesSeq = map[int][][]gh.PullRequestFile{
			1: {nil, {{Filename: "pkg/net/dial.go"}}},
		}
		fc.reviews[1] = []gh.Review{{ID: 1, User: gh.User{ID: 20, Login: "netowner", Type: "User"}, State: "APPROVED", CommitID: "pr1"}}
		res, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 1, DryRun: true})
		if err != nil || !res.Approved {
			t.Fatalf("expected transient ChangedFiles mismatch to retry and succeed, res=%+v err=%v", res, err)
		}
	})

	t.Run("closing sibling PR mid-evaluation does not fail shared head SHA", func(t *testing.T) {
		fc := baseFixture()
		fc.openBySHA["shared"] = []int{1, 2}
		fc.prs[1] = &gh.PullRequest{
			Number: 1, State: "open", User: gh.User{ID: 10, Type: "User"},
			Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "shared"},
			Commits: 1, ChangedFiles: 1,
		}
		fc.prSeq = map[int][]*gh.PullRequest{
			2: {
				{Number: 2, State: "open", User: gh.User{ID: 99, Type: "User"}, Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "shared"}, Commits: 1, ChangedFiles: 1},
				{Number: 2, State: "closed", User: gh.User{ID: 99, Type: "User"}, Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "shared"}, Commits: 1, ChangedFiles: 1},
				{Number: 2, State: "closed", User: gh.User{ID: 99, Type: "User"}, Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "shared"}, Commits: 1, ChangedFiles: 1},
				{Number: 2, State: "closed", User: gh.User{ID: 99, Type: "User"}, Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "shared"}, Commits: 1, ChangedFiles: 1},
			},
		}
		fc.files[1] = []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}}
		fc.files[2] = []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}}
		fc.reviews[1] = []gh.Review{{ID: 1, User: gh.User{ID: 20, Login: "netowner", Type: "User"}, State: "APPROVED", CommitID: "shared"}}
		res, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", HeadSHA: "shared", ManagedBases: []string{"main"}, DryRun: true})
		if err != nil || !res.Approved || len(res.Decisions) != 1 || res.Decisions[0].PRNumber != 1 {
			t.Fatalf("expected closed sibling PR to be dropped cleanly, res=%+v err=%v", res, err)
		}
	})

	t.Run("incremental sweep skips old PRs while keeping older sibling on same SHA", func(t *testing.T) {
		now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
		fc := baseFixture()
		fc.openPRs = []gh.OpenPullRequestSummary{
			{Number: 1, HeadRefOID: "shared", BaseRefName: "main", UpdatedAt: now.Add(-10 * time.Minute)},
			{Number: 2, HeadRefOID: "shared", BaseRefName: "main", UpdatedAt: now.Add(-3 * time.Hour)}, // older sibling on same SHA
			{Number: 3, HeadRefOID: "oldsha", BaseRefName: "main", UpdatedAt: now.Add(-3 * time.Hour)}, // old PR on another SHA
		}
		fc.prs[1] = &gh.PullRequest{Number: 1, State: "open", User: gh.User{ID: 10, Type: "User"}, Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "shared"}, Commits: 1, ChangedFiles: 1}
		fc.prs[2] = &gh.PullRequest{Number: 2, State: "open", User: gh.User{ID: 11, Type: "User"}, Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "shared"}, Labels: []gh.Label{{Name: DefaultHoldLabel}}, Commits: 1, ChangedFiles: 1}
		fc.files[1] = []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}}
		fc.files[2] = []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}}
		fc.reviews[1] = []gh.Review{{ID: 1, User: gh.User{ID: 20, Login: "netowner", Type: "User"}, State: "APPROVED", CommitID: "shared"}}

		res, err := RunSweep(context.Background(), fc, Options{
			Owner: "o", Repo: "r", ManagedBases: []string{"main"}, OwnersAppID: 777, DryRun: true,
			nowFn: func() time.Time { return now },
		}, 45*time.Minute)
		if err != nil {
			t.Fatalf("RunSweep failed: %v", err)
		}
		if len(res) != 1 || res[0].TargetSHA != "shared" {
			t.Fatalf("expected only recent head SHA evaluated, got %+v", res)
		}
		if res[0].Approved {
			t.Fatal("expected held older sibling PR #2 to block shared SHA without calling ListOpenPullRequestsByHeadSHA")
		}
		if fc.openBySHACalls != 0 {
			t.Fatalf("expected 0 ListOpenPullRequestsByHeadSHA calls, got %d", fc.openBySHACalls)
		}
	})

	t.Run("unapproved PR with many OWNERS files avoids rate-limit exhaustion and sweep stays green on invalid OWNERS", func(t *testing.T) {
		fc := baseFixture()
		// PR #1: unapproved PR touching 10 OWNERS files -> validation deferred (0 ListTreeNonRecursive calls).
		files10 := make([]gh.PullRequestFile, 10)
		for i := range files10 {
			files10[i] = gh.PullRequestFile{Filename: fmt.Sprintf("pkg/net/d%d/OWNERS", i)}
		}
		fc.prs[1] = &gh.PullRequest{Number: 1, State: "open", User: gh.User{ID: 10, Type: "User"}, Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "head10"}, Commits: 1, ChangedFiles: len(files10)}
		fc.files[1] = files10
		res10, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 1, DryRun: true})
		if err != nil || res10.Approved || res10.ValidationFailed {
			t.Fatalf("expected unapproved 10-OWNERS PR to stay pending, res=%+v err=%v", res10, err)
		}
		if fc.listTreeNonRecCalls != 0 {
			t.Fatalf("expected 0 ListTreeNonRecursive calls for unapproved 10-OWNERS PR, got %d", fc.listTreeNonRecCalls)
		}

		// PR #2: unapproved PR exceeding 200 OWNERS cap -> fails closed with 0 API calls and sweep stays green.
		files250 := make([]gh.PullRequestFile, 250)
		for i := range files250 {
			files250[i] = gh.PullRequestFile{Filename: fmt.Sprintf("pkg/net/x%d/OWNERS", i)}
		}
		fc.prs[2] = &gh.PullRequest{Number: 2, State: "open", User: gh.User{ID: 10, Type: "User"}, Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "head250"}, Commits: 1, ChangedFiles: len(files250)}
		fc.files[2] = files250
		fc.openPRs = []gh.OpenPullRequestSummary{
			{Number: 2, HeadRefOID: "head250", BaseRefName: "main", UpdatedAt: time.Now()},
		}
		sweepRes, err := RunSweep(context.Background(), fc, Options{Owner: "o", Repo: "r", ManagedBases: []string{"main"}, OwnersAppID: 777, DryRun: true}, 0)
		if err != nil {
			t.Fatalf("expected RunSweep to succeed when PR fails deterministic OWNERS validation, got %v", err)
		}
		if len(sweepRes) != 1 || sweepRes[0].Approved || !sweepRes[0].ValidationFailed {
			t.Fatalf("expected ValidationFailed on 250-OWNERS PR, got %+v", sweepRes)
		}
		if fc.listTreeNonRecCalls != 0 {
			t.Fatalf("expected 0 ListTreeNonRecursive calls for >200 OWNERS cap violation, got %d", fc.listTreeNonRecCalls)
		}

		// PR #3: unapproved PR with 5 nested OWNERS paths (depth 20 each, total segments 105 > 32) defers with 0 API calls.
		deep5 := make([]gh.PullRequestFile, 5)
		for i := range deep5 {
			deep5[i] = gh.PullRequestFile{Filename: fmt.Sprintf("pkg/net/d%d/%sOWNERS", i, strings.Repeat("a/", 18))}
		}
		fc.prs[3] = &gh.PullRequest{Number: 3, State: "open", User: gh.User{ID: 10, Type: "User"}, Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "headdeep5"}, Commits: 1, ChangedFiles: len(deep5)}
		fc.files[3] = deep5
		resDeep, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 3, DryRun: true})
		if err != nil || resDeep.Approved || resDeep.ValidationFailed {
			t.Fatalf("expected unapproved 5-deep-OWNERS PR to defer validation, res=%+v err=%v", resDeep, err)
		}
		if fc.listTreeNonRecCalls != 0 {
			t.Fatalf("expected 0 ListTreeNonRecursive calls for deep unapproved OWNERS PR, got %d", fc.listTreeNonRecCalls)
		}
	})

	t.Run("runMergeGroup skips if ref is evicted during GraphQL lag retry and polls branch head on ancestor merge", func(t *testing.T) {
		// Evicted during lag retry: skips without markInProgress/publish.
		fcEvict := baseFixture()
		fcEvict.matchingRefsSeq = [][]gh.GitRef{
			{mkGitRef("refs/heads/gh-readonly-queue/main/pr-1-mg1", "mg1")},
			nil, // evicted by the time lag retries finish
		}
		resEvict, err := Run(context.Background(), fcEvict, Options{
			Owner: "o", Repo: "r", BaseRef: "main", MergeGroupHead: "mg1",
			sleepFn: func(context.Context, time.Duration) error { return nil },
		})
		if err != nil || !resEvict.SkippedNoPR || len(fcEvict.created) != 0 {
			t.Fatalf("expected evicted merge group to skip without publishing check run, res=%+v created=%+v err=%v", resEvict, fcEvict.created, err)
		}

		// Ancestor merged: GetBranchHeadSHA lags 1 poll before advancing, then retry succeeds.
		fcAdv := baseFixture()
		fcAdv.branchSHASeq = map[string][]string{
			"main": {"livebase111", "livebase111", "livebase222", "livebase222", "livebase222"},
		}
		fcAdv.owners["livebase222"] = fcAdv.owners["livebase111"]
		fcAdv.prs[2] = &gh.PullRequest{
			Number: 2, State: "open", User: gh.User{ID: 10, Type: "User"},
			Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "pr2"},
			Commits: 1, ChangedFiles: 1,
		}
		fcAdv.files[2] = []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}}
		fcAdv.reviews[2] = []gh.Review{{ID: 2, User: gh.User{ID: 20, Login: "netowner", Type: "User"}, State: "APPROVED", CommitID: "pr2"}}
		fcAdv.mqEntries = []gh.MergeQueueEntry{{HeadCommitOID: "mg2", PRNumber: 2, PRHeadRefOID: "pr2"}}
		fcAdv.cmpByBase = map[string]*gh.Comparison{
			"livebase111": {
				Status: "ahead", TotalCommits: 2,
				Commits: []gh.Commit{
					{SHA: "mg1-merged", Parents: []gh.CommitRef{{SHA: "livebase111"}}},
					{SHA: "mg2", Parents: []gh.CommitRef{{SHA: "mg1-merged"}}},
				},
			},
			"livebase222": {
				Status: "ahead", TotalCommits: 1,
				Commits: []gh.Commit{
					{SHA: "mg2", Parents: []gh.CommitRef{{SHA: "livebase222"}}},
				},
			},
		}
		fcAdv.commitFiles = map[string][]gh.PullRequestFile{"mg2": {{Filename: "pkg/net/dial.go"}}}
		resAdv, err := Run(context.Background(), fcAdv, Options{
			Owner: "o", Repo: "r", BaseRef: "main", MergeGroupHead: "mg2", DryRun: true,
			sleepFn: func(context.Context, time.Duration) error { return nil },
		})
		if err != nil || !resAdv.Approved {
			t.Fatalf("expected lagged branch-head advance after ancestor merge to recover on retry, res=%+v err=%v", resAdv, err)
		}
	})
}

func TestAuthorSelfApproval(t *testing.T) {
	newFixture := func() *fakeClient {
		fc := baseFixture()
		fc.owners["livebase111"] = map[string][]byte{
			"OWNERS":                  []byte("approvers:\n  - RootOwner\nreviewers:\n  - RootRev\nemeritus_approvers:\n  - OldRoot\nemeritus_reviewers:\n  - OldRev\n"),
			"pkg/net/OWNERS":          []byte("approvers:\n  - NetOwner\nreviewers:\n  - NetRev\n"),
			"pkg/storage/OWNERS":      []byte("approvers:\n  - StorageOwner\nreviewers:\n  - StorageRev\n"),
			"plugins/isolated/OWNERS": []byte("options:\n  no_parent_owners: true\napprovers:\n  - SoloOwner\n"),
		}
		return fc
	}

	t.Run("approver author self-approves with review from ancestor or sibling OWNERS member", func(t *testing.T) {
		tests := []struct {
			name             string
			author           gh.User
			files            []gh.PullRequestFile
			reviews          []gh.Review
			wantApproved     bool
			wantGetFileCalls int
			wantSelfPaths    int
			wantNeedsPeer    bool
			wantSubstr       string
		}{
			{
				name:   "area approver with same-dir reviewer avoids sibling OWNERS reads",
				author: gh.User{ID: 20, Login: "NetOwner", Type: "User"},
				files:  []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}},
				reviews: []gh.Review{
					{ID: 1, User: gh.User{ID: 21, Login: "netrev", Type: "User"}, State: "APPROVED", CommitID: "h1", SubmittedAt: "2026-12-09T01:00:00Z"},
				},
				wantApproved:     true,
				wantGetFileCalls: 2,
				wantSelfPaths:    1,
				wantSubstr:       "1 self-approved by author `NetOwner`",
			},
			{
				name:   "area approver with outsider plus sibling-dir approver passes lazily without re-listing tree",
				author: gh.User{ID: 20, Login: "NetOwner", Type: "User"},
				files:  []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}},
				reviews: []gh.Review{
					{ID: 20, User: gh.User{ID: 99, Login: "outsider", Type: "User"}, State: "APPROVED", CommitID: "h1", SubmittedAt: "2026-12-09T01:00:00Z"},
					{ID: 2, User: gh.User{ID: 30, Login: "storageowner", Type: "User"}, State: "APPROVED", CommitID: "h1", SubmittedAt: "2026-12-09T01:01:00Z"},
				},
				wantApproved:  true,
				wantSelfPaths: 1,
				wantSubstr:    "1 self-approved by author `NetOwner`",
			},
			{
				name:   "sole no_parent_owners approver with sibling OWNERS member passes",
				author: gh.User{ID: 40, Login: "SoloOwner", Type: "User"},
				files:  []gh.PullRequestFile{{Filename: "plugins/isolated/main.go"}},
				reviews: []gh.Review{
					{ID: 3, User: gh.User{ID: 31, Login: "storagerev", Type: "User"}, State: "APPROVED", CommitID: "h1", SubmittedAt: "2026-12-09T01:00:00Z"},
				},
				wantApproved:  true,
				wantSelfPaths: 1,
				wantSubstr:    "1 self-approved by author `SoloOwner`",
			},
			{
				name:   "root approver editing .github workflow cannot self-approve with non-root reviewer",
				author: gh.User{ID: 1, Login: "RootOwner", Type: "User"},
				files:  []gh.PullRequestFile{{Filename: ".github/workflows/ci.yaml"}},
				reviews: []gh.Review{
					{ID: 4, User: gh.User{ID: 31, Login: "storagerev", Type: "User"}, State: "APPROVED", CommitID: "h1", SubmittedAt: "2026-12-09T01:00:00Z"},
				},
				wantApproved:  false,
				wantSelfPaths: 0,
				wantSubstr:    "(OWNERS and .github/ paths cannot be self-approved)",
			},
			{
				name:   "root approver editing .github CODEOWNERS cannot self-approve",
				author: gh.User{ID: 1, Login: "RootOwner", Type: "User"},
				files:  []gh.PullRequestFile{{Filename: ".github/CODEOWNERS"}},
				reviews: []gh.Review{
					{ID: 79, User: gh.User{ID: 2, Login: "rootrev", Type: "User"}, State: "APPROVED", CommitID: "h1", SubmittedAt: "2026-12-09T01:00:00Z"},
				},
				wantApproved:  false,
				wantSelfPaths: 0,
				wantSubstr:    "(OWNERS and .github/ paths cannot be self-approved)",
			},
			{
				name:   "non-root approver cannot self-approve .github workflow",
				author: gh.User{ID: 20, Login: "NetOwner", Type: "User"},
				files:  []gh.PullRequestFile{{Filename: ".github/workflows/ci.yaml"}},
				reviews: []gh.Review{
					{ID: 5, User: gh.User{ID: 31, Login: "storagerev", Type: "User"}, State: "APPROVED", CommitID: "h1", SubmittedAt: "2026-12-09T01:00:00Z"},
				},
				wantApproved: false,
				wantSubstr:   "`.github/workflows/ci.yaml`",
			},
			{
				name:   "direct approver review does not mark self-approved",
				author: gh.User{ID: 20, Login: "NetOwner", Type: "User"},
				files:  []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}},
				reviews: []gh.Review{
					{ID: 6, User: gh.User{ID: 1, Login: "rootowner", Type: "User"}, State: "APPROVED", CommitID: "h1", SubmittedAt: "2026-12-09T01:00:00Z"},
				},
				wantApproved:  true,
				wantSelfPaths: 0,
				wantSubstr:    "approved** (1 paths covered)",
			},
			{
				name:          "approver author with no reviews waits for second-person OWNERS review",
				author:        gh.User{ID: 20, Login: "NetOwner", Type: "User"},
				files:         []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}},
				wantApproved:  false,
				wantSelfPaths: 1,
				wantNeedsPeer: true,
				wantSubstr:    "requires an approving review from another OWNERS member",
			},
			{
				name:   "approver author with external non-OWNERS review is rejected",
				author: gh.User{ID: 20, Login: "NetOwner", Type: "User"},
				files:  []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}},
				reviews: []gh.Review{
					{ID: 7, User: gh.User{ID: 99, Login: "outsider", Type: "User"}, State: "APPROVED", CommitID: "h1", SubmittedAt: "2026-12-09T01:00:00Z"},
				},
				wantApproved:  false,
				wantSelfPaths: 1,
				wantNeedsPeer: true,
				wantSubstr:    "requires an approving review from another OWNERS member",
			},
			{
				name:   "emeritus member does not satisfy second-person OWNERS review",
				author: gh.User{ID: 20, Login: "NetOwner", Type: "User"},
				files:  []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}},
				reviews: []gh.Review{
					{ID: 8, User: gh.User{ID: 98, Login: "oldroot", Type: "User"}, State: "APPROVED", CommitID: "h1", SubmittedAt: "2026-12-09T01:00:00Z"},
					{ID: 9, User: gh.User{ID: 97, Login: "oldrev", Type: "User"}, State: "APPROVED", CommitID: "h1", SubmittedAt: "2026-12-09T01:00:00Z"},
				},
				wantApproved:  false,
				wantSelfPaths: 1,
				wantNeedsPeer: true,
				wantSubstr:    "requires an approving review from another OWNERS member",
			},
			{
				name:   "bot-suffix peer review with non-Bot type is ignored without sibling OWNERS reads",
				author: gh.User{ID: 20, Login: "NetOwner", Type: "User"},
				files:  []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}},
				reviews: []gh.Review{
					{ID: 70, User: gh.User{ID: 31, Login: "storagerev[bot]", Type: "User"}, State: "APPROVED", CommitID: "h1", SubmittedAt: "2026-12-09T01:00:00Z"},
				},
				wantApproved:     false,
				wantGetFileCalls: 2,
				wantSelfPaths:    1,
				wantNeedsPeer:    true,
				wantSubstr:       "bot reviews are not counted",
			},
			{
				name:   "bot peer review does not satisfy second-person OWNERS review",
				author: gh.User{ID: 20, Login: "NetOwner", Type: "User"},
				files:  []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}},
				reviews: []gh.Review{
					{ID: 71, User: gh.User{ID: 31, Login: "storagerev", Type: "Bot"}, State: "APPROVED", CommitID: "h1", SubmittedAt: "2026-12-09T01:00:00Z"},
				},
				wantApproved:  false,
				wantSelfPaths: 1,
				wantNeedsPeer: true,
				wantSubstr:    "bot reviews are not counted",
			},
			{
				name:   "withdrawn or stale peer review does not satisfy second-person OWNERS review",
				author: gh.User{ID: 20, Login: "NetOwner", Type: "User"},
				files:  []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}},
				reviews: []gh.Review{
					{ID: 72, User: gh.User{ID: 31, Login: "storagerev", Type: "User"}, State: "APPROVED", CommitID: "h1", SubmittedAt: "2026-12-09T01:00:00Z"},
					{ID: 73, User: gh.User{ID: 31, Login: "storagerev", Type: "User"}, State: "CHANGES_REQUESTED", CommitID: "h1", SubmittedAt: "2026-12-09T01:05:00Z"},
					{ID: 74, User: gh.User{ID: 21, Login: "netrev", Type: "User"}, State: "APPROVED", CommitID: "oldsha", SubmittedAt: "2026-12-09T01:00:00Z"},
				},
				wantApproved:  false,
				wantSelfPaths: 1,
				wantNeedsPeer: true,
				wantSubstr:    "requires an approving review from another OWNERS member",
			},
			{
				name:   "OWNERS_ALIASES and non-terminal OWNERS segment cannot be self-approved",
				author: gh.User{ID: 1, Login: "RootOwner", Type: "User"},
				files:  []gh.PullRequestFile{{Filename: "OWNERS_ALIASES"}, {Filename: "pkg/net/OWNERS/foo.go"}},
				reviews: []gh.Review{
					{ID: 75, User: gh.User{ID: 20, Login: "netowner", Type: "User"}, State: "APPROVED", CommitID: "h1", SubmittedAt: "2026-12-09T01:00:00Z"},
				},
				wantApproved: false,
				wantSubstr:   "(OWNERS and .github/ paths cannot be self-approved)",
			},
			{
				name:   "reviewer-only author cannot self-approve",
				author: gh.User{ID: 21, Login: "NetRev", Type: "User"},
				files:  []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}},
				reviews: []gh.Review{
					{ID: 10, User: gh.User{ID: 31, Login: "storagerev", Type: "User"}, State: "APPROVED", CommitID: "h1", SubmittedAt: "2026-12-09T01:00:00Z"},
				},
				wantApproved: false,
				wantSubstr:   "`pkg/net/dial.go`",
			},
			{
				name:   "emeritus approver author cannot self-approve",
				author: gh.User{ID: 98, Login: "OldRoot", Type: "User"},
				files:  []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}},
				reviews: []gh.Review{
					{ID: 11, User: gh.User{ID: 21, Login: "netrev", Type: "User"}, State: "APPROVED", CommitID: "h1", SubmittedAt: "2026-12-09T01:00:00Z"},
				},
				wantApproved: false,
				wantSubstr:   "`pkg/net/dial.go`",
			},
			{
				name:   "bot author cannot self-approve even if login matches approver",
				author: gh.User{ID: 20, Login: "NetOwner", Type: "Bot"},
				files:  []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}},
				reviews: []gh.Review{
					{ID: 12, User: gh.User{ID: 21, Login: "netrev", Type: "User"}, State: "APPROVED", CommitID: "h1", SubmittedAt: "2026-12-09T01:00:00Z"},
				},
				wantApproved: false,
				wantSubstr:   "`pkg/net/dial.go`",
			},
			{
				name:   "non-User author types (Mannequin, Organization, empty) cannot self-approve",
				author: gh.User{ID: 20, Login: "NetOwner", Type: "Mannequin"},
				files:  []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}},
				reviews: []gh.Review{
					{ID: 76, User: gh.User{ID: 21, Login: "netrev", Type: "User"}, State: "APPROVED", CommitID: "h1", SubmittedAt: "2026-12-09T01:00:00Z"},
				},
				wantApproved: false,
				wantSubstr:   "`pkg/net/dial.go`",
			},
			{
				name:   "Organization author type cannot self-approve",
				author: gh.User{ID: 20, Login: "NetOwner", Type: "Organization"},
				files:  []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}},
				reviews: []gh.Review{
					{ID: 77, User: gh.User{ID: 21, Login: "netrev", Type: "User"}, State: "APPROVED", CommitID: "h1", SubmittedAt: "2026-12-09T01:00:00Z"},
				},
				wantApproved: false,
				wantSubstr:   "`pkg/net/dial.go`",
			},
			{
				name:   "empty author type cannot self-approve",
				author: gh.User{ID: 20, Login: "NetOwner"},
				files:  []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}},
				reviews: []gh.Review{
					{ID: 78, User: gh.User{ID: 21, Login: "netrev", Type: "User"}, State: "APPROVED", CommitID: "h1", SubmittedAt: "2026-12-09T01:00:00Z"},
				},
				wantApproved: false,
				wantSubstr:   "`pkg/net/dial.go`",
			},
			{
				name:   "mixed PR passes when other area approver reviews",
				author: gh.User{ID: 20, Login: "NetOwner", Type: "User"},
				files:  []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}, {Filename: "pkg/storage/disk.go"}},
				reviews: []gh.Review{
					{ID: 13, User: gh.User{ID: 30, Login: "storageowner", Type: "User"}, State: "APPROVED", CommitID: "h1", SubmittedAt: "2026-12-09T01:00:00Z"},
				},
				wantApproved:  true,
				wantSelfPaths: 1,
				wantSubstr:    "2 paths covered, 1 self-approved by author `NetOwner`",
			},
			{
				name:   "mixed PR with outsider review skips sibling OWNERS reads and leaves NeedsPeerReview false",
				author: gh.User{ID: 20, Login: "NetOwner", Type: "User"},
				files:  []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}, {Filename: "pkg/storage/disk.go"}},
				reviews: []gh.Review{
					{ID: 14, User: gh.User{ID: 99, Login: "outsider", Type: "User"}, State: "APPROVED", CommitID: "h1", SubmittedAt: "2026-12-09T01:00:00Z"},
				},
				wantApproved:     false,
				wantGetFileCalls: 3, // OWNERS, pkg/net/OWNERS, pkg/storage/OWNERS only (not plugins/isolated/OWNERS)
				wantSelfPaths:    1,
				wantNeedsPeer:    false,
				wantSubstr:       "1 of 2 paths uncovered, 1 self-approved by author `NetOwner`",
			},
			{
				name:   "root OWNERS edit cannot be self-approved",
				author: gh.User{ID: 1, Login: "RootOwner", Type: "User"},
				files:  []gh.PullRequestFile{{Filename: "OWNERS"}},
				reviews: []gh.Review{
					{ID: 15, User: gh.User{ID: 20, Login: "netowner", Type: "User"}, State: "APPROVED", CommitID: "h1", SubmittedAt: "2026-12-09T01:00:00Z"},
				},
				wantApproved: false,
				wantSubstr:   "(OWNERS and .github/ paths cannot be self-approved)",
			},
			{
				name:   ".github/OWNERS edit cannot be self-approved",
				author: gh.User{ID: 1, Login: "RootOwner", Type: "User"},
				files:  []gh.PullRequestFile{{Filename: ".github/OWNERS"}},
				reviews: []gh.Review{
					{ID: 16, User: gh.User{ID: 20, Login: "netowner", Type: "User"}, State: "APPROVED", CommitID: "h1", SubmittedAt: "2026-12-09T01:00:00Z"},
				},
				wantApproved: false,
				wantSubstr:   "(OWNERS and .github/ paths cannot be self-approved)",
			},
			{
				name:   "subdirectory OWNERS edit cannot be self-approved",
				author: gh.User{ID: 20, Login: "NetOwner", Type: "User"},
				files:  []gh.PullRequestFile{{Filename: "pkg/net/OWNERS"}, {Filename: "pkg/net/dial.go"}},
				reviews: []gh.Review{
					{ID: 17, User: gh.User{ID: 21, Login: "netrev", Type: "User"}, State: "APPROVED", CommitID: "h1", SubmittedAt: "2026-12-09T01:00:00Z"},
				},
				wantApproved:  false,
				wantSelfPaths: 1,
				wantSubstr:    "(OWNERS and .github/ paths cannot be self-approved)",
			},
			{
				name:   "renamed subdirectory OWNERS cannot be self-approved",
				author: gh.User{ID: 20, Login: "NetOwner", Type: "User"},
				files:  []gh.PullRequestFile{{Filename: "pkg/net/README.md", PreviousFilename: "pkg/net/OWNERS"}},
				reviews: []gh.Review{
					{ID: 18, User: gh.User{ID: 21, Login: "netrev", Type: "User"}, State: "APPROVED", CommitID: "h1", SubmittedAt: "2026-12-09T01:00:00Z"},
				},
				wantApproved:  false,
				wantSelfPaths: 1,
				wantSubstr:    "(OWNERS and .github/ paths cannot be self-approved)",
			},
			{
				name:   "empty PR cannot be self-approved by root approver",
				author: gh.User{ID: 1, Login: "RootOwner", Type: "User"},
				files:  nil,
				reviews: []gh.Review{
					{ID: 19, User: gh.User{ID: 20, Login: "netowner", Type: "User"}, State: "APPROVED", CommitID: "h1", SubmittedAt: "2026-12-09T01:00:00Z"},
				},
				wantApproved: false,
				wantSubstr:   "(OWNERS and .github/ paths cannot be self-approved)",
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				fc := newFixture()
				fc.owners["h1"] = fc.owners["livebase111"]
				fc.prs[1] = &gh.PullRequest{
					Number: 1, State: "open", User: tc.author,
					Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "h1"},
					Commits: 1, ChangedFiles: len(tc.files),
				}
				fc.files[1] = tc.files
				fc.reviews[1] = tc.reviews

				res, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 1, DryRun: true})
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if res.Approved != tc.wantApproved {
					t.Fatalf("Approved = %v, want %v; summary:\n%s", res.Approved, tc.wantApproved, res.Summary)
				}
				if fc.listTreeCalls != 1 {
					t.Errorf("listTreeCalls = %d, want 1", fc.listTreeCalls)
				}
				if tc.wantGetFileCalls > 0 && fc.getFileCalls != tc.wantGetFileCalls {
					t.Errorf("getFileCalls = %d, want %d", fc.getFileCalls, tc.wantGetFileCalls)
				}
				if len(res.Decisions) != 1 {
					t.Fatalf("expected 1 decision, got %d", len(res.Decisions))
				}
				dec := res.Decisions[0]
				if dec.SelfApprovedPaths != tc.wantSelfPaths {
					t.Errorf("SelfApprovedPaths = %d, want %d", dec.SelfApprovedPaths, tc.wantSelfPaths)
				}
				if dec.NeedsPeerReview != tc.wantNeedsPeer {
					t.Errorf("NeedsPeerReview = %v, want %v", dec.NeedsPeerReview, tc.wantNeedsPeer)
				}
				if tc.wantSubstr != "" && !strings.Contains(res.Summary, tc.wantSubstr) {
					t.Errorf("expected summary to contain %q, got:\n%s", tc.wantSubstr, res.Summary)
				}
			})
		}
	})

	t.Run("merge_group re-evaluates peer OWNERS membership against queued parent commit", func(t *testing.T) {
		fc := newFixture()
		// Queued PR #1 removes storagerev from pkg/storage/OWNERS.
		fc.owners["mg1"] = map[string][]byte{
			"OWNERS":             []byte("approvers:\n  - RootOwner\n"),
			"pkg/net/OWNERS":     []byte("approvers:\n  - NetOwner\n"),
			"pkg/storage/OWNERS": []byte("approvers:\n  - StorageOwner\n"),
		}
		fc.prs[1] = &gh.PullRequest{
			Number: 1, State: "open", User: gh.User{ID: 30, Login: "StorageOwner", Type: "User"},
			Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "pr1head"},
			Commits: 1, ChangedFiles: 1,
		}
		fc.files[1] = []gh.PullRequestFile{{Filename: "pkg/storage/OWNERS"}}
		fc.reviews[1] = []gh.Review{{ID: 1, User: gh.User{ID: 1, Login: "rootowner", Type: "User"}, State: "APPROVED", CommitID: "pr1head"}}

		// Queued PR #2 relies on NetOwner self-approval + storagerev's review.
		fc.prs[2] = &gh.PullRequest{
			Number: 2, State: "open", User: gh.User{ID: 20, Login: "NetOwner", Type: "User"},
			Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "pr2head"},
			Commits: 1, ChangedFiles: 1,
		}
		fc.files[2] = []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}}
		fc.reviews[2] = []gh.Review{{ID: 2, User: gh.User{ID: 31, Login: "storagerev", Type: "User"}, State: "APPROVED", CommitID: "pr2head"}}

		fc.mqEntries = []gh.MergeQueueEntry{
			{HeadCommitOID: "mg1", PRNumber: 1, PRHeadRefOID: "pr1head"},
			{HeadCommitOID: "mg2", PRNumber: 2, PRHeadRefOID: "pr2head"},
		}
		fc.cmp = &gh.Comparison{
			Status: "ahead", TotalCommits: 2,
			Commits: []gh.Commit{
				{SHA: "mg1", Parents: []gh.CommitRef{{SHA: "livebase111"}}},
				{SHA: "mg2", Parents: []gh.CommitRef{{SHA: "mg1"}}},
			},
		}
		fc.commitFiles = map[string][]gh.PullRequestFile{
			"mg1": {{Filename: "pkg/storage/OWNERS"}},
			"mg2": {{Filename: "pkg/net/dial.go"}},
		}

		res, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", BaseRef: "main", MergeGroupHead: "mg2", DryRun: true})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Approved {
			t.Fatalf("expected merge_group to fail after PR #1 removed peer reviewer storagerev, got:\n%s", res.Summary)
		}
		if len(res.Decisions) != 2 || !res.Decisions[0].Approved || res.Decisions[1].Approved || !res.Decisions[1].NeedsPeerReview {
			t.Fatalf("unexpected merge_group decisions: %+v", res.Decisions)
		}
	})

	t.Run("LocalOwnersDir dry-run supports self-approval with sibling OWNERS member", func(t *testing.T) {
		dir := t.TempDir()
		for rel, content := range map[string]string{
			"OWNERS":             "approvers:\n  - rootowner\n",
			"pkg/net/OWNERS":     "approvers:\n  - netowner\n",
			"pkg/storage/OWNERS": "reviewers:\n  - storagerev\n",
		} {
			full := filepath.Join(dir, rel)
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		fc := baseFixture()
		fc.prs[1] = &gh.PullRequest{
			Number: 1, State: "open", User: gh.User{ID: 20, Login: "netowner", Type: "User"},
			Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "h1"},
			Commits: 1, ChangedFiles: 1,
		}
		fc.files[1] = []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}}
		fc.reviews[1] = []gh.Review{{ID: 1, User: gh.User{ID: 31, Login: "storagerev", Type: "User"}, State: "APPROVED", CommitID: "h1"}}

		res, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 1, LocalOwnersDir: dir, DryRun: true})
		if err != nil || !res.Approved {
			t.Fatalf("expected LocalOwnersDir self-approval with sibling reviewer to pass, res=%+v err=%v", res, err)
		}
		if fc.listTreeCalls != 0 {
			t.Errorf("expected 0 ListTree calls with LocalOwnersDir, got %d", fc.listTreeCalls)
		}
	})

	t.Run("truncated tree and unrelated broken sibling OWNERS do not fail closed, and API errors propagate", func(t *testing.T) {
		// Truncated tree: real sibling reviewer degrades safely with summary note; ancestor review passes.
		fcTrunc := newFixture()
		fcTrunc.treeTruncated = true
		fcTrunc.prs[1] = &gh.PullRequest{
			Number: 1, State: "open", User: gh.User{ID: 20, Login: "NetOwner", Type: "User"},
			Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "h1"},
			Commits: 1, ChangedFiles: 1,
		}
		fcTrunc.files[1] = []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}}
		fcTrunc.reviews[1] = []gh.Review{{ID: 1, User: gh.User{ID: 31, Login: "storagerev", Type: "User"}, State: "APPROVED", CommitID: "h1", SubmittedAt: "2026-12-09T01:00:00Z"}}
		res, err := Run(context.Background(), fcTrunc, Options{Owner: "o", Repo: "r", PRNumber: 1})
		if err != nil || res.Approved || !res.Decisions[0].NeedsPeerReview || !strings.Contains(res.Summary, "git tree was truncated") {
			t.Fatalf("expected truncated tree + sibling review to stay pending with truncation note, res=%+v err=%v", res, err)
		}
		if last := fcTrunc.updated[len(fcTrunc.updated)-1]; last.Status != "queued" || last.Conclusion != "" {
			t.Fatalf("expected queued resting check on truncated tree, got %+v", last)
		}
		// Ancestor reviewer still passes on truncated tree.
		fcTrunc.reviews[1] = []gh.Review{{ID: 2, User: gh.User{ID: 21, Login: "netrev", Type: "User"}, State: "APPROVED", CommitID: "h1", SubmittedAt: "2026-12-09T01:00:00Z"}}
		res, err = Run(context.Background(), fcTrunc, Options{Owner: "o", Repo: "r", PRNumber: 1, DryRun: true})
		if err != nil || !res.Approved {
			t.Fatalf("expected ancestor reviewer to pass on truncated tree, res=%+v err=%v", res, err)
		}

		// Unrelated broken YAML and symlink sibling OWNERS files are skipped without failing closed.
		fcBroken := newFixture()
		fcBroken.owners["livebase111"]["a/broken/OWNERS"] = []byte("invalid_key:\n  - x\n")
		fcBroken.owners["livebase111"]["a/sym/OWNERS"] = []byte("reviewers:\n  - symrev\n")
		fcBroken.ownerModes = map[string]string{"a/sym/OWNERS": "120000"}
		fcBroken.prs[1] = &gh.PullRequest{
			Number: 1, State: "open", User: gh.User{ID: 20, Login: "NetOwner", Type: "User"},
			Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "h1"},
			Commits: 1, ChangedFiles: 1,
		}
		fcBroken.files[1] = []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}}
		fcBroken.reviews[1] = []gh.Review{{ID: 3, User: gh.User{ID: 99, Login: "outsider", Type: "User"}, State: "APPROVED", CommitID: "h1", SubmittedAt: "2026-12-09T01:00:00Z"}}
		res, err = Run(context.Background(), fcBroken, Options{Owner: "o", Repo: "r", PRNumber: 1, DryRun: true})
		if err != nil || res.Approved || !res.Decisions[0].NeedsPeerReview {
			t.Fatalf("expected broken sibling OWNERS + outsider review to stay unapproved without error, res=%+v err=%v", res, err)
		}
		// Symlink sibling reviewer must not be accepted, while healthy sibling reviewer still passes.
		fcBroken.reviews[1] = []gh.Review{{ID: 4, User: gh.User{ID: 95, Login: "symrev", Type: "User"}, State: "APPROVED", CommitID: "h1", SubmittedAt: "2026-12-09T01:00:00Z"}}
		res, err = Run(context.Background(), fcBroken, Options{Owner: "o", Repo: "r", PRNumber: 1, DryRun: true})
		if err != nil || res.Approved {
			t.Fatalf("expected symlink sibling reviewer to be ignored, res=%+v err=%v", res, err)
		}
		fcBroken.reviews[1] = []gh.Review{{ID: 5, User: gh.User{ID: 31, Login: "storagerev", Type: "User"}, State: "APPROVED", CommitID: "h1", SubmittedAt: "2026-12-09T01:00:00Z"}}
		res, err = Run(context.Background(), fcBroken, Options{Owner: "o", Repo: "r", PRNumber: 1, DryRun: true})
		if err != nil || !res.Approved {
			t.Fatalf("expected healthy sibling reviewer to pass despite unrelated broken OWNERS, res=%+v err=%v", res, err)
		}

		// API error during lazy sibling read fails closed and propagates.
		fcErr := newFixture()
		fcErr.getFileErrByPath = map[string]error{"pkg/storage/OWNERS": &gh.APIError{StatusCode: 503, Message: "unavailable"}}
		fcErr.prs[1] = &gh.PullRequest{
			Number: 1, State: "open", User: gh.User{ID: 20, Login: "NetOwner", Type: "User"},
			Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "h1"},
			Commits: 1, ChangedFiles: 1,
		}
		fcErr.files[1] = []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}}
		fcErr.reviews[1] = []gh.Review{{ID: 6, User: gh.User{ID: 31, Login: "storagerev", Type: "User"}, State: "APPROVED", CommitID: "h1", SubmittedAt: "2026-12-09T01:00:00Z"}}
		if _, err := Run(context.Background(), fcErr, Options{Owner: "o", Repo: "r", PRNumber: 1, DryRun: true}); err == nil || !gh.IsTransientError(err) {
			t.Fatalf("expected transient error from LookupAnyMember to propagate, got %v", err)
		}
	})

	t.Run("base_ref_changed invalidates peer review, held PR skips sibling lookup, and author drift fails closed", func(t *testing.T) {
		fc := newFixture()
		fc.prs[1] = &gh.PullRequest{
			Number: 1, State: "open", User: gh.User{ID: 20, Login: "NetOwner", Type: "User"},
			Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "h1"},
			Commits: 1, ChangedFiles: 1,
		}
		fc.files[1] = []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}}
		fc.reviews[1] = []gh.Review{{ID: 1, User: gh.User{ID: 31, Login: "storagerev", Type: "User"}, State: "APPROVED", CommitID: "h1", SubmittedAt: "2026-12-09T01:00:00Z"}}
		fc.baseRefChanged[1] = time.Date(2026, 12, 9, 2, 0, 0, 0, time.UTC)

		res, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 1, DryRun: true})
		if err != nil || res.Approved || !res.Decisions[0].NeedsPeerReview || !strings.Contains(res.Summary, "stale approval before base branch change") {
			t.Fatalf("expected base_ref_changed to invalidate peer review, res=%+v err=%v", res, err)
		}

		// Held PR skips sibling OWNERS reads and leaves NeedsPeerReview false.
		fcHeld := newFixture()
		fcHeld.prs[1] = &gh.PullRequest{
			Number: 1, State: "open", User: gh.User{ID: 20, Login: "NetOwner", Type: "User"},
			Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "h1"},
			Commits: 1, ChangedFiles: 1, Labels: []gh.Label{{Name: DefaultHoldLabel}},
		}
		fcHeld.files[1] = []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}}
		fcHeld.reviews[1] = []gh.Review{{ID: 1, User: gh.User{ID: 31, Login: "storagerev", Type: "User"}, State: "APPROVED", CommitID: "h1", SubmittedAt: "2026-12-09T01:00:00Z"}}
		resHeld, err := Run(context.Background(), fcHeld, Options{Owner: "o", Repo: "r", PRNumber: 1, DryRun: true})
		if err != nil || resHeld.Approved || !resHeld.Decisions[0].Held || resHeld.Decisions[0].NeedsPeerReview {
			t.Fatalf("expected held PR to skip peer check and leave NeedsPeerReview=false, res=%+v err=%v", resHeld, err)
		}
		// Only root OWNERS and pkg/net/OWNERS should be read (2 files), not sibling OWNERS.
		if fcHeld.getFileCalls != 2 {
			t.Errorf("expected 2 ancestor GetFileRaw calls on held PR, got %d", fcHeld.getFileCalls)
		}

		// Author ID, Login, and Type drift all trigger snapshotDriftError with before/after details.
		before := &gh.PullRequest{Number: 1, State: "open", User: gh.User{ID: 20, Login: "NetOwner", Type: "User"}, Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "h1"}, ChangedFiles: 1, Commits: 1}
		for name, mutated := range map[string]gh.User{
			"id":    {ID: 99, Login: "NetOwner", Type: "User"},
			"login": {ID: 20, Login: "ghost", Type: "User"},
			"type":  {ID: 20, Login: "NetOwner", Type: "Bot"},
		} {
			after := *before
			after.User = mutated
			var driftErr *snapshotDriftError
			err := verifyPRSnapshot(before, &after, DefaultHoldLabel)
			if !errors.As(err, &driftErr) {
				t.Fatalf("expected snapshotDriftError on author %s drift, got %v", name, err)
			}
			for _, want := range []string{before.User.Login, fmt.Sprintf("id=%d", before.User.ID), fmt.Sprintf("type=%q", before.User.Type), mutated.Login, fmt.Sprintf("id=%d", mutated.ID), fmt.Sprintf("type=%q", mutated.Type)} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("author %s drift error %q missing %q", name, err.Error(), want)
				}
			}
		}
	})

	t.Run("non-User reviewer types cannot satisfy direct approval or peer review", func(t *testing.T) {
		for _, typ := range []string{"Mannequin", "Organization", ""} {
			// Direct approval by non-User account matching root approver login must be rejected.
			fcDirect := newFixture()
			fcDirect.prs[1] = &gh.PullRequest{
				Number: 1, State: "open", User: gh.User{ID: 99, Login: "outsider", Type: "User"},
				Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "h1"},
				Commits: 1, ChangedFiles: 1,
			}
			fcDirect.files[1] = []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}}
			fcDirect.reviews[1] = []gh.Review{{ID: 1, User: gh.User{ID: 1, Login: "rootowner", Type: typ}, State: "APPROVED", CommitID: "h1", SubmittedAt: "2026-12-09T01:00:00Z"}}
			res, err := Run(context.Background(), fcDirect, Options{Owner: "o", Repo: "r", PRNumber: 1, DryRun: true})
			if err != nil || res.Approved || len(res.Decisions[0].ValidApprovals) != 0 {
				t.Fatalf("expected direct approval from Type=%q to be rejected, res=%+v err=%v", typ, res, err)
			}
			if !strings.Contains(res.Summary, "non-user reviews") {
				t.Errorf("expected summary to explain non-user skip for Type=%q, got:\n%s", typ, res.Summary)
			}

			// Second-person peer review by non-User account must be rejected.
			fcPeer := newFixture()
			fcPeer.prs[1] = &gh.PullRequest{
				Number: 1, State: "open", User: gh.User{ID: 20, Login: "NetOwner", Type: "User"},
				Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "h1"},
				Commits: 1, ChangedFiles: 1,
			}
			fcPeer.files[1] = []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}}
			fcPeer.reviews[1] = []gh.Review{{ID: 2, User: gh.User{ID: 21, Login: "netrev", Type: typ}, State: "APPROVED", CommitID: "h1", SubmittedAt: "2026-12-09T01:00:00Z"}}
			res, err = Run(context.Background(), fcPeer, Options{Owner: "o", Repo: "r", PRNumber: 1, DryRun: true})
			if err != nil || res.Approved || !res.Decisions[0].NeedsPeerReview {
				t.Fatalf("expected peer review from Type=%q to be rejected, res=%+v err=%v", typ, res, err)
			}
		}
	})

	t.Run("non-sweep Run caches immutable SHA reads across shared-SHA PRs", func(t *testing.T) {
		fc := newFixture()
		fc.prs[1] = &gh.PullRequest{
			Number: 1, State: "open", User: gh.User{ID: 20, Login: "NetOwner", Type: "User"},
			Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "shared1"},
			Commits: 1, ChangedFiles: 1,
		}
		fc.prs[2] = &gh.PullRequest{
			Number: 2, State: "open", User: gh.User{ID: 20, Login: "NetOwner", Type: "User"},
			Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "shared1"},
			Commits: 1, ChangedFiles: 1,
		}
		fc.files[1] = []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}}
		fc.files[2] = []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}}
		fc.reviews[1] = []gh.Review{{ID: 1, User: gh.User{ID: 31, Login: "storagerev", Type: "User"}, State: "APPROVED", CommitID: "shared1"}}
		fc.reviews[2] = []gh.Review{{ID: 2, User: gh.User{ID: 31, Login: "storagerev", Type: "User"}, State: "APPROVED", CommitID: "shared1"}}
		fc.openBySHA = map[string][]int{"shared1": {1, 2}}
		res, err := Run(context.Background(), fc, Options{Owner: "o", Repo: "r", PRNumber: 1, DryRun: true})
		if err != nil || !res.Approved || len(res.Decisions) != 2 {
			t.Fatalf("expected shared-SHA Run to evaluate both PRs cleanly, res=%+v err=%v", res, err)
		}
		if fc.listTreeCalls != 1 {
			t.Errorf("expected 1 cached ListTree call across shared-SHA PRs, got %d", fc.listTreeCalls)
		}
		if fc.getFileCalls != 3 {
			t.Errorf("expected 3 cached GetFileRaw calls across shared-SHA PRs, got %d", fc.getFileCalls)
		}
	})

	t.Run("merge_group chain caches unchanged sibling OWNERS blobs by blob SHA across distinct parent commits", func(t *testing.T) {
		fc := newFixture()
		// Two commits in a merge_group chain: base1 -> c1 (PR #1) -> c2 (PR #2).
		// Neither PR edits OWNERS, so pkg/storage/OWNERS has the exact same blob content/SHA across both parents.
		fc.branchSHAs["main"] = "base1"
		fc.owners["base1"] = fc.owners["livebase111"]
		fc.owners["c1"] = fc.owners["livebase111"]
		fc.mqEntries = []gh.MergeQueueEntry{
			{HeadCommitOID: "c1", BaseCommitOID: "base1", PRNumber: 1, PRHeadRefOID: "h1"},
			{HeadCommitOID: "mg2", BaseCommitOID: "base1", PRNumber: 2, PRHeadRefOID: "h2"},
		}
		fc.cmp = &gh.Comparison{
			Status:       "ahead",
			TotalCommits: 2,
			Commits: []gh.Commit{
				{SHA: "c1", Parents: []gh.CommitRef{{SHA: "base1"}}},
				{SHA: "mg2", Parents: []gh.CommitRef{{SHA: "c1"}}},
			},
		}
		fc.commitFiles = map[string][]gh.PullRequestFile{
			"c1":  {{Filename: "pkg/net/a.go"}},
			"mg2": {{Filename: "pkg/net/b.go"}},
		}
		fc.prs[1] = &gh.PullRequest{
			Number: 1, State: "open", User: gh.User{ID: 20, Login: "NetOwner", Type: "User"},
			Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "h1"},
			Commits: 1, ChangedFiles: 1,
		}
		fc.prs[2] = &gh.PullRequest{
			Number: 2, State: "open", User: gh.User{ID: 20, Login: "NetOwner", Type: "User"},
			Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "h2"},
			Commits: 1, ChangedFiles: 1,
		}
		fc.files[1] = []gh.PullRequestFile{{Filename: "pkg/net/a.go"}}
		fc.files[2] = []gh.PullRequestFile{{Filename: "pkg/net/b.go"}}
		fc.reviews[1] = []gh.Review{{ID: 1, User: gh.User{ID: 31, Login: "storagerev", Type: "User"}, State: "APPROVED", CommitID: "h1"}}
		fc.reviews[2] = []gh.Review{{ID: 2, User: gh.User{ID: 31, Login: "storagerev", Type: "User"}, State: "APPROVED", CommitID: "h2"}}

		bc := newBatchBlobFakeClient(fc)
		res, err := Run(context.Background(), bc, Options{Owner: "o", Repo: "r", BaseRef: "main", MergeGroupHead: "mg2", DryRun: true})
		if err != nil || !res.Approved || len(res.Decisions) != 2 {
			t.Fatalf("expected merge_group chain to pass with batched sibling lookup, res=%+v err=%v", res, err)
		}
		// Unchanged sibling OWNERS blobs should be fetched via GraphQL once across both distinct parent commits (base1 and c1).
		if bc.blobBatchCalls != 1 {
			t.Errorf("expected 1 cached GetBlobsBySHA call across both merge_group parents, got %d", bc.blobBatchCalls)
		}
		// Only root + pkg/net OWNERS at base1 and c1 (4 ancestor GetFileRaw calls), zero GetFileRaw calls for siblings.
		if fc.getFileCalls != 4 {
			t.Errorf("expected 4 ancestor GetFileRaw calls (0 sibling REST reads), got %d", fc.getFileCalls)
		}
	})

	t.Run("RunSweep caches sibling OWNERS reads and skips unchanged self-approved summaries across base SHA moves", func(t *testing.T) {
		fc := newFixture()
		fc.owners["livebase222"] = fc.owners["livebase111"]
		fc.prs[1] = &gh.PullRequest{
			Number: 1, State: "open", User: gh.User{ID: 20, Login: "NetOwner", Type: "User"},
			Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "h1"},
			Commits: 1, ChangedFiles: 1,
		}
		fc.prs[2] = &gh.PullRequest{
			Number: 2, State: "open", User: gh.User{ID: 20, Login: "NetOwner", Type: "User"},
			Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "h2"},
			Commits: 1, ChangedFiles: 1,
		}
		fc.files[1] = []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}}
		fc.files[2] = []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}}
		fc.reviews[1] = []gh.Review{{ID: 1, User: gh.User{ID: 31, Login: "storagerev", Type: "User"}, State: "APPROVED", CommitID: "h1"}}
		fc.reviews[2] = []gh.Review{{ID: 2, User: gh.User{ID: 31, Login: "storagerev", Type: "User"}, State: "APPROVED", CommitID: "h2"}}
		fc.openPRs = []gh.OpenPullRequestSummary{
			{Number: 1, HeadRefOID: "h1", BaseRefName: "main"},
			{Number: 2, HeadRefOID: "h2", BaseRefName: "main"},
		}
		fc.checkRuns = map[string][]gh.CheckRun{}

		ownersApp := &struct {
			ID   int64  `json:"id"`
			Slug string `json:"slug"`
		}{ID: 777, Slug: "substrate-owners-bot"}
		results, err := RunSweep(context.Background(), fc, Options{Owner: "o", Repo: "r", OwnersAppID: 777, SweepConcurrency: 1}, 0)
		if err != nil || len(results) != 2 || !results[0].Approved || !results[1].Approved {
			t.Fatalf("expected both self-approved PRs to pass sweep, results=%+v err=%v", results, err)
		}
		if fc.listTreeCalls != 1 {
			t.Errorf("expected 1 cached ListTree call across sweep, got %d", fc.listTreeCalls)
		}
		// OWNERS, pkg/net/OWNERS, and pkg/storage/OWNERS should each be fetched once across both PRs.
		if fc.getFileCalls != 3 {
			t.Errorf("expected 3 cached GetFileRaw calls across sweep, got %d", fc.getFileCalls)
		}
		// Seed existing check runs from first sweep, move base SHA, and verify second sweep skips unchanged publish.
		for _, cr := range fc.created {
			fc.checkRuns[cr.HeadSHA] = []gh.CheckRun{{
				ID: 10, Name: cr.Name, Status: cr.Status, Conclusion: cr.Conclusion,
				Output: cr.Output, App: ownersApp,
			}}
		}
		fc.created = nil
		fc.branchSHAs["main"] = "livebase222"
		results2, err := RunSweep(context.Background(), fc, Options{Owner: "o", Repo: "r", OwnersAppID: 777, SweepConcurrency: 1}, 0)
		if err != nil || len(results2) != 2 || len(fc.created) != 0 {
			t.Fatalf("expected unchanged self-approved sweep to skip republish across base SHA move, created=%d err=%v", len(fc.created), err)
		}
	})

	t.Run("RunSweep wires BlobBatchReader and shares blob cache with sweepMergeGroups", func(t *testing.T) {
		fc := newFixture()
		fc.owners["mgbase"] = fc.owners["livebase111"]
		// Use a different live base SHA when sweepMergeGroups runs so ListTree/GetFileRaw see a fresh commit,
		// while the shared ReadCache still reuses the sibling blob fetched during the PR sweep.
		fc.branchSHASeq = map[string][]string{"main": {"livebase111", "mgbase"}}
		mgRef := gh.GitRef{Ref: "refs/heads/gh-readonly-queue/main/pr-1-abc"}
		mgRef.Object.SHA = "mg1"
		fc.matchingRefs = []gh.GitRef{mgRef}
		fc.mqEntries = []gh.MergeQueueEntry{{
			State:                 "AWAITING_CHECKS",
			PRNumber:              1,
			PRHeadRefOID:          "h1",
			BaseCommitOID:         "livebase111",
			HeadCommitOID:         "mg1",
			EnqueuedAt:            time.Now().Add(-10 * time.Minute),
			HeadCommitCommittedAt: time.Now().Add(-10 * time.Minute),
		}}
		fc.cmp = &gh.Comparison{
			Status:       "ahead",
			TotalCommits: 1,
			Commits: []gh.Commit{
				{SHA: "mg1", Parents: []gh.CommitRef{{SHA: "livebase111"}}},
			},
		}
		fc.commitFiles = map[string][]gh.PullRequestFile{
			"mg1": {{Filename: "pkg/net/dial.go"}},
		}
		fc.prs[1] = &gh.PullRequest{
			Number: 1, State: "open", User: gh.User{ID: 20, Login: "NetOwner", Type: "User"},
			Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "h1"},
			Commits: 1, ChangedFiles: 1,
		}
		fc.prs[2] = &gh.PullRequest{
			Number: 2, State: "open", User: gh.User{ID: 20, Login: "NetOwner", Type: "User"},
			Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "h2"},
			Commits: 1, ChangedFiles: 1,
		}
		fc.files[1] = []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}}
		fc.files[2] = []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}}
		fc.reviews[1] = []gh.Review{{ID: 1, User: gh.User{ID: 31, Login: "storagerev", Type: "User"}, State: "APPROVED", CommitID: "h1"}}
		fc.reviews[2] = []gh.Review{{ID: 2, User: gh.User{ID: 31, Login: "storagerev", Type: "User"}, State: "APPROVED", CommitID: "h2"}}
		fc.openPRs = []gh.OpenPullRequestSummary{
			{Number: 1, HeadRefOID: "h1", BaseRefName: "main"},
			{Number: 2, HeadRefOID: "h2", BaseRefName: "main"},
		}
		bc := newBatchBlobFakeClient(fc)
		results, err := RunSweep(context.Background(), bc, Options{Owner: "o", Repo: "r", OwnersAppID: 777, SweepConcurrency: 1, DryRun: true}, 0)
		if err != nil || len(results) != 3 {
			t.Fatalf("expected 2 PR results + 1 merge_group result, got len=%d err=%v", len(results), err)
		}
		for _, r := range results {
			if !r.Approved {
				t.Fatalf("expected all swept results approved, got %+v", r)
			}
		}
		if bc.blobBatchCalls != 1 {
			t.Fatalf("expected 1 shared GetBlobsBySHA call across PR sweep and sweepMergeGroups, got %d", bc.blobBatchCalls)
		}
		// Only root + pkg/net OWNERS at livebase111 and mgbase (4 ancestor files), 0 sibling GetFileRaw calls.
		if fc.getFileCalls != 4 {
			t.Fatalf("expected 4 ancestor GetFileRaw calls (0 sibling REST reads), got %d", fc.getFileCalls)
		}
	})

	t.Run("capped sibling scan note and empty-login User skip reason", func(t *testing.T) {
		fc := newFixture()
		for i := 0; i < owners.MaxPeerOwnersFiles+2; i++ {
			fc.owners["livebase111"][fmt.Sprintf("pkg/area%03d/OWNERS", i)] = []byte("reviewers:\n  - someoneelse\n")
		}
		fc.prs[1] = &gh.PullRequest{
			Number: 1, State: "open", User: gh.User{ID: 20, Login: "NetOwner", Type: "User"},
			Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "h1"},
			Commits: 1, ChangedFiles: 1,
		}
		fc.files[1] = []gh.PullRequestFile{{Filename: "pkg/net/dial.go"}}
		fc.reviews[1] = []gh.Review{
			{ID: 1, User: gh.User{ID: 31, Login: "outsider", Type: "User"}, State: "APPROVED", CommitID: "h1"},
			{ID: 2, User: gh.User{ID: 32, Login: "", Type: "User"}, State: "APPROVED", CommitID: "h1"},
		}
		bc := newBatchBlobFakeClient(fc)
		res, err := Run(context.Background(), bc, Options{Owner: "o", Repo: "r", PRNumber: 1, DryRun: true})
		if err != nil || res.Approved || !res.Decisions[0].NeedsPeerReview {
			t.Fatalf("expected capped lookup to remain unapproved, res=%+v err=%v", res, err)
		}
		wantCapNote := fmt.Sprintf("sibling OWNERS scan reached the %d-file cap", owners.MaxPeerOwnersFiles)
		if !strings.Contains(res.Summary, wantCapNote) {
			t.Errorf("expected summary to contain %q, got:\n%s", wantCapNote, res.Summary)
		}
		foundEmptyLogin := false
		for _, sk := range res.Decisions[0].SkippedReviews {
			if sk.ReviewID == 2 && sk.Reason == "reviewer login is empty" {
				foundEmptyLogin = true
			}
		}
		if !foundEmptyLogin {
			t.Errorf("expected empty-login User review to report 'reviewer login is empty', got %+v", res.Decisions[0].SkippedReviews)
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
	b.mu.Lock()
	defer b.mu.Unlock()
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
	b.mu.Lock()
	defer b.mu.Unlock()
	b.blobBatchCalls++
	out := make(map[string]gh.BlobObject, len(shas))
	for _, s := range shas {
		if blob, ok := b.blobsBySHA[s]; ok {
			out[s] = blob
		}
	}
	return out, nil
}
