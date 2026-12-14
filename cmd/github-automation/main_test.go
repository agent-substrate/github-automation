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

package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCLIHelpAndArgValidation(t *testing.T) {
	var out, errBuf bytes.Buffer
	if err := run(context.Background(), []string{"help"}, &out, &errBuf); err != nil {
		t.Fatalf("unexpected error for help: %v", err)
	}
	for _, sub := range []string{"pr-gate", "retest", "owners-check", "merge-queue"} {
		if !strings.Contains(out.String(), sub) {
			t.Errorf("expected help output to mention %q", sub)
		}
	}

	if err := run(context.Background(), []string{"unknown"}, &out, &errBuf); err == nil {
		t.Fatal("expected error for unknown subcommand")
	}
}

func TestRecordedEventReplay(t *testing.T) {
	var (
		gotCheckConclusion string
		gotCheckHeadSHA    string
		gotEnqueued        bool
		gotApprovedRun     bool
		gotReranRun        bool
	)

	encodeFile := func(content string) []byte {
		b, _ := json.Marshal(map[string]any{
			"type":     "file",
			"encoding": "base64",
			"content":  base64.StdEncoding.EncodeToString([]byte(content)),
		})
		return b
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/graphql":
			var body struct {
				Query string `json:"query"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			switch {
			case strings.Contains(body.Query, "timelineItems"):
				_, _ = w.Write([]byte(`{"data":{"repository":{"pullRequest":{"timelineItems":{"nodes":[]}}}}}`))
			case strings.Contains(body.Query, "enqueuePullRequest"):
				gotEnqueued = true
				_, _ = w.Write([]byte(`{"data":{"enqueuePullRequest":{"mergeQueueEntry":{"id":"MQE_1","state":"QUEUED"}}}}`))
			case strings.Contains(body.Query, "mergeQueue"):
				_, _ = w.Write([]byte(`{"data":{"repository":{"mergeQueue":{"entries":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[{"position":1,"state":"QUEUED","headCommit":{"oid":"mghead1"},"baseCommit":{"oid":"mgbase1"},"pullRequest":{"id":"PR_42","number":42,"headRefOid":"forksha42","state":"OPEN"}}]}}}}}`))
			default:
				_, _ = w.Write([]byte(`{"data":{"repository":{"pullRequests":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[{"number":42,"headRefOid":"forksha42","baseRefName":"main","updatedAt":"2026-12-09T03:00:00Z","isDraft":false}]}}}}`))
			}
		case r.URL.Path == "/installation/repositories":
			_, _ = w.Write([]byte(`{"total_count":5,"repositories":[{"id":101,"name":"test-repo","owner":{"login":"agent-substrate"}},{"id":102,"name":"substrate","owner":{"login":"agent-substrate"}},{"id":103,"name":"archived-repo","owner":{"login":"agent-substrate"},"archived":true},{"id":104,"name":"other-org-repo","owner":{"login":"other-org"}},{"id":105,"name":"automation-runner","owner":{"login":"agent-substrate"}}]}`))
		case r.URL.Path == "/orgs/agent-substrate/repos":
			_, _ = w.Write([]byte(`[{"id":101,"name":"test-repo","owner":{"login":"agent-substrate"}},{"id":106,"name":"env","owner":{"login":"agent-substrate"}},{"id":102,"name":"substrate","owner":{"login":"agent-substrate"}},{"id":107,"name":"github-admin","owner":{"login":"agent-substrate"}}]`))
		case r.URL.Path == "/repos/agent-substrate/substrate":
			_, _ = w.Write([]byte(`{"id":1,"name":"substrate","owner":{"login":"agent-substrate"}}`))
		case r.URL.Path == "/repos/agent-substrate/secret-repo":
			_, _ = w.Write([]byte(`{"id":2,"name":"secret-repo","owner":{"login":"agent-substrate"},"private":true}`))
		case r.URL.Path == "/repos/agent-substrate/old-alias":
			_, _ = w.Write([]byte(`{"id":3,"name":"new-name","owner":{"login":"agent-substrate"}}`))
		case r.URL.Path == "/repos/agent-substrate/substrate/pulls/42":
			_, _ = w.Write([]byte(`{
				"number":42,"node_id":"PR_42","state":"open","created_at":"2026-12-09T02:55:00Z","body":"Fixes #100\n","commits":1,"changed_files":1,
				"user":{"id":10,"login":"contrib","type":"User"},
				"base":{"ref":"main","sha":"stale000"},
				"head":{"ref":"fix","sha":"forksha42","repo":{"full_name":"contrib/substrate"}}
			}`))
		case r.URL.Path == "/repos/agent-substrate/substrate/issues/100":
			_, _ = w.Write([]byte(`{"number":100,"state":"open","labels":[{"name":"ready-for-pr"}]}`))
		case r.URL.Path == "/repos/agent-substrate/substrate/pulls/42/files":
			_, _ = w.Write([]byte(`[{"filename":"pkg/net/dial.go","status":"modified"}]`))
		case r.URL.Path == "/repos/agent-substrate/substrate/pulls/42/reviews":
			_, _ = w.Write([]byte(`[{"id":7,"user":{"id":20,"login":"NetOwner","type":"User"},"state":"APPROVED","commit_id":"forksha42","submitted_at":"2026-12-09T03:00:00Z"}]`))
		case r.URL.Path == "/repos/agent-substrate/substrate/git/ref/heads/main":
			_, _ = w.Write([]byte(`{"object":{"sha":"livemain1"}}`))
		case r.URL.Path == "/repos/agent-substrate/substrate/git/matching-refs/heads/gh-readonly-queue/":
			_, _ = w.Write([]byte(`[]`))
		case r.URL.Path == "/repos/agent-substrate/substrate/git/trees/livemain1":
			_, _ = w.Write([]byte(`{"truncated":false,"tree":[{"path":"OWNERS","type":"blob","mode":"100644"},{"path":"pkg/net/OWNERS","type":"blob","mode":"100644"}]}`))
		case r.URL.Path == "/repos/agent-substrate/substrate/contents/OWNERS":
			_, _ = w.Write(encodeFile("approvers:\n  - bentheelder\n"))
		case r.URL.Path == "/repos/agent-substrate/substrate/contents/pkg/net/OWNERS":
			_, _ = w.Write(encodeFile("approvers:\n  - netowner\n"))
		case r.URL.Path == "/repos/agent-substrate/substrate/check-runs" && r.Method == http.MethodPost:
			var req struct {
				HeadSHA string `json:"head_sha"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			gotCheckHeadSHA = req.HeadSHA
			_, _ = w.Write([]byte(`{"id":500,"name":"owners","status":"in_progress"}`))
		case r.URL.Path == "/repos/agent-substrate/substrate/check-runs/500" && r.Method == http.MethodPatch:
			var req struct {
				Conclusion string `json:"conclusion"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			gotCheckConclusion = req.Conclusion
			_, _ = w.Write([]byte(`{"id":500,"name":"owners","status":"completed","conclusion":"success"}`))
		case r.URL.Path == "/repos/agent-substrate/substrate/commits/forksha42/check-runs":
			_, _ = w.Write([]byte(`{"check_runs":[{"id":500,"name":"owners","status":"completed","conclusion":"success","app":{"id":888,"slug":"substrate-owners-bot"}}]}`))
		case r.URL.Path == "/repos/agent-substrate/substrate/compare/livemain1...mghead1":
			_, _ = w.Write([]byte(`{"status":"ahead","total_commits":1,"commits":[{"sha":"mghead1","parents":[{"sha":"livemain1"}]}]}`))
		case r.URL.Path == "/repos/agent-substrate/substrate/commits/mghead1":
			_, _ = w.Write([]byte(`{"files":[{"filename":"pkg/net/dial.go"}]}`))
		case r.URL.Path == "/repos/agent-substrate/substrate/actions/runs":
			_, _ = w.Write([]byte(`{"workflow_runs":[
				{"id":701,"name":"pr-workflow","path":".github/workflows/pr-workflow.yaml","event":"pull_request","head_branch":"fix","head_repository":{"full_name":"contrib/substrate"},"created_at":"2026-12-09T03:00:00Z","status":"completed","conclusion":"timed_out"},
				{"id":702,"name":"owners-review-trigger","path":".github/workflows/owners-review-trigger.yaml","event":"pull_request_review","head_branch":"fix","head_repository":{"full_name":"contrib/substrate"},"created_at":"2026-12-09T03:00:00Z","status":"action_required"}
			]}`))
		case r.URL.Path == "/repos/agent-substrate/substrate/actions/runs/701/rerun-failed-jobs" && r.Method == http.MethodPost:
			gotReranRun = true
			w.WriteHeader(http.StatusCreated)
		case r.URL.Path == "/repos/agent-substrate/substrate/actions/runs/702/approve" && r.Method == http.MethodPost:
			gotApprovedRun = true
			w.WriteHeader(http.StatusCreated)
		case r.URL.Path == "/repos/agent-substrate/substrate/issues/comments/901" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"id":901,"issue_url":"https://api.github.com/repos/agent-substrate/substrate/issues/42","body":"/enqueue","user":{"id":20,"login":"netowner","type":"User"}}`))
		case r.URL.Path == "/repos/agent-substrate/substrate/issues/comments/902" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"id":902,"issue_url":"https://api.github.com/repos/agent-substrate/substrate/issues/99","body":"/enqueue","user":{"id":20,"login":"netowner","type":"User"}}`))
		case r.URL.Path == "/repos/agent-substrate/substrate/issues/comments/903" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"id":903,"issue_url":"https://api.github.com/repos/agent-substrate/substrate/issues/42","body":"/enqueue","user":{"id":30,"login":"outsider","type":"User"}}`))
		case r.URL.Path == "/repos/agent-substrate/substrate/issues/comments/999" && r.Method == http.MethodGet:
			http.NotFound(w, r)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.String())
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	t.Setenv("GITHUB_API_URL", srv.URL)
	t.Setenv("GITHUB_GRAPHQL_URL", srv.URL+"/graphql")
	t.Setenv("GITHUB_TOKEN", "test-token")
	t.Setenv("GITHUB_REPOSITORY", "agent-substrate/substrate")
	t.Setenv("GITHUB_EVENT_PATH", "")
	t.Setenv("GITHUB_EVENT_NAME", "")

	writeEvent := func(name, payload string) string {
		p := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(p, []byte(payload), 0o600); err != nil {
			t.Fatalf("failed to write event %s: %v", name, err)
		}
		return p
	}

	t.Run("pull_request_target pr-gate", func(t *testing.T) {
		ev := writeEvent("pr.json", `{"pull_request":{"number":42,"head":{"sha":"forksha42"},"base":{"ref":"main"}}}`)
		var out, errBuf bytes.Buffer
		if err := run(context.Background(), []string{"pr-gate", "--event-path=" + ev, "--dry-run=false"}, &out, &errBuf); err != nil {
			t.Fatalf("pr-gate failed: %v", err)
		}
		if !strings.Contains(out.String(), "allowed=true") {
			t.Errorf("expected allowed=true, got %q", out.String())
		}
	})

	t.Run("workflow_run fork owners-check (empty pull_requests)", func(t *testing.T) {
		ev := writeEvent("workflow_run.json", `{"workflow_run":{"head_sha":"forksha42","pull_requests":[]}}`)
		var out, errBuf bytes.Buffer
		if err := run(context.Background(), []string{"owners-check", "--event-path=" + ev, "--branches=main"}, &out, &errBuf); err != nil {
			t.Fatalf("owners-check workflow_run failed: %v", err)
		}
		if gotCheckHeadSHA != "forksha42" || gotCheckConclusion != "success" {
			t.Errorf("expected check run success on forksha42, got sha=%q conclusion=%q", gotCheckHeadSHA, gotCheckConclusion)
		}
	})

	t.Run("merge_group owners-check", func(t *testing.T) {
		ev := writeEvent("merge_group.json", `{"merge_group":{"base_ref":"refs/heads/main","base_sha":"mgbase1","head_sha":"mghead1"}}`)
		var out, errBuf bytes.Buffer
		if err := run(context.Background(), []string{"owners-check", "--event-path=" + ev, "--branches=main"}, &out, &errBuf); err != nil {
			t.Fatalf("owners-check merge_group failed: %v", err)
		}
		if gotCheckHeadSHA != "mghead1" || gotCheckConclusion != "success" {
			t.Errorf("expected merge_group check run success on mghead1, got sha=%q conclusion=%q", gotCheckHeadSHA, gotCheckConclusion)
		}
	})

	t.Run("head-sha merge-queue reconcile", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		if err := run(context.Background(), []string{"merge-queue", "--event-path=", "--head-sha=forksha42", "--owners-app-id=888"}, &out, &errBuf); err != nil {
			t.Fatalf("merge-queue failed: %v", err)
		}
		// PR #42 is already in the mocked mergeQueue above so noop is expected cleanly
		if !strings.Contains(out.String(), "already in merge queue") && !gotEnqueued {
			t.Errorf("unexpected merge-queue output: %q", out.String())
		}
	})

	t.Run("runner-config validate, resolve, and list", func(t *testing.T) {
		cfgPath := writeEvent("repos.json", `{"default":{"branches":"main"},"enrolled":{"env":{},"test-repo":{"branches":"main,release-*,!release-1.0"}}}`)
		outFile := filepath.Join(t.TempDir(), "github_output")
		var out, errBuf bytes.Buffer
		if err := run(context.Background(), []string{"runner-config", "validate", "--file=" + cfgPath, "--self-repo=automation-runner"}, &out, &errBuf); err != nil {
			t.Fatalf("validate failed: %v", err)
		}
		if err := run(context.Background(), []string{"runner-config", "resolve", "--file=" + cfgPath, "--self-repo=automation-runner", "--mode=reconcile", "--repo=test-repo", "--head-sha=" + strings.Repeat("b", 40), "--github-output=" + outFile}, &out, &errBuf); err != nil {
			t.Fatalf("resolve failed: %v", err)
		}
		data, err := os.ReadFile(outFile)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), "default_branch=main\n") || !strings.Contains(string(data), "merge_method=SQUASH\n") {
			t.Fatalf("unexpected resolve output:\n%s", data)
		}
		if err := run(context.Background(), []string{"runner-config", "resolve", "--file=" + cfgPath, "--self-repo=automation-runner", "--mode=reconcile", "--repo=substrate", "--head-sha=" + strings.Repeat("b", 40)}, &out, &errBuf); err == nil {
			t.Fatal("expected error for unlisted repository")
		}
		out.Reset()
		if err := run(context.Background(), []string{"runner-config", "list", "--file=" + cfgPath, "--self-repo=automation-runner", "--owner=agent-substrate", "--since=45m"}, &out, &errBuf); err != nil {
			t.Fatalf("list installation failed: %v", err)
		}
		if out.String() != "repos=[\"test-repo\"]\nrepo_ids=[101]\nsince=45m\n" {
			t.Fatalf("unexpected installation list output: %q", out.String())
		}
		out.Reset()
		if err := run(context.Background(), []string{"runner-config", "list", "--file=" + cfgPath, "--self-repo=automation-runner", "--owner=agent-substrate", "--source=org"}, &out, &errBuf); err != nil {
			t.Fatalf("list org failed: %v", err)
		}
		if out.String() != "repos=[\"env\",\"test-repo\"]\nrepo_ids=[106,101]\nsince=45m\n" {
			t.Fatalf("unexpected org list output: %q", out.String())
		}
		staleCfg := writeEvent("stale-repos.json", `{"default":{"branches":"main"},"enrolled":{"missing-repo":{}}}`)
		if err := run(context.Background(), []string{"runner-config", "list", "--file=" + staleCfg, "--self-repo=automation-runner", "--owner=agent-substrate", "--source=org"}, &out, &errBuf); err == nil {
			t.Fatal("expected error for missing enrolled repo with --source=org")
		}
		if err := run(context.Background(), []string{"owners-check", "--event-path=", "--repo=agent-substrate/secret-repo", "--branches=main", "--sweep"}, &out, &errBuf); err == nil {
			t.Fatal("expected error for private repository")
		}
		if err := run(context.Background(), []string{"merge-queue", "--event-path=", "--repo=agent-substrate/old-alias", "--branches=main", "--sweep-queued"}, &out, &errBuf); err == nil {
			t.Fatal("expected error for renamed repository alias")
		}
	})

	t.Run("issue_comment /retest /ok-to-test", func(t *testing.T) {
		ev := writeEvent("comment.json", `{"issue":{"number":42,"pull_request":{"url":"x"}},"comment":{"body":"/ok-to-test\n/retest","created_at":"2026-12-09T03:05:00Z","user":{"id":20,"login":"netowner","type":"User"}}}`)
		var out, errBuf bytes.Buffer
		if err := run(context.Background(), []string{"retest", "--event-path=" + ev}, &out, &errBuf); err != nil {
			t.Fatalf("retest failed: %v", err)
		}
		if !gotApprovedRun || !gotReranRun {
			t.Errorf("expected approve=%v rerun=%v to both be true", gotApprovedRun, gotReranRun)
		}

		edited := writeEvent("comment-edited.json", `{"action":"edited","issue":{"number":42,"pull_request":{"url":"x"}},"comment":{"body":"/ok-to-test","created_at":"2026-12-09T03:05:00Z","user":{"id":20,"login":"netowner","type":"User"}}}`)
		out.Reset()
		if err := run(context.Background(), []string{"retest", "--event-path=" + edited}, &out, &errBuf); err != nil {
			t.Fatalf("retest edited issue_comment failed: %v", err)
		}
		if !strings.Contains(out.String(), `Ignoring issue_comment action "edited"`) {
			t.Errorf("expected edited issue_comment ignored, got %q", out.String())
		}
	})

	t.Run("issue_comment /enqueue", func(t *testing.T) {
		ev := writeEvent("enqueue.json", `{"action":"created","issue":{"number":42,"pull_request":{"url":"x"}},"comment":{"body":"/enqueue","user":{"id":20,"login":"netowner","type":"User"}}}`)
		var out, errBuf bytes.Buffer
		if err := run(context.Background(), []string{"merge-queue", "--event-path=" + ev, "--owners-app-id=888"}, &out, &errBuf); err != nil {
			t.Fatalf("merge-queue /enqueue failed: %v", err)
		}
		if !strings.Contains(out.String(), "already in merge queue") {
			t.Errorf("expected authorized /enqueue to reconcile PR #42, got %q", out.String())
		}

		edited := writeEvent("enqueue-edited.json", `{"action":"edited","issue":{"number":42,"pull_request":{"url":"x"}},"comment":{"body":"/enqueue","user":{"id":20,"login":"netowner","type":"User"}}}`)
		out.Reset()
		if err := run(context.Background(), []string{"merge-queue", "--event-path=" + edited, "--owners-app-id=888"}, &out, &errBuf); err != nil {
			t.Fatalf("merge-queue edited issue_comment failed: %v", err)
		}
		if !strings.Contains(out.String(), `Ignoring issue_comment action "edited"`) {
			t.Errorf("expected edited issue_comment ignored, got %q", out.String())
		}

		plainIssue := writeEvent("issue-only.json", `{"action":"created","issue":{"number":42},"comment":{"body":"/enqueue","user":{"id":20,"login":"netowner","type":"User"}}}`)
		out.Reset()
		if err := run(context.Background(), []string{"merge-queue", "--event-path=" + plainIssue, "--owners-app-id=888"}, &out, &errBuf); err != nil {
			t.Fatalf("merge-queue plain issue comment failed: %v", err)
		}
		if !strings.Contains(out.String(), "Ignoring issue comment (not a pull request)") {
			t.Errorf("expected non-PR issue comment ignored, got %q", out.String())
		}

		t.Setenv("GITHUB_EVENT_NAME", "issue_comment")
		missingComment := writeEvent("missing-comment.json", `{"action":"created","issue":{"number":42,"pull_request":{"url":"x"}}}`)
		if err := run(context.Background(), []string{"merge-queue", "--event-path=" + missingComment, "--owners-app-id=888"}, &out, &errBuf); err == nil {
			t.Fatal("expected issue_comment payload without comment to fail")
		}
	})

	t.Run("merge-queue --comment-id live fetch", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		if err := run(context.Background(), []string{"merge-queue", "--event-path=", "--pr=42", "--comment-id=901", "--owners-app-id=888"}, &out, &errBuf); err != nil {
			t.Fatalf("merge-queue --comment-id=901 failed: %v", err)
		}
		if !strings.Contains(out.String(), "already in merge queue") {
			t.Errorf("expected authorized live comment to reconcile PR #42, got %q", out.String())
		}
		if err := run(context.Background(), []string{"merge-queue", "--event-path=", "--pr=42", "--comment-id=902", "--owners-app-id=888"}, &out, &errBuf); err == nil {
			t.Fatal("expected comment belonging to PR #99 to fail")
		}
		out.Reset()
		if err := run(context.Background(), []string{"merge-queue", "--event-path=", "--pr=42", "--comment-id=903", "--owners-app-id=888"}, &out, &errBuf); err != nil {
			t.Fatalf("merge-queue --comment-id=903 failed: %v", err)
		}
		if !strings.Contains(out.String(), "not in main OWNERS") {
			t.Errorf("expected outsider comment noop, got %q", out.String())
		}
		for _, args := range [][]string{
			{"merge-queue", "--event-path=", "--comment-id=901", "--owners-app-id=888"},
			{"merge-queue", "--event-path=", "--pr=42", "--head-sha=forksha42", "--comment-id=901", "--owners-app-id=888"},
			{"merge-queue", "--event-path=", "--pr=42", "--comment-id=901", "--dequeue=true", "--owners-app-id=888"},
			{"merge-queue", "--event-path=", "--pr=42", "--comment-id=-1", "--owners-app-id=888"},
			{"merge-queue", "--event-path=", "--pr=42", "--comment-id=999", "--owners-app-id=888"},
			{"merge-queue", "--event-path=", "--sweep-queued", "--pr=42", "--owners-app-id=888"},
		} {
			if err := run(context.Background(), args, &out, &errBuf); err == nil {
				t.Errorf("expected %v to fail", args)
			}
		}
		t.Setenv("GITHUB_EVENT_NAME", "issue_comment")
		if err := run(context.Background(), []string{"merge-queue", "--event-path=", "--pr=42", "--comment-id=901", "--owners-app-id=888"}, &out, &errBuf); err == nil {
			t.Fatal("expected --comment-id with GITHUB_EVENT_NAME=issue_comment to fail")
		}
		for _, raw := range []string{
			"",
			"http://api.github.com/repos/o/r/issues/42",
			"https://api.github.com/repos/other/r/issues/42",
			"https://api.github.com/repos/o/r/issues/42?x=1",
			"https://api.github.com/repos/o/r/issues/42#frag",
		} {
			if commentMatchesIssue(raw, "o", "r", 42) {
				t.Errorf("expected commentMatchesIssue(%q) to be false", raw)
			}
		}
	})

	t.Run("flag and endpoint validation", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		if err := run(context.Background(), []string{"merge-queue", "--pr=42"}, &out, &errBuf); err == nil {
			t.Fatal("expected merge-queue without --owners-app-id to fail")
		}
		if err := run(context.Background(), []string{"merge-queue", "--owners-app-id=888", "--sweep=true"}, &out, &errBuf); err == nil {
			t.Fatal("expected removed merge-queue --sweep flag to fail")
		}
		if err := run(context.Background(), []string{"merge-queue", "--pr=42", "--owners-app-id=888", "--default-branch=   "}, &out, &errBuf); err == nil {
			t.Fatal("expected whitespace merge-queue --default-branch to fail")
		}
		if err := run(context.Background(), []string{"merge-queue", "--pr=42", "--owners-app-id=888", "--branches="}, &out, &errBuf); err == nil {
			t.Fatal("expected explicit empty merge-queue --branches to fail")
		}
		if err := run(context.Background(), []string{"merge-queue", "--pr=42", "--owners-app-id=888", "--branches=   "}, &out, &errBuf); err == nil {
			t.Fatal("expected whitespace merge-queue --branches to fail")
		}
		if err := run(context.Background(), []string{"owners-check", "--pr=42"}, &out, &errBuf); err == nil {
			t.Fatal("expected owners-check without --branches outside --dry-run to fail")
		}
		if err := run(context.Background(), []string{"owners-check", "--pr=42", "--branches=   "}, &out, &errBuf); err == nil {
			t.Fatal("expected owners-check with whitespace --branches to fail")
		}
		if err := run(context.Background(), []string{"owners-check", "--pr=42", "--branches=", "--dry-run=true"}, &out, &errBuf); err == nil {
			t.Fatal("expected explicit empty owners-check --branches under --dry-run to fail")
		}
		if err := run(context.Background(), []string{"owners-check", "--pr=42", "--dry-run=true"}, &out, &errBuf); err != nil {
			t.Fatalf("expected omitted owners-check --branches under --dry-run to succeed, got: %v", err)
		}
		if err := run(context.Background(), []string{"owners-check", "--pr=42", "--branches=!release-1.0", "--dry-run=true"}, &out, &errBuf); err == nil {
			t.Fatal("expected exclude-only --branches to fail")
		}
		if err := run(context.Background(), []string{"owners-check", "--pr=42", "--branches=main,,release-*", "--dry-run=true"}, &out, &errBuf); err == nil {
			t.Fatal("expected empty branch pattern segment to fail")
		}
		if err := run(context.Background(), []string{"retest", "--pr=42", "--comment-created-at=not-a-time"}, &out, &errBuf); err == nil {
			t.Fatal("expected invalid --comment-created-at to fail")
		}
		prOpenedEv := writeEvent("pr_opened.json", `{"action":"opened","pull_request":{"number":42}}`)
		if err := run(context.Background(), []string{"retest", "--event-path=" + prOpenedEv, "--pr=42", "--comment-created-at=not-a-time"}, &out, &errBuf); err == nil {
			t.Fatal("expected invalid --comment-created-at to fail even when GITHUB_EVENT_PATH holds a pull_request event")
		}
		if err := run(context.Background(), []string{"owners-check", "--pr=42", "--branches=release-1.0", "--owners-app-id=888", "--dry-run=true"}, &out, &errBuf); err != nil {
			t.Fatalf("owners-check --branches --owners-app-id failed: %v", err)
		}
		t.Setenv("GITHUB_API_URL", "http://api.github.com")
		if err := run(context.Background(), []string{"pr-gate", "--pr=42"}, &out, &errBuf); err == nil {
			t.Fatal("expected non-loopback http GITHUB_API_URL to fail")
		}
	})
}

