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

package label

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	gh "github.com/agent-substrate/github-automation/internal/github"
)

type fakeClient struct {
	ownersFiles   map[string][]byte
	repoLabels    []gh.Label
	issues        map[int]*gh.Issue
	prs           map[int]*gh.PullRequest
	comments      []gh.IssueComment
	commentsErr   error
	labelEvents   gh.LabelEventTimes
	labelEventErr error
	addErr        error
	removeErrs    map[string]error
	added         [][]string
	removed       []string
}

func (f *fakeClient) GetBranchHeadSHA(_ context.Context, _, _, _ string) (string, error) {
	return "1111111111111111111111111111111111111111", nil
}

func (f *fakeClient) ListTree(_ context.Context, _, _, _ string) ([]gh.TreeEntry, bool, error) {
	entries := make([]gh.TreeEntry, 0, len(f.ownersFiles))
	for p := range f.ownersFiles {
		entries = append(entries, gh.TreeEntry{Path: p, Type: "blob", Mode: "100644"})
	}
	return entries, false, nil
}

func (f *fakeClient) ListTreeNonRecursive(_ context.Context, _, _, _ string) ([]gh.TreeEntry, bool, error) {
	return nil, false, nil
}

func (f *fakeClient) GetFileRaw(_ context.Context, _, _, _, filePath string) ([]byte, error) {
	b, ok := f.ownersFiles[filePath]
	if !ok {
		return nil, fmt.Errorf("missing %s", filePath)
	}
	return b, nil
}

func (f *fakeClient) IsNotFound(_ error) bool {
	return false
}

func (f *fakeClient) ListRepoLabels(_ context.Context, _, _ string) ([]gh.Label, error) {
	return f.repoLabels, nil
}

func (f *fakeClient) GetIssue(_ context.Context, _, _ string, number int) (*gh.Issue, error) {
	iss, ok := f.issues[number]
	if !ok {
		return nil, fmt.Errorf("issue #%d not found", number)
	}
	return iss, nil
}

func (f *fakeClient) GetPullRequest(_ context.Context, _, _ string, number int) (*gh.PullRequest, error) {
	pr, ok := f.prs[number]
	if !ok {
		return nil, fmt.Errorf("PR #%d not found", number)
	}
	return pr, nil
}

func (f *fakeClient) ListIssueComments(_ context.Context, _, _ string, _ int) ([]gh.IssueComment, error) {
	if f.commentsErr != nil {
		return nil, f.commentsErr
	}
	return f.comments, nil
}

func (f *fakeClient) LatestLabelEventTimes(_ context.Context, _, _ string, _ int, _ string) (gh.LabelEventTimes, error) {
	if f.labelEventErr != nil {
		return gh.LabelEventTimes{}, f.labelEventErr
	}
	return f.labelEvents, nil
}

func (f *fakeClient) AddLabels(_ context.Context, _, _ string, _ int, labels []string) error {
	if f.addErr != nil {
		return f.addErr
	}
	f.added = append(f.added, append([]string(nil), labels...))
	return nil
}

func (f *fakeClient) RemoveLabel(_ context.Context, _, _ string, _ int, name string) error {
	if err, ok := f.removeErrs[name]; ok {
		return err
	}
	f.removed = append(f.removed, name)
	return nil
}

