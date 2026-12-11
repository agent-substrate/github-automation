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

package prgate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	gh "github.com/agent-substrate/github-automation/internal/github"
)

func TestParseIssueRefs(t *testing.T) {
	tests := []struct {
		name string
		body string
		want []int
	}{
		{
			name: "strips html comments and fenced code blocks",
			body: "<!-- Fixes #111 -->\n```\nFixes #112\n```\n~~~\nCloses #113\n~~~\nFixes #222\n<!--\nCloses #333\n-->",
			want: []int{222},
		},
		{
			name: "multiple keywords and url",
			body: "Part-of: #7\nPart of: #10\nAddresses #12\nRelated: #15\nRefs agent-substrate/substrate#20\nCloses https://github.com/agent-substrate/substrate/issues/30\nResolves other/repo#40",
			want: []int{7, 10, 12, 15, 20, 30},
		},
		{
			name: "deduplicates",
			body: "Fixes #5\nCloses #5",
			want: []int{5},
		},
		{
			name: "bare number without keyword ignored",
			body: "See #99 for context",
			want: nil,
		},
		{
			name: "strips fences matching char and length before html comments",
			body: "````\n```\nFixes #1\n<!--\n````\nFixes #2\n<!-- hidden -->\n```\n~~~\nFixes #3\n```",
			want: []int{2},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseIssueRefs(tc.body, "agent-substrate", "substrate")
			if !slices.Equal(got, tc.want) {
				t.Errorf("expected %v, but got %v", tc.want, got)
			}
		})
	}
}

var errNotFound = errors.New("not found")

type fakeClient struct {
	prs           map[int]*gh.PullRequest
	issues        map[int]*gh.Issue
	comments      map[int][]gh.IssueComment
	runs          []gh.WorkflowRun
	owners        map[string][]byte
	listTreeCalls int
	readPaths     []string
	closed        []int
	cancelled     []int64
	posted        []string
	updatedIDs    []int64
}

func (f *fakeClient) GetBranchHeadSHA(context.Context, string, string, string) (string, error) {
	return "mainsha", nil
}
func (f *fakeClient) ListTree(context.Context, string, string, string) ([]gh.TreeEntry, bool, error) {
	f.listTreeCalls++
	entries := make([]gh.TreeEntry, 0, len(f.owners))
	for p := range f.owners {
		entries = append(entries, gh.TreeEntry{Path: p, Type: "blob", Mode: "100644"})
	}
	return entries, false, nil
}
func (f *fakeClient) ListTreeNonRecursive(context.Context, string, string, string) ([]gh.TreeEntry, bool, error) {
	return nil, false, errors.New("not implemented")
}
func (f *fakeClient) GetFileRaw(_ context.Context, _, _, _, filePath string) ([]byte, error) {
	f.readPaths = append(f.readPaths, filePath)
	b, ok := f.owners[filePath]
	if !ok {
		return nil, errNotFound
	}
	return b, nil
}
func (f *fakeClient) IsNotFound(err error) bool { return errors.Is(err, errNotFound) }
func (f *fakeClient) GetPullRequest(_ context.Context, _, _ string, n int) (*gh.PullRequest, error) {
	pr, ok := f.prs[n]
	if !ok {
		return nil, errNotFound
	}
	return pr, nil
}
func (f *fakeClient) GetIssue(_ context.Context, _, _ string, n int) (*gh.Issue, error) {
	iss, ok := f.issues[n]
	if !ok {
		return nil, errNotFound
	}
	return iss, nil
}
func (f *fakeClient) ListIssueComments(_ context.Context, _, _ string, n int) ([]gh.IssueComment, error) {
	return f.comments[n], nil
}
func (f *fakeClient) CreateIssueComment(_ context.Context, _, _ string, _ int, body string) (*gh.IssueComment, error) {
	f.posted = append(f.posted, body)
	return &gh.IssueComment{ID: 1, Body: body}, nil
}
func (f *fakeClient) UpdateIssueComment(_ context.Context, _, _ string, id int64, body string) (*gh.IssueComment, error) {
	f.updatedIDs = append(f.updatedIDs, id)
	return &gh.IssueComment{ID: id, Body: body}, nil
}
func (f *fakeClient) ClosePullRequest(_ context.Context, _, _ string, n int) error {
	f.closed = append(f.closed, n)
	return nil
}
func (f *fakeClient) ListWorkflowRunsForHeadSHA(context.Context, string, string, string) ([]gh.WorkflowRun, error) {
	return f.runs, nil
}
func (f *fakeClient) CancelWorkflowRun(_ context.Context, _, _ string, id int64) error {
	f.cancelled = append(f.cancelled, id)
	return nil
}

func TestRunGate(t *testing.T) {
	tests := []struct {
		name          string
		pr            *gh.PullRequest
		extraPRs      map[int]*gh.PullRequest
		issues        map[int]*gh.Issue
		runs          []gh.WorkflowRun
		dryRun        bool
		wantAllowed   bool
		wantClosed    bool
		wantCancelled []int64
	}{
		{
			name: "valid open ready-for-pr issue passes",
			pr: &gh.PullRequest{
				Number: 1, State: "open", Body: "Fixes #100",
				Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "h1"},
			},
			issues: map[int]*gh.Issue{
				100: {Number: 100, State: "open", Labels: []gh.Label{{Name: "ready-for-pr"}}},
			},
			wantAllowed: true,
		},
		{
			name: "linked PR instead of issue fails and cancels only matching pull_request runs",
			pr: &gh.PullRequest{
				Number: 2, State: "open", Body: "Fixes #101",
				Base: gh.PullRequestRef{Ref: "main"},
				Head: gh.PullRequestRef{Ref: "feat", SHA: "h2", Repo: &gh.Repository{FullName: "fork/substrate"}},
			},
			issues: map[int]*gh.Issue{
				101: {Number: 101, State: "open", Labels: []gh.Label{{Name: "ready-for-pr"}}, PullRequest: json.RawMessage(`{"url":"x"}`)},
			},
			runs: []gh.WorkflowRun{
				{ID: 50, Event: "pull_request", HeadBranch: "feat", HeadRepository: &gh.Repository{FullName: "fork/substrate"}, Status: "in_progress"},
				{ID: 51, Event: "pull_request", HeadBranch: "feat", HeadRepository: &gh.Repository{FullName: "fork/substrate"}, Status: "completed"},
				{ID: 52, Event: "push", HeadBranch: "feat", HeadRepository: &gh.Repository{FullName: "fork/substrate"}, Status: "in_progress"},
				{ID: 53, Event: "merge_group", HeadBranch: "feat", HeadRepository: &gh.Repository{FullName: "fork/substrate"}, Status: "in_progress"},
				{ID: 54, Event: "pull_request", HeadBranch: "other", HeadRepository: &gh.Repository{FullName: "fork/substrate"}, Status: "in_progress"},
				{ID: 55, Event: "pull_request", HeadBranch: "feat", HeadRepository: &gh.Repository{FullName: "other/substrate"}, Status: "in_progress"},
				{ID: 56, Event: "pull_request", HeadBranch: "feat", HeadRepository: &gh.Repository{FullName: "fork/substrate"}, PullRequests: []gh.WorkflowRunPullRequest{{Number: 999}}, Status: "in_progress"},
				{ID: 99, Event: "pull_request", HeadBranch: "feat", HeadRepository: &gh.Repository{FullName: "fork/substrate"}, Status: "in_progress"}, // current run id
			},
			wantAllowed:   false,
			wantClosed:    true,
			wantCancelled: []int64{50},
		},
		{
			name: "dry-run comments without closing or cancelling",
			pr: &gh.PullRequest{
				Number: 3, State: "open", Body: "<!-- Fixes #100 -->",
				Base: gh.PullRequestRef{Ref: "main"}, Head: gh.PullRequestRef{SHA: "h3"},
			},
			runs:        []gh.WorkflowRun{{ID: 60, Status: "queued"}},
			dryRun:      true,
			wantAllowed: false,
			wantClosed:  false,
		},
		{
			name: "dependabot exempt",
			pr: &gh.PullRequest{
				Number: 4, State: "open", Body: "bump foo",
				User: gh.User{ID: 1, Login: "dependabot[bot]", Type: "Bot"},
				Base: gh.PullRequestRef{Ref: "main"},
			},
			wantAllowed: true,
		},
		{
			name: "skip-issue-check label exempt",
			pr: &gh.PullRequest{
				Number: 5, State: "open", Body: "urgent CVE fix",
				Labels: []gh.Label{{Name: "skip-issue-check"}},
				Base:   gh.PullRequestRef{Ref: "main"},
			},
			wantAllowed: true,
		},
		{
			name: "release cherry-pick by original author exempt",
			pr: &gh.PullRequest{
				Number: 6, State: "open", Body: "Cherry-pick of #500",
				User: gh.User{ID: 42, Login: "contrib"},
				Base: gh.PullRequestRef{Ref: "release-1.1"},
			},
			extraPRs: map[int]*gh.PullRequest{
				500: {Number: 500, Merged: true, User: gh.User{ID: 42, Login: "contrib"}, Base: gh.PullRequestRef{Ref: "main"}},
			},
			wantAllowed: true,
		},
		{
			name: "release cherry-pick by OWNERS member exempt",
			pr: &gh.PullRequest{
				Number: 7, State: "open", Body: "Backport #500",
				User: gh.User{ID: 77, Login: "AreaReviewer"},
				Base: gh.PullRequestRef{Ref: "release-1.1"},
			},
			extraPRs: map[int]*gh.PullRequest{
				500: {Number: 500, Merged: true, User: gh.User{ID: 42, Login: "contrib"}, Base: gh.PullRequestRef{Ref: "main"}},
			},
			wantAllowed: true,
		},
		{
			name: "root OWNERS approver exempt on opened",
			pr: &gh.PullRequest{
				Number: 9, State: "open", Body: "urgent CVE fix",
				User: gh.User{ID: 1, Login: "Root"},
				Base: gh.PullRequestRef{Ref: "main"},
			},
			wantAllowed: true,
		},
		{
			name: "release cherry-pick by random outsider rejected",
			pr: &gh.PullRequest{
				Number: 8, State: "open", Body: "Backport #500",
				User: gh.User{ID: 999, Login: "stranger"},
				Base: gh.PullRequestRef{Ref: "release-1.1"},
			},
			extraPRs: map[int]*gh.PullRequest{
				500: {Number: 500, Merged: true, User: gh.User{ID: 42, Login: "contrib"}, Base: gh.PullRequestRef{Ref: "main"}},
			},
			dryRun:      true,
			wantAllowed: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			prs := map[int]*gh.PullRequest{tc.pr.Number: tc.pr}
			for k, v := range tc.extraPRs {
				prs[k] = v
			}
			fc := &fakeClient{
				prs:    prs,
				issues: tc.issues,
				runs:   tc.runs,
				owners: map[string][]byte{
					"OWNERS": []byte("approvers:\n  - root\nreviewers:\n  - areareviewer\n"),
				},
			}
			res, err := Run(context.Background(), fc, Options{
				Owner:            "agent-substrate",
				Repo:             "substrate",
				PRNumber:         tc.pr.Number,
				ExemptRootOwners: true,
				DryRun:           tc.dryRun,
				PostComment:      true,
				CurrentRunID:     99,
			})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if res.Allowed != tc.wantAllowed {
				t.Errorf("expected Allowed=%v, but got %v (reason: %s)", tc.wantAllowed, res.Allowed, res.Reason)
			}
			if res.Closed != tc.wantClosed {
				t.Errorf("expected Closed=%v, but got %v", tc.wantClosed, res.Closed)
			}
			if !slices.Equal(res.CancelledRunIDs, tc.wantCancelled) {
				t.Errorf("expected cancelled runs %v, but got %v", tc.wantCancelled, res.CancelledRunIDs)
			}
		})
	}
}

func TestPRGateHardening(t *testing.T) {
	t.Run("cherry-pick refs require explicit keyword and cap at 20", func(t *testing.T) {
		if got := ParseCherryPickPRRefs("See #500 and #501", "o", "r"); len(got) != 0 {
			t.Fatalf("expected bare refs ignored, got %v", got)
		}
		var b strings.Builder
		for i := 1; i <= 30; i++ {
			fmt.Fprintf(&b, "Backport #%d\nFixes #%d\n", i, i)
		}
		if got := ParseCherryPickPRRefs(b.String(), "o", "r"); len(got) != maxParsedRefs {
			t.Fatalf("expected %d cherry-pick refs, got %d", maxParsedRefs, len(got))
		}
		if got := ParseIssueRefs(b.String(), "o", "r"); len(got) != maxParsedRefs {
			t.Fatalf("expected %d issue refs, got %d", maxParsedRefs, len(got))
		}
	})

	t.Run("loads root OWNERS first and fetches full tree only once when IsAnyMember is reached", func(t *testing.T) {
		// original-author cherry-pick skips loading unrelated broken subdirectory OWNERS
		fcOrig := &fakeClient{
			prs: map[int]*gh.PullRequest{
				6:   {Number: 6, State: "open", Body: "Backport #500", User: gh.User{ID: 42, Login: "contrib"}, Base: gh.PullRequestRef{Ref: "release-1.1"}},
				500: {Number: 500, Merged: true, User: gh.User{ID: 42, Login: "contrib"}, Base: gh.PullRequestRef{Ref: "main"}},
			},
			owners: map[string][]byte{
				"OWNERS":        []byte("approvers:\n  - root\n"),
				"broken/OWNERS": []byte("unknown: [1, 2]\n"),
			},
		}
		res, err := Run(context.Background(), fcOrig, Options{Owner: "o", Repo: "r", PRNumber: 6, ExemptRootOwners: true})
		if err != nil || !res.Allowed {
			t.Fatalf("expected original-author cherry-pick allowed, res=%+v err=%v", res, err)
		}
		if !slices.Equal(fcOrig.readPaths, []string{"OWNERS"}) {
			t.Fatalf("expected root-only OWNERS read, got %v", fcOrig.readPaths)
		}

		// multiple merged PR refs checked against non-root stranger trigger only one root load + one full load
		fcMember := &fakeClient{
			prs: map[int]*gh.PullRequest{
				7:   {Number: 7, State: "open", Body: "Backport #500\nBackport #501", User: gh.User{ID: 99, Login: "stranger"}, Base: gh.PullRequestRef{Ref: "release-1.1"}},
				500: {Number: 500, Merged: true, User: gh.User{ID: 42, Login: "contrib"}, Base: gh.PullRequestRef{Ref: "main"}},
				501: {Number: 501, Merged: true, User: gh.User{ID: 43, Login: "contrib2"}, Base: gh.PullRequestRef{Ref: "main"}},
			},
			owners: map[string][]byte{"OWNERS": []byte("approvers:\n  - root\nreviewers:\n  - areareviewer\n")},
		}
		if _, err := Run(context.Background(), fcMember, Options{Owner: "o", Repo: "r", PRNumber: 7, ExemptRootOwners: true, DryRun: true}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if fcMember.listTreeCalls != 2 {
			t.Fatalf("expected 1 root load and 1 cached full load, got %d ListTree calls", fcMember.listTreeCalls)
		}
	})

	t.Run("upsertGateComment updates only github-actions[bot] comments", func(t *testing.T) {
		fc := &fakeClient{
			comments: map[int][]gh.IssueComment{
				1: {
					{ID: 10, Body: commentMarker + " human", User: gh.User{Login: "alice", Type: "User"}},
					{ID: 11, Body: commentMarker + " otherbot", User: gh.User{Login: "other[bot]", Type: "Bot"}},
				},
			},
		}
		body := formatGateComment(Options{RequiredLabel: DefaultRequiredLabel, DryRun: false}, nil)
		if !strings.Contains(body, "fresh PR") {
			t.Fatalf("expected non-dry-run comment to instruct opening a fresh PR, got:\n%s", body)
		}
		if err := upsertGateComment(context.Background(), fc, "o", "r", 1, body); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(fc.posted) != 1 || len(fc.updatedIDs) != 0 {
			t.Fatalf("expected create instead of patching non-actions comments, posted=%d updated=%v", len(fc.posted), fc.updatedIDs)
		}
		fc.comments[1] = append(fc.comments[1], gh.IssueComment{ID: 12, Body: commentMarker + " old", User: gh.User{Login: "github-actions[bot]", Type: "Bot"}})
		if err := upsertGateComment(context.Background(), fc, "o", "r", 1, body); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !slices.Equal(fc.updatedIDs, []int64{12}) {
			t.Fatalf("expected comment 12 updated, got %v", fc.updatedIDs)
		}
	})

	t.Run("isConflictOrGone matches wrapped 409 APIError", func(t *testing.T) {
		err := fmt.Errorf("wrap: %w", &gh.APIError{StatusCode: 409, Message: "conflict"})
		if !isConflictOrGone(err) {
			t.Fatal("expected wrapped 409 APIError to match")
		}
	})
}
