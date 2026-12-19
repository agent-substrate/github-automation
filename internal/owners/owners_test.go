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

package owners

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	gh "github.com/agent-substrate/github-automation/internal/github"
)

func TestParse(t *testing.T) {
	tests := []struct {
		name      string
		yaml      string
		approvers []string
		reviewers []string
		noParent  bool
		wantErr   bool
	}{
		{
			name:      "basic case insensitive and deduped",
			yaml:      "approvers:\n  - BenTheElder\n  - thockin\n  - bentheelder\nreviewers:\n  - Alice\n",
			approvers: []string{"bentheelder", "thockin"},
			reviewers: []string{"alice"},
		},
		{
			name:      "no_parent_owners option",
			yaml:      "options:\n  no_parent_owners: true\napprovers:\n  - area-owner\n",
			approvers: []string{"area-owner"},
			noParent:  true,
		},
		{
			name:      "doc markers inline comments quoted handles and indent zero lists",
			yaml:      "# header\n--- # start\napprovers: # root\n- \"BenTheElder\" # lead\n- 'Alice'\nreviewers: [Bob, \"Carol\"] # inline\noptions: {}\n... # end\n# trailing comment\n",
			approvers: []string{"alice", "bentheelder"},
			reviewers: []string{"bob", "carol"},
		},
		{
			name:      "crlf line endings and empty flow lists",
			yaml:      "approvers:\r\n  - alice\r\nreviewers: []\r\noptions:\r\n  no_parent_owners: false # explicit\r\n",
			approvers: []string{"alice"},
		},
		{
			name: "empty comments only",
			yaml: "# nothing here\n",
		},
		{
			name:    "unknown field fails closed",
			yaml:    "approver:\n  - BenTheElder\n",
			wantErr: true,
		},
		{
			name:    "filters unsupported fails closed",
			yaml:    "filters:\n  \".*\":\n    approvers:\n      - alice\n",
			wantErr: true,
		},
		{
			name:    "github team rejected",
			yaml:    "approvers:\n  - agent-substrate/maintainers\n",
			wantErr: true,
		},
		{
			name:    "at mention rejected",
			yaml:    "approvers:\n  - @BenTheElder\n",
			wantErr: true,
		},
		{
			name:    "bot handle rejected",
			yaml:    "approvers:\n  - dependabot[bot]\n",
			wantErr: true,
		},
		{
			name:    "double hyphen rejected",
			yaml:    "approvers:\n  - foo--bar\n",
			wantErr: true,
		},
		{
			name:    "multi document yaml rejected",
			yaml:    "approvers:\n  - alice\n---\napprovers:\n  - bob\n",
			wantErr: true,
		},
		{
			name:    "second leading doc marker rejected",
			yaml:    "---\n---\napprovers:\n  - alice\n",
			wantErr: true,
		},
		{
			name:    "content after doc end marker rejected",
			yaml:    "approvers:\n  - alice\n...\nreviewers:\n  - bob\n",
			wantErr: true,
		},
		{
			name:    "duplicate top-level key rejected",
			yaml:    "approvers:\n  - alice\napprovers:\n  - bob\n",
			wantErr: true,
		},
		{
			name:    "duplicate option rejected",
			yaml:    "options:\n  no_parent_owners: false\n  no_parent_owners: true\napprovers:\n  - alice\n",
			wantErr: true,
		},
		{
			name:    "unknown option rejected",
			yaml:    "options:\n  ignore_dirs: true\napprovers:\n  - alice\n",
			wantErr: true,
		},
		{
			name:    "yaml 1.1 boolean rejected",
			yaml:    "options:\n  no_parent_owners: yes\napprovers:\n  - alice\n",
			wantErr: true,
		},
		{
			name:    "yaml anchor rejected",
			yaml:    "approvers: &a\n  - alice\nreviewers: *a\n",
			wantErr: true,
		},
		{
			name:    "tab indentation rejected",
			yaml:    "approvers:\n\t- alice\n",
			wantErr: true,
		},
		{
			name:    "inconsistent list indentation rejected",
			yaml:    "approvers:\n  - alice\n    - bob\n",
			wantErr: true,
		},
		{
			name:    "block items after flow list rejected",
			yaml:    "approvers: [alice]\n  - bob\n",
			wantErr: true,
		},
		{
			name:    "trailing comma in flow list rejected",
			yaml:    "approvers: [alice,]\n",
			wantErr: true,
		},
		{
			name:    "unterminated quote rejected",
			yaml:    "approvers:\n  - \"alice\n",
			wantErr: true,
		},
		{
			name:    "trailing text after quoted handle rejected",
			yaml:    "approvers:\n  - \"alice\"bob\n",
			wantErr: true,
		},
		{
			name:    "nul byte rejected",
			yaml:    "approvers:\n  - alice\x00\n",
			wantErr: true,
		},
		{
			name:    "bare cr rejected",
			yaml:    "approvers:\r  - alice\r",
			wantErr: true,
		},
		{
			name:    "vertical tab around no_parent_owners rejected",
			yaml:    "options:\n  no_parent_owners: \vtrue\napprovers:\n  - alice\n",
			wantErr: true,
		},
		{
			name:    "nbsp around no_parent_owners rejected",
			yaml:    "options:\n  no_parent_owners: true\u00a0\napprovers:\n  - alice\n",
			wantErr: true,
		},
		{
			name:    "escape control char in comment rejected",
			yaml:    "# ok\x1b[31m\napprovers:\n  - alice\n",
			wantErr: true,
		},
		{
			name:    "bidi override in comment rejected",
			yaml:    "# \u202ecomment\napprovers:\n  - alice\n",
			wantErr: true,
		},
		{
			name:    "unicode line separator in comment rejected",
			yaml:    "options: # x\u2028  no_parent_owners: true\napprovers:\n  - alice\n",
			wantErr: true,
		},
		{
			name:    "unicode paragraph separator in comment rejected",
			yaml:    "# \u2029approvers:\napprovers:\n  - alice\n",
			wantErr: true,
		},
		{
			name:    "tab after dash rejected",
			yaml:    "approvers:\n  -\talice\n",
			wantErr: true,
		},
		{
			name:    "unquoted null handle rejected",
			yaml:    "approvers:\n  - null\n",
			wantErr: true,
		},
		{
			name:    "unquoted Null in flow list rejected",
			yaml:    "approvers: [alice, Null]\n",
			wantErr: true,
		},
		{
			name:    "no_parent_owners without approvers rejected",
			yaml:    "options:\n  no_parent_owners: true\nreviewers:\n  - alice\n",
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Parse([]byte(tc.yaml))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error parsing OWNERS, got %+v", cfg)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error parsing OWNERS: %v", err)
			}
			if !slices.Equal(cfg.Approvers, tc.approvers) {
				t.Errorf("expected approvers %v, but got %v", tc.approvers, cfg.Approvers)
			}
			if !slices.Equal(cfg.Reviewers, tc.reviewers) {
				t.Errorf("expected reviewers %v, but got %v", tc.reviewers, cfg.Reviewers)
			}
			if cfg.Options.NoParentOwners != tc.noParent {
				t.Errorf("expected no_parent_owners %v, but got %v", tc.noParent, cfg.Options.NoParentOwners)
			}
		})
	}
}

func TestTreeApproversForPath(t *testing.T) {
	tree, err := NewTree(map[string][]byte{
		"OWNERS":                      []byte("approvers:\n  - RootA\n  - RootB\nreviewers:\n  - RevRoot\n"),
		"pkg/net/OWNERS":              []byte("approvers:\n  - NetOwner\nreviewers:\n  - NetRev\n"),
		"plugins/isolated/OWNERS":     []byte("options:\n  no_parent_owners: true\napprovers:\n  - PlugOwner\n"),
		"plugins/isolated/sub/OWNERS": []byte("approvers:\n  - SubOwner\n"),
	})
	if err != nil {
		t.Fatalf("failed to build tree: %v", err)
	}

	tests := []struct {
		file string
		want []string
	}{
		{file: "README.md", want: []string{"roota", "rootb"}},
		{file: "pkg/net/dial.go", want: []string{"netowner", "roota", "rootb"}},
		{file: "pkg/net/sub/foo.go", want: []string{"netowner", "roota", "rootb"}},
		{file: "plugins/isolated/main.go", want: []string{"plugowner"}},
		{file: "plugins/isolated/sub/a.go", want: []string{"plugowner", "subowner"}},
		// root OWNERS, OWNERS_ALIASES, and non-terminal OWNERS directory segments require root OWNERS only
		{file: "OWNERS", want: []string{"roota", "rootb"}},
		{file: "pkg/net/OWNERS/file.go", want: []string{"roota", "rootb"}},
		{file: "OWNERS_ALIASES", want: []string{"roota", "rootb"}},
		{file: "OWNERS_ALIASES/file.go", want: []string{"roota", "rootb"}},
		// subdirectory OWNERS follow directory ownership and keep root approvers eligible even under no_parent_owners
		{file: "pkg/net/OWNERS", want: []string{"netowner", "roota", "rootb"}},
		{file: "pkg/net/sub/OWNERS", want: []string{"netowner", "roota", "rootb"}},
		{file: "plugins/isolated/OWNERS", want: []string{"plugowner", "roota", "rootb"}},
		{file: "plugins/isolated/sub/OWNERS", want: []string{"plugowner", "roota", "rootb", "subowner"}},
		// all paths under .github (including .github/OWNERS) always require root OWNERS only
		{file: ".github/OWNERS", want: []string{"roota", "rootb"}},
		{file: ".github/workflows/OWNERS", want: []string{"roota", "rootb"}},
		{file: ".github/workflows/pr.yaml", want: []string{"roota", "rootb"}},
		{file: ".github/CODEOWNERS", want: []string{"roota", "rootb"}},
		{file: ".github/actions/build/action.yaml", want: []string{"roota", "rootb"}},
		// non-canonical paths fail closed
		{file: "/.github/workflows/sub/ci.yaml", want: nil},
		{file: `.github\workflows\..\..\pkg\net\dial.go`, want: nil},
		{file: "pkg/net/../api/foo.go", want: nil},
	}

	for _, tc := range tests {
		t.Run(tc.file, func(t *testing.T) {
			got := tree.ApproversForPath(tc.file)
			if !slices.Equal(got, tc.want) {
				t.Errorf("ApproversForPath(%q): expected %v, but got %v", tc.file, tc.want, got)
			}
		})
	}

	if !tree.IsRootApprover("ROOTA") {
		t.Error("expected ROOTA to match root approver case-insensitively")
	}
	if tree.IsRootApprover("netowner") {
		t.Error("expected netowner not to be root approver")
	}
	if !tree.IsAnyApprover("ROOTA") {
		t.Error("expected ROOTA to match IsAnyApprover")
	}
	if !tree.IsAnyApprover("NETOWNER") {
		t.Error("expected NETOWNER to match IsAnyApprover")
	}
	if tree.IsAnyApprover("netrev") {
		t.Error("expected reviewer-only netrev not to match IsAnyApprover")
	}
	if tree.IsAnyApprover("outsider") {
		t.Error("expected outsider not to match IsAnyApprover")
	}
	if !tree.IsAnyMember("netrev") {
		t.Error("expected netrev to be recognized as member")
	}
	if tree.IsAnyMember("outsider") {
		t.Error("expected outsider not to be recognized as member")
	}
}

func TestIsOwnersPath(t *testing.T) {
	tests := []struct {
		file string
		want bool
	}{
		{file: "OWNERS", want: true},
		{file: "pkg/net/OWNERS", want: true},
		{file: ".github/OWNERS", want: true},
		{file: ".github/workflows/OWNERS", want: true},
		{file: "vendor/OWNERS", want: true},
		{file: "pkg/vendor/OWNERS", want: true},
		{file: "OWNERS_ALIASES", want: true},
		{file: "OWNERS_ALIASES/foo", want: true},
		{file: "OWNERS/foo.go", want: true},
		{file: "pkg/net/OWNERS/foo.go", want: true},
		// ignored vendored OWNERS paths are treated as normal code
		{file: "vendor/k8s.io/client-go/OWNERS", want: false},
		{file: "pkg/vendor/k8s.io/OWNERS", want: false},
		{file: "vendor/k8s.io/OWNERS/foo.go", want: false},
		{file: "node_modules/pkg/OWNERS", want: false},
		{file: "web/node_modules/pkg/OWNERS/foo.js", want: false},
		// normal paths (including .github workflows) are not OWNERS files
		{file: "README.md", want: false},
		{file: "pkg/net/dial.go", want: false},
		{file: ".github/workflows/ci.yaml", want: false},
		{file: ".github/CODEOWNERS", want: false},
		{file: "pkg/net/owners", want: false},
		// non-canonical paths fail closed
		{file: "", want: true},
		{file: "/OWNERS", want: true},
		{file: "pkg/../OWNERS", want: true},
		{file: `pkg\OWNERS`, want: true},
	}

	for _, tc := range tests {
		t.Run(tc.file, func(t *testing.T) {
			if got := IsOwnersPath(tc.file); got != tc.want {
				t.Errorf("IsOwnersPath(%q) = %v, want %v", tc.file, got, tc.want)
			}
		})
	}
}

func TestNewTreeRequiresRootApprovers(t *testing.T) {
	if _, err := NewTree(map[string][]byte{}); err == nil {
		t.Fatal("expected error when root OWNERS is missing")
	}
	if _, err := NewTree(map[string][]byte{"OWNERS": []byte("reviewers:\n  - alice\n")}); err == nil {
		t.Fatal("expected error when root OWNERS has no approvers")
	}
}

var errFakeNotFound = errors.New("not found")

type fakeRepoReader struct {
	sha       string
	entries   []gh.TreeEntry
	dirTrees  map[string][]gh.TreeEntry
	truncated bool
	files     map[string][]byte
	readPaths []string
}

func (f *fakeRepoReader) GetBranchHeadSHA(context.Context, string, string, string) (string, error) {
	return f.sha, nil
}

func (f *fakeRepoReader) ListTree(context.Context, string, string, string) ([]gh.TreeEntry, bool, error) {
	return f.entries, f.truncated, nil
}

func (f *fakeRepoReader) ListTreeNonRecursive(_ context.Context, _, _, treeSHA string) ([]gh.TreeEntry, bool, error) {
	entries, ok := f.dirTrees[treeSHA]
	if !ok {
		return nil, false, errFakeNotFound
	}
	return entries, false, nil
}

func (f *fakeRepoReader) GetFileRaw(_ context.Context, _, _, _, filePath string) ([]byte, error) {
	f.readPaths = append(f.readPaths, filePath)
	b, ok := f.files[filePath]
	if !ok {
		return nil, errFakeNotFound
	}
	return b, nil
}

func (f *fakeRepoReader) IsNotFound(err error) bool {
	return errors.Is(err, errFakeNotFound)
}

func TestLoadFromBranchTruncatedFallback(t *testing.T) {
	r := &fakeRepoReader{
		sha:       "abc123",
		truncated: true,
		dirTrees: map[string][]gh.TreeEntry{
			"abc123": {
				{Path: "OWNERS", Type: "blob", Mode: "100644", SHA: "b-root"},
				{Path: "a", Type: "tree", Mode: "040000", SHA: "t-a"},
				{Path: "sym", Type: "tree", Mode: "040000", SHA: "t-sym"},
			},
			"t-a": {
				{Path: "b", Type: "tree", Mode: "040000", SHA: "t-b"},
			},
			"t-b": {
				{Path: "OWNERS", Type: "blob", Mode: "100644", SHA: "b-ab"},
			},
			"t-sym": {
				{Path: "OWNERS", Type: "blob", Mode: "120000", SHA: "b-sym"},
			},
		},
		files: map[string][]byte{
			"OWNERS":     []byte("approvers:\n  - root\n"),
			"a/b/OWNERS": []byte("approvers:\n  - sub\n"),
		},
	}

	// truncated with no changedPaths must fail closed
	if _, _, err := LoadFromBranch(context.Background(), r, "o", "r", "main", nil); err == nil {
		t.Fatal("expected error on truncated tree without changedPaths")
	}

	// truncated with changedPaths walks non-recursive trees and verifies mode 100644
	sha, tree, err := LoadFromBranch(context.Background(), r, "o", "r", "main", []string{"a/b/c/file.go"})
	if err != nil {
		t.Fatalf("unexpected error loading truncated tree: %v", err)
	}
	if sha != "abc123" {
		t.Errorf("expected sha abc123, but got %q", sha)
	}
	got := tree.ApproversForPath("a/b/c/file.go")
	want := []string{"root", "sub"}
	if !slices.Equal(got, want) {
		t.Errorf("expected %v, but got %v", want, got)
	}

	// truncated tree rejects symlink OWNERS on an ancestor path
	if _, _, err := LoadFromBranch(context.Background(), r, "o", "r", "main", []string{"sym/file.go"}); err == nil {
		t.Fatal("expected symlink OWNERS in truncated tree to fail closed")
	}
}

func TestCleanPathStrict(t *testing.T) {
	invalid := []string{
		"",
		"a\x00b",
		`a\b`,
		`.github\..\pkg\net\a.go`,
		"/a/b",
		"a/b/",
		"a//b",
		".",
		"./a",
		"a/./b",
		"..",
		"../a",
		"a/../b",
	}
	for _, p := range invalid {
		if _, err := CleanPath(p); err == nil {
			t.Errorf("expected CleanPath(%q) to fail", p)
		}
		if !IsRootOnlyPath(p) {
			t.Errorf("expected IsRootOnlyPath(%q) to fail closed to true", p)
		}
	}
	for _, p := range []string{"OWNERS", "README.md", "pkg/net/dial.go", ".github/dependabot.yml"} {
		got, err := CleanPath(p)
		if err != nil || got != p {
			t.Errorf("CleanPath(%q) = (%q, %v)", p, got, err)
		}
	}
}

func TestLoadFromBranchModeAndAncestorScoping(t *testing.T) {
	t.Run("rejects non-100644 candidate OWNERS and skips directories named OWNERS and unrelated paths", func(t *testing.T) {
		for _, mode := range []string{"120000", "160000", "100755", ""} {
			r := &fakeRepoReader{
				sha: "abc",
				entries: []gh.TreeEntry{
					{Path: "OWNERS", Type: "blob", Mode: "100644"},
					{Path: "sub/OWNERS", Type: "blob", Mode: mode},
				},
				files: map[string][]byte{
					"OWNERS":     []byte("approvers:\n  - root\n"),
					"sub/OWNERS": []byte("approvers:\n  - sub\n"),
				},
			}
			if _, _, err := LoadFromBranch(context.Background(), r, "o", "r", "main", []string{"sub/file.go"}); err == nil {
				t.Errorf("expected mode %q on ancestor candidate to be rejected", mode)
			}
			if _, _, err := LoadFromBranch(context.Background(), r, "o", "r", "main", []string{"other/file.go"}); err != nil {
				t.Errorf("expected mode %q outside ancestor candidates not to block unrelated path, got %v", mode, err)
			}
			if _, _, err := LoadFromBranch(context.Background(), r, "o", "r", "main", nil); err == nil {
				t.Errorf("expected mode %q to be rejected on full-tree load", mode)
			}
		}

		// directory named OWNERS (type tree, mode 040000) does not fail loading
		r := &fakeRepoReader{
			sha: "abc",
			entries: []gh.TreeEntry{
				{Path: "OWNERS", Type: "blob", Mode: "100644"},
				{Path: "pkg/OWNERS", Type: "tree", Mode: "040000"},
			},
			files: map[string][]byte{
				"OWNERS": []byte("approvers:\n  - root\n"),
			},
		}
		if _, _, err := LoadFromBranch(context.Background(), r, "o", "r", "main", []string{"pkg/file.go"}); err != nil {
			t.Fatalf("expected directory named OWNERS to be skipped, got %v", err)
		}
		if _, _, err := LoadFromBranch(context.Background(), r, "o", "r", "main", nil); err != nil {
			t.Fatalf("expected directory named OWNERS to be skipped on full load, got %v", err)
		}
	})

	t.Run("loads only ancestor OWNERS when changedPaths is non-empty", func(t *testing.T) {
		r := &fakeRepoReader{
			sha: "abc",
			entries: []gh.TreeEntry{
				{Path: "OWNERS", Type: "blob", Mode: "100644"},
				{Path: "pkg/net/OWNERS", Type: "blob", Mode: "100644"},
				{Path: "other/broken/OWNERS", Type: "blob", Mode: "100644"},
			},
			files: map[string][]byte{
				"OWNERS":              []byte("approvers:\n  - root\n"),
				"pkg/net/OWNERS":      []byte("approvers:\n  - netowner\n"),
				"other/broken/OWNERS": []byte("unknown_field: [1, 2]\n"),
			},
		}
		_, tree, err := LoadFromBranch(context.Background(), r, "o", "r", "main", []string{"pkg/net/dial.go"})
		if err != nil {
			t.Fatalf("unexpected error with unrelated broken OWNERS: %v", err)
		}
		if want := []string{"OWNERS", "pkg/net/OWNERS"}; !slices.Equal(r.readPaths, want) {
			t.Errorf("expected readPaths %v, got %v", want, r.readPaths)
		}
		if got, want := tree.ApproversForPath("pkg/net/dial.go"), []string{"netowner", "root"}; !slices.Equal(got, want) {
			t.Errorf("expected approvers %v, got %v", want, got)
		}
		if _, _, err := LoadFromBranch(context.Background(), r, "o", "r", "main", []string{"other/broken/file.go"}); err == nil {
			t.Fatal("expected error when ancestor OWNERS for changed path is invalid")
		}
	})

	t.Run("ignores vendored OWNERS under vendor subdirs and node_modules while honoring vendor/OWNERS", func(t *testing.T) {
		r := &fakeRepoReader{
			sha: "abc",
			entries: []gh.TreeEntry{
				{Path: "OWNERS", Type: "blob", Mode: "100644"},
				{Path: "vendor/OWNERS", Type: "blob", Mode: "100644"},
				{Path: "vendor/k8s.io/client-go/OWNERS", Type: "blob", Mode: "100644"},
				{Path: "vendor/k8s.io/symlink/OWNERS", Type: "blob", Mode: "120000"},
				{Path: "tools/foo/vendor/dep/OWNERS", Type: "blob", Mode: "100644"},
				{Path: "node_modules/OWNERS", Type: "blob", Mode: "100644"},
				{Path: "web/node_modules/pkg/OWNERS", Type: "blob", Mode: "120000"},
			},
			files: map[string][]byte{
				"OWNERS":                         []byte("approvers:\n  - root\n"),
				"vendor/OWNERS":                  []byte("approvers:\n  - depowner\n"),
				"vendor/k8s.io/client-go/OWNERS": []byte("approvers:\n  - upstream\nlabels:\n  - sig/api\n"),
				"tools/foo/vendor/dep/OWNERS":    []byte("filters:\n  .*:\n    approvers:\n      - old\n"),
				"node_modules/OWNERS":            []byte("unknown_field: true\n"),
			},
		}
		// full load skips vendor subdirs and node_modules (even invalid YAML or symlinks)
		_, fullTree, err := LoadFromBranch(context.Background(), r, "o", "r", "main", nil)
		if err != nil {
			t.Fatalf("expected full load to ignore vendored OWNERS, got %v", err)
		}
		if want := []string{"OWNERS", "vendor/OWNERS"}; !slices.Equal(r.readPaths, want) {
			t.Fatalf("expected readPaths %v, got %v", want, r.readPaths)
		}
		if fullTree.IsAnyMember("upstream") {
			t.Fatal("vendored OWNERS member should not be loaded")
		}
		if got, want := fullTree.ApproversForPath("vendor/k8s.io/client-go/rest.go"), []string{"depowner", "root"}; !slices.Equal(got, want) {
			t.Fatalf("expected vendor file to inherit vendor/OWNERS + root, got %v", got)
		}
		if got, want := fullTree.ApproversForPath("web/node_modules/pkg/index.js"), []string{"root"}; !slices.Equal(got, want) {
			t.Fatalf("expected node_modules file to inherit root, got %v", got)
		}

		// changedPaths load skips vendored ancestor OWNERS
		r.readPaths = nil
		_, scopedTree, err := LoadFromBranch(context.Background(), r, "o", "r", "main", []string{
			"vendor/k8s.io/client-go/rest.go",
			"web/node_modules/pkg/index.js",
		})
		if err != nil {
			t.Fatalf("expected scoped load to ignore vendored OWNERS, got %v", err)
		}
		if want := []string{"OWNERS", "vendor/OWNERS"}; !slices.Equal(r.readPaths, want) {
			t.Fatalf("expected scoped readPaths %v, got %v", want, r.readPaths)
		}
		if got, want := scopedTree.ApproversForPath("vendor/k8s.io/client-go/OWNERS"), []string{"depowner", "root"}; !slices.Equal(got, want) {
			t.Fatalf("expected vendored OWNERS file edit not to force root-only escalation, got %v", got)
		}

		// root escalation still protects root OWNERS, non-terminal OWNERS directory segments, and .github/**
		for _, rootOnly := range []string{
			"OWNERS",
			"vendor/OWNERS/foo",
			"pkg/vendor/OWNERS/foo",
			"pkg/OWNERS/node_modules/x",
			"OWNERS/vendor/foo/x",
			".github/OWNERS",
			".github/vendor/pkg/OWNERS",
		} {
			if !IsRootOnlyPath(rootOnly) {
				t.Errorf("expected %q to remain root-only", rootOnly)
			}
		}
		// active subdirectory OWNERS and ignored vendored OWNERS paths are not root-only
		for _, notRootOnly := range []string{
			"vendor/OWNERS",
			"pkg/vendor/OWNERS",
			"vendor/k8s.io/client-go/OWNERS",
			"vendor/k8s.io/OWNERS/sub/file.go",
			"pkg/vendor/dep/OWNERS",
			"web/node_modules/pkg/OWNERS",
			"node_modules/OWNERS",
		} {
			if IsRootOnlyPath(notRootOnly) {
				t.Errorf("expected %q not to be root-only", notRootOnly)
			}
		}

		// LoadFromLocalDir applies the same vendor/<subdir> and node_modules skips
		// and does not skip when rootDir itself is named node_modules
		dir := filepath.Join(t.TempDir(), "node_modules")
		write := func(rel, body string) {
			p := filepath.Join(dir, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		write("OWNERS", "approvers:\n  - root\n")
		write("vendor/OWNERS", "approvers:\n  - depowner\n")
		write("vendor/k8s.io/OWNERS", "unknown_field: true\n")
		write("node_modules/pkg/OWNERS", "unknown_field: true\n")
		localTree, err := LoadFromLocalDir(dir)
		if err != nil {
			t.Fatalf("LoadFromLocalDir should skip vendored OWNERS, got %v", err)
		}
		if got, want := localTree.ApproversForPath("vendor/k8s.io/file.go"), []string{"depowner", "root"}; !slices.Equal(got, want) {
			t.Fatalf("unexpected local approvers %v, want %v", got, want)
		}
	})

	t.Run("LoadFromLocalDir rejects symlink OWNERS", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "real")
		if err := os.WriteFile(target, []byte("approvers:\n  - root\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(dir, "OWNERS")); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadFromLocalDir(dir); err == nil {
			t.Fatal("expected symlink OWNERS in local dir to fail")
		}
	})

	t.Run("LoadFromLocalDir skips directory named OWNERS", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "OWNERS"), []byte("approvers:\n  - root\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(dir, "pkg", "OWNERS"), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadFromLocalDir(dir); err != nil {
			t.Fatalf("expected directory named OWNERS to be skipped, got %v", err)
		}
	})

	t.Run("rejects root OWNERS_ALIASES while ignoring subdirectory and vendored OWNERS_ALIASES", func(t *testing.T) {
		r := &fakeRepoReader{
			sha: "abc",
			entries: []gh.TreeEntry{
				{Path: "OWNERS", Type: "blob", Mode: "100644"},
				{Path: "OWNERS_ALIASES", Type: "blob", Mode: "100644"},
			},
			files: map[string][]byte{
				"OWNERS": []byte("approvers:\n  - root\n"),
			},
		}
		if _, _, err := LoadFromBranch(context.Background(), r, "o", "r", "main", []string{"README.md"}); err == nil {
			t.Fatal("expected root OWNERS_ALIASES to fail closed on scoped load")
		}
		if _, _, err := LoadFromBranch(context.Background(), r, "o", "r", "main", nil); err == nil {
			t.Fatal("expected root OWNERS_ALIASES to fail closed on full load")
		}

		// subdirectory and vendored OWNERS_ALIASES are ignored (matching Prow)
		rv := &fakeRepoReader{
			sha: "abc",
			entries: []gh.TreeEntry{
				{Path: "OWNERS", Type: "blob", Mode: "100644"},
				{Path: "testdata/OWNERS_ALIASES", Type: "blob", Mode: "100644"},
				{Path: "vendor/k8s.io/client-go/OWNERS_ALIASES", Type: "blob", Mode: "100644"},
			},
			files: map[string][]byte{
				"OWNERS": []byte("approvers:\n  - root\n"),
			},
		}
		if _, _, err := LoadFromBranch(context.Background(), rv, "o", "r", "main", nil); err != nil {
			t.Fatalf("expected non-root OWNERS_ALIASES to be ignored, got %v", err)
		}

		// truncated tree rejects root OWNERS_ALIASES
		rt := &fakeRepoReader{
			sha:       "abc",
			truncated: true,
			dirTrees: map[string][]gh.TreeEntry{
				"abc": {
					{Path: "OWNERS", Type: "blob", Mode: "100644", SHA: "b-root"},
					{Path: "OWNERS_ALIASES", Type: "blob", Mode: "100644", SHA: "b-alias"},
				},
			},
			files: map[string][]byte{
				"OWNERS": []byte("approvers:\n  - root\n"),
			},
		}
		if _, _, err := LoadFromBranch(context.Background(), rt, "o", "r", "main", []string{"README.md"}); err == nil {
			t.Fatal("expected truncated tree with root OWNERS_ALIASES to fail closed")
		}

		// LoadFromLocalDir ignores subdirectory OWNERS_ALIASES and rejects root OWNERS_ALIASES
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "OWNERS"), []byte("approvers:\n  - root\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(dir, "testdata"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "testdata", "OWNERS_ALIASES"), []byte("aliases:\n  leads:\n    - root\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadFromLocalDir(dir); err != nil {
			t.Fatalf("expected subdirectory OWNERS_ALIASES in LoadFromLocalDir to be ignored, got %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, "OWNERS_ALIASES"), []byte("aliases:\n  leads:\n    - root\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadFromLocalDir(dir); err == nil {
			t.Fatal("expected LoadFromLocalDir with root OWNERS_ALIASES to fail closed")
		}
	})
}

func TestValidateChangedOwners(t *testing.T) {
	baseReader := func() *fakeRepoReader {
		return &fakeRepoReader{
			dirTrees: map[string][]gh.TreeEntry{
				"head1": {
					{Path: "OWNERS", Type: "blob", Mode: "100644", SHA: "b-root"},
					{Path: "pkg", Type: "tree", Mode: "040000", SHA: "t-pkg"},
				},
				"t-pkg": {
					{Path: "OWNERS", Type: "blob", Mode: "100644", SHA: "b-pkg"},
				},
			},
			files: map[string][]byte{
				"OWNERS":     []byte("approvers:\n  - root\n"),
				"pkg/OWNERS": []byte("approvers:\n  - alice\n"),
			},
		}
	}

	// Non-OWNERS changes and vendored OWNERS do zero tree lookups.
	if err := ValidateChangedOwners(context.Background(), &fakeRepoReader{}, "o", "r", "head1", []string{"README.md", "vendor/dep/OWNERS", "node_modules/x/OWNERS"}); err != nil {
		t.Fatalf("expected non-OWNERS/vendored paths to pass without API calls, got %v", err)
	}
	// Valid root + subdirectory OWNERS pass.
	if err := ValidateChangedOwners(context.Background(), baseReader(), "o", "r", "head1", []string{"OWNERS", "pkg/OWNERS"}); err != nil {
		t.Fatalf("expected valid OWNERS to pass, got %v", err)
	}
	// Deleting a subdirectory OWNERS passes.
	if err := ValidateChangedOwners(context.Background(), baseReader(), "o", "r", "head1", []string{"pkg/sub/OWNERS"}); err != nil {
		t.Fatalf("expected deleted subdirectory OWNERS to pass, got %v", err)
	}
	// Deleting root OWNERS fails.
	rDelRoot := baseReader()
	rDelRoot.dirTrees["head1"] = []gh.TreeEntry{{Path: "pkg", Type: "tree", Mode: "040000", SHA: "t-pkg"}}
	if err := ValidateChangedOwners(context.Background(), rDelRoot, "o", "r", "head1", []string{"OWNERS"}); err == nil {
		t.Fatal("expected deleting root OWNERS to fail")
	}
	// Root OWNERS without approvers fails.
	rEmptyRoot := baseReader()
	rEmptyRoot.files["OWNERS"] = []byte("reviewers:\n  - alice\n")
	if err := ValidateChangedOwners(context.Background(), rEmptyRoot, "o", "r", "head1", []string{"OWNERS"}); err == nil {
		t.Fatal("expected root OWNERS with empty approvers to fail")
	}
	// Invalid subdirectory OWNERS syntax fails.
	rBadSub := baseReader()
	rBadSub.files["pkg/OWNERS"] = []byte("labels:\n  - area/net\n")
	if err := ValidateChangedOwners(context.Background(), rBadSub, "o", "r", "head1", []string{"pkg/OWNERS"}); err == nil {
		t.Fatal("expected invalid subdirectory OWNERS syntax to fail")
	}
	// Emeritus fields are valid documentary syntax and grant no permissions.
	rEmeritus := baseReader()
	rEmeritus.files["pkg/OWNERS"] = []byte("approvers:\n  - alice\nemeritus_approvers:\n  - OldLead\nemeritus_reviewers: [FormerRev]\n")
	if err := ValidateChangedOwners(context.Background(), rEmeritus, "o", "r", "head1", []string{"pkg/OWNERS"}); err != nil {
		t.Fatalf("expected emeritus_approvers/emeritus_reviewers to pass validation, got %v", err)
	}
	rOnlyEmeritusRoot := baseReader()
	rOnlyEmeritusRoot.files["OWNERS"] = []byte("emeritus_approvers:\n  - oldlead\n")
	if err := ValidateChangedOwners(context.Background(), rOnlyEmeritusRoot, "o", "r", "head1", []string{"OWNERS"}); err == nil {
		t.Fatal("expected root OWNERS with only emeritus_approvers (no active approvers) to fail")
	}
	rawEm := []byte("approvers:\n  - alice\nemeritus_approvers:\n  - OldLead\nemeritus_reviewers: [FormerRev]\n")
	cfgEm, err := Parse(rawEm)
	if err != nil {
		t.Fatalf("unexpected Parse error with emeritus fields: %v", err)
	}
	if !slices.Equal(cfgEm.EmeritusApprovers, []string{"oldlead"}) || !slices.Equal(cfgEm.EmeritusReviewers, []string{"formerrev"}) {
		t.Fatalf("unexpected emeritus fields: %+v", cfgEm)
	}
	treeEm, err := NewTree(map[string][]byte{"OWNERS": rawEm})
	if err != nil {
		t.Fatalf("NewTree failed: %v", err)
	}
	if treeEm.IsAnyMember("oldlead") || treeEm.IsAnyMember("formerrev") || treeEm.IsRootApprover("oldlead") || slices.Contains(treeEm.ApproversForPath("main.go"), "oldlead") {
		t.Fatal("emeritus_approvers and emeritus_reviewers must grant zero permissions")
	}
	if _, err := Parse([]byte("emeritus_approvers:\n  - @bad\n")); err == nil {
		t.Fatal("expected invalid handle in emeritus_approvers to fail")
	}
	if _, err := Parse([]byte("emeritus_approvers:\n  - a\nemeritus_approvers:\n  - b\n")); err == nil {
		t.Fatal("expected duplicate emeritus_approvers to fail")
	}
	if _, err := Parse([]byte("emeritus_approvers:\n  - a\noptions:\n  no_parent_owners: true\n")); err == nil {
		t.Fatal("expected no_parent_owners with only emeritus_approvers to fail")
	}
	// Symlink subdirectory OWNERS fails.
	rSym := baseReader()
	rSym.dirTrees["t-pkg"] = []gh.TreeEntry{{Path: "OWNERS", Type: "blob", Mode: "120000", SHA: "b-sym"}}
	if err := ValidateChangedOwners(context.Background(), rSym, "o", "r", "head1", []string{"pkg/OWNERS"}); err == nil {
		t.Fatal("expected symlink subdirectory OWNERS to fail")
	}
	// Adding root OWNERS_ALIASES fails with *ValidationError; deleting it passes.
	rAlias := baseReader()
	rAlias.dirTrees["head1"] = append(rAlias.dirTrees["head1"], gh.TreeEntry{Path: "OWNERS_ALIASES", Type: "blob", Mode: "100644", SHA: "b-a"})
	err = ValidateChangedOwners(context.Background(), rAlias, "o", "r", "head1", []string{"OWNERS_ALIASES"})
	var valErr *ValidationError
	if !errors.As(err, &valErr) {
		t.Fatalf("expected *ValidationError for adding OWNERS_ALIASES, got %v", err)
	}
	if err := ValidateChangedOwners(context.Background(), baseReader(), "o", "r", "head1", []string{"OWNERS_ALIASES"}); err != nil {
		t.Fatalf("expected deleting OWNERS_ALIASES to pass, got %v", err)
	}
	// Empty sha fails as a plain error (not ValidationError).
	if err := ValidateChangedOwners(context.Background(), baseReader(), "o", "r", "", []string{"OWNERS"}); err == nil || errors.As(err, &valErr) {
		t.Fatalf("expected plain error for empty sha, got %v", err)
	}
	// Deleting x/OWNERS while replacing x with a symlink passes cleanly.
	rSymDir := baseReader()
	rSymDir.dirTrees["head1"] = append(rSymDir.dirTrees["head1"], gh.TreeEntry{Path: "x", Type: "blob", Mode: "120000", SHA: "b-xsym"})
	if err := ValidateChangedOwners(context.Background(), rSymDir, "o", "r", "head1", []string{"x/OWNERS"}); err != nil {
		t.Fatalf("expected deleting x/OWNERS when x became a symlink to pass, got %v", err)
	}
	// Exceeding MaxValidateChangedOwners fails with *ValidationError and zero API calls.
	tooMany := make([]string, MaxValidateChangedOwners+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("d%d/OWNERS", i)
	}
	err = ValidateChangedOwners(context.Background(), &fakeRepoReader{}, "o", "r", "head1", tooMany)
	if !errors.As(err, &valErr) {
		t.Fatalf("expected *ValidationError when exceeding MaxValidateChangedOwners, got %v", err)
	}
	// Exceeding MaxValidateChangedOwnersDepth fails with *ValidationError and zero API calls.
	deepPath := ""
	for i := 0; i <= MaxValidateChangedOwnersDepth; i++ {
		deepPath += "a/"
	}
	deepPath += "OWNERS"
	err = ValidateChangedOwners(context.Background(), &fakeRepoReader{}, "o", "r", "head1", []string{deepPath})
	if !errors.As(err, &valErr) {
		t.Fatalf("expected *ValidationError when exceeding MaxValidateChangedOwnersDepth, got %v", err)
	}
}

func TestTreeLookupAnyMember(t *testing.T) {
	t.Run("checks loaded ancestors first, then lazy shallow-first siblings with early exit and skips broken or oversized siblings", func(t *testing.T) {
		r := &fakeRepoReader{
			sha: "sha1",
			entries: []gh.TreeEntry{
				{Path: "OWNERS", Type: "blob", Mode: "100644"},
				{Path: "pkg/net/OWNERS", Type: "blob", Mode: "100644"},
				{Path: "a/OWNERS", Type: "blob", Mode: "100644"},
				{Path: "b/broken/OWNERS", Type: "blob", Mode: "100644"},
				{Path: "b/oversized/OWNERS", Type: "blob", Mode: "100644", Size: maxOwnersFileBytes + 1},
				{Path: "b/sym/OWNERS", Type: "blob", Mode: "120000"},
				{Path: "c/deep/sub/OWNERS", Type: "blob", Mode: "100644"},
				{Path: "z/OWNERS", Type: "blob", Mode: "100644"},
				{Path: "vendor/k8s.io/foo/OWNERS", Type: "blob", Mode: "100644"},
			},
			files: map[string][]byte{
				"OWNERS":                   []byte("approvers:\n  - root\n"),
				"pkg/net/OWNERS":           []byte("approvers:\n  - netowner\nreviewers:\n  - netrev\n"),
				"a/OWNERS":                 []byte("reviewers:\n  - arev\n"),
				"b/broken/OWNERS":          []byte("unknown_field:\n  - bad\n"),
				"b/oversized/OWNERS":       []byte("reviewers:\n  - hugerev\n"),
				"b/sym/OWNERS":             []byte("reviewers:\n  - symrev\n"),
				"c/deep/sub/OWNERS":        []byte("reviewers:\n  - deeprev\n"),
				"z/OWNERS":                 []byte("approvers:\n  - zapprover\n"),
				"vendor/k8s.io/foo/OWNERS": []byte("reviewers:\n  - vendorrev\n"),
			},
		}
		tree, err := LoadFromSHA(context.Background(), r, "o", "r", "sha1", []string{"pkg/net/dial.go"})
		if err != nil {
			t.Fatalf("LoadFromSHA failed: %v", err)
		}
		// Ancestor hit reads zero additional files, even when preceded by a non-member login.
		r.readPaths = nil
		res, err := tree.LookupAnyMember(context.Background(), r, []string{"outsider", "NetRev"})
		if err != nil || !res.Matched || res.Truncated || res.Capped || len(r.readPaths) != 0 {
			t.Fatalf("expected ancestor hit with 0 reads, res=%+v err=%v reads=%v", res, err, r.readPaths)
		}
		// Shallow sibling hit stops before reading deeper or later siblings.
		r.readPaths = nil
		res, err = tree.LookupAnyMember(context.Background(), r, []string{"arev"})
		if err != nil || !res.Matched || res.Truncated || res.Capped || !slices.Equal(r.readPaths, []string{"a/OWNERS"}) {
			t.Fatalf("expected early exit after a/OWNERS, res=%+v err=%v reads=%v", res, err, r.readPaths)
		}
		// Shallow-first ordering checks z/OWNERS before deeper b/broken/OWNERS and matches sibling approvers with multi-login input.
		r.readPaths = nil
		res, err = tree.LookupAnyMember(context.Background(), r, []string{"outsider", "ZApprover"})
		if err != nil || !res.Matched || res.Truncated || res.Capped || !slices.Equal(r.readPaths, []string{"a/OWNERS", "z/OWNERS"}) {
			t.Fatalf("expected shallow-first sibling approver hit at z/OWNERS, res=%+v err=%v reads=%v", res, err, r.readPaths)
		}
		// Deep sibling match skips malformed b/broken/OWNERS, oversized b/oversized/OWNERS, and symlink b/sym/OWNERS without error.
		r.readPaths = nil
		res, err = tree.LookupAnyMember(context.Background(), r, []string{"outsider", "deeprev"})
		if err != nil || !res.Matched || res.Truncated || res.Capped || !slices.Equal(r.readPaths, []string{"a/OWNERS", "z/OWNERS", "b/broken/OWNERS", "c/deep/sub/OWNERS"}) {
			t.Fatalf("expected shallow-first deep sibling match past broken/oversized/symlink siblings, res=%+v err=%v reads=%v", res, err, r.readPaths)
		}
		if slices.Contains(r.readPaths, "b/sym/OWNERS") || slices.Contains(r.readPaths, "b/oversized/OWNERS") || slices.Contains(r.readPaths, "vendor/k8s.io/foo/OWNERS") {
			t.Fatalf("must not read symlink, oversized, or vendored OWNERS files, reads=%v", r.readPaths)
		}
		// Symlink, oversized, and vendored OWNERS never grant membership.
		res, err = tree.LookupAnyMember(context.Background(), r, []string{"symrev", "hugerev", "vendorrev", "outsider"})
		if err != nil || res.Matched || res.Truncated || res.Capped {
			t.Fatalf("expected false without error for symlink/oversized/vendored/outsider logins, res=%+v err=%v", res, err)
		}
		// Nil reader fails closed with an error when unloaded siblings must be checked.
		if _, err := tree.LookupAnyMember(context.Background(), nil, []string{"arev"}); err == nil {
			t.Fatal("expected error when FileReader is nil with unloaded sibling OWNERS files")
		}
	})

	t.Run("truncated tree degrades safely with Truncated result and API errors fail closed", func(t *testing.T) {
		r := &fakeRepoReader{
			sha:       "sha1",
			truncated: true,
			entries: []gh.TreeEntry{
				{Path: "OWNERS", Type: "blob", Mode: "100644"},
				{Path: "pkg/OWNERS", Type: "blob", Mode: "100644"},
				{Path: "sibling/OWNERS", Type: "blob", Mode: "100644"},
			},
			dirTrees: map[string][]gh.TreeEntry{
				"sha1": {
					{Path: "OWNERS", Type: "blob", Mode: "100644", SHA: "b-root"},
					{Path: "pkg", Type: "tree", Mode: "040000", SHA: "t-pkg"},
					{Path: "sibling", Type: "tree", Mode: "040000", SHA: "t-sib"},
				},
				"t-pkg": {
					{Path: "OWNERS", Type: "blob", Mode: "100644", SHA: "b-pkg"},
				},
				"t-sib": {
					{Path: "OWNERS", Type: "blob", Mode: "100644", SHA: "b-sib"},
				},
			},
			files: map[string][]byte{
				"OWNERS":         []byte("approvers:\n  - root\n"),
				"pkg/OWNERS":     []byte("approvers:\n  - pkgowner\nreviewers:\n  - pkgrev\n"),
				"sibling/OWNERS": []byte("reviewers:\n  - sibrev\n"),
			},
		}
		tree, err := LoadFromSHA(context.Background(), r, "o", "r", "sha1", []string{"pkg/file.go"})
		if err != nil {
			t.Fatalf("LoadFromSHA on truncated tree failed: %v", err)
		}
		if res, err := tree.LookupAnyMember(context.Background(), r, []string{"pkgrev"}); err != nil || !res.Matched || res.Truncated {
			t.Fatalf("expected ancestor hit on truncated tree, res=%+v err=%v", res, err)
		}
		// Real sibling member cannot be scanned on a truncated tree: returns Truncated=true.
		if res, err := tree.LookupAnyMember(context.Background(), r, []string{"sibrev"}); err != nil || res.Matched || !res.Truncated {
			t.Fatalf("expected truncated tree sibling miss to return Truncated=true, res=%+v err=%v", res, err)
		}

		// Non-truncated tree surfaces GetFileRaw errors rather than swallowing them.
		rErr := &fakeRepoReader{
			sha: "sha2",
			entries: []gh.TreeEntry{
				{Path: "OWNERS", Type: "blob", Mode: "100644"},
				{Path: "other/OWNERS", Type: "blob", Mode: "100644"},
			},
			files: map[string][]byte{
				"OWNERS": []byte("approvers:\n  - root\n"),
				// other/OWNERS missing -> GetFileRaw returns errFakeNotFound
			},
		}
		treeErr, err := LoadFromSHA(context.Background(), rErr, "o", "r", "sha2", []string{"main.go"})
		if err != nil {
			t.Fatalf("LoadFromSHA failed: %v", err)
		}
		if _, err := treeErr.LookupAnyMember(context.Background(), rErr, []string{"someone"}); err == nil {
			t.Fatal("expected GetFileRaw failure to return an error")
		}
	})

	t.Run("caps lazy sibling reads at MaxPeerOwnersFiles and sets Capped result", func(t *testing.T) {
		entries := []gh.TreeEntry{{Path: "OWNERS", Type: "blob", Mode: "100644"}}
		files := map[string][]byte{"OWNERS": []byte("approvers:\n  - root\n")}
		for i := 0; i < MaxPeerOwnersFiles+5; i++ {
			p := fmt.Sprintf("d%03d/OWNERS", i)
			entries = append(entries, gh.TreeEntry{Path: p, Type: "blob", Mode: "100644"})
			if i == MaxPeerOwnersFiles+4 {
				files[p] = []byte("reviewers:\n  - beyondcap\n")
			} else {
				files[p] = []byte("reviewers:\n  - other\n")
			}
		}
		r := &fakeRepoReader{sha: "sha-cap", entries: entries, files: files}
		tree, err := LoadFromSHA(context.Background(), r, "o", "r", "sha-cap", []string{"main.go"})
		if err != nil {
			t.Fatalf("LoadFromSHA failed: %v", err)
		}
		r.readPaths = nil
		res, err := tree.LookupAnyMember(context.Background(), r, []string{"beyondcap"})
		if err != nil || res.Matched || !res.Capped || res.Limit != MaxPeerOwnersFiles {
			t.Fatalf("expected peer beyond MaxPeerOwnersFiles to return Capped=true Limit=%d, res=%+v err=%v", MaxPeerOwnersFiles, res, err)
		}
		if len(r.readPaths) != MaxPeerOwnersFiles {
			t.Fatalf("expected %d sibling reads (cap), got %d", MaxPeerOwnersFiles, len(r.readPaths))
		}
	})

	t.Run("batches sibling reads via BlobBatchReader with early exit, binary skip, truncation/null/mismatch/empty-SHA fallback, and SHA dedupe", func(t *testing.T) {
		dupText := "reviewers:\n  - duprev\n"
		batch2Text := "reviewers:\n  - batch2rev\n"
		fillerText := "reviewers:\n  - filler\n"
		entries := []gh.TreeEntry{
			{Path: "OWNERS", Type: "blob", Mode: "100644", SHA: "sha-root", Size: 20},
			{Path: "a/OWNERS", Type: "blob", Mode: "100644", SHA: "sha-dup", Size: int64(len(dupText))},
			{Path: "b/OWNERS", Type: "blob", Mode: "100644", SHA: "sha-dup", Size: int64(len(dupText))}, // identical SHA deduped within batch
			{Path: "c/OWNERS", Type: "blob", Mode: "100644", SHA: "sha-bin", Size: 8},
			{Path: "d/OWNERS", Type: "blob", Mode: "100644", SHA: "sha-trunc", Size: 600000},
			{Path: "e/OWNERS", Type: "blob", Mode: "100644", SHA: "sha-oversized", Size: 100},
			{Path: "f/OWNERS", Type: "blob", Mode: "100644", SHA: "sha-nulltext", Size: 25},
			{Path: "g/OWNERS", Type: "blob", Mode: "100644", SHA: "sha-mismatch", Size: 30},
			{Path: "h/OWNERS", Type: "blob", Mode: "100644", SHA: "", Size: 23}, // empty SHA falls back to GetFileRaw
		}
		files := map[string][]byte{
			"OWNERS":   []byte("approvers:\n  - root\n"),
			"d/OWNERS": []byte("reviewers:\n  - truncrev\n"),
			"f/OWNERS": []byte("reviewers:\n  - nulltextrev\n"),
			// Invalid raw UTF-8 fails Parse on GetFileRaw fallback even if GraphQL transcoded text would match.
			"g/OWNERS": []byte("# caf\xe9\nreviewers:\n  - latin1rev\n"),
			"h/OWNERS": []byte("reviewers:\n  - nosharev\n"),
		}
		blobs := map[string]gh.BlobObject{
			"sha-dup":       {ByteSize: int64(len(dupText)), Text: dupText, HasText: true},
			"sha-bin":       {ByteSize: 8, IsBinary: true, HasText: false},
			"sha-trunc":     {ByteSize: 600000, IsTruncated: true, Text: "partial", HasText: true},
			"sha-oversized": {ByteSize: maxOwnersFileBytes + 1, Text: "reviewers:\n  - bigrev\n", HasText: true},
			"sha-nulltext":  {ByteSize: int64(len(files["f/OWNERS"])), IsBinary: false, IsTruncated: false, HasText: false},
			"sha-mismatch":  {ByteSize: int64(len(files["g/OWNERS"])), IsBinary: false, IsTruncated: false, Text: "# caf\xc3\xa9\nreviewers:\n  - latin1rev\n", HasText: true},
		}
		for i := 0; i < gh.MaxGraphQLBlobBatch+10; i++ {
			p := fmt.Sprintf("z/sub%03d/OWNERS", i)
			sha := fmt.Sprintf("sha-deep-%03d", i)
			sz := int64(len(fillerText))
			switch i {
			case gh.MaxGraphQLBlobBatch + 2:
				// Duplicate SHA across chunks should not be batched a second time.
				sha = "sha-dup"
				sz = int64(len(dupText))
			case gh.MaxGraphQLBlobBatch + 5:
				sz = int64(len(batch2Text))
			}
			entries = append(entries, gh.TreeEntry{Path: p, Type: "blob", Mode: "100644", SHA: sha, Size: sz})
			if sha == "sha-dup" {
				continue
			}
			if i == gh.MaxGraphQLBlobBatch+5 {
				blobs[sha] = gh.BlobObject{ByteSize: int64(len(batch2Text)), Text: batch2Text, HasText: true}
			} else {
				blobs[sha] = gh.BlobObject{ByteSize: int64(len(fillerText)), Text: fillerText, HasText: true}
			}
		}

		base := &fakeRepoReader{sha: "base1", entries: entries, files: files}
		br := &fakeBatchRepoReader{fakeRepoReader: base, blobs: blobs}
		tree, err := LoadFromSHA(context.Background(), br, "o", "r", "base1", []string{"main.go"})
		if err != nil {
			t.Fatalf("LoadFromSHA failed: %v", err)
		}

		// Shallow match in batch 1 stops before fetching batch 2, dedupes sha-dup, and makes 0 GetFileRaw calls.
		br.readPaths = nil
		br.batchCalls = 0
		br.batchSHAs = nil
		res, err := tree.LookupAnyMember(context.Background(), br, []string{"duprev"})
		if err != nil || !res.Matched || br.batchCalls != 1 || len(br.readPaths) != 0 {
			t.Fatalf("expected 1 batch call and 0 GetFileRaw calls for batch-1 hit, res=%+v batchCalls=%d readPaths=%v err=%v", res, br.batchCalls, br.readPaths, err)
		}
		if len(br.batchSHAs) != gh.MaxGraphQLBlobBatch {
			t.Fatalf("expected full batch of %d unique SHAs in batch 1, got %d", gh.MaxGraphQLBlobBatch, len(br.batchSHAs))
		}
		dupCount := 0
		for _, s := range br.batchSHAs {
			if s == "sha-dup" {
				dupCount++
			}
		}
		if dupCount != 1 {
			t.Fatalf("expected sha-dup once in batch 1, got %d", dupCount)
		}

		// Truncated blob falls back to GetFileRaw for just d/OWNERS and matches truncrev in batch 1.
		br.readPaths = nil
		br.batchCalls = 0
		res, err = tree.LookupAnyMember(context.Background(), br, []string{"truncrev"})
		if err != nil || !res.Matched || br.batchCalls != 1 || !slices.Equal(br.readPaths, []string{"d/OWNERS"}) {
			t.Fatalf("expected truncated blob fallback to GetFileRaw for d/OWNERS, res=%+v batchCalls=%d readPaths=%v err=%v", res, br.batchCalls, br.readPaths, err)
		}

		// Non-binary null-text blob falls back to GetFileRaw and matches nulltextrev.
		br.readPaths = nil
		br.batchCalls = 0
		res, err = tree.LookupAnyMember(context.Background(), br, []string{"nulltextrev"})
		if err != nil || !res.Matched || br.batchCalls != 1 || !slices.Equal(br.readPaths, []string{"d/OWNERS", "f/OWNERS"}) {
			t.Fatalf("expected null-text blob fallback to match nulltextrev, res=%+v batchCalls=%d readPaths=%v err=%v", res, br.batchCalls, br.readPaths, err)
		}

		// Byte-size-mismatched transcoded GraphQL text falls back to GetFileRaw, where invalid UTF-8 is rejected.
		br.readPaths = nil
		br.batchCalls = 0
		res, err = tree.LookupAnyMember(context.Background(), br, []string{"latin1rev"})
		if err != nil || res.Matched {
			t.Fatalf("expected byte-size-mismatched invalid UTF-8 blob to fail closed via GetFileRaw, res=%+v err=%v", res, err)
		}

		// Empty-SHA entry falls back to GetFileRaw and matches nosharev in batch 1.
		br.readPaths = nil
		br.batchCalls = 0
		res, err = tree.LookupAnyMember(context.Background(), br, []string{"nosharev"})
		if err != nil || !res.Matched || br.batchCalls != 1 || !slices.Contains(br.readPaths, "h/OWNERS") {
			t.Fatalf("expected empty-SHA entry to fall back to GetFileRaw and match nosharev, res=%+v batchCalls=%d readPaths=%v err=%v", res, br.batchCalls, br.readPaths, err)
		}

		// Match in batch 2 uses 2 GraphQL batch calls, skips binary/oversized siblings, and never re-batches cross-chunk sha-dup.
		br.readPaths = nil
		br.batchCalls = 0
		br.batchSHAs = nil
		res, err = tree.LookupAnyMember(context.Background(), br, []string{"batch2rev"})
		if err != nil || !res.Matched || br.batchCalls != 2 {
			t.Fatalf("expected 2 batch calls for batch-2 match, res=%+v batchCalls=%d err=%v", res, br.batchCalls, err)
		}
		dupCount = 0
		for _, s := range br.batchSHAs {
			if s == "sha-dup" {
				dupCount++
			}
		}
		if dupCount != 1 {
			t.Fatalf("expected cross-chunk sha-dup to be batched only once, got %d", dupCount)
		}

		// Oversized and binary blobs never grant membership.
		br.batchCalls = 0
		res, err = tree.LookupAnyMember(context.Background(), br, []string{"bigrev", "outsider"})
		if err != nil || res.Matched || br.batchCalls != 2 {
			t.Fatalf("expected oversized/outsider miss across 2 batches, res=%+v batchCalls=%d err=%v", res, br.batchCalls, err)
		}

		// Missing blob in raw BlobBatchReader response fails closed.
		delete(br.blobs, "sha-dup")
		if _, err := tree.LookupAnyMember(context.Background(), br, []string{"outsider"}); err == nil {
			t.Fatal("expected missing blob in BlobBatchReader response to fail closed")
		}
		br.blobs["sha-dup"] = gh.BlobObject{ByteSize: int64(len(dupText)), Text: dupText, HasText: true}

		// Batch API error fails closed and propagates.
		br.batchErr = errors.New("graphql unavailable")
		if _, err := tree.LookupAnyMember(context.Background(), br, []string{"duprev"}); err == nil {
			t.Fatal("expected GetBlobsBySHA error to propagate")
		}
	})

	t.Run("non-batch LookupAnyMember dedupes duplicate SHAs and BlobFileReader caches fallback reads across commits", func(t *testing.T) {
		entries := []gh.TreeEntry{
			{Path: "OWNERS", Type: "blob", Mode: "100644", SHA: "sha-root"},
			{Path: "a/OWNERS", Type: "blob", Mode: "100644", SHA: "sha-same"},
			{Path: "b/OWNERS", Type: "blob", Mode: "100644", SHA: "sha-same"},
		}
		files := map[string][]byte{
			"OWNERS":   []byte("approvers:\n  - root\n"),
			"a/OWNERS": []byte("reviewers:\n  - peer\n"),
			"b/OWNERS": []byte("reviewers:\n  - peer\n"),
		}
		r := &fakeRepoReader{sha: "c1", entries: entries, files: files}
		tree, err := LoadFromSHA(context.Background(), r, "o", "r", "c1", []string{"main.go"})
		if err != nil {
			t.Fatalf("LoadFromSHA failed: %v", err)
		}
		r.readPaths = nil
		if res, err := tree.LookupAnyMember(context.Background(), r, []string{"outsider"}); err != nil || res.Matched {
			t.Fatalf("expected miss, res=%+v err=%v", res, err)
		}
		if len(r.readPaths) != 1 {
			t.Fatalf("expected non-batch path to dedupe identical sibling SHA to 1 GetFileRaw call, got %v", r.readPaths)
		}

		// Truncated GraphQL fallback reuses ReadCache.GetFileRawByBlob across two distinct commit SHAs.
		cache := NewReadCache()
		truncRaw := []byte("reviewers:\n  - cachedrev\n")
		truncEntries := []gh.TreeEntry{
			{Path: "OWNERS", Type: "blob", Mode: "100644", SHA: "sha-root"},
			{Path: "t/OWNERS", Type: "blob", Mode: "100644", SHA: "sha-trunc", Size: int64(len(truncRaw))},
		}
		base1 := &fakeRepoReader{sha: "commit1", entries: truncEntries, files: map[string][]byte{"OWNERS": files["OWNERS"], "t/OWNERS": truncRaw}}
		base2 := &fakeRepoReader{sha: "commit2", entries: truncEntries, files: map[string][]byte{"OWNERS": files["OWNERS"], "t/OWNERS": truncRaw}}
		truncBlobs := map[string]gh.BlobObject{
			"sha-trunc": {ByteSize: int64(len(truncRaw)), IsTruncated: true, Text: "rev", HasText: true},
		}
		br1 := &cachedBatchFileReader{cache: cache, base: &fakeBatchRepoReader{fakeRepoReader: base1, blobs: truncBlobs}}
		br2 := &cachedBatchFileReader{cache: cache, base: &fakeBatchRepoReader{fakeRepoReader: base2, blobs: truncBlobs}}

		t1, err := LoadFromSHA(context.Background(), br1, "o", "r", "commit1", []string{"main.go"})
		if err != nil {
			t.Fatalf("LoadFromSHA commit1 failed: %v", err)
		}
		t2, err := LoadFromSHA(context.Background(), br2, "o", "r", "commit2", []string{"main.go"})
		if err != nil {
			t.Fatalf("LoadFromSHA commit2 failed: %v", err)
		}
		base1.readPaths = nil
		base2.readPaths = nil
		if res, err := t1.LookupAnyMember(context.Background(), br1, []string{"cachedrev"}); err != nil || !res.Matched {
			t.Fatalf("commit1 lookup failed: res=%+v err=%v", res, err)
		}
		if res, err := t2.LookupAnyMember(context.Background(), br2, []string{"cachedrev"}); err != nil || !res.Matched {
			t.Fatalf("commit2 lookup failed: res=%+v err=%v", res, err)
		}
		if len(base1.readPaths) != 1 || len(base2.readPaths) != 0 {
			t.Fatalf("expected truncated fallback GetFileRaw once across commits via BlobFileReader, got c1=%v c2=%v", base1.readPaths, base2.readPaths)
		}
	})

	t.Run("GraphQL batch byte budget splits 1 MiB siblings below 20 MiB response limit", func(t *testing.T) {
		const numSiblings = 3 // 3 * 1 MiB exceeds maxGraphQLBatchBytes (2 MiB) -> [2, 1] batches
		suffix := "\nreviewers:\n  - bigmatch\n"
		missSuffix := "\nreviewers:\n  - nobody00\n"
		pad := "# " + strings.Repeat("a", maxOwnersFileBytes-len(suffix)-2)
		blobs := make(map[string]string, numSiblings)
		entries := []gh.TreeEntry{
			{Path: "OWNERS", Type: "blob", Mode: "100644", SHA: "sha-root", Size: 20},
		}
		for i := 0; i < numSiblings; i++ {
			sha := fmt.Sprintf("sha-big-%02d", i)
			content := pad + missSuffix
			if i == numSiblings-1 {
				content = pad + suffix
			}
			blobs[sha] = content
			entries = append(entries, gh.TreeEntry{
				Path: fmt.Sprintf("s%02d/OWNERS", i),
				Type: "blob",
				Mode: "100644",
				SHA:  sha,
				Size: int64(len(content)),
			})
		}

		var batchSizes []int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Variables map[string]any `json:"variables"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			repoMap := make(map[string]any)
			count := 0
			for k, v := range req.Variables {
				if !strings.HasPrefix(k, "b") {
					continue
				}
				count++
				sha := v.(string)
				txt := blobs[sha]
				repoMap[k] = map[string]any{
					"__typename":  "Blob",
					"byteSize":    len(txt),
					"isBinary":    false,
					"isTruncated": false,
					"text":        txt,
				}
			}
			batchSizes = append(batchSizes, count)
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"repository": repoMap}})
		}))
		defer srv.Close()

		ghClient := gh.NewClient("tok", gh.WithGraphQLURL(srv.URL))
		base := &fakeRepoReader{
			sha:     "bigbase",
			entries: entries,
			files:   map[string][]byte{"OWNERS": []byte("approvers:\n  - root\n")},
		}
		reader := &ghBlobBackedReader{fakeRepoReader: base, gh: ghClient}
		tree, err := LoadFromSHA(context.Background(), reader, "o", "r", "bigbase", []string{"main.go"})
		if err != nil {
			t.Fatalf("LoadFromSHA failed: %v", err)
		}
		res, err := tree.LookupAnyMember(context.Background(), reader, []string{"bigmatch"})
		if err != nil || !res.Matched {
			t.Fatalf("expected byte-budgeted GraphQL batches to succeed, res=%+v err=%v", res, err)
		}
		if !slices.Equal(batchSizes, []int{2, 1}) {
			t.Fatalf("expected GraphQL batch sizes [2 1] under 2 MiB budget, got %v", batchSizes)
		}

		// Omitted/zero tree sizes are charged conservatively as maxOwnersFileBytes so missing sizes still split [2 1].
		noSizeEntries := slices.Clone(entries)
		for i := range noSizeEntries {
			noSizeEntries[i].Size = 0
		}
		batchSizes = nil
		baseNoSize := &fakeRepoReader{
			sha:     "bigbase-nosize",
			entries: noSizeEntries,
			files:   map[string][]byte{"OWNERS": []byte("approvers:\n  - root\n")},
		}
		readerNoSize := &ghBlobBackedReader{fakeRepoReader: baseNoSize, gh: ghClient}
		treeNoSize, err := LoadFromSHA(context.Background(), readerNoSize, "o", "r", "bigbase-nosize", []string{"main.go"})
		if err != nil {
			t.Fatalf("LoadFromSHA (missing sizes) failed: %v", err)
		}
		res, err = treeNoSize.LookupAnyMember(context.Background(), readerNoSize, []string{"bigmatch"})
		if err != nil || !res.Matched {
			t.Fatalf("expected missing-size GraphQL batches to succeed, res=%+v err=%v", res, err)
		}
		if !slices.Equal(batchSizes, []int{2, 1}) {
			t.Fatalf("expected missing-size GraphQL batch sizes [2 1], got %v", batchSizes)
		}
	})
}

type cachedBatchFileReader struct {
	cache *ReadCache
	base  *fakeBatchRepoReader
}

func (r *cachedBatchFileReader) GetBranchHeadSHA(ctx context.Context, owner, repo, branch string) (string, error) {
	return r.base.GetBranchHeadSHA(ctx, owner, repo, branch)
}
func (r *cachedBatchFileReader) ListTree(ctx context.Context, owner, repo, sha string) ([]gh.TreeEntry, bool, error) {
	return r.cache.ListTree(ctx, r.base, owner, repo, sha)
}
func (r *cachedBatchFileReader) ListTreeNonRecursive(ctx context.Context, owner, repo, treeSHA string) ([]gh.TreeEntry, bool, error) {
	return r.cache.ListTreeNonRecursive(ctx, r.base, owner, repo, treeSHA)
}
func (r *cachedBatchFileReader) GetFileRaw(ctx context.Context, owner, repo, ref, filePath string) ([]byte, error) {
	return r.cache.GetFileRaw(ctx, r.base, owner, repo, ref, filePath)
}
func (r *cachedBatchFileReader) GetFileRawByBlob(ctx context.Context, owner, repo, ref, filePath, blobSHA string) ([]byte, error) {
	return r.cache.GetFileRawByBlob(ctx, r.base, owner, repo, ref, filePath, blobSHA)
}
func (r *cachedBatchFileReader) GetBlobsBySHA(ctx context.Context, owner, repo string, shas []string) (map[string]gh.BlobObject, error) {
	return r.cache.GetBlobsBySHA(ctx, r.base, owner, repo, shas)
}
func (r *cachedBatchFileReader) IsNotFound(err error) bool { return r.base.IsNotFound(err) }

type ghBlobBackedReader struct {
	*fakeRepoReader
	gh *gh.Client
}

func (r *ghBlobBackedReader) GetBlobsBySHA(ctx context.Context, owner, repo string, shas []string) (map[string]gh.BlobObject, error) {
	return r.gh.GetBlobsBySHA(ctx, owner, repo, shas)
}

type fakeBatchRepoReader struct {
	*fakeRepoReader
	blobs      map[string]gh.BlobObject
	batchCalls int
	batchSHAs  []string
	batchErr   error
}

func (r *fakeBatchRepoReader) GetBlobsBySHA(_ context.Context, _, _ string, shas []string) (map[string]gh.BlobObject, error) {
	r.batchCalls++
	r.batchSHAs = append(r.batchSHAs, shas...)
	if r.batchErr != nil {
		return nil, r.batchErr
	}
	out := make(map[string]gh.BlobObject, len(shas))
	for _, s := range shas {
		if b, ok := r.blobs[s]; ok {
			out[s] = b
		}
	}
	return out, nil
}