func TestParseCommands(t *testing.T) {
	body := strings.Join([]string{
		"Some prose mentioning /label foo inline is ignored.",
		"> /label quoted-ignored",
		"```",
		"/label fenced-ignored",
		"```",
		"<!-- /label html-comment-ignored -->",
		"/label area/network",
		"/LABEL good first issue",
		"/remove-label prio/P2",
		"/label",
		"/labeling bad",
		"/remove-label",
		"/label dup-label",
		"/remove-label DUP-LABEL",
	}, "\n")

	got := ParseCommands(body)
	want := []Command{
		{Kind: OpAdd, Label: "area/network"},
		{Kind: OpAdd, Label: "good first issue"},
		{Kind: OpRemove, Label: "prio/P2"},
		{Kind: OpRemove, Label: "DUP-LABEL"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ParseCommands got %+v, want %+v", got, want)
	}
}

func TestParseCommandsCapAndDedupe(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 30; i++ {
		fmt.Fprintf(&b, "/label lbl-%d\n", i)
	}
	got := ParseCommands(b.String())
	if len(got) != maxCommands {
		t.Fatalf("expected %d capped commands, got %d", maxCommands, len(got))
	}

	// repeated directives for one label collapse before hitting maxCommands
	b.Reset()
	for i := 0; i < 25; i++ {
		b.WriteString("/label foo\n")
	}
	b.WriteString("/remove-label FOO\n")
	got = ParseCommands(b.String())
	want := []Command{{Kind: OpRemove, Label: "FOO"}}
	if !slices.Equal(got, want) {
		t.Fatalf("expected dedupe before cap to yield %+v, got %+v", want, got)
	}
}

func TestParseHoldCommand(t *testing.T) {
	cases := []struct {
		name string
		body string
		want HoldAction
	}{
		{name: "empty", body: "just a comment", want: HoldNone},
		{name: "hold", body: "needs rebase\n/hold\n", want: HoldAdd},
		{name: "hold uppercase", body: "  /HOLD  ", want: HoldAdd},
		{name: "hold with reason", body: "/hold waiting on #123", want: HoldAdd},
		{name: "hold with reason multiline", body: "looks close\n/hold for rebase\n", want: HoldAdd},
		{name: "cancel", body: "/hold cancel", want: HoldCancel},
		{name: "cancel mixed case", body: "/Hold   CANCEL", want: HoldCancel},
		{name: "cancel trailing text ignored", body: "/hold cancel now", want: HoldNone},
		{name: "quoted and fenced ignored", body: "> /hold\n```\n/hold cancel\n```\n<!-- /hold -->", want: HoldNone},
		{name: "ambiguous", body: "/hold waiting\n/hold cancel", want: HoldAmbiguous},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ParseHoldCommand(tc.body); got != tc.want {
				t.Fatalf("ParseHoldCommand(%q) = %q, want %q", tc.body, got, tc.want)
			}
		})
	}
}

func testOwnersFiles() map[string][]byte {
	return map[string][]byte{
		"OWNERS":     []byte("approvers:\n  - rootapp\nreviewers:\n  - rootrev\nemeritus_approvers:\n  - oldapp\n"),
		"pkg/OWNERS": []byte("approvers:\n  - areaapp\nreviewers:\n  - arearev\n"),
	}
}

func testRepoLabels() []gh.Label {
	return []gh.Label{
		{Name: "area/microVM"},
		{Name: "good first issue"},
		{Name: "kind/bug"},
		{Name: "ready-for-pr"},
		{Name: "DO NOT MERGE"},
		{Name: "needs-dco"},
		{Name: "milestone-ack"},
		{Name: "skip-issue-check"},
		{Name: "root-only-label"},
		{Name: "custom-denied"},
	}
}

