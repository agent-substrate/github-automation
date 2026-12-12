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

package runnerconfig

import (
	"bytes"
	"strings"
	"testing"
)

func TestParseAndSelectRepos(t *testing.T) {
	cfg, err := Parse([]byte(`{
		"default": {"branches": "main"},
		"exclude": ["substrate", "tmp-repo"],
		"repos": {
			"test-repo": {"branches": "main,release-*,!release-1.0"},
			"auto-repo": {"branches": "main", "default_branch": "trunk", "auto_merge": true, "merge_method": "REBASE"}
		}
	}`), "automation-runner")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Default.Branches != "main" || cfg.Default.DefaultBranch != "main" || cfg.Default.AutoMerge || cfg.Default.MergeMethod != "SQUASH" {
		t.Fatalf("unexpected default config: %+v", cfg.Default)
	}
	got := cfg.Repos["test-repo"]
	if got.Branches != "main,release-*,!release-1.0" || got.DefaultBranch != "main" || got.AutoMerge || got.MergeMethod != "SQUASH" {
		t.Fatalf("unexpected test-repo override: %+v", got)
	}
	selected, err := SelectRepos(cfg, "automation-runner", []string{
		"new-repo",
		"test-repo",
		"Substrate",
		"tmp-repo",
		"automation-runner",
		"GitHub-Admin",
		"github-automation",
		"auto-repo",
	})
	if err != nil {
		t.Fatalf("SelectRepos failed: %v", err)
	}
	if strings.Join(selected, ",") != "auto-repo,new-repo,test-repo" {
		t.Fatalf("unexpected selected repos: %v", selected)
	}

	minimal, err := Parse([]byte(`{"default": {"branches": "main"}}`), "automation-runner")
	if err != nil {
		t.Fatalf("expected default-only config to succeed: %v", err)
	}
	empty, err := SelectRepos(minimal, "automation-runner", nil)
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("expected empty non-nil slice, got %#v err=%v", empty, err)
	}

	if _, err := SelectRepos(cfg, "automation-runner", []string{"Test-Repo"}); err == nil {
		t.Fatal("expected error for candidate casing mismatch with repos override")
	}
	if _, err := SelectRepos(cfg, "automation-runner", []string{"dup", "Dup"}); err == nil {
		t.Fatal("expected error for duplicate candidate repositories")
	}
	if _, err := SelectRepos(cfg, "automation-runner", []string{"bad/name"}); err == nil {
		t.Fatal("expected error for malformed candidate repository")
	}
	if err := VerifyConfiguredReposPresent(cfg, []string{"Substrate", "tmp-repo", "test-repo", "auto-repo", "new-repo"}); err != nil {
		t.Fatalf("unexpected VerifyConfiguredReposPresent error: %v", err)
	}
	if err := VerifyConfiguredReposPresent(cfg, []string{"tmp-repo", "test-repo", "auto-repo"}); err == nil {
		t.Fatal("expected error for missing exclude repository")
	}
	if err := VerifyConfiguredReposPresent(cfg, []string{"substrate", "tmp-repo", "test-repo"}); err == nil {
		t.Fatal("expected error for missing repos override")
	}

	invalid := []struct {
		name string
		raw  string
	}{
		{"null root", `null`},
		{"array root", `[]`},
		{"empty root missing default", `{}`},
		{"legacy flat map", `{"r": {"branches": "main"}}`},
		{"trailing token", `{"default": {"branches": "main"}} {}`},
		{"null default", `{"default": null}`},
		{"case-folded default", `{"Default": {"branches": "main"}}`},
		{"duplicate top-level key", `{"default": {"branches": "main"}, "default": {"branches": "main"}}`},
		{"unknown top-level key", `{"default": {"branches": "main"}, "extra": {}}`},
		{"null exclude", `{"default": {"branches": "main"}, "exclude": null}`},
		{"object exclude", `{"default": {"branches": "main"}, "exclude": {}}`},
		{"non-string exclude entry", `{"default": {"branches": "main"}, "exclude": [1]}`},
		{"null exclude entry", `{"default": {"branches": "main"}, "exclude": [null]}`},
		{"duplicate exclude entry", `{"default": {"branches": "main"}, "exclude": ["Repo", "repo"]}`},
		{"self repo in exclude", `{"default": {"branches": "main"}, "exclude": ["Automation-Runner"]}`},
		{"github-admin in exclude", `{"default": {"branches": "main"}, "exclude": ["github-admin"]}`},
		{"github-automation in exclude", `{"default": {"branches": "main"}, "exclude": ["github-automation"]}`},
		{"slash repo in exclude", `{"default": {"branches": "main"}, "exclude": ["o/r"]}`},
		{"null repos", `{"default": {"branches": "main"}, "repos": null}`},
		{"array repos", `{"default": {"branches": "main"}, "repos": []}`},
		{"overlap exclude and repos", `{"default": {"branches": "main"}, "exclude": ["substrate"], "repos": {"Substrate": {"branches": "main"}}}`},
		{"null entry", `{"default": {"branches": "main"}, "repos": {"r": null}}`},
		{"unknown field", `{"default": {"branches": "main", "extra": 1}}`},
		{"missing branches", `{"default": {}}`},
		{"blank branches", `{"default": {"branches": "   "}}`},
		{"newline branches", `{"default": {"branches": "main\n"}}`},
		{"invalid branch glob", `{"default": {"branches": "[unclosed"}}`},
		{"exclude-only branches", `{"default": {"branches": "!release-1.0"}}`},
		{"empty branch element", `{"default": {"branches": "main,"}}`},
		{"empty default_branch", `{"default": {"branches": "main", "default_branch": ""}}`},
		{"whitespace default_branch", `{"default": {"branches": "main", "default_branch": "main branch"}}`},
		{"invalid merge_method", `{"default": {"branches": "main", "merge_method": "FAST"}}`},
		{"empty merge_method", `{"default": {"branches": "main", "merge_method": ""}}`},
		{"self repo in repos", `{"default": {"branches": "main"}, "repos": {"automation-runner": {"branches": "main"}}}`},
		{"self repo mixed case", `{"default": {"branches": "main"}, "repos": {"Automation-Runner": {"branches": "main"}}}`},
		{"github-admin in repos", `{"default": {"branches": "main"}, "repos": {"github-admin": {"branches": "main"}}}`},
		{"github-admin mixed case", `{"default": {"branches": "main"}, "repos": {"GitHub-Admin": {"branches": "main"}}}`},
		{"github-automation in repos", `{"default": {"branches": "main"}, "repos": {"github-automation": {"branches": "main"}}}`},
		{"dot repo", `{"default": {"branches": "main"}, "repos": {".": {"branches": "main"}}}`},
		{"dotdot repo", `{"default": {"branches": "main"}, "repos": {"..": {"branches": "main"}}}`},
		{"newline repo", `{"default": {"branches": "main"}, "repos": {"r\n": {"branches": "main"}}}`},
		{"slash repo", `{"default": {"branches": "main"}, "repos": {"o/r": {"branches": "main"}}}`},
		{"duplicate repo", `{"default": {"branches": "main"}, "repos": {"r": {"branches": "main"}, "r": {"branches": "main"}}}`},
		{"case-conflicting repo", `{"default": {"branches": "main"}, "repos": {"Repo": {"branches": "main"}, "repo": {"branches": "main"}}}`},
		{"duplicate inner key", `{"default": {"branches": "main", "branches": "release-*"}}`},
		{"case-folded inner key", `{"default": {"Branches": "main"}}`},
		{"shadowed case-folded inner key", `{"default": {"branches": "main", "BRANCHES": "release-*"}}`},
		{"explicit null default_branch", `{"default": {"branches": "main", "default_branch": null}}`},
		{"explicit null auto_merge", `{"default": {"branches": "main", "auto_merge": null}}`},
		{"explicit null merge_method", `{"default": {"branches": "main", "merge_method": null}}`},
		{"default_branch with refs prefix", `{"default": {"branches": "main", "default_branch": "refs/heads/main"}}`},
		{"escape control char in branches", "{\"default\": {\"branches\": \"main\\u001b\"}}"},
		{"del control char in branches", "{\"default\": {\"branches\": \"main\\u007f\"}}"},
		{"bidi override in branches", "{\"default\": {\"branches\": \"main\\u202e\"}}"},
		{"nested object field", `{"default": {"branches": {}}}`},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse([]byte(tc.raw), "automation-runner"); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}

func TestResolve(t *testing.T) {
	cfg, err := Parse([]byte(`{
		"default": {"branches": "main"},
		"exclude": ["opted-out"],
		"repos": {"test-repo": {"branches": "main,release-*"}}
	}`), "automation-runner")
	if err != nil {
		t.Fatal(err)
	}
	sha := strings.Repeat("a", 40)

	valid := []struct {
		name      string
		in        DispatchInput
		owners    bool
		mq        bool
		key       string
		wantPairs string
	}{
		{"reconcile override", DispatchInput{Mode: "reconcile", Repo: "test-repo", HeadSHA: sha}, true, true, "test-repo-" + sha, "branches=main,release-*"},
		{"reconcile default", DispatchInput{Mode: "reconcile", Repo: "other", HeadSHA: sha}, true, true, "other-" + sha, "branches=main"},
		{"reconcile default mixed case concurrency key", DispatchInput{Mode: "reconcile", Repo: "Other-Repo", HeadSHA: sha}, true, true, "other-repo-" + sha, "repo=Other-Repo"},
		{"merge-queue sha", DispatchInput{Mode: "merge-queue", Repo: "test-repo", HeadSHA: sha}, false, true, "test-repo-" + sha, "run_merge_queue=true"},
		{"merge-queue comment", DispatchInput{Mode: "merge-queue", Repo: "test-repo", PR: "12", CommentID: "99"}, false, true, "test-repo-pr-12", "comment_id=99"},
		{"merge-group", DispatchInput{Mode: "merge-group", Repo: "test-repo", BaseRef: "refs/heads/main", MergeGroupHead: sha}, true, false, "test-repo-mg-" + sha, "base_ref=refs/heads/main"},
		{"sweep", DispatchInput{Mode: "sweep", Repo: "test-repo"}, true, true, "test-repo-sweep", "concurrency_key=test-repo-sweep"},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			res, err := Resolve(cfg, "automation-runner", tc.in)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if res.RunOwners != tc.owners || res.RunMergeQueue != tc.mq || res.ConcurrencyKey != tc.key {
				t.Fatalf("unexpected resolved dispatch: %+v", res)
			}
			var buf bytes.Buffer
			if err := WriteGitHubOutput(&buf, res.OutputPairs()); err != nil {
				t.Fatalf("WriteGitHubOutput failed: %v", err)
			}
			if !strings.Contains(buf.String(), tc.wantPairs+"\n") {
				t.Fatalf("expected %q in output:\n%s", tc.wantPairs, buf.String())
			}
		})
	}

	invalid := []DispatchInput{
		{Mode: "reconcile", Repo: "opted-out", HeadSHA: sha},
		{Mode: "reconcile", Repo: "Opted-Out", HeadSHA: sha},
		{Mode: "reconcile", Repo: "automation-runner", HeadSHA: sha},
		{Mode: "reconcile", Repo: "GitHub-Admin", HeadSHA: sha},
		{Mode: "reconcile", Repo: "github-automation", HeadSHA: sha},
		{Mode: "reconcile", Repo: "Test-Repo", HeadSHA: sha},
		{Mode: "reconcile", Repo: "test-repo.git", HeadSHA: sha},
		{Mode: "reconcile", Repo: "github-admin.GIT", HeadSHA: sha},
		{Mode: "reconcile", Repo: "test-repo", HeadSHA: strings.Repeat("A", 40)},
		{Mode: "reconcile", Repo: "test-repo", HeadSHA: sha, PR: "1"},
		{Mode: "merge-queue", Repo: "test-repo"},
		{Mode: "merge-queue", Repo: "test-repo", PR: "12"},
		{Mode: "merge-queue", Repo: "test-repo", PR: "12", CommentID: "09"},
		{Mode: "merge-queue", Repo: "test-repo", PR: "12", CommentID: "99", HeadSHA: sha},
		{Mode: "merge-group", Repo: "test-repo", BaseRef: "/main", MergeGroupHead: sha},
		{Mode: "merge-group", Repo: "test-repo", BaseRef: "refs/heads/./main", MergeGroupHead: sha},
		{Mode: "merge-group", Repo: "test-repo", BaseRef: "refs/heads/main..x", MergeGroupHead: sha},
		{Mode: "merge-group", Repo: "test-repo", BaseRef: "refs/heads/main.lock", MergeGroupHead: sha},
		{Mode: "merge-group", Repo: "test-repo", BaseRef: "refs/heads/main"},
		{Mode: "sweep", Repo: "test-repo", HeadSHA: sha},
		{Mode: "unknown", Repo: "test-repo"},
	}
	for i, in := range invalid {
		if _, err := Resolve(cfg, "automation-runner", in); err == nil {
			t.Errorf("case %d (%+v): expected error", i, in)
		}
	}
}

func TestValidateSince(t *testing.T) {
	for _, ok := range []string{"0s", "1s", "45m", "24h", "1440m", "86400s"} {
		if err := ValidateSince(ok); err != nil {
			t.Errorf("ValidateSince(%q) unexpected error: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "0", "0m", "00s", "-1s", "25h", "1441m", "86401s", "99999999999999999999999s", "1d", "45m\n"} {
		if err := ValidateSince(bad); err == nil {
			t.Errorf("ValidateSince(%q): expected error", bad)
		}
	}
}
