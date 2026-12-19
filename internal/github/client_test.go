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

package github

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestPaginationAndCrossOriginGuard(t *testing.T) {
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
			t.Errorf("expected bearer token, got %q", got)
		}
		if r.URL.Path == "/repos/o/r/pulls/1/reviews" {
			if r.URL.Query().Get("page") == "2" {
				_ = json.NewEncoder(w).Encode([]Review{{ID: 2, State: "APPROVED"}})
				return
			}
			w.Header().Set("Link", fmt.Sprintf(`<%s/repos/o/r/pulls/1/reviews?per_page=100&page=2>; rel="next"`, srvURL))
			_ = json.NewEncoder(w).Encode([]Review{{ID: 1, State: "COMMENTED"}})
			return
		}
		if r.URL.Path == "/repos/o/r/pulls/2/reviews" {
			w.Header().Set("Link", `<https://evil.example/steal>; rel="next"`)
			_ = json.NewEncoder(w).Encode([]Review{{ID: 1}})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	srvURL = srv.URL

	c := NewClient("test-token", WithBaseURL(srv.URL))

	reviews, err := c.ListPullRequestReviews(context.Background(), "o", "r", 1)
	if err != nil {
		t.Fatalf("unexpected error listing reviews: %v", err)
	}
	if len(reviews) != 2 || reviews[0].ID != 1 || reviews[1].ID != 2 {
		t.Fatalf("expected 2 paginated reviews, got %+v", reviews)
	}

	if _, err := c.ListPullRequestReviews(context.Background(), "o", "r", 2); err == nil {
		t.Fatal("expected cross-origin Link header to fail")
	}
}

func TestListPullRequestFilesFailsClosedAtCap(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		files := make([]PullRequestFile, MaxPRFiles)
		for i := range files {
			files[i] = PullRequestFile{Filename: fmt.Sprintf("f%d.go", i)}
		}
		_ = json.NewEncoder(w).Encode(files)
	}))
	defer srv.Close()

	c := NewClient("tok", WithBaseURL(srv.URL))
	if _, err := c.ListPullRequestFiles(context.Background(), "o", "r", 42); err == nil {
		t.Fatal("expected error at 3000-file cap")
	}
}

func TestListOpenPullRequestsByHeadSHA(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			_, _ = w.Write([]byte(`{"data":{"repository":{"pullRequests":{
				"pageInfo":{"hasNextPage":true,"endCursor":"c1"},
				"nodes":[{"number":10,"headRefOid":"aaa"},{"number":11,"headRefOid":"target"}]
			}}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":{"repository":{"pullRequests":{
			"pageInfo":{"hasNextPage":false,"endCursor":""},
			"nodes":[{"number":12,"headRefOid":"TARGET"}]
		}}}}`))
	}))
	defer srv.Close()

	c := NewClient("tok", WithGraphQLURL(srv.URL))
	got, err := c.ListOpenPullRequestsByHeadSHA(context.Background(), "o", "r", "target")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []int{11, 12}
	if !slices.Equal(got, want) {
		t.Fatalf("expected PRs %v, but got %v", want, got)
	}
}