func TestRunLabelAuthorizationAndTiers(t *testing.T) {
	t.Run("reviewer applies normal labels and is denied ready-for-pr and denied labels for add and remove", func(t *testing.T) {
		fc := &fakeClient{
			ownersFiles: testOwnersFiles(),
			repoLabels:  testRepoLabels(),
			issues: map[int]*gh.Issue{
				10: {Number: 10, State: "open", Labels: []gh.Label{{Name: "kind/bug"}, {Name: "ready-for-pr"}, {Name: "DO NOT MERGE"}}},
			},
		}
		res, err := Run(context.Background(), fc, Options{
			Owner:             "o",
			Repo:              "r",
			IssueNumber:       10,
			CommentAuthor:     "arearev",
			ExtraDeniedLabels: []string{"custom-denied"},
			CommentBody: strings.Join([]string{
				"/label area/microvm",
				"/label good first issue",
				"/remove-label kind/bug",
				"/remove-label ready-for-pr",
				"/remove-label DO NOT MERGE",
				"/label custom-denied",
				"/label needs-dco",
				"/label skip-issue-check",
				"/label nonexistent",
			}, "\n"),
		})
		if err != nil {
			t.Fatalf("Run error: %v", err)
		}
		if !res.Authorized {
			t.Fatal("expected authorized")
		}
		if !slices.Equal(res.Added, []string{"area/microVM", "good first issue"}) {
			t.Fatalf("unexpected Added: %v", res.Added)
		}
		if !slices.Equal(res.Removed, []string{"kind/bug"}) {
			t.Fatalf("unexpected Removed: %v", res.Removed)
		}
		wantDenied := []string{"ready-for-pr", "DO NOT MERGE", "custom-denied", "needs-dco", "skip-issue-check"}
		if !slices.Equal(res.Denied, wantDenied) {
			t.Fatalf("unexpected Denied: got %v want %v", res.Denied, wantDenied)
		}
		if !slices.Equal(res.Unknown, []string{"nonexistent"}) {
			t.Fatalf("unexpected Unknown: %v", res.Unknown)
		}
		if len(fc.added) != 1 || !slices.Equal(fc.added[0], []string{"area/microVM", "good first issue"}) {
			t.Fatalf("unexpected API added calls: %v", fc.added)
		}
		if !slices.Equal(fc.removed, []string{"kind/bug"}) {
			t.Fatalf("unexpected API removed calls: %v", fc.removed)
		}
	})

	t.Run("area approver can apply ready-for-pr but not root-only or denied labels", func(t *testing.T) {
		fc := &fakeClient{
			ownersFiles: testOwnersFiles(),
			repoLabels:  testRepoLabels(),
			issues:      map[int]*gh.Issue{11: {Number: 11, State: "open", Labels: []gh.Label{{Name: "root-only-label"}}}},
		}
		res, err := Run(context.Background(), fc, Options{
			Owner:           "o",
			Repo:            "r",
			IssueNumber:     11,
			CommentAuthor:   "areaapp",
			RootOwnerLabels: []string{"root-only-label"},
			CommentBody:     "/label ready-for-pr\n/remove-label root-only-label\n/label DO NOT MERGE",
		})
		if err != nil {
			t.Fatalf("Run error: %v", err)
		}
		if !slices.Equal(res.Added, []string{"ready-for-pr"}) {
			t.Fatalf("unexpected Added: %v", res.Added)
		}
		if !slices.Equal(res.Denied, []string{"root-only-label", "DO NOT MERGE"}) {
			t.Fatalf("unexpected Denied: %v", res.Denied)
		}
	})

	t.Run("tier overlap precedence: denied > root > approver, and built-in denied cannot be overridden", func(t *testing.T) {
		fc := &fakeClient{
			ownersFiles: testOwnersFiles(),
			repoLabels:  testRepoLabels(),
			issues:      map[int]*gh.Issue{12: {Number: 12, State: "open"}},
		}
		res, err := Run(context.Background(), fc, Options{
			Owner:             "o",
			Repo:              "r",
			IssueNumber:       12,
			CommentAuthor:     "rootapp",
			ExtraDeniedLabels: []string{"custom-denied"},
			RootOwnerLabels:   []string{"custom-denied", "root-only-label", "DO NOT MERGE"},
			ApproverLabels:    []string{"custom-denied", "root-only-label", "DO NOT MERGE"},
			CommentBody:       "/label custom-denied\n/label DO NOT MERGE\n/label root-only-label",
		})
		if err != nil {
			t.Fatalf("Run error: %v", err)
		}
		if !slices.Equal(res.Added, []string{"root-only-label"}) {
			t.Fatalf("unexpected Added: %v", res.Added)
		}
		if !slices.Equal(res.Denied, []string{"custom-denied", "DO NOT MERGE"}) {
			t.Fatalf("unexpected Denied: %v", res.Denied)
		}
	})

	t.Run("explicit empty ApproverLabels clears ready-for-pr tier and DryRun does not mutate", func(t *testing.T) {
		fc := &fakeClient{
			ownersFiles: testOwnersFiles(),
			repoLabels:  testRepoLabels(),
			issues:      map[int]*gh.Issue{12: {Number: 12, State: "open", Labels: []gh.Label{{Name: "kind/bug"}}}},
		}
		res, err := Run(context.Background(), fc, Options{
			Owner:          "o",
			Repo:           "r",
			IssueNumber:    12,
			CommentAuthor:  "arearev",
			ApproverLabels: []string{},
			CommentBody:    "/label ready-for-pr\n/remove-label kind/bug",
			DryRun:         true,
		})
		if err != nil {
			t.Fatalf("Run error: %v", err)
		}
		if !slices.Equal(res.Added, []string{"ready-for-pr"}) || !slices.Equal(res.Removed, []string{"kind/bug"}) {
			t.Fatalf("unexpected DryRun result: %+v", res)
		}
		if len(fc.added) != 0 || len(fc.removed) != 0 {
			t.Fatalf("DryRun must not call API, added=%v removed=%v", fc.added, fc.removed)
		}
	})

	t.Run("partial error returns both populated result and joined error", func(t *testing.T) {
		rmErr := errors.New("boom")
		fc := &fakeClient{
			ownersFiles: testOwnersFiles(),
			repoLabels:  testRepoLabels(),
			issues:      map[int]*gh.Issue{15: {Number: 15, State: "open", Labels: []gh.Label{{Name: "kind/bug"}, {Name: "good first issue"}}}},
			removeErrs:  map[string]error{"kind/bug": rmErr},
		}
		res, err := Run(context.Background(), fc, Options{
			Owner:         "o",
			Repo:          "r",
			IssueNumber:   15,
			CommentAuthor: "rootapp",
			CommentBody:   "/label area/microVM\n/remove-label kind/bug\n/remove-label good first issue",
		})
		if !errors.Is(err, rmErr) {
			t.Fatalf("expected joined remove error, got %v", err)
		}
		if res == nil || !slices.Equal(res.Added, []string{"area/microVM"}) || !slices.Equal(res.Removed, []string{"good first issue"}) {
			t.Fatalf("expected partial mutations recorded in res, got %+v", res)
		}
	})

	t.Run("emeritus, outsider, empty author, and bots are rejected", func(t *testing.T) {
		cases := []struct {
			author string
			uType  string
		}{
			{author: ""},
			{author: "oldapp"},
			{author: "outsider"},
			{author: "dependabot[bot]", uType: "Bot"},
			{author: "spoof[bot]", uType: "User"},
		}
		for _, tc := range cases {
			fc := &fakeClient{
				ownersFiles: testOwnersFiles(),
				repoLabels:  testRepoLabels(),
				issues:      map[int]*gh.Issue{13: {Number: 13, State: "open"}},
			}
			res, err := Run(context.Background(), fc, Options{
				Owner:             "o",
				Repo:              "r",
				IssueNumber:       13,
				CommentAuthor:     tc.author,
				CommentAuthorType: tc.uType,
				CommentBody:       "/label kind/bug",
			})
			if err != nil {
				t.Fatalf("author=%s err=%v", tc.author, err)
			}
			if res.Authorized || len(fc.added) != 0 || len(fc.removed) != 0 {
				t.Fatalf("author=%s should not mutate: res=%+v", tc.author, res)
			}
		}
	})

	t.Run("idempotent add and remove skip unnecessary API calls", func(t *testing.T) {
		fc := &fakeClient{
			ownersFiles: testOwnersFiles(),
			repoLabels:  testRepoLabels(),
			issues:      map[int]*gh.Issue{14: {Number: 14, State: "open", Labels: []gh.Label{{Name: "kind/bug"}}}},
		}
		res, err := Run(context.Background(), fc, Options{
			Owner:         "o",
			Repo:          "r",
			IssueNumber:   14,
			CommentAuthor: "rootapp",
			CommentBody:   "/label kind/bug\n/remove-label area/microVM",
		})
		if err != nil {
			t.Fatalf("Run error: %v", err)
		}
		if len(res.Added) != 0 || len(res.Removed) != 0 || len(fc.added) != 0 || len(fc.removed) != 0 {
			t.Fatalf("expected idempotent no-op, got res=%+v added=%v removed=%v", res, fc.added, fc.removed)
		}
	})
}