func TestOwnersCheckSynchronizeEvaluatesBeforeSHA(t *testing.T) {
	var (
		checkedSHAs []string
		errOnce     = true
	)
	encodeFile := func(content string) []byte {
		b, _ := json.Marshal(map[string]any{
			"type":     "file",
			"encoding": "base64",
			"content":  base64.StdEncoding.EncodeToString([]byte(content)),
		})
		return b
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/graphql":
			var body struct {
				Query string `json:"query"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if strings.Contains(body.Query, "timelineItems") {
				_, _ = w.Write([]byte(`{"data":{"repository":{"pullRequest":{"timelineItems":{"nodes":[]}}}}}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"repository":{"pullRequests":{
				"pageInfo":{"hasNextPage":false,"endCursor":""},
				"nodes":[{"number":43,"headRefOid":"oldsha"}]
			}}}}`))
		case r.URL.Path == "/repos/o/r":
			_, _ = w.Write([]byte(`{"id":1,"name":"r","owner":{"login":"o"}}`))
		case r.URL.Path == "/repos/o/r/pulls/42":
			if errOnce {
				errOnce = false
				http.Error(w, "boom", http.StatusNotFound)
				return
			}
		case r.URL.Path == "/repos/o/r/pulls/43":
			_, _ = w.Write([]byte(`{"number":43,"state":"open","commits":1,"changed_files":1,"user":{"id":10},"base":{"ref":"main"},"head":{"ref":"f","sha":"oldsha"}}`))
		case r.URL.Path == "/repos/o/r/pulls/43/files":
			_, _ = w.Write([]byte(`[{"filename":"README.md"}]`))
		case r.URL.Path == "/repos/o/r/pulls/43/reviews":
			_, _ = w.Write([]byte(`[{"id":1,"user":{"id":20,"login":"root","type":"User"},"state":"APPROVED","commit_id":"oldsha"}]`))
		case r.URL.Path == "/repos/o/r/git/ref/heads/main":
			_, _ = w.Write([]byte(`{"object":{"sha":"base1"}}`))
		case r.URL.Path == "/repos/o/r/git/trees/base1":
			_, _ = w.Write([]byte(`{"truncated":false,"tree":[{"path":"OWNERS","type":"blob","mode":"100644"}]}`))
		case r.URL.Path == "/repos/o/r/contents/OWNERS":
			_, _ = w.Write(encodeFile("approvers:\n  - root\n"))
		case r.URL.Path == "/repos/o/r/git/matching-refs/heads/gh-readonly-queue/":
			_, _ = w.Write([]byte(`[]`))
		case r.URL.Path == "/repos/o/r/check-runs" && r.Method == http.MethodPost:
			var req struct {
				HeadSHA string `json:"head_sha"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			checkedSHAs = append(checkedSHAs, req.HeadSHA)
			_, _ = w.Write([]byte(`{"id":1,"name":"owners","status":"in_progress"}`))
		case r.URL.Path == "/repos/o/r/check-runs/1" && r.Method == http.MethodPatch:
			_, _ = w.Write([]byte(`{"id":1,"name":"owners","status":"completed","conclusion":"success"}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.String())
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	t.Setenv("GITHUB_API_URL", srv.URL)
	t.Setenv("GITHUB_GRAPHQL_URL", srv.URL+"/graphql")
	t.Setenv("GITHUB_TOKEN", "tok")
	t.Setenv("GITHUB_REPOSITORY", "o/r")

	evPath := filepath.Join(t.TempDir(), "sync.json")
	payload := `{"action":"synchronize","before":"oldsha","pull_request":{"number":42,"head":{"sha":"newsha"},"base":{"ref":"main"}}}`
	if err := os.WriteFile(evPath, []byte(payload), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errBuf bytes.Buffer
	err := run(context.Background(), []string{"owners-check", "--event-path=" + evPath, "--branches=main"}, &out, &errBuf)
	if err == nil {
		t.Fatal("expected joined error from failing primary PR #42 lookup")
	}
	if !strings.Contains(strings.Join(checkedSHAs, ","), "oldsha") || !strings.Contains(out.String(), "SHA oldsha: approved=true published=true") {
		t.Fatalf("expected before SHA oldsha evaluated despite primary error, checkedSHAs=%v out=%q", checkedSHAs, out.String())
	}
}