func TestGraphQLErrorsFail(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"errors":[{"message":"forbidden"}]}`))
	}))
	defer srv.Close()

	c := NewClient("tok", WithGraphQLURL(srv.URL))
	if err := c.EnqueuePullRequest(context.Background(), "PR_1", "sha1"); err == nil {
		t.Fatal("expected graphql error")
	}
}

func TestClientHardening(t *testing.T) {
	t.Run("rejects response body exceeding cap", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"message":"` + strings.Repeat("a", 64) + `"}`))
		}))
		defer srv.Close()

		c := NewClient("tok", WithBaseURL(srv.URL))
		c.maxResponseBody = 32
		if _, err := c.GetBranchHeadSHA(context.Background(), "o", "r", "main"); err == nil {
			t.Fatal("expected error when response exceeds maxResponseBody")
		}
	})

	t.Run("refuses cross-origin redirect", func(t *testing.T) {
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"object":{"sha":"abc"}}`))
		}))
		defer target.Close()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/other", http.StatusFound)
		}))
		defer srv.Close()

		c := NewClient("tok", WithBaseURL(srv.URL))
		if _, err := c.GetBranchHeadSHA(context.Background(), "o", "r", "main"); err == nil {
			t.Fatal("expected cross-origin redirect to fail")
		}
	})

	t.Run("validates endpoint scheme for non-loopback hosts", func(t *testing.T) {
		valid := []string{"https://api.github.com", "http://127.0.0.1:8080", "http://[::1]:8080", "http://localhost:9000"}
		for _, u := range valid {
			if err := ValidateEndpointURL(u); err != nil {
				t.Errorf("expected %q valid, got %v", u, err)
			}
		}
		invalid := []string{"http://api.github.com", "ftp://api.github.com", "https:///nohost", "http://example.com:443", "https://user:pass@api.github.com", "http://user@127.0.0.1:8080"}
		for _, u := range invalid {
			if err := ValidateEndpointURL(u); err == nil {
				t.Errorf("expected %q invalid", u)
			}
		}
		c := NewClient("tok", WithBaseURL("http://api.github.com"))
		if _, err := c.GetBranchHeadSHA(context.Background(), "o", "r", "main"); err == nil {
			t.Fatal("expected request to non-loopback http URL to fail")
		}
	})

	t.Run("retries GET and check-run POST/PATCH on 429/5xx, never other POSTs", func(t *testing.T) {
		getCalls := 0
		createCalls := 0
		updateCalls := 0
		cancelCalls := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet:
				getCalls++
				if getCalls == 1 {
					w.Header().Set("Retry-After", "1")
					w.WriteHeader(http.StatusTooManyRequests)
					return
				}
				if getCalls == 2 {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				_, _ = w.Write([]byte(`{"object":{"sha":"oksha"}}`))
			case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/check-runs":
				createCalls++
				var raw map[string]any
				if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
					t.Errorf("failed to decode create payload: %v", err)
				}
				if raw["details_url"] != "https://github.com/o/runner/actions/runs/1" {
					t.Errorf("CreateCheckRun should forward details_url, got %v", raw["details_url"])
				}
				if createCalls == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				_, _ = w.Write([]byte(`{"id":42,"name":"owners","status":"in_progress"}`))
			case r.Method == http.MethodPatch && r.URL.Path == "/repos/o/r/check-runs/42":
				updateCalls++
				var raw map[string]any
				if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
					t.Errorf("failed to decode patch payload: %v", err)
				}
				if _, hasHead := raw["head_sha"]; hasHead {
					t.Errorf("UpdateCheckRun should omit head_sha, got %v", raw)
				}
				if raw["started_at"] != "2026-12-10T08:00:00Z" {
					t.Errorf("UpdateCheckRun should forward started_at, got %v", raw["started_at"])
				}
				if raw["details_url"] != "https://github.com/o/runner/actions/runs/1" {
					t.Errorf("UpdateCheckRun should forward details_url, got %v", raw["details_url"])
				}
				if updateCalls == 1 {
					w.Header().Set("Retry-After", "1")
					w.WriteHeader(http.StatusTooManyRequests)
					return
				}
				_, _ = w.Write([]byte(`{"id":42,"name":"owners","status":"completed","conclusion":"success"}`))
			default:
				cancelCalls++
				w.WriteHeader(http.StatusInternalServerError)
			}
		}))
		defer srv.Close()

		var sleeps []time.Duration
		c := NewClient("tok", WithBaseURL(srv.URL))
		c.retryBaseDelay = 10 * time.Millisecond
		c.sleepFn = func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return nil
		}
		sha, err := c.GetBranchHeadSHA(context.Background(), "o", "r", "main")
		if err != nil || sha != "oksha" || getCalls != 3 {
			t.Fatalf("expected GET retry recovery, sha=%q calls=%d err=%v", sha, getCalls, err)
		}
		cr, err := c.CreateCheckRun(context.Background(), "o", "r", CheckRunRequest{Name: "owners", HeadSHA: "abc", DetailsURL: "https://github.com/o/runner/actions/runs/1", Status: "in_progress"})
		if err != nil || cr.ID != 42 || createCalls != 2 {
			t.Fatalf("expected CreateCheckRun retry recovery, cr=%+v calls=%d err=%v", cr, createCalls, err)
		}
		if _, err := c.UpdateCheckRun(context.Background(), "o", "r", 42, CheckRunRequest{Name: "owners", HeadSHA: "abc", DetailsURL: "https://github.com/o/runner/actions/runs/1", Status: "queued", StartedAt: "2026-12-10T08:00:00Z"}); err != nil || updateCalls != 2 {
			t.Fatalf("expected UpdateCheckRun retry recovery, calls=%d err=%v", updateCalls, err)
		}
		wantSleeps := []time.Duration{time.Second, 20 * time.Millisecond, 10 * time.Millisecond, time.Second}
		if !slices.Equal(sleeps, wantSleeps) {
			t.Fatalf("expected retry delays %v, got %v", wantSleeps, sleeps)
		}
		if err := c.CancelWorkflowRun(context.Background(), "o", "r", 99); err == nil {
			t.Fatal("expected CancelWorkflowRun 500 error")
		}
		if cancelCalls != 1 {
			t.Fatalf("expected non-check-run POST not to retry, got %d calls", cancelCalls)
		}
	})

	t.Run("rejects empty or null GraphQL data and nil repository", func(t *testing.T) {
		payloads := []string{`{}`, `{"data":null}`, `{"data":{"repository":null}}`}
		for _, body := range payloads {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(body))
			}))
			c := NewClient("tok", WithGraphQLURL(srv.URL))
			if _, err := c.ListOpenPullRequestsByHeadSHA(context.Background(), "o", "r", "abc"); err == nil {
				t.Errorf("ListOpenPullRequestsByHeadSHA accepted %s", body)
			}
			if _, err := c.ListOpenPullRequests(context.Background(), "o", "r", time.Time{}); err == nil {
				t.Errorf("ListOpenPullRequests accepted %s", body)
			}
			if _, err := c.ListMergeQueueEntries(context.Background(), "o", "r", "main"); err == nil {
				t.Errorf("ListMergeQueueEntries accepted %s", body)
			}
			srv.Close()
		}
	})

	t.Run("returns ErrNoMergeQueue when branch mergeQueue is null", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"data":{"repository":{"mergeQueue":null}}}`))
		}))
		defer srv.Close()

		c := NewClient("tok", WithGraphQLURL(srv.URL))
		_, err := c.ListMergeQueueEntries(context.Background(), "o", "r", "main")
		if !errors.Is(err, ErrNoMergeQueue) {
			t.Fatalf("expected ErrNoMergeQueue, got %v", err)
		}
	})

	t.Run("paginates check runs with filter=latest and app_id", func(t *testing.T) {
		var srvURL string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("filter") != "latest" {
				t.Errorf("expected filter=latest, got %q", r.URL.RawQuery)
			}
			if r.URL.Query().Get("app_id") != "777" {
				t.Errorf("expected app_id=777, got %q", r.URL.RawQuery)
			}
			if r.URL.Query().Get("page") == "2" {
				_, _ = w.Write([]byte(`{"check_runs":[{"id":2,"name":"owners"}]}`))
				return
			}
			w.Header().Set("Link", fmt.Sprintf(`<%s/repos/o/r/commits/abc/check-runs?per_page=100&filter=latest&check_name=owners&app_id=777&page=2>; rel="next"`, srvURL))
			_, _ = w.Write([]byte(`{"check_runs":[{"id":1,"name":"owners"}]}`))
		}))
		defer srv.Close()
		srvURL = srv.URL

		c := NewClient("tok", WithBaseURL(srv.URL))
		runs, err := c.ListCheckRunsForRef(context.Background(), "o", "r", "abc", "owners", 777)
		if err != nil || len(runs) != 2 {
			t.Fatalf("expected 2 check runs, got runs=%+v err=%v", runs, err)
		}
	})

	t.Run("paginates CompareCommits and GetCommitFiles", func(t *testing.T) {
		var srvURL string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/repos/o/r/compare/base...head":
				if r.URL.Query().Get("page") == "2" {
					_, _ = w.Write([]byte(`{"status":"ahead","total_commits":2,"commits":[{"sha":"c2","parents":[{"sha":"c1"}]}]}`))
					return
				}
				w.Header().Set("Link", fmt.Sprintf(`<%s/repos/o/r/compare/base...head?per_page=100&page=2>; rel="next"`, srvURL))
				_, _ = w.Write([]byte(`{"status":"ahead","total_commits":2,"commits":[{"sha":"c1","parents":[{"sha":"base"}]}]}`))
			case "/repos/o/r/commits/c1":
				if r.URL.Query().Get("page") == "2" {
					_, _ = w.Write([]byte(`{"files":[{"filename":"b.go"}]}`))
					return
				}
				w.Header().Set("Link", fmt.Sprintf(`<%s/repos/o/r/commits/c1?per_page=100&page=2>; rel="next"`, srvURL))
				_, _ = w.Write([]byte(`{"files":[{"filename":"a.go"}]}`))
			case "/repos/o/r/commits/missing":
				_, _ = w.Write([]byte(`{"sha":"missing"}`))
			case "/repos/o/r/commits/missing-page2":
				if r.URL.Query().Get("page") == "2" {
					_, _ = w.Write([]byte(`{"sha":"missing-page2"}`))
					return
				}
				w.Header().Set("Link", fmt.Sprintf(`<%s/repos/o/r/commits/missing-page2?per_page=100&page=2>; rel="next"`, srvURL))
				_, _ = w.Write([]byte(`{"files":[{"filename":"a.go"}]}`))
			case "/repos/o/r/git/trees/dirsha":
				if r.URL.RawQuery != "" {
					t.Errorf("expected non-recursive tree query, got %q", r.URL.RawQuery)
				}
				_, _ = w.Write([]byte(`{"truncated":false,"tree":[{"path":"OWNERS","type":"blob","mode":"100644","sha":"b1"}]}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()
		srvURL = srv.URL

		c := NewClient("tok", WithBaseURL(srv.URL))
		cmp, err := c.CompareCommits(context.Background(), "o", "r", "base", "head")
		if err != nil || len(cmp.Commits) != 2 || cmp.Commits[1].Parents[0].SHA != "c1" {
			t.Fatalf("unexpected comparison: cmp=%+v err=%v", cmp, err)
		}
		files, err := c.GetCommitFiles(context.Background(), "o", "r", "c1")
		if err != nil || len(files) != 2 {
			t.Fatalf("unexpected commit files: files=%+v err=%v", files, err)
		}
		if _, err := c.GetCommitFiles(context.Background(), "o", "r", "missing"); err == nil {
			t.Fatal("expected error when commit response omits files")
		}
		if _, err := c.GetCommitFiles(context.Background(), "o", "r", "missing-page2"); err == nil {
			t.Fatal("expected error when commit response omits files on page 2")
		}
		entries, _, err := c.ListTreeNonRecursive(context.Background(), "o", "r", "dirsha")
		if err != nil || len(entries) != 1 || entries[0].SHA != "b1" {
			t.Fatalf("unexpected non-recursive tree entries=%+v err=%v", entries, err)
		}
	})

	t.Run("GetFileRaw decodes regular file and rejects symlink or size mismatch", func(t *testing.T) {
		raw := "approvers:\n  - root\n"
		encoded := base64.StdEncoding.EncodeToString([]byte(raw))
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/repos/o/r/contents/OWNERS":
				_ = json.NewEncoder(w).Encode(map[string]any{"type": "file", "encoding": "base64", "size": len(raw), "content": encoded})
			case "/repos/o/r/contents/badsize/OWNERS":
				_ = json.NewEncoder(w).Encode(map[string]any{"type": "file", "encoding": "base64", "size": 99, "content": encoded})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"type": "symlink", "target": "other"})
			}
		}))
		defer srv.Close()

		c := NewClient("tok", WithBaseURL(srv.URL))
		got, err := c.GetFileRaw(context.Background(), "o", "r", "sha1", "OWNERS")
		if err != nil || string(got) != raw {
			t.Fatalf("unexpected file body %q err=%v", got, err)
		}
		if _, err := c.GetFileRaw(context.Background(), "o", "r", "sha1", "badsize/OWNERS"); err == nil {
			t.Fatal("expected size mismatch to fail")
		}
		if _, err := c.GetFileRaw(context.Background(), "o", "r", "sha1", "sub/OWNERS"); err == nil {
			t.Fatal("expected symlink contents entry to fail")
		}
	})

	t.Run("paginates ListMatchingRefs and calls RerunWorkflowRun", func(t *testing.T) {
		var (
			srvURL   string
			reranAll bool
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/repos/o/r/git/matching-refs/heads/gh-readonly-queue/":
				if r.URL.Query().Get("page") == "2" {
					_, _ = w.Write([]byte(`[{"ref":"refs/heads/gh-readonly-queue/release-1.0/pr-2","object":{"sha":"sha2"}}]`))
					return
				}
				w.Header().Set("Link", fmt.Sprintf(`<%s/repos/o/r/git/matching-refs/heads/gh-readonly-queue/?per_page=100&page=2>; rel="next"`, srvURL))
				_, _ = w.Write([]byte(`[{"ref":"refs/heads/gh-readonly-queue/main/pr-1","object":{"sha":"sha1"}}]`))
			case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/actions/runs/55/rerun":
				reranAll = true
				w.WriteHeader(http.StatusCreated)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()
		srvURL = srv.URL

		c := NewClient("tok", WithBaseURL(srv.URL))
		refs, err := c.ListMatchingRefs(context.Background(), "o", "r", "heads/gh-readonly-queue/")
		if err != nil || len(refs) != 2 || refs[1].Object.SHA != "sha2" {
			t.Fatalf("unexpected matching refs: refs=%+v err=%v", refs, err)
		}
		if err := c.RerunWorkflowRun(context.Background(), "o", "r", 55); err != nil || !reranAll {
			t.Fatalf("expected RerunWorkflowRun call, reranAll=%v err=%v", reranAll, err)
		}
	})

	t.Run("LatestBaseRefChangedAt decodes GraphQL timeline item and fails closed", func(t *testing.T) {
		wantTS := time.Date(2026, 12, 9, 2, 0, 0, 0, time.UTC)
		cases := []struct {
			name    string
			body    string
			want    time.Time
			wantErr bool
		}{
			{
				name: "zero events",
				body: `{"data":{"repository":{"pullRequest":{"timelineItems":{"nodes":[]}}}}}`,
			},
			{
				name: "one valid event",
				body: `{"data":{"repository":{"pullRequest":{"timelineItems":{"nodes":[{"__typename":"BaseRefChangedEvent","createdAt":"2026-12-09T02:00:00Z"}]}}}}}`,
				want: wantTS,
			},
			{
				name:    "null repository",
				body:    `{"data":{"repository":null}}`,
				wantErr: true,
			},
			{
				name:    "null pullRequest",
				body:    `{"data":{"repository":{"pullRequest":null}}}`,
				wantErr: true,
			},
			{
				name:    "null timelineItems",
				body:    `{"data":{"repository":{"pullRequest":{"timelineItems":null}}}}`,
				wantErr: true,
			},
			{
				name:    "null nodes",
				body:    `{"data":{"repository":{"pullRequest":{"timelineItems":{"nodes":null}}}}}`,
				wantErr: true,
			},
			{
				name:    "missing nodes",
				body:    `{"data":{"repository":{"pullRequest":{"timelineItems":{}}}}}`,
				wantErr: true,
			},
			{
				name:    "more than one node",
				body:    `{"data":{"repository":{"pullRequest":{"timelineItems":{"nodes":[{"__typename":"BaseRefChangedEvent","createdAt":"2026-12-09T01:00:00Z"},{"__typename":"BaseRefChangedEvent","createdAt":"2026-12-09T02:00:00Z"}]}}}}}`,
				wantErr: true,
			},
			{
				name:    "null node",
				body:    `{"data":{"repository":{"pullRequest":{"timelineItems":{"nodes":[null]}}}}}`,
				wantErr: true,
			},
			{
				name:    "unexpected typename",
				body:    `{"data":{"repository":{"pullRequest":{"timelineItems":{"nodes":[{"__typename":"LabeledEvent","createdAt":"2026-12-09T02:00:00Z"}]}}}}}`,
				wantErr: true,
			},
			{
				name:    "missing timestamp",
				body:    `{"data":{"repository":{"pullRequest":{"timelineItems":{"nodes":[{"__typename":"BaseRefChangedEvent","createdAt":""}]}}}}}`,
				wantErr: true,
			},
			{
				name:    "malformed timestamp",
				body:    `{"data":{"repository":{"pullRequest":{"timelineItems":{"nodes":[{"__typename":"BaseRefChangedEvent","createdAt":"not-rfc3339"}]}}}}}`,
				wantErr: true,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = w.Write([]byte(tc.body))
				}))
				defer srv.Close()
				c := NewClient("tok", WithGraphQLURL(srv.URL))
				got, err := c.LatestBaseRefChangedAt(context.Background(), "o", "r", 7)
				if tc.wantErr {
					if err == nil {
						t.Fatalf("expected error, got %v", got)
					}
					return
				}
				if err != nil || !got.Equal(tc.want) {
					t.Fatalf("got (%v, %v), want (%v, nil)", got, err, tc.want)
				}
			})
		}

		// ListHeadRefForcePushes paginates HeadRefForcePushedEvent with beforeCommit OIDs and fails closed
		fpPage := 0
		srvFP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fpPage++
			if fpPage == 1 {
				_, _ = w.Write([]byte(`{"data":{"repository":{"pullRequest":{"timelineItems":{"pageInfo":{"hasNextPage":true,"endCursor":"c1"},"nodes":[{"__typename":"HeadRefForcePushedEvent","createdAt":"2026-12-09T01:00:00Z","beforeCommit":{"oid":"deadbeef"}}]}}}}}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"repository":{"pullRequest":{"timelineItems":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[{"__typename":"HeadRefForcePushedEvent","createdAt":"2026-12-09T02:00:00Z","beforeCommit":null}]}}}}}`))
		}))
		defer srvFP.Close()
		cFP := NewClient("tok", WithGraphQLURL(srvFP.URL))
		gotFP, err := cFP.ListHeadRefForcePushes(context.Background(), "o", "r", 7)
		if err != nil || len(gotFP) != 2 || gotFP[0].BeforeCommitOID != "deadbeef" || !gotFP[1].CreatedAt.Equal(wantTS) || gotFP[1].BeforeCommitOID != "" {
			t.Fatalf("ListHeadRefForcePushes got (%+v, %v)", gotFP, err)
		}
		srvBadFP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"data":{"repository":{"pullRequest":{"timelineItems":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[{"__typename":"LabeledEvent","createdAt":"2026-12-09T02:00:00Z"}]}}}}}`))
		}))
		defer srvBadFP.Close()
		if _, err := NewClient("tok", WithGraphQLURL(srvBadFP.URL)).ListHeadRefForcePushes(context.Background(), "o", "r", 7); err == nil {
			t.Fatal("expected ListHeadRefForcePushes to fail closed on unexpected node typename")
		}
	})

	t.Run("retries GraphQLQuery, HTTP 403 with Retry-After, and transient transport errors", func(t *testing.T) {
		queryCalls := 0
		mutCalls := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Query string `json:"query"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if strings.HasPrefix(body.Query, "mutation") {
				mutCalls++
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusForbidden)
				return
			}
			queryCalls++
			if queryCalls == 1 {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte(`{"data":{"ok":true}}`))
		}))
		defer srv.Close()

		c := NewClient("tok", WithGraphQLURL(srv.URL))
		c.sleepFn = func(context.Context, time.Duration) error { return nil }
		var out struct {
			OK bool `json:"ok"`
		}
		if err := c.GraphQLQuery(context.Background(), "query { ok }", nil, &out); err != nil || !out.OK || queryCalls != 2 {
			t.Fatalf("expected GraphQLQuery retry on 403 Retry-After, out=%+v calls=%d err=%v", out, queryCalls, err)
		}
		if err := c.GraphQLMutation(context.Background(), "mutation { x }", nil, nil); err == nil || mutCalls != 1 {
			t.Fatalf("expected GraphQLMutation not to retry, calls=%d err=%v", mutCalls, err)
		}

		// secondary rate limits: 429 without Retry-After and Retry-After > maxRetryDelay must fail immediately
		for _, tc := range []struct {
			name       string
			status     int
			retryAfter string
		}{
			{name: "429 without Retry-After", status: http.StatusTooManyRequests},
			{name: "429 with long Retry-After", status: http.StatusTooManyRequests, retryAfter: "60"},
			{name: "403 with long Retry-After", status: http.StatusForbidden, retryAfter: "60"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				calls := 0
				sleepCalls := 0
				rlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls++
					if tc.retryAfter != "" {
						w.Header().Set("Retry-After", tc.retryAfter)
					}
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(`{"message":"You have exceeded a secondary rate limit"}`))
				}))
				defer rlSrv.Close()
				rlc := NewClient("tok", WithBaseURL(rlSrv.URL))
				rlc.sleepFn = func(context.Context, time.Duration) error {
					sleepCalls++
					return nil
				}
				_, err := rlc.GetBranchHeadSHA(context.Background(), "o", "r", "main")
				if err == nil || calls != 1 || sleepCalls != 0 {
					t.Fatalf("expected immediate failure without retry, calls=%d sleeps=%d err=%v", calls, sleepCalls, err)
				}
				if !IsTransientError(err) {
					t.Fatalf("expected rate-limit error to be classified transient, got %v", err)
				}
			})
		}

		if IsTransientError(&APIError{StatusCode: http.StatusForbidden, Message: "Resource not accessible by integration"}) {
			t.Fatal("permission 403 must not be classified transient")
		}
		if !IsTransientError(&GraphQLError{Types: []string{"RATE_LIMITED"}, Messages: []string{"API rate limit exceeded"}}) {
			t.Fatal("GraphQL RATE_LIMITED should be classified transient")
		}
		if IsTransientError(&GraphQLError{Types: []string{"FORBIDDEN"}, Messages: []string{"denied"}}) {
			t.Fatal("GraphQL FORBIDDEN must not be classified transient")
		}
		for _, nonTransient := range []error{
			&url.Error{Op: "Get", URL: "https://api.github.com", Err: fmt.Errorf("%w from https://api.github.com to https://evil.example", errCrossOriginRedirect)},
			&url.Error{Op: "Get", URL: "https://api.github.com", Err: x509.UnknownAuthorityError{}},
			&url.Error{Op: "Get", URL: "https://api.github.com", Err: context.Canceled},
			&url.Error{Op: "Get", URL: "https://api.github.com", Err: &net.DNSError{IsNotFound: true}},
		} {
			if IsTransientError(nonTransient) {
				t.Errorf("expected %v not to be classified transient", nonTransient)
			}
		}
		for _, transient := range []error{
			&url.Error{Op: "Get", URL: "https://api.github.com", Err: context.DeadlineExceeded},
			&url.Error{Op: "Get", URL: "https://api.github.com", Err: &net.OpError{Op: "read", Err: syscall.ECONNRESET}},
			&url.Error{Op: "Get", URL: "https://api.github.com", Err: &net.DNSError{IsTimeout: true}},
			&url.Error{Op: "Get", URL: "https://api.github.com", Err: &net.DNSError{IsTemporary: true}},
		} {
			if !IsTransientError(transient) {
				t.Errorf("expected %v to be classified transient", transient)
			}
		}

		transportCalls := 0
		rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			transportCalls++
			if transportCalls == 1 {
				return nil, errors.New("temporary reset")
			}
			return nil, context.DeadlineExceeded
		})
		tc := NewClient("tok", WithBaseURL("https://api.github.com"), WithHTTPClient(&http.Client{Transport: rt}))
		tc.sleepFn = func(context.Context, time.Duration) error { return nil }
		if _, err := tc.GetBranchHeadSHA(context.Background(), "o", "r", "main"); !errors.Is(err, context.DeadlineExceeded) || transportCalls != 2 {
			t.Fatalf("expected retry on transient error and stop on DeadlineExceeded, calls=%d err=%v", transportCalls, err)
		}

		// case-insensitive scheme/host accepted in sameOriginRedirect
		origin, _ := url.Parse("https://API.GitHub.com/a")
		next, _ := url.Parse("HTTPS://api.github.com/b")
		if err := sameOriginRedirect(&http.Request{URL: next}, []*http.Request{{URL: origin}}); err != nil {
			t.Fatalf("expected case-insensitive same-origin redirect allowed, got %v", err)
		}
	})

	t.Run("list installation and org repositories", func(t *testing.T) {
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.RequestURI() {
			case "/installation/repositories?per_page=100":
				w.Header().Set("Link", `<`+srv.URL+`/installation/repositories?page=2>; rel="next"`)
				_, _ = w.Write([]byte(`{"repositories":[{"id":1,"name":"alpha","owner":{"login":"My-Org"}},{"id":2,"name":"old","owner":{"login":"my-org"},"archived":true},{"id":3,"name":"foreign","owner":{"login":"other"}},{"id":6,"name":"secret","owner":{"login":"my-org"},"private":true}]}`))
			case "/installation/repositories?page=2":
				_, _ = w.Write([]byte(`{"repositories":[{"id":4,"name":"beta","owner":{"login":"my-org"}},{"id":5,"name":"off","owner":{"login":"my-org"},"disabled":true}]}`))
			case "/orgs/my-org/repos?type=public&per_page=100":
				_, _ = w.Write([]byte(`[{"id":1,"name":"alpha","owner":{"login":"my-org"}},{"id":2,"name":"old","owner":{"login":"my-org"},"archived":true},{"id":6,"name":"secret","owner":{"login":"my-org"},"private":true}]`))
			case "/repos/my-org/alpha":
				_, _ = w.Write([]byte(`{"id":1,"name":"alpha","owner":{"login":"my-org"},"private":false}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()
		c := NewClient("tok", WithBaseURL(srv.URL))
		inst, err := c.ListInstallationRepositories(context.Background(), "my-org")
		if err != nil || len(inst) != 2 || inst[0].Name != "alpha" || inst[1].Name != "beta" {
			t.Fatalf("unexpected installation repos: %+v err=%v", inst, err)
		}
		org, err := c.ListOrgRepositories(context.Background(), "my-org")
		if err != nil || len(org) != 1 || org[0].Name != "alpha" {
			t.Fatalf("unexpected org repos: %+v err=%v", org, err)
		}
		repo, err := c.GetRepository(context.Background(), "my-org", "alpha")
		if err != nil || repo.ID != 1 || repo.Name != "alpha" {
			t.Fatalf("unexpected repository metadata: %+v err=%v", repo, err)
		}
	})

	t.Run("tracks rate limit status, IsRateLimitError, and parses merge queue timestamps", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/repos/o/r":
				w.Header().Set("X-RateLimit-Resource", "core")
				w.Header().Set("X-RateLimit-Limit", "5000")
				w.Header().Set("X-RateLimit-Remaining", "4123")
				_, _ = w.Write([]byte(`{"id":1,"name":"r","owner":{"login":"o"}}`))
			case "/graphql":
				w.Header().Set("X-RateLimit-Resource", "graphql")
				w.Header().Set("X-RateLimit-Limit", "15000")
				w.Header().Set("X-RateLimit-Remaining", "3890")
				_, _ = w.Write([]byte(`{"data":{"repository":{"mergeQueue":{"entries":{"pageInfo":{"hasNextPage":false},"nodes":[{"position":1,"state":"AWAITING_CHECKS","enqueuedAt":"2026-12-14T10:00:00Z","headCommit":{"oid":"mg1","committedDate":"2026-12-14T10:02:00Z"},"baseCommit":{"oid":"base1"},"pullRequest":{"id":"PR_1","number":7,"headRefOid":"prhead1","state":"OPEN"}}]}}}}}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		c := NewClient("tok", WithBaseURL(srv.URL), WithGraphQLURL(srv.URL+"/graphql"))
		if st := c.RateLimitStatus(); st.CoreRemaining >= 0 || st.CoreLimit >= 0 || st.GraphQLRemaining >= 0 || st.GraphQLLimit >= 0 {
			t.Fatalf("expected unknown rate limits before any request, got %+v", st)
		}
		if _, err := c.GetRepository(context.Background(), "o", "r"); err != nil {
			t.Fatal(err)
		}
		entries, err := c.ListMergeQueueEntries(context.Background(), "o", "r", "main")
		if err != nil {
			t.Fatal(err)
		}
		st := c.RateLimitStatus()
		if st.CoreRemaining != 4123 || st.CoreLimit != 5000 || st.GraphQLRemaining != 3890 || st.GraphQLLimit != 15000 {
			t.Fatalf("unexpected rate limit status: %+v", st)
		}
		if len(entries) != 1 || entries[0].EnqueuedAt.IsZero() || entries[0].HeadCommitCommittedAt.IsZero() {
			t.Fatalf("expected parsed merge queue timestamps, got %+v", entries)
		}
		if !entries[0].HeadCommitCommittedAt.Equal(time.Date(2026, 12, 14, 10, 2, 0, 0, time.UTC)) {
			t.Fatalf("unexpected HeadCommitCommittedAt: %v", entries[0].HeadCommitCommittedAt)
		}
		if !IsRateLimitError(&APIError{StatusCode: http.StatusTooManyRequests}) {
			t.Error("expected 429 to be a rate-limit error")
		}
		if !IsRateLimitError(&APIError{StatusCode: http.StatusForbidden, RetryAfter: "60", Message: "secondary rate limit"}) {
			t.Error("expected 403 with Retry-After to be a rate-limit error")
		}
		if IsRateLimitError(&APIError{StatusCode: http.StatusForbidden, Message: "Resource not accessible by integration"}) {
			t.Error("plain 403 permission error must not be treated as rate-limit error")
		}
		if !IsRateLimitError(&GraphQLError{Types: []string{"RATE_LIMITED"}, Messages: []string{"API rate limit exceeded"}}) {
			t.Error("expected GraphQL RATE_LIMITED to be a rate-limit error")
		}
	})

	t.Run("lists, adds, and removes labels with URL escaping, 5xx retry, and 404 no-op", func(t *testing.T) {
		var (
			srv       *httptest.Server
			added     []string
			deleted   []string
			delete404 bool
			postCalls int
			delCalls  int
		)
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.RequestURI() == "/repos/o/r/labels?per_page=100":
				w.Header().Set("Link", `<`+srv.URL+`/repos/o/r/labels?per_page=100&page=2>; rel="next"`)
				_, _ = w.Write([]byte(`[{"name":"area/microVM"},{"name":"good first issue"}]`))
			case r.Method == http.MethodGet && r.URL.RequestURI() == "/repos/o/r/labels?per_page=100&page=2":
				_, _ = w.Write([]byte(`[{"name":"ready-for-pr"}]`))
			case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/issues/7/labels":
				postCalls++
				if postCalls == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				var payload struct {
					Labels []string `json:"labels"`
				}
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Errorf("decode add labels payload: %v", err)
				}
				added = append(added, payload.Labels...)
				_, _ = w.Write([]byte(`[]`))
			case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.EscapedPath(), "/repos/o/r/issues/7/labels/"):
				escaped := strings.TrimPrefix(r.URL.EscapedPath(), "/repos/o/r/issues/7/labels/")
				if escaped == "area%2FmicroVM" {
					delCalls++
					if delCalls == 1 {
						w.WriteHeader(http.StatusBadGateway)
						return
					}
				}
				deleted = append(deleted, escaped)
				if escaped == "absent" {
					delete404 = true
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(`{"message":"Label does not exist"}`))
					return
				}
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`[]`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		c := NewClient("tok", WithBaseURL(srv.URL))
		c.sleepFn = func(context.Context, time.Duration) error { return nil }
		labels, err := c.ListRepoLabels(context.Background(), "o", "r")
		if err != nil || len(labels) != 3 || labels[0].Name != "area/microVM" || labels[2].Name != "ready-for-pr" {
			t.Fatalf("unexpected ListRepoLabels: labels=%+v err=%v", labels, err)
		}
		if err := c.AddLabels(context.Background(), "o", "r", 7, nil); err != nil {
			t.Fatalf("empty AddLabels should be no-op: %v", err)
		}
		if err := c.AddLabels(context.Background(), "o", "r", 7, []string{"area/microVM", "good first issue"}); err != nil {
			t.Fatalf("AddLabels error: %v", err)
		}
		if postCalls != 2 || !slices.Equal(added, []string{"area/microVM", "good first issue"}) {
			t.Fatalf("unexpected added labels=%v postCalls=%d", added, postCalls)
		}
		for _, name := range []string{"area/microVM", "good first issue", "absent"} {
			if err := c.RemoveLabel(context.Background(), "o", "r", 7, name); err != nil {
				t.Fatalf("RemoveLabel(%q) error: %v", name, err)
			}
		}
		wantDeleted := []string{"area%2FmicroVM", "good%20first%20issue", "absent"}
		if delCalls != 2 || !slices.Equal(deleted, wantDeleted) || !delete404 {
			t.Fatalf("unexpected deleted escaped paths=%v want=%v delCalls=%d delete404=%v", deleted, wantDeleted, delCalls, delete404)
		}
	})

	t.Run("LatestLabelEventTimes reverse-paginates, tracks human vs bot, and fails closed", func(t *testing.T) {
		wantAny := time.Date(2026, 12, 16, 1, 17, 58, 0, time.UTC)
		wantHuman := time.Date(2026, 12, 16, 1, 16, 39, 0, time.UTC)
		page := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			page++
			if page == 1 {
				_, _ = w.Write([]byte(`{"data":{"repository":{"pullRequest":{"timelineItems":{"pageInfo":{"hasPreviousPage":true,"startCursor":"c1"},"nodes":[{"__typename":"LabeledEvent","createdAt":"2026-12-16T01:18:00Z","actor":{"__typename":"User"},"label":null},{"__typename":"UnlabeledEvent","createdAt":"2026-12-16T01:17:58Z","actor":{"__typename":"Bot"},"label":{"name":"do not merge"}}]}}}}}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"repository":{"pullRequest":{"timelineItems":{"pageInfo":{"hasPreviousPage":false,"startCursor":""},"nodes":[{"__typename":"LabeledEvent","createdAt":"2026-12-16T01:16:39Z","actor":{"__typename":"User"},"label":{"name":"DO NOT MERGE"}}]}}}}}`))
		}))
		defer srv.Close()

		c := NewClient("tok", WithGraphQLURL(srv.URL))
		got, err := c.LatestLabelEventTimes(context.Background(), "o", "r", 20, "DO NOT MERGE")
		if err != nil || !got.LatestAny.Equal(wantAny) || !got.LatestAnyLabeled.Equal(wantHuman) || !got.LatestHuman.Equal(wantHuman) || page != 2 {
			t.Fatalf("LatestLabelEventTimes got (%+v, %v) page=%d, want any=%v labeled=%v human=%v page=2", got, err, page, wantAny, wantHuman, wantHuman)
		}

		// zero matching events returns zero times
		srvEmpty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"data":{"repository":{"pullRequest":{"timelineItems":{"pageInfo":{"hasPreviousPage":false,"startCursor":""},"nodes":[]}}}}}`))
		}))
		defer srvEmpty.Close()
		if gotZero, err := NewClient("tok", WithGraphQLURL(srvEmpty.URL)).LatestLabelEventTimes(context.Background(), "o", "r", 20, "DO NOT MERGE"); err != nil || !gotZero.LatestAny.IsZero() || !gotZero.LatestAnyLabeled.IsZero() || !gotZero.LatestHuman.IsZero() {
			t.Fatalf("expected zero times for empty timeline, got (%+v, %v)", gotZero, err)
		}

		badBodies := []string{
			`{"data":{"repository":null}}`,
			`{"data":{"repository":{"pullRequest":null}}}`,
			`{"data":{"repository":{"pullRequest":{"timelineItems":null}}}}`,
			`{"data":{"repository":{"pullRequest":{"timelineItems":{"pageInfo":{"hasPreviousPage":false},"nodes":null}}}}}`,
			`{"data":{"repository":{"pullRequest":{"timelineItems":{"pageInfo":{"hasPreviousPage":false},"nodes":[null]}}}}}`,
			`{"data":{"repository":{"pullRequest":{"timelineItems":{"pageInfo":{"hasPreviousPage":false},"nodes":[{"__typename":"ClosedEvent","createdAt":"2026-12-16T01:17:58Z"}]}}}}}`,
			`{"data":{"repository":{"pullRequest":{"timelineItems":{"pageInfo":{"hasPreviousPage":false},"nodes":[{"__typename":"LabeledEvent","createdAt":""}]}}}}}`,
			`{"data":{"repository":{"pullRequest":{"timelineItems":{"pageInfo":{"hasPreviousPage":false},"nodes":[{"__typename":"LabeledEvent","createdAt":"bad-ts"}]}}}}}`,
			`{"data":{"repository":{"pullRequest":{"timelineItems":{"pageInfo":{"hasPreviousPage":true,"startCursor":""},"nodes":[]}}}}}`,
		}
		for _, body := range badBodies {
			srvBad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(body))
			}))
			if _, err := NewClient("tok", WithGraphQLURL(srvBad.URL)).LatestLabelEventTimes(context.Background(), "o", "r", 20, "DO NOT MERGE"); err == nil {
				t.Errorf("expected fail-closed error for %s", body)
			}
			srvBad.Close()
		}
	})

	t.Run("GetBlobsBySHA batches GraphQL blob reads, dedupes, chunks, and fails closed", func(t *testing.T) {
		var (
			calls      int
			batchSizes []int
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			var req struct {
				Query     string         `json:"query"`
				Variables map[string]any `json:"variables"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if req.Variables["owner"] != "o" || req.Variables["repo"] != "r" {
				http.Error(w, "unexpected owner/repo variables", http.StatusBadRequest)
				return
			}
			if !strings.Contains(req.Query, "query($owner: String!, $repo: String!") || !strings.Contains(req.Query, "repository(owner: $owner, name: $repo)") {
				http.Error(w, "malformed graphql query header", http.StatusBadRequest)
				return
			}
			n := len(req.Variables) - 2
			batchSizes = append(batchSizes, n)
			repoMap := make(map[string]any, n)
			for i := 0; i < n; i++ {
				k := fmt.Sprintf("b%d", i)
				decl := fmt.Sprintf("$%s: GitObjectID!", k)
				sel := fmt.Sprintf("%s: object(oid: $%s) { __typename ... on Blob { byteSize isBinary isTruncated text } }", k, k)
				if !strings.Contains(req.Query, decl) || !strings.Contains(req.Query, sel) {
					http.Error(w, "missing declaration or alias for "+k, http.StatusBadRequest)
					return
				}
				sha, ok := req.Variables[k].(string)
				if !ok {
					http.Error(w, "missing variable "+k, http.StatusBadRequest)
					return
				}
				switch sha {
				case "sha-bin":
					repoMap[k] = map[string]any{"__typename": "Blob", "byteSize": 4, "isBinary": true, "isTruncated": false, "text": nil}
				case "sha-trunc":
					repoMap[k] = map[string]any{"__typename": "Blob", "byteSize": 600000, "isBinary": false, "isTruncated": true, "text": "partial"}
				default:
					repoMap[k] = map[string]any{"__typename": "Blob", "byteSize": len("content:" + sha), "isBinary": false, "isTruncated": false, "text": "content:" + sha}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"repository": repoMap}})
		}))
		defer srv.Close()

		c := NewClient("tok", WithGraphQLURL(srv.URL))
		// Empty slice makes zero requests.
		empty, err := c.GetBlobsBySHA(context.Background(), "o", "r", nil)
		if err != nil || len(empty) != 0 || calls != 0 {
			t.Fatalf("expected empty result with 0 calls, got %v err=%v calls=%d", empty, err, calls)
		}

		// 55 unique SHAs + duplicates -> 2 GraphQL requests (50 + 5).
		shas := make([]string, 0, MaxGraphQLBlobBatch+7)
		shas = append(shas, "sha-bin", "sha-trunc", "sha-bin")
		for i := 0; i < MaxGraphQLBlobBatch+3; i++ {
			shas = append(shas, fmt.Sprintf("sha-%03d", i))
		}
		got, err := c.GetBlobsBySHA(context.Background(), "o", "r", shas)
		if err != nil {
			t.Fatalf("GetBlobsBySHA failed: %v", err)
		}
		if calls != 2 || len(batchSizes) != 2 || batchSizes[0] != MaxGraphQLBlobBatch || batchSizes[1] != 5 {
			t.Fatalf("expected 2 chunked GraphQL calls [50, 5], got calls=%d batchSizes=%v", calls, batchSizes)
		}
		if len(got) != MaxGraphQLBlobBatch+5 {
			t.Fatalf("expected %d blobs, got %d", MaxGraphQLBlobBatch+5, len(got))
		}
		if !got["sha-bin"].IsBinary || got["sha-bin"].HasText {
			t.Errorf("unexpected binary blob: %+v", got["sha-bin"])
		}
		if !got["sha-trunc"].IsTruncated || !got["sha-trunc"].HasText || got["sha-trunc"].ByteSize != 600000 {
			t.Errorf("unexpected truncated blob: %+v", got["sha-trunc"])
		}
		if got["sha-000"].Text != "content:sha-000" || !got["sha-000"].HasText {
			t.Errorf("unexpected text blob: %+v", got["sha-000"])
		}

		if _, err := c.GetBlobsBySHA(context.Background(), "o", "r", []string{""}); err == nil {
			t.Fatal("expected empty sha to fail")
		}

		badBodies := []string{
			`{"data":{"repository":null}}`,
			`{"data":{"repository":{}}}`,
			`{"data":{"repository":{"b0":null}}}`,
			`{"data":{"repository":{"b0":{"__typename":"Tree"}}}}`,
			`{"data":{"repository":{"b0":{"__typename":"Blob","byteSize":-1,"isBinary":false,"isTruncated":false,"text":""}}}}`,
		}
		for _, body := range badBodies {
			srvBad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(body))
			}))
			if _, err := NewClient("tok", WithGraphQLURL(srvBad.URL)).GetBlobsBySHA(context.Background(), "o", "r", []string{"sha-1"}); err == nil {
				t.Errorf("expected fail-closed error for %s", body)
			}
			srvBad.Close()
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }
