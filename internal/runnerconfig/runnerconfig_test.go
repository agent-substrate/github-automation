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
		"enrolled": {
			"inherited-repo": {},
			"test-repo": {"branches": "main,release-*,!release-1.0"},
			"auto-repo": {"default_branch": "trunk", "auto_merge": false, "merge_method": "REBASE"}
		},
		"default": {"branches": "main", "default_branch": "develop", "auto_merge": true, "merge_method": "MERGE"}
	}`), "automation-runner")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Default.Branches != "main" || cfg.Default.DefaultBranch != "develop" || !cfg.Default.AutoMerge || cfg.Default.MergeMethod != "MERGE" {
		t.Fatalf("unexpected default config: %+v", cfg.Default)
	}
	if got := cfg.Enrolled["inherited-repo"]; got != cfg.Default {
		t.Fatalf("expected {} to inherit default %+v, got %+v", cfg.Default, got)
	}
	if got := cfg.Enrolled["test-repo"]; got.Branches != "main,release-*,!release-1.0" || got.DefaultBranch != "develop" || !got.AutoMerge || got.MergeMethod != "MERGE" {
		t.Fatalf("unexpected test-repo partial override: %+v", got)
	}
	if got := cfg.Enrolled["auto-repo"]; got.Branches != "main" || got.DefaultBranch != "trunk" || got.AutoMerge || got.MergeMethod != "REBASE" {
		t.Fatalf("unexpected auto-repo partial override: %+v", got)
	}

	selected, err := SelectRepos(cfg, "automation-runner", []string{
		"unlisted-repo",
		"inherited-repo",
		"test-repo",
		"Substrate",
		"automation-runner",
		"GitHub-Admin",
		"github-automation",
		"auto-repo",
	})
	if err != nil {
		t.Fatalf("SelectRepos failed: %v", err)
	}
	if strings.Join(selected, ",") != "auto-repo,inherited-repo,test-repo" {
		t.Fatalf("unexpected selected repos: %v", selected)
	}

	minimal, err := Parse([]byte(`{"default": {"branches": "main"}, "enrolled": {}}`), "automation-runner")
	if err != nil {
		t.Fatalf("expected empty enrolled map to succeed: %v", err)
	}
	if minimal.Default.DefaultBranch != "main" || minimal.Default.AutoMerge || minimal.Default.MergeMethod != "SQUASH" {
		t.Fatalf("unexpected minimal defaults: %+v", minimal.Default)
	}
	empty, err := SelectRepos(minimal, "automation-runner", []string{"unlisted"})
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("expected empty non-nil slice, got %#v err=%v", empty, err)
	}

	if _, err := SelectRepos(cfg, "automation-runner", []string{"Test-Repo"}); err == nil {
		t.Fatal("expected error for candidate casing mismatch with enrolled entry")
	}
	if _, err := SelectRepos(cfg, "automation-runner", []string{"dup", "Dup"}); err == nil {
		t.Fatal("expected error for duplicate candidate repositories")
	}
	if _, err := SelectRepos(cfg, "automation-runner", []string{"bad/name"}); err == nil {
		t.Fatal("expected error for malformed candidate repository")
	}
	if err := VerifyConfiguredReposPresent(cfg, []string{"inherited-repo", "test-repo", "auto-repo", "unlisted-repo"}); err != nil {
		t.Fatalf("unexpected VerifyConfiguredReposPresent error: %v", err)
	}
	if err := VerifyConfiguredReposPresent(cfg, []string{"inherited-repo", "Test-Repo", "auto-repo"}); err == nil {
		t.Fatal("expected error for casing mismatch in VerifyConfiguredReposPresent")
	}
	if err := VerifyConfiguredReposPresent(cfg, []string{"inherited-repo", "test-repo"}); err == nil {
		t.Fatal("expected error for missing enrolled repository")
	}

	invalid := []struct {
		name string
		raw  string
	}{
		{"null root", `null`},
		{"array root", `[]`},
		{"empty root missing default", `{}`},
		{"missing enrolled", `{"default": {"branches": "main"}}`},
		{"legacy repos key rejected", `{"default": {"branches": "main"}, "repos": {"r": {"branches": "main"}}}`},
		{"legacy flat map", `{"r": {"branches": "main"}}`},
		{"trailing token", `{"default": {"branches": "main"}, "enrolled": {}} {}`},
		{"null default", `{"default": null, "enrolled": {}}`},
		{"case-folded default", `{"Default": {"branches": "main"}, "enrolled": {}}`},
		{"duplicate top-level key", `{"default": {"branches": "main"}, "default": {"branches": "main"}, "enrolled": {}}`},
		{"unknown top-level key", `{"default": {"branches": "main"}, "enrolled": {}, "extra": {}}`},
		{"legacy exclude rejected", `{"default": {"branches": "main"}, "exclude": ["substrate"], "enrolled": {}}`},
		{"null enrolled", `{"default": {"branches": "main"}, "enrolled": null}`},
		{"array enrolled", `{"default": {"branches": "main"}, "enrolled": []}`},
		{"null entry", `{"default": {"branches": "main"}, "enrolled": {"r": null}}`},
		{"unknown field", `{"default": {"branches": "main", "extra": 1}, "enrolled": {}}`},
		{"missing default branches", `{"default": {}, "enrolled": {}}`},
		{"blank branches", `{"default": {"branches": "   "}, "enrolled": {}}`},
		{"blank repo branches", `{"default": {"branches": "main"}, "enrolled": {"r": {"branches": "   "}}}`},
		{"newline branches", `{"default": {"branches": "main\n"}, "enrolled": {}}`},
		{"invalid branch glob", `{"default": {"branches": "[unclosed"}, "enrolled": {}}`},
		{"exclude-only branches", `{"default": {"branches": "!release-1.0"}, "enrolled": {}}`},
		{"empty branch element", `{"default": {"branches": "main,"}, "enrolled": {}}`},
		{"empty default_branch", `{"default": {"branches": "main", "default_branch": ""}, "enrolled": {}}`},
		{"whitespace default_branch", `{"default": {"branches": "main", "default_branch": "main branch"}, "enrolled": {}}`},
		{"invalid merge_method", `{"default": {"branches": "main", "merge_method": "FAST"}, "enrolled": {}}`},
		{"empty merge_method", `{"default": {"branches": "main", "merge_method": ""}, "enrolled": {}}`},
		{"self repo in enrolled", `{"default": {"branches": "main"}, "enrolled": {"automation-runner": {}}}`},
		{"self repo mixed case", `{"default": {"branches": "main"}, "enrolled": {"Automation-Runner": {}}}`},
		{"github-admin in enrolled", `{"default": {"branches": "main"}, "enrolled": {"github-admin": {}}}`},
		{"github-admin mixed case", `{"default": {"branches": "main"}, "enrolled": {"GitHub-Admin": {}}}`},
		{"github-automation in enrolled", `{"default": {"branches": "main"}, "enrolled": {"github-automation": {}}}`},
		{"dot repo", `{"default": {"branches": "main"}, "enrolled": {".": {}}}`},
		{"dotdot repo", `{"default": {"branches": "main"}, "enrolled": {"..": {}}}`},
		{"newline repo", `{"default": {"branches": "main"}, "enrolled": {"r\n": {}}}`},
		{"slash repo", `{"default": {"branches": "main"}, "enrolled": {"o/r": {}}}`},
		{"duplicate repo", `{"default": {"branches": "main"}, "enrolled": {"r": {}, "r": {}}}`},
		{"case-conflicting repo", `{"default": {"branches": "main"}, "enrolled": {"Repo": {}, "repo": {}}}`},
		{"duplicate inner key", `{"default": {"branches": "main", "branches": "release-*"}, "enrolled": {}}`},
		{"case-folded inner key", `{"default": {"Branches": "main"}, "enrolled": {}}`},
		{"shadowed case-folded inner key", `{"default": {"branches": "main", "BRANCHES": "release-*"}, "enrolled": {}}`},
		{"explicit null default_branch", `{"default": {"branches": "main", "default_branch": null}, "enrolled": {}}`},
		{"explicit null auto_merge", `{"default": {"branches": "main", "auto_merge": null}, "enrolled": {}}`},
		{"explicit null merge_method", `{"default": {"branches": "main", "merge_method": null}, "enrolled": {}}`},
		{"explicit null repo branches", `{"default": {"branches": "main"}, "enrolled": {"r": {"branches": null}}}`},
		{"default_branch with refs prefix", `{"default": {"branches": "main", "default_branch": "refs/heads/main"}, "enrolled": {}}`},
		{"escape control char in branches", "{\"default\": {\"branches\": \"main\\u001b\"}, \"enrolled\": {}}"},
		{"del control char in branches", "{\"default\": {\"branches\": \"main\\u007f\"}, \"enrolled\": {}}"},
		{"bidi override in branches", "{\"default\": {\"branches\": \"main\\u202e\"}, \"enrolled\": {}}"},
		{"nested object field", `{"default": {"branches": {}}, "enrolled": {}}`},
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
		"enrolled": {
			"test-repo": {"branches": "main,release-*"},
			"Other-Repo": {}
		}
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
		{"reconcile inherited default", DispatchInput{Mode: "reconcile", Repo: "Other-Repo", HeadSHA: sha}, true, true, "other-repo-" + sha, "branches=main"},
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
		{Mode: "reconcile", Repo: "unlisted", HeadSHA: sha},
		{Mode: "reconcile", Repo: "other-repo", HeadSHA: sha},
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
	for _, ok := range []string{"0s", "1s", "45m", "4h", "24h", "1440m", "86400s"} {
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

func TestEnqueueOptionInheritanceAndValidation(t *testing.T) {
	raw := `{
		"default": {"branches": "main"},
		"enrolled": {
			"repo-a": {},
			"repo-b": {"enqueue": false}
		}
	}`
	cfg, err := Parse([]byte(raw), "automation-runner")
	if err != nil {
		t.Fatalf("unexpected parse error: %v", err)
	}
	if !cfg.Default.Enqueue || !cfg.Enrolled["repo-a"].Enqueue || cfg.Enrolled["repo-b"].Enqueue {
		t.Fatalf("unexpected enqueue defaults/overrides: default=%v a=%v b=%v", cfg.Default.Enqueue, cfg.Enrolled["repo-a"].Enqueue, cfg.Enrolled["repo-b"].Enqueue)
	}
	res, err := Resolve(cfg, "automation-runner", DispatchInput{Mode: "reconcile", Repo: "repo-b", HeadSHA: strings.Repeat("a", 40)})
	if err != nil {
		t.Fatalf("unexpected resolve error: %v", err)
	}
	if !res.RunOwners || res.RunMergeQueue {
		t.Fatalf("expected enqueue=false to run owners only and skip merge-queue, got %+v", res)
	}
	if resMQ, err := Resolve(cfg, "automation-runner", DispatchInput{Mode: "merge-queue", Repo: "repo-b", HeadSHA: strings.Repeat("a", 40)}); err != nil || resMQ.RunMergeQueue || resMQ.RunHold {
		t.Fatalf("expected enqueue=false merge-queue head_sha dispatch to set RunMergeQueue=false and RunHold=false, got %+v err=%v", resMQ, err)
	}
	if resComment, err := Resolve(cfg, "automation-runner", DispatchInput{Mode: "merge-queue", Repo: "repo-b", PR: "12", CommentID: "345"}); err != nil || !resComment.RunHold || resComment.RunOwners || resComment.RunMergeQueue {
		t.Fatalf("expected enqueue=false comment dispatch to set RunHold=true and RunMergeQueue=false, got %+v err=%v", resComment, err)
	}
	if resSweep, err := Resolve(cfg, "automation-runner", DispatchInput{Mode: "sweep", Repo: "repo-b"}); err != nil || !resSweep.RunOwners || resSweep.RunMergeQueue || resSweep.RunHold {
		t.Fatalf("expected enqueue=false sweep dispatch to run owners only, got %+v err=%v", resSweep, err)
	}
	var buf bytes.Buffer
	if err := WriteGitHubOutput(&buf, res.OutputPairs()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "enqueue=false\n") || !strings.Contains(buf.String(), "run_hold=false\n") || !strings.Contains(buf.String(), "run_merge_queue=false\n") {
		t.Fatalf("expected enqueue=false, run_hold=false, and run_merge_queue=false in GITHUB_OUTPUT, got:\n%s", buf.String())
	}
	if _, err := Parse([]byte(`{"default":{"branches":"main","enqueue":"no"},"enrolled":{}}`), "automation-runner"); err == nil {
		t.Fatal("expected non-boolean enqueue to fail")
	}
	if _, err := Parse([]byte(`{"default":{"branches":"main","enqueue":null},"enrolled":{}}`), "automation-runner"); err == nil {
		t.Fatal("expected null enqueue to fail")
	}
}
