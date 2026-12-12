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

// Package owners parses and evaluates path-scoped OWNERS files
package owners

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	gh "github.com/agent-substrate/github-automation/internal/github"
	"gopkg.in/yaml.v3"
)

// Config represents a single OWNERS file
// No OWNERS_ALIASES or GitHub teams are supported.
type Config struct {
	Approvers []string `yaml:"approvers"`
	Reviewers []string `yaml:"reviewers"`
	Options   Options  `yaml:"options"`
}

// Options configures inheritance for a single OWNERS file
type Options struct {
	NoParentOwners bool `yaml:"no_parent_owners"`
}

// GitHub usernames are 1-39 chars, alphanumeric or single hyphens, no leading/trailing hyphen.
// We also allow underscores for enterprise-managed user handles, while rejecting
// slashes (teams), @ prefixes, brackets (bots), and whitespace.
var validUsernameRE = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9_-]{0,37}[a-zA-Z0-9])?$`)

// Parse parses and validates a single OWNERS YAML document
func Parse(data []byte) (Config, error) {
	var cfg Config
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		if errors.Is(err, io.EOF) {
			return Config{}, nil
		}
		return Config{}, fmt.Errorf("failed to parse OWNERS yaml: %w", err)
	}
	// reject multi-document YAML so extra documents can't be smuggled past review
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return Config{}, fmt.Errorf("OWNERS file must contain a single yaml document")
	}

	var err error
	cfg.Approvers, err = normalizeHandles("approvers", cfg.Approvers)
	if err != nil {
		return Config{}, err
	}
	cfg.Reviewers, err = normalizeHandles("reviewers", cfg.Reviewers)
	if err != nil {
		return Config{}, err
	}
	if cfg.Options.NoParentOwners && len(cfg.Approvers) == 0 {
		return Config{}, fmt.Errorf("OWNERS file with no_parent_owners must list at least one approver")
	}
	return cfg, nil
}

func normalizeHandles(field string, raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, h := range raw {
		if h == "" || strings.TrimSpace(h) != h {
			return nil, fmt.Errorf("invalid handle %q in %s", h, field)
		}
		if strings.Contains(h, "--") || !validUsernameRE.MatchString(h) {
			return nil, fmt.Errorf("invalid github username %q in %s (teams, @mentions, and bots are not allowed)", h, field)
		}
		lower := strings.ToLower(h)
		if _, ok := seen[lower]; ok {
			continue
		}
		seen[lower] = struct{}{}
		out = append(out, lower)
	}
	slices.Sort(out)
	return out, nil
}

// Tree holds all parsed OWNERS files for a repository snapshot
type Tree struct {
	// byDir maps cleaned posix directory ("." for root) to parsed OWNERS config.
	byDir map[string]Config
}

// NewTree builds a validated Tree from repo-relative OWNERS file paths to raw YAML bytes
func NewTree(files map[string][]byte) (*Tree, error) {
	byDir := make(map[string]Config, len(files))
	for rawPath, content := range files {
		clean, err := CleanPath(rawPath)
		if err != nil {
			return nil, fmt.Errorf("invalid OWNERS path %q: %w", rawPath, err)
		}
		if path.Base(clean) != "OWNERS" {
			return nil, fmt.Errorf("unexpected non-OWNERS path %q", rawPath)
		}
		cfg, err := Parse(content)
		if err != nil {
			return nil, fmt.Errorf("failed to parse %q: %w", clean, err)
		}
		dir := path.Dir(clean)
		if _, exists := byDir[dir]; exists {
			return nil, fmt.Errorf("duplicate OWNERS file for directory %q", dir)
		}
		byDir[dir] = cfg
	}
	root, ok := byDir["."]
	if !ok {
		return nil, fmt.Errorf("root OWNERS file is missing")
	}
	if len(root.Approvers) == 0 {
		return nil, fmt.Errorf("root OWNERS file must list at least one approver")
	}
	return &Tree{byDir: byDir}, nil
}

// CleanPath validates and returns a canonical repo-relative posix path
func CleanPath(p string) (string, error) {
	if p == "" {
		return "", fmt.Errorf("empty repository path")
	}
	if strings.ContainsRune(p, 0) {
		return "", fmt.Errorf("repository path %q contains NUL byte", p)
	}
	if strings.ContainsRune(p, '\\') {
		return "", fmt.Errorf("repository path %q contains backslash", p)
	}
	if strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") {
		return "", fmt.Errorf("repository path %q must not have leading or trailing slash", p)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("repository path %q contains invalid segment %q", p, seg)
		}
	}
	return p, nil
}

// IsRootOnlyPath reports whether a file path always requires root OWNERS approval.
// Non-canonical paths fail closed to root-only.
func IsRootOnlyPath(filePath string) bool {
	c, err := CleanPath(filePath)
	if err != nil {
		return true
	}
	if c == ".github" || strings.HasPrefix(c, ".github/") {
		return true
	}
	if slices.Contains(strings.Split(c, "/"), "OWNERS") {
		if isIgnoredOwnersDir(path.Dir(c)) {
			return false
		}
		return true
	}
	return false
}

// isIgnoredOwnersDir reports whether OWNERS files under cleaned directory dir are ignored.
// Matches Prow's vendor/.*/.* rule (allowing top-level vendor/OWNERS while skipping third-party
// modules under vendor/<subdir>/...) and skips all node_modules directories.
func isIgnoredOwnersDir(dir string) bool {
	if dir == "." || dir == "" {
		return false
	}
	segs := strings.Split(dir, "/")
	for i, seg := range segs {
		if seg == "node_modules" {
			return true
		}
		if seg == "vendor" && i+1 < len(segs) {
			return true
		}
	}
	return false
}

// RootApprovers returns a sorted copy of root OWNERS approvers (lowercase)
func (t *Tree) RootApprovers() []string {
	return slices.Clone(t.byDir["."].Approvers)
}

// ApproversForPath returns the sorted lowercase GitHub handles allowed to approve filePath.
// Non-canonical paths fail closed with nil.
func (t *Tree) ApproversForPath(filePath string) []string {
	c, err := CleanPath(filePath)
	if err != nil {
		return nil
	}
	if IsRootOnlyPath(c) {
		return t.RootApprovers()
	}

	seen := make(map[string]struct{})
	dir := path.Dir(c)
	for {
		if cfg, ok := t.byDir[dir]; ok {
			for _, a := range cfg.Approvers {
				seen[a] = struct{}{}
			}
			if cfg.Options.NoParentOwners {
				break
			}
		}
		if dir == "." {
			break
		}
		dir = path.Dir(dir)
	}

	out := make([]string, 0, len(seen))
	for a := range seen {
		out = append(out, a)
	}
	slices.Sort(out)
	return out
}

// IsRootApprover reports whether login is in root OWNERS approvers
func (t *Tree) IsRootApprover(login string) bool {
	return slices.Contains(t.byDir["."].Approvers, strings.ToLower(login))
}

// IsAnyMember reports whether login appears as an approver or reviewer in any OWNERS file
func (t *Tree) IsAnyMember(login string) bool {
	lower := strings.ToLower(login)
	for _, cfg := range t.byDir {
		if slices.Contains(cfg.Approvers, lower) || slices.Contains(cfg.Reviewers, lower) {
			return true
		}
	}
	return false
}

// AncestorOwnersPaths returns all candidate OWNERS file paths along ancestor directories of paths
func AncestorOwnersPaths(paths []string) ([]string, error) {
	seen := map[string]struct{}{"OWNERS": {}}
	for _, raw := range paths {
		clean, err := CleanPath(raw)
		if err != nil {
			return nil, err
		}
		dir := path.Dir(clean)
		for {
			if dir == "." {
				seen["OWNERS"] = struct{}{}
				break
			}
			if !isIgnoredOwnersDir(dir) {
				seen[dir+"/OWNERS"] = struct{}{}
			}
			dir = path.Dir(dir)
		}
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	slices.Sort(out)
	return out, nil
}

// RepoReader is the minimal GitHub read interface required to load OWNERS from a commit or branch tip
type RepoReader interface {
	GetBranchHeadSHA(ctx context.Context, owner, repo, branch string) (string, error)
	ListTree(ctx context.Context, owner, repo, sha string) (entries []gh.TreeEntry, truncated bool, err error)
	ListTreeNonRecursive(ctx context.Context, owner, repo, treeSHA string) (entries []gh.TreeEntry, truncated bool, err error)
	GetFileRaw(ctx context.Context, owner, repo, ref, filePath string) ([]byte, error)
	IsNotFound(err error) bool
}

// LoadFromBranch resolves the live tip of refs/heads/<branch> and loads its OWNERS tree.
// When changedPaths is non-empty, only ancestor OWNERS files for changedPaths (including root) are read.
func LoadFromBranch(ctx context.Context, r RepoReader, owner, repo, branch string, changedPaths []string) (string, *Tree, error) {
	baseSHA, err := r.GetBranchHeadSHA(ctx, owner, repo, branch)
	if err != nil {
		return "", nil, fmt.Errorf("failed to resolve branch %q head: %w", branch, err)
	}
	if baseSHA == "" {
		return "", nil, fmt.Errorf("branch %q resolved to empty sha", branch)
	}
	tree, err := LoadFromSHA(ctx, r, owner, repo, baseSHA, changedPaths)
	if err != nil {
		return "", nil, err
	}
	return baseSHA, tree, nil
}

// LoadFromSHA loads the OWNERS tree at commit sha.
// Fails closed if any checked non-directory OWNERS entry does not have file mode 100644.
// When changedPaths is non-empty, only ancestor OWNERS entries for changedPaths (including root) are checked and loaded.
func LoadFromSHA(ctx context.Context, r RepoReader, owner, repo, sha string, changedPaths []string) (*Tree, error) {
	if sha == "" {
		return nil, fmt.Errorf("commit sha is empty")
	}
	entries, truncated, err := r.ListTree(ctx, owner, repo, sha)
	if err != nil {
		return nil, fmt.Errorf("failed to list git tree at %s: %w", sha, err)
	}

	var ownersPaths []string
	switch {
	case truncated:
		if len(changedPaths) == 0 {
			return nil, fmt.Errorf("git tree at %s was truncated and no changed paths were provided", sha)
		}
		candidates, err := AncestorOwnersPaths(changedPaths)
		if err != nil {
			return nil, err
		}
		ownersPaths, err = resolveTruncatedOwners(ctx, r, owner, repo, sha, candidates)
		if err != nil {
			return nil, err
		}
	case len(changedPaths) > 0:
		candidates, err := AncestorOwnersPaths(changedPaths)
		if err != nil {
			return nil, err
		}
		candidateSet := make(map[string]struct{}, len(candidates))
		for _, c := range candidates {
			candidateSet[c] = struct{}{}
		}
		ownersInTree := make(map[string]struct{}, len(candidates))
		for _, entry := range entries {
			if entry.Type == "tree" || !isOwnersEntryPath(entry.Path) {
				continue
			}
			approx := strings.TrimLeft(path.Clean(entry.Path), "/")
			if _, needed := candidateSet[approx]; !needed {
				continue
			}
			clean, err := CleanPath(entry.Path)
			if err != nil {
				return nil, fmt.Errorf("invalid OWNERS tree path %q at %s: %w", entry.Path, sha, err)
			}
			if entry.Mode != "100644" {
				return nil, fmt.Errorf("OWNERS entry %q at %s has mode %q, expected 100644", clean, sha, entry.Mode)
			}
			ownersInTree[clean] = struct{}{}
		}
		for _, c := range candidates {
			if _, ok := ownersInTree[c]; ok {
				ownersPaths = append(ownersPaths, c)
			}
		}
	default:
		ownersInTree := make(map[string]struct{})
		for _, entry := range entries {
			if entry.Type == "tree" || !isOwnersEntryPath(entry.Path) {
				continue
			}
			clean, err := CleanPath(entry.Path)
			if err != nil {
				return nil, fmt.Errorf("invalid OWNERS tree path %q at %s: %w", entry.Path, sha, err)
			}
			if isIgnoredOwnersDir(path.Dir(clean)) {
				continue
			}
			if entry.Mode != "100644" {
				return nil, fmt.Errorf("OWNERS entry %q at %s has mode %q, expected 100644", clean, sha, entry.Mode)
			}
			ownersInTree[clean] = struct{}{}
		}
		ownersPaths = make([]string, 0, len(ownersInTree))
		for p := range ownersInTree {
			ownersPaths = append(ownersPaths, p)
		}
		slices.Sort(ownersPaths)
	}

	files := make(map[string][]byte, len(ownersPaths))
	for _, p := range ownersPaths {
		data, err := r.GetFileRaw(ctx, owner, repo, sha, p)
		if err != nil {
			return nil, fmt.Errorf("failed to read %q at %s: %w", p, sha, err)
		}
		files[p] = data
	}

	tree, err := NewTree(files)
	if err != nil {
		return nil, fmt.Errorf("failed to load OWNERS tree at %s: %w", sha, err)
	}
	return tree, nil
}

func resolveTruncatedOwners(ctx context.Context, r RepoReader, owner, repo, rootSHA string, candidates []string) ([]string, error) {
	dirCache := make(map[string]map[string]gh.TreeEntry, len(candidates))
	var loadDir func(dir string) (map[string]gh.TreeEntry, bool, error)
	loadDir = func(dir string) (map[string]gh.TreeEntry, bool, error) {
		if cached, seen := dirCache[dir]; seen {
			return cached, cached != nil, nil
		}
		treeSHA := rootSHA
		if dir != "" {
			parent, name := "", dir
			if idx := strings.LastIndexByte(dir, '/'); idx >= 0 {
				parent, name = dir[:idx], dir[idx+1:]
			}
			parentEntries, exists, err := loadDir(parent)
			if err != nil || !exists {
				if err == nil {
					dirCache[dir] = nil
				}
				return nil, false, err
			}
			entry, ok := parentEntries[name]
			if !ok {
				dirCache[dir] = nil
				return nil, false, nil
			}
			if entry.Mode == "120000" {
				return nil, false, fmt.Errorf("ancestor directory %q at %s is a symlink", dir, rootSHA)
			}
			if entry.Type != "tree" {
				dirCache[dir] = nil
				return nil, false, nil
			}
			if entry.SHA == "" {
				return nil, false, fmt.Errorf("directory tree entry %q at %s has empty sha", dir, rootSHA)
			}
			treeSHA = entry.SHA
		}
		entries, truncated, err := r.ListTreeNonRecursive(ctx, owner, repo, treeSHA)
		if err != nil {
			return nil, false, fmt.Errorf("failed to list git tree for %q at %s: %w", dir, rootSHA, err)
		}
		if truncated {
			return nil, false, fmt.Errorf("git tree for directory %q at %s was truncated", dir, rootSHA)
		}
		byName := make(map[string]gh.TreeEntry, len(entries))
		for _, entry := range entries {
			if _, dup := byName[entry.Path]; dup {
				return nil, false, fmt.Errorf("duplicate git tree entry %q in %q at %s", entry.Path, dir, rootSHA)
			}
			byName[entry.Path] = entry
		}
		dirCache[dir] = byName
		return byName, true, nil
	}

	var found []string
	for _, cand := range candidates {
		dir := path.Dir(cand)
		if dir == "." {
			dir = ""
		}
		entries, exists, err := loadDir(dir)
		if err != nil {
			return nil, err
		}
		if !exists {
			continue
		}
		entry, ok := entries["OWNERS"]
		if !ok || entry.Type == "tree" {
			continue
		}
		if entry.Mode != "100644" {
			return nil, fmt.Errorf("OWNERS entry %q at %s has mode %q, expected 100644", cand, rootSHA, entry.Mode)
		}
		found = append(found, cand)
	}
	return found, nil
}

func isOwnersEntryPath(p string) bool {
	return path.Base(p) == "OWNERS"
}

// LoadFromLocalDir loads OWNERS files from a local directory tree for dry-run testing
func LoadFromLocalDir(rootDir string) (*Tree, error) {
	files := make(map[string][]byte)
	err := filepath.WalkDir(rootDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == "node_modules" {
				return filepath.SkipDir
			}
			rel, err := filepath.Rel(rootDir, p)
			if err != nil {
				return err
			}
			if isIgnoredOwnersDir(filepath.ToSlash(rel)) {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() != "OWNERS" {
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 || !d.Type().IsRegular() {
			return fmt.Errorf("OWNERS entry %q must be a regular file", p)
		}
		rel, err := filepath.Rel(rootDir, p)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		files[filepath.ToSlash(rel)] = data
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to walk local OWNERS dir %q: %w", rootDir, err)
	}
	return NewTree(files)
}
