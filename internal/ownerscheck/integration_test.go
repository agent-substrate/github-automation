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

package ownerscheck_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	gh "github.com/agent-substrate/github-automation/internal/github"
	"github.com/agent-substrate/github-automation/internal/ownerscheck"
)

func encodeContentsFile(content string) []byte {
	b, _ := json.Marshal(map[string]any{
		"type":     "file",
		"encoding": "base64",
		"content":  base64.StdEncoding.EncodeToString([]byte(content)),
	})
	return b
}

func TestOwnersCheckHTTPIntegration(t *testing.T) {
	var (
		createdChecks []gh.CheckRunRequest
		updatedChecks []gh.CheckRunRequest
	)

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
				"nodes":[{"number":42,"headRefOid":"head42"}]
			}}}}`))
		case r.URL.Path == "/repos/agent-substrate/substrate/git/matching-refs/heads/gh-readonly-queue/":
			_, _ = w.Write([]byte(`[]`))
		case r.URL.Path == "/repos/agent-substrate/substrate/pulls/42":
			_, _ = w.Write([]byte(`{
				"number":42,"state":"open","commits":2,"changed_files":2,
				"user":{"id":10,"login":"contrib","type":"User"},
				"base":{"ref":"main","sha":"stale000"},
				"head":{"ref":"feat","sha":"head42"}
			}`))
		case r.URL.Path == "/repos/agent-substrate/substrate/pulls/42/files":
			_, _ = w.Write([]byte(`[
				{"filename":"pkg/net/dial.go","status":"modified"},
				{"filename":"pkg/net/new.go","previous_filename":"pkg/net/old.go","status":"renamed"}
			]`))
		case r.URL.Path == "/repos/agent-substrate/substrate/git/ref/heads/main":
			_, _ = w.Write([]byte(`{"object":{"sha":"livemain999"}}`))
		case r.URL.Path == "/repos/agent-substrate/substrate/git/trees/livemain999":
			_, _ = w.Write([]byte(`{"truncated":false,"tree":[
				{"path":"OWNERS","type":"blob","mode":"100644"},
				{"path":"pkg/net/OWNERS","type":"blob","mode":"100644"},
				{"path":"README.md","type":"blob","mode":"100644"}
			]}`))
		case r.URL.Path == "/repos/agent-substrate/substrate/contents/OWNERS":
			if r.URL.Query().Get("ref") != "livemain999" {
				t.Errorf("expected OWNERS read from livemain999, got %q", r.URL.Query().Get("ref"))
			}
			_, _ = w.Write(encodeContentsFile("approvers:\n  - rootowner\n"))
		case r.URL.Path == "/repos/agent-substrate/substrate/contents/pkg/net/OWNERS":
			_, _ = w.Write(encodeContentsFile("approvers:\n  - netowner\n"))
		case r.URL.Path == "/repos/agent-substrate/substrate/pulls/42/reviews":
			_, _ = w.Write([]byte(`[
				{"id":1,"user":{"id":20,"login":"NetOwner","type":"User"},"state":"APPROVED","commit_id":"head42","submitted_at":"2026-12-09T01:00:00Z"}
			]`))
		case r.URL.Path == "/repos/agent-substrate/substrate/check-runs" && r.Method == http.MethodPost:
			var req gh.CheckRunRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("failed to decode check run body: %v", err)
			}
			createdChecks = append(createdChecks, req)
			_, _ = w.Write([]byte(`{"id":999,"name":"owners","status":"in_progress"}`))
		case r.URL.Path == "/repos/agent-substrate/substrate/check-runs/999" && r.Method == http.MethodPatch:
			var req gh.CheckRunRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("failed to decode check run patch body: %v", err)
			}
			updatedChecks = append(updatedChecks, req)
			_, _ = w.Write([]byte(`{"id":999,"name":"owners","status":"completed","conclusion":"success"}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.String())
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := gh.NewClient("tok", gh.WithBaseURL(srv.URL), gh.WithGraphQLURL(srv.URL+"/graphql"))
	res, err := ownerscheck.Run(context.Background(), client, ownerscheck.Options{
		Owner:   "agent-substrate",
		Repo:    "substrate",
		HeadSHA: "head42",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !res.Approved || !res.Published {
		t.Fatalf("expected approved and published result, got %+v", res)
	}
	if len(createdChecks) != 1 || createdChecks[0].Status != "queued" || createdChecks[0].HeadSHA != "head42" {
		t.Fatalf("expected single queued create on head42, got %+v", createdChecks)
	}
	if len(updatedChecks) != 1 {
		t.Fatalf("expected single patched check run, got %+v", updatedChecks)
	}
	createdCheck := updatedChecks[0]
	if createdCheck.Name != "owners" || createdCheck.Conclusion != "success" {
		t.Fatalf("unexpected check run payload: %+v", createdCheck)
	}
	if !strings.Contains(createdCheck.Output.Summary, "livemain999") || !strings.Contains(createdCheck.Output.Summary, "NetOwner") {
		t.Errorf("expected decision trace with live base SHA and reviewer, got:\n%s", createdCheck.Output.Summary)
	}
}