func TestRunHold(t *testing.T) {
	headSHA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	now := time.Date(2026, 12, 16, 2, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }
	freshTS := now.Add(-30 * time.Second)

	t.Run("area approver can hold with reason, repeat hold to reconcile, and cancel case-insensitive label", func(t *testing.T) {
		fc := &fakeClient{
			ownersFiles: testOwnersFiles(),
			prs: map[int]*gh.PullRequest{
				7: {Number: 7, State: "open", Head: gh.PullRequestRef{SHA: headSHA}},
			},
		}
		res, err := RunHold(context.Background(), fc, HoldOptions{
			Owner:            "o",
			Repo:             "r",
			PRNumber:         7,
			CommentAuthor:    "areaapp",
			CommentBody:      "/hold waiting on #123",
			CommentCreatedAt: freshTS,
			CommentUpdatedAt: freshTS.Add(5 * time.Second), // edited /hold is allowed (safe direction)
			Now:              nowFn,
		})
		if err != nil {
			t.Fatalf("RunHold error: %v", err)
		}
		if !res.Authorized || !res.Changed || !res.Reconcile || res.HeadSHA != headSHA {
			t.Fatalf("unexpected hold result: %+v", res)
		}
		if len(fc.added) != 1 || !slices.Equal(fc.added[0], []string{"DO NOT MERGE"}) {
			t.Fatalf("unexpected added labels: %v", fc.added)
		}

		// repeated /hold postdating label event still triggers reconcile without duplicate AddLabels
		fc.prs[7].Labels = []gh.Label{{Name: "do not merge"}}
		fc.labelEvents = gh.LabelEventTimes{LatestAny: freshTS.Add(2 * time.Second), LatestAnyLabeled: freshTS.Add(2 * time.Second), LatestHuman: freshTS.Add(2 * time.Second)}
		res, err = RunHold(context.Background(), fc, HoldOptions{
			Owner:            "o",
			Repo:             "r",
			PRNumber:         7,
			CommentAuthor:    "areaapp",
			CommentBody:      "/hold",
			CommentCreatedAt: freshTS.Add(10 * time.Second),
			CommentUpdatedAt: freshTS.Add(10 * time.Second),
			Now:              nowFn,
		})
		if err != nil {
			t.Fatalf("repeated RunHold error: %v", err)
		}
		if !res.Authorized || res.Changed || !res.Reconcile || res.HeadSHA != headSHA {
			t.Fatalf("expected repeated /hold to reconcile without changing label: %+v", res)
		}
		if len(fc.added) != 1 {
			t.Fatalf("expected no second AddLabels call, got %v", fc.added)
		}

		// cancel removes exact existing casing ("do not merge")
		res, err = RunHold(context.Background(), fc, HoldOptions{
			Owner:            "o",
			Repo:             "r",
			PRNumber:         7,
			CommentAuthor:    "areaapp",
			CommentBody:      "/hold cancel",
			CommentCreatedAt: freshTS.Add(15 * time.Second),
			CommentUpdatedAt: freshTS.Add(15 * time.Second),
			Now:              nowFn,
		})
		if err != nil {
			t.Fatalf("RunHold cancel error: %v", err)
		}
		if !res.Authorized || !res.Changed || !res.Reconcile || res.HeadSHA != headSHA {
			t.Fatalf("unexpected cancel result: %+v", res)
		}
		if !slices.Equal(fc.removed, []string{"do not merge"}) {
			t.Fatalf("unexpected removed labels: %v", fc.removed)
		}
	})

	t.Run("reviewer-only cannot hold or unhold", func(t *testing.T) {
		fc := &fakeClient{
			ownersFiles: testOwnersFiles(),
			prs: map[int]*gh.PullRequest{
				8: {Number: 8, State: "open", Head: gh.PullRequestRef{SHA: headSHA}},
			},
		}
		res, err := RunHold(context.Background(), fc, HoldOptions{
			Owner:            "o",
			Repo:             "r",
			PRNumber:         8,
			CommentAuthor:    "rootrev",
			CommentBody:      "/hold",
			CommentCreatedAt: freshTS,
			CommentUpdatedAt: freshTS,
			Now:              nowFn,
		})
		if err != nil {
			t.Fatalf("RunHold error: %v", err)
		}
		if res.Authorized || res.Changed || res.Reconcile || len(fc.added) != 0 {
			t.Fatalf("expected reviewer to be rejected: %+v", res)
		}
	})

	t.Run("DryRun reports change and reconcile without mutating", func(t *testing.T) {
		fc := &fakeClient{
			ownersFiles: testOwnersFiles(),
			prs: map[int]*gh.PullRequest{
				8: {Number: 8, State: "open", Head: gh.PullRequestRef{SHA: headSHA}},
			},
		}
		res, err := RunHold(context.Background(), fc, HoldOptions{
			Owner:            "o",
			Repo:             "r",
			PRNumber:         8,
			CommentAuthor:    "rootapp",
			CommentBody:      "/hold",
			CommentCreatedAt: freshTS,
			CommentUpdatedAt: freshTS,
			Now:              nowFn,
			DryRun:           true,
		})
		if err != nil || !res.Changed || !res.Reconcile || len(fc.added) != 0 {
			t.Fatalf("unexpected DryRun hold: res=%+v err=%v added=%v", res, err, fc.added)
		}
	})

	t.Run("hold after hold-cancel wins in both job completion orders, and old /hold still applies", func(t *testing.T) {
		cancelTS := freshTS
		holdTS := freshTS.Add(10 * time.Second)
		botActionTS := freshTS.Add(40 * time.Second)
		bothComments := []gh.IssueComment{
			{ID: 100, Body: "/hold cancel", CreatedAt: cancelTS.Format(time.RFC3339), UpdatedAt: cancelTS.Format(time.RFC3339), User: gh.User{Login: "rootapp", Type: "User"}},
			{ID: 101, Body: "/hold", CreatedAt: holdTS.Format(time.RFC3339), UpdatedAt: holdTS.Format(time.RFC3339), User: gh.User{Login: "areaapp", Type: "User"}},
		}

		// Order 1: cancel ran first (removed label via Bot at T+40s), then /hold at T+10s runs.
		// Prior hold's LabeledEvent was at T-60s (< T+10s), and bot unlabel does not block /hold.
		fc1 := &fakeClient{
			ownersFiles: testOwnersFiles(),
			prs:         map[int]*gh.PullRequest{7: {Number: 7, State: "open", Head: gh.PullRequestRef{SHA: headSHA}}},
			comments:    bothComments,
			labelEvents: gh.LabelEventTimes{LatestAny: botActionTS, LatestAnyLabeled: cancelTS.Add(-time.Minute)},
		}
		res1, err := RunHold(context.Background(), fc1, HoldOptions{
			Owner: "o", Repo: "r", PRNumber: 7, CommentID: 101,
			CommentAuthor: "areaapp", CommentBody: "/hold",
			CommentCreatedAt: holdTS, CommentUpdatedAt: holdTS, Now: nowFn,
		})
		if err != nil || !res1.Changed || !res1.Reconcile || len(fc1.added) != 1 {
			t.Fatalf("order 1: expected /hold to re-add hold after bot unlabel, res=%+v err=%v added=%v", res1, err, fc1.added)
		}

		// Order 2: /hold ran first (label still on PR), then older /hold cancel at T runs.
		// Newer /hold comment at T+10s supersedes /hold cancel, so PR stays held.
		fc2 := &fakeClient{
			ownersFiles: testOwnersFiles(),
			prs:         map[int]*gh.PullRequest{7: {Number: 7, State: "open", Head: gh.PullRequestRef{SHA: headSHA}, Labels: []gh.Label{{Name: "DO NOT MERGE"}}}},
			comments:    bothComments,
		}
		res2, err := RunHold(context.Background(), fc2, HoldOptions{
			Owner: "o", Repo: "r", PRNumber: 7, CommentID: 100,
			CommentAuthor: "rootapp", CommentBody: "/hold cancel",
			CommentCreatedAt: cancelTS, CommentUpdatedAt: cancelTS, Now: nowFn,
		})
		if err != nil || res2.Changed || res2.Reconcile || len(fc2.removed) != 0 {
			t.Fatalf("order 2: expected older /hold cancel to be superseded, res=%+v err=%v removed=%v", res2, err, fc2.removed)
		}

		// Delayed /hold (>15m Actions queue delay) is still honored (max age applies to /hold cancel only).
		// An edited newer /hold cancel does not suppress /hold.
		oldHoldTS := now.Add(-20 * time.Minute)
		editedCancelTS := now.Add(-5 * time.Minute)
		fc3 := &fakeClient{
			ownersFiles: testOwnersFiles(),
			prs:         map[int]*gh.PullRequest{7: {Number: 7, State: "open", Head: gh.PullRequestRef{SHA: headSHA}}},
			comments: []gh.IssueComment{
				{ID: 200, Body: "/hold cancel", CreatedAt: editedCancelTS.Format(time.RFC3339), UpdatedAt: editedCancelTS.Add(time.Second).Format(time.RFC3339), User: gh.User{Login: "rootapp", Type: "User"}},
			},
		}
		res3, err := RunHold(context.Background(), fc3, HoldOptions{
			Owner: "o", Repo: "r", PRNumber: 7, CommentID: 199,
			CommentAuthor: "rootapp", CommentBody: "/hold",
			CommentCreatedAt: oldHoldTS, CommentUpdatedAt: oldHoldTS, Now: nowFn,
		})
		if err != nil || !res3.Changed || !res3.Reconcile || len(fc3.added) != 1 {
			t.Fatalf("expected delayed /hold to succeed and ignore edited cancel, res=%+v err=%v added=%v", res3, err, fc3.added)
		}
	})

	t.Run("replay, stale, edited cancel, missing timestamps, timeline errors, and invalid states fail closed", func(t *testing.T) {
		cases := []struct {
			name        string
			pr          *gh.PullRequest
			author      string
			uType       string
			body        string
			commentID   int64
			createdAt   time.Time
			updatedAt   time.Time
			labelEvents gh.LabelEventTimes
			comments    []gh.IssueComment
		}{
			{
				name:      "not held cancel",
				pr:        &gh.PullRequest{Number: 9, State: "open", Head: gh.PullRequestRef{SHA: headSHA}},
				author:    "rootapp",
				body:      "/hold cancel",
				createdAt: freshTS,
				updatedAt: freshTS,
			},
			{
				name:      "closed PR",
				pr:        &gh.PullRequest{Number: 9, State: "closed", Head: gh.PullRequestRef{SHA: headSHA}},
				author:    "rootapp",
				body:      "/hold",
				createdAt: freshTS,
				updatedAt: freshTS,
			},
			{
				name:      "ambiguous",
				pr:        &gh.PullRequest{Number: 9, State: "open", Head: gh.PullRequestRef{SHA: headSHA}},
				author:    "rootapp",
				body:      "/hold\n/hold cancel",
				createdAt: freshTS,
				updatedAt: freshTS,
			},
			{
				name:      "bot",
				pr:        &gh.PullRequest{Number: 9, State: "open", Head: gh.PullRequestRef{SHA: headSHA}},
				author:    "my-bot[bot]",
				uType:     "Bot",
				body:      "/hold",
				createdAt: freshTS,
				updatedAt: freshTS,
			},
			{
				name:      "bot suffix with User type",
				pr:        &gh.PullRequest{Number: 9, State: "open", Head: gh.PullRequestRef{SHA: headSHA}},
				author:    "spoof[bot]",
				uType:     "User",
				body:      "/hold",
				createdAt: freshTS,
				updatedAt: freshTS,
			},
			{
				name:      "emeritus",
				pr:        &gh.PullRequest{Number: 9, State: "open", Head: gh.PullRequestRef{SHA: headSHA}},
				author:    "oldapp",
				body:      "/hold",
				createdAt: freshTS,
				updatedAt: freshTS,
			},
			{
				name:      "missing created_at",
				pr:        &gh.PullRequest{Number: 9, State: "open", Head: gh.PullRequestRef{SHA: headSHA}},
				author:    "rootapp",
				body:      "/hold",
				updatedAt: freshTS,
			},
			{
				name:      "stale cancel exceeds max age",
				pr:        &gh.PullRequest{Number: 9, State: "open", Head: gh.PullRequestRef{SHA: headSHA}, Labels: []gh.Label{{Name: "DO NOT MERGE"}}},
				author:    "rootapp",
				body:      "/hold cancel",
				createdAt: now.Add(-16 * time.Minute),
				updatedAt: now.Add(-16 * time.Minute),
			},
			{
				name:      "edited hold cancel rejected",
				pr:        &gh.PullRequest{Number: 9, State: "open", Head: gh.PullRequestRef{SHA: headSHA}, Labels: []gh.Label{{Name: "DO NOT MERGE"}}},
				author:    "rootapp",
				body:      "/hold cancel",
				createdAt: freshTS,
				updatedAt: freshTS.Add(time.Second),
			},
			{
				name:      "missing updated_at on hold cancel rejected",
				pr:        &gh.PullRequest{Number: 9, State: "open", Head: gh.PullRequestRef{SHA: headSHA}, Labels: []gh.Label{{Name: "DO NOT MERGE"}}},
				author:    "rootapp",
				body:      "/hold cancel",
				createdAt: freshTS,
			},
			{
				name:        "replayed hold cancel predating newer bot hold rejected",
				pr:          &gh.PullRequest{Number: 9, State: "open", Head: gh.PullRequestRef{SHA: headSHA}, Labels: []gh.Label{{Name: "DO NOT MERGE"}}},
				author:      "rootapp",
				body:        "/hold cancel",
				createdAt:   freshTS,
				updatedAt:   freshTS,
				labelEvents: gh.LabelEventTimes{LatestAny: freshTS.Add(5 * time.Second)},
			},
			{
				name:        "replayed hold cancel equal to label event timestamp rejected",
				pr:          &gh.PullRequest{Number: 9, State: "open", Head: gh.PullRequestRef{SHA: headSHA}, Labels: []gh.Label{{Name: "DO NOT MERGE"}}},
				author:      "rootapp",
				body:        "/hold cancel",
				createdAt:   freshTS,
				updatedAt:   freshTS,
				labelEvents: gh.LabelEventTimes{LatestAny: freshTS},
			},
			{
				name:        "replayed hold predating newer human unhold rejected",
				pr:          &gh.PullRequest{Number: 9, State: "open", Head: gh.PullRequestRef{SHA: headSHA}},
				author:      "rootapp",
				body:        "/hold",
				createdAt:   freshTS,
				updatedAt:   freshTS,
				labelEvents: gh.LabelEventTimes{LatestAny: freshTS.Add(5 * time.Second), LatestHuman: freshTS.Add(5 * time.Second)},
			},
			{
				name:        "replayed hold after prior bot apply and deleted cancel rejected via LatestAnyLabeled",
				pr:          &gh.PullRequest{Number: 9, State: "open", Head: gh.PullRequestRef{SHA: headSHA}},
				author:      "rootapp",
				body:        "/hold",
				createdAt:   freshTS,
				updatedAt:   freshTS,
				labelEvents: gh.LabelEventTimes{LatestAny: freshTS.Add(20 * time.Second), LatestAnyLabeled: freshTS.Add(5 * time.Second)},
			},
			{
				name:      "stale hold exceeds 1h max hold age",
				pr:        &gh.PullRequest{Number: 9, State: "open", Head: gh.PullRequestRef{SHA: headSHA}},
				author:    "rootapp",
				body:      "/hold",
				createdAt: now.Add(-61 * time.Minute),
				updatedAt: now.Add(-61 * time.Minute),
			},
			{
				name:      "replayed hold superseded by newer hold cancel comment rejected",
				pr:        &gh.PullRequest{Number: 9, State: "open", Head: gh.PullRequestRef{SHA: headSHA}},
				author:    "rootapp",
				body:      "/hold",
				commentID: 50,
				createdAt: freshTS,
				updatedAt: freshTS,
				comments: []gh.IssueComment{
					{ID: 51, Body: "/hold cancel", CreatedAt: freshTS.Format(time.RFC3339), UpdatedAt: freshTS.Format(time.RFC3339), User: gh.User{Login: "areaapp", Type: "User"}},
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				fc := &fakeClient{
					ownersFiles: testOwnersFiles(),
					prs:         map[int]*gh.PullRequest{9: tc.pr},
					labelEvents: tc.labelEvents,
					comments:    tc.comments,
				}
				res, err := RunHold(context.Background(), fc, HoldOptions{
					Owner:             "o",
					Repo:              "r",
					PRNumber:          9,
					CommentID:         tc.commentID,
					CommentAuthor:     tc.author,
					CommentAuthorType: tc.uType,
					CommentBody:       tc.body,
					CommentCreatedAt:  tc.createdAt,
					CommentUpdatedAt:  tc.updatedAt,
					Now:               nowFn,
				})
				if err != nil {
					t.Fatalf("RunHold error: %v", err)
				}
				if res.Changed || res.Reconcile || len(fc.added) != 0 || len(fc.removed) != 0 {
					t.Fatalf("expected no-op, got res=%+v added=%v removed=%v", res, fc.added, fc.removed)
				}
			})
		}

		// timeline query error fails closed
		fcErr := &fakeClient{
			ownersFiles:   testOwnersFiles(),
			prs:           map[int]*gh.PullRequest{9: {Number: 9, State: "open", Head: gh.PullRequestRef{SHA: headSHA}, Labels: []gh.Label{{Name: "DO NOT MERGE"}}}},
			labelEventErr: errors.New("graphql down"),
		}
		if _, err := RunHold(context.Background(), fcErr, HoldOptions{
			Owner:            "o",
			Repo:             "r",
			PRNumber:         9,
			CommentAuthor:    "rootapp",
			CommentBody:      "/hold cancel",
			CommentCreatedAt: freshTS,
			CommentUpdatedAt: freshTS,
			Now:              nowFn,
		}); err == nil || len(fcErr.removed) != 0 {
			t.Fatalf("expected fail-closed error on timeline query failure, err=%v removed=%v", err, fcErr.removed)
		}

		// comment listing error fails closed
		fcCmErr := &fakeClient{
			ownersFiles: testOwnersFiles(),
			prs:         map[int]*gh.PullRequest{9: {Number: 9, State: "open", Head: gh.PullRequestRef{SHA: headSHA}, Labels: []gh.Label{{Name: "DO NOT MERGE"}}}},
			commentsErr: errors.New("comments down"),
		}
		if _, err := RunHold(context.Background(), fcCmErr, HoldOptions{
			Owner:            "o",
			Repo:             "r",
			PRNumber:         9,
			CommentAuthor:    "rootapp",
			CommentBody:      "/hold cancel",
			CommentCreatedAt: freshTS,
			CommentUpdatedAt: freshTS,
			Now:              nowFn,
		}); err == nil || len(fcCmErr.removed) != 0 {
			t.Fatalf("expected fail-closed error on comment listing failure, err=%v removed=%v", err, fcCmErr.removed)
		}
	})
}
