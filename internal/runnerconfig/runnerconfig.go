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

// Package runnerconfig loads and validates automation-runner repos.json config
// and untrusted workflow_dispatch reconcile hints.
package runnerconfig

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/agent-substrate/github-automation/internal/ownerscheck"
)

const (
	DefaultBranch      = "main"
	DefaultMergeMethod = "SQUASH"
	maxSweepSeconds    = 24 * 60 * 60
)

var reservedRepos = []string{
	"github-admin",
	"github-automation",
}

// Config holds validated automation-runner defaults, opt-outs, and per-repo overrides.
type Config struct {
	Default      RepoConfig
	Exclude      []string
	Repos        map[string]RepoConfig
	excludeLower map[string]struct{}
	reposLower   map[string]string
}

// RepoConfig holds validated automation settings for one repository or the org default.
type RepoConfig struct {
	Branches      string
	DefaultBranch string
	AutoMerge     bool
	MergeMethod   string
}

type rawRepoConfig struct {
	Branches      *string `json:"branches"`
	DefaultBranch *string `json:"default_branch"`
	AutoMerge     *bool   `json:"auto_merge"`
	MergeMethod   *string `json:"merge_method"`
}

// DispatchInput captures raw untrusted workflow_dispatch inputs sent to automation-runner.
type DispatchInput struct {
	Mode           string
	Repo           string
	HeadSHA        string
	PR             string
	CommentID      string
	BaseRef        string
	MergeGroupHead string
}

// ResolvedDispatch contains validated workflow outputs for a single dispatch.
type ResolvedDispatch struct {
	Mode           string
	Repo           string
	HeadSHA        string
	PR             string
	CommentID      string
	BaseRef        string
	MergeGroupHead string
	Config         RepoConfig
	RunOwners      bool
	RunMergeQueue  bool
	ConcurrencyKey string
}

// LoadFile reads and strictly validates a repos.json file.
func LoadFile(path, selfRepo string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %q: %w", path, err)
	}
	return Parse(data, selfRepo)
}

// Parse strictly decodes and validates a default-in repos.json document.
func Parse(data []byte, selfRepo string) (*Config, error) {
	if err := ValidateBareName(selfRepo); err != nil {
		return nil, fmt.Errorf("invalid self-repo %q: %w", selfRepo, err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))

	tok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("parse repos config: %w", err)
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return nil, errors.New("repos config must be a JSON object")
	}

	cfg := &Config{
		Repos:        make(map[string]RepoConfig),
		excludeLower: make(map[string]struct{}),
		reposLower:   make(map[string]string),
	}
	var hasDefault bool
	seenTop := make(map[string]struct{}, 3)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("parse top-level key: %w", err)
		}
		field, ok := keyTok.(string)
		if !ok {
			return nil, errors.New("top-level key must be a string")
		}
		lower := strings.ToLower(field)
		if _, dup := seenTop[lower]; dup {
			return nil, fmt.Errorf("duplicate top-level key %q", field)
		}
		seenTop[lower] = struct{}{}

		switch field {
		case "default":
			raw, err := decodeRawRepoConfig(dec)
			if err != nil {
				return nil, fmt.Errorf("default: %w", err)
			}
			def, err := validateRepoConfig(raw)
			if err != nil {
				return nil, fmt.Errorf("default: %w", err)
			}
			cfg.Default = def
			hasDefault = true
		case "exclude":
			exclude, excludeLower, err := decodeExcludeList(dec, selfRepo)
			if err != nil {
				return nil, fmt.Errorf("exclude: %w", err)
			}
			cfg.Exclude = exclude
			cfg.excludeLower = excludeLower
		case "repos":
			repos, reposLower, err := decodeRepoMap(dec, selfRepo)
			if err != nil {
				return nil, fmt.Errorf("repos: %w", err)
			}
			cfg.Repos = repos
			cfg.reposLower = reposLower
		default:
			return nil, fmt.Errorf("unknown top-level key %q", field)
		}
	}

	endTok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("parse repos config end: %w", err)
	}
	if endDelim, ok := endTok.(json.Delim); !ok || endDelim != '}' {
		return nil, errors.New("expected closing brace for repos config")
	}
	if err := ensureEOF(dec); err != nil {
		return nil, err
	}
	if !hasDefault {
		return nil, errors.New("default is required")
	}
	for lower, repo := range cfg.reposLower {
		if _, excluded := cfg.excludeLower[lower]; excluded {
			return nil, fmt.Errorf("repository %q cannot appear in both exclude and repos", repo)
		}
	}
	return cfg, nil
}

func decodeExcludeList(dec *json.Decoder, selfRepo string) ([]string, map[string]struct{}, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, nil, err
	}
	if tok == nil {
		return nil, nil, errors.New("must not be null")
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '[' {
		return nil, nil, errors.New("must be an array of repository names")
	}
	var out []string
	seenLower := make(map[string]struct{})
	for dec.More() {
		itemTok, err := dec.Token()
		if err != nil {
			return nil, nil, err
		}
		repo, ok := itemTok.(string)
		if !ok {
			return nil, nil, errors.New("entries must be strings")
		}
		if err := validateConfigurableRepoName(repo, selfRepo, "always excluded"); err != nil {
			return nil, nil, fmt.Errorf("repository %q: %w", repo, err)
		}
		lower := strings.ToLower(repo)
		if _, dup := seenLower[lower]; dup {
			return nil, nil, fmt.Errorf("duplicate repository %q", repo)
		}
		seenLower[lower] = struct{}{}
		out = append(out, repo)
	}
	endTok, err := dec.Token()
	if err != nil {
		return nil, nil, err
	}
	if endDelim, ok := endTok.(json.Delim); !ok || endDelim != ']' {
		return nil, nil, errors.New("expected closing bracket")
	}
	return out, seenLower, nil
}

func decodeRepoMap(dec *json.Decoder, selfRepo string) (map[string]RepoConfig, map[string]string, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, nil, err
	}
	if tok == nil {
		return nil, nil, errors.New("must not be null")
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return nil, nil, errors.New("must be a JSON object")
	}
	out := make(map[string]RepoConfig)
	seenLower := make(map[string]string)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, nil, fmt.Errorf("parse repository key: %w", err)
		}
		repo, ok := keyTok.(string)
		if !ok {
			return nil, nil, errors.New("repository key must be a string")
		}
		if err := validateConfigurableRepoName(repo, selfRepo, "cannot be configured"); err != nil {
			return nil, nil, fmt.Errorf("repository %q: %w", repo, err)
		}
		lower := strings.ToLower(repo)
		if prev, dup := seenLower[lower]; dup {
			return nil, nil, fmt.Errorf("duplicate repository key %q (conflicts with %q)", repo, prev)
		}
		seenLower[lower] = repo

		raw, err := decodeRawRepoConfig(dec)
		if err != nil {
			return nil, nil, fmt.Errorf("repository %q: %w", repo, err)
		}
		cfg, err := validateRepoConfig(raw)
		if err != nil {
			return nil, nil, fmt.Errorf("repository %q: %w", repo, err)
		}
		out[repo] = cfg
	}
	endTok, err := dec.Token()
	if err != nil {
		return nil, nil, err
	}
	if endDelim, ok := endTok.(json.Delim); !ok || endDelim != '}' {
		return nil, nil, errors.New("expected closing brace")
	}
	return out, seenLower, nil
}

func decodeRawRepoConfig(dec *json.Decoder) (*rawRepoConfig, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return nil, errors.New("entry must be an object")
	}
	var raw rawRepoConfig
	seenLower := make(map[string]struct{}, 4)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		field, ok := keyTok.(string)
		if !ok {
			return nil, errors.New("field name must be a string")
		}
		lower := strings.ToLower(field)
		if _, dup := seenLower[lower]; dup {
			return nil, fmt.Errorf("duplicate field %q", field)
		}
		seenLower[lower] = struct{}{}
		valTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		if valTok == nil {
			return nil, fmt.Errorf("field %q must not be null", field)
		}
		switch field {
		case "branches":
			s, ok := valTok.(string)
			if !ok {
				return nil, errors.New("field \"branches\" must be a string")
			}
			raw.Branches = &s
		case "default_branch":
			s, ok := valTok.(string)
			if !ok {
				return nil, errors.New("field \"default_branch\" must be a string")
			}
			raw.DefaultBranch = &s
		case "auto_merge":
			b, ok := valTok.(bool)
			if !ok {
				return nil, errors.New("field \"auto_merge\" must be a boolean")
			}
			raw.AutoMerge = &b
		case "merge_method":
			s, ok := valTok.(string)
			if !ok {
				return nil, errors.New("field \"merge_method\" must be a string")
			}
			raw.MergeMethod = &s
		default:
			return nil, fmt.Errorf("unknown field %q", field)
		}
	}
	endTok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if endDelim, ok := endTok.(json.Delim); !ok || endDelim != '}' {
		return nil, errors.New("expected closing brace for repository entry")
	}
	return &raw, nil
}

func ensureEOF(dec *json.Decoder) error {
	if tok, err := dec.Token(); err != io.EOF {
		if err != nil {
			return fmt.Errorf("trailing content in repos config: %w", err)
		}
		return fmt.Errorf("unexpected trailing JSON token %v", tok)
	}
	return nil
}

func validateRepoConfig(raw *rawRepoConfig) (RepoConfig, error) {
	if raw.Branches == nil {
		return RepoConfig{}, errors.New("branches is required")
	}
	branches := *raw.Branches
	if err := validateSingleLine(branches); err != nil {
		return RepoConfig{}, fmt.Errorf("invalid branches: %w", err)
	}
	if strings.TrimSpace(branches) == "" {
		return RepoConfig{}, errors.New("branches must not be empty")
	}
	if err := ownerscheck.ValidateBranchPatterns(ownerscheck.SplitBranchPatterns(branches)); err != nil {
		return RepoConfig{}, fmt.Errorf("invalid branches: %w", err)
	}

	defaultBranch := DefaultBranch
	if raw.DefaultBranch != nil {
		defaultBranch = *raw.DefaultBranch
		if err := validateBranchRef(defaultBranch, false); err != nil {
			return RepoConfig{}, fmt.Errorf("invalid default_branch: %w", err)
		}
	}

	autoMerge := false
	if raw.AutoMerge != nil {
		autoMerge = *raw.AutoMerge
	}

	mergeMethod := DefaultMergeMethod
	if raw.MergeMethod != nil {
		mergeMethod = *raw.MergeMethod
		switch mergeMethod {
		case "SQUASH", "MERGE", "REBASE":
		default:
			return RepoConfig{}, fmt.Errorf("invalid merge_method %q", mergeMethod)
		}
	}

	return RepoConfig{
		Branches:      branches,
		DefaultBranch: defaultBranch,
		AutoMerge:     autoMerge,
		MergeMethod:   mergeMethod,
	}, nil
}

// SelectRepos filters candidate org repository names against reserved and excluded entries.
func SelectRepos(cfg *Config, selfRepo string, candidates []string) ([]string, error) {
	if err := ValidateBareName(selfRepo); err != nil {
		return nil, fmt.Errorf("invalid self-repo %q: %w", selfRepo, err)
	}
	selected := []string{}
	seenLower := make(map[string]string, len(candidates))
	for _, name := range candidates {
		if err := ValidateBareName(name); err != nil {
			return nil, fmt.Errorf("invalid candidate repository %q: %w", name, err)
		}
		lower := strings.ToLower(name)
		if prev, dup := seenLower[lower]; dup {
			return nil, fmt.Errorf("duplicate candidate repository %q (conflicts with %q)", name, prev)
		}
		seenLower[lower] = name
		if isReservedRepo(name, selfRepo) {
			continue
		}
		if _, excluded := cfg.excludeLower[lower]; excluded {
			continue
		}
		if canonical, ok := cfg.reposLower[lower]; ok && name != canonical {
			return nil, fmt.Errorf("repository %q casing does not match repos override %q", name, canonical)
		}
		selected = append(selected, name)
	}
	slices.Sort(selected)
	return selected, nil
}

// VerifyConfiguredReposPresent fails if any exclude or repos entry does not match a candidate repository.
func VerifyConfiguredReposPresent(cfg *Config, candidates []string) error {
	present := make(map[string]struct{}, len(candidates))
	for _, name := range candidates {
		present[strings.ToLower(name)] = struct{}{}
	}
	for _, name := range cfg.Exclude {
		if _, ok := present[strings.ToLower(name)]; !ok {
			return fmt.Errorf("exclude entry %q does not match any active public repository", name)
		}
	}
	repos := make([]string, 0, len(cfg.Repos))
	for name := range cfg.Repos {
		repos = append(repos, name)
	}
	slices.Sort(repos)
	for _, name := range repos {
		if _, ok := present[strings.ToLower(name)]; !ok {
			return fmt.Errorf("repos override %q does not match any active public repository", name)
		}
	}
	return nil
}

// Resolve validates untrusted dispatch inputs against defaults, opt-outs, and overrides.
func Resolve(cfg *Config, selfRepo string, in DispatchInput) (ResolvedDispatch, error) {
	if err := ValidateBareName(selfRepo); err != nil {
		return ResolvedDispatch{}, fmt.Errorf("invalid self-repo %q: %w", selfRepo, err)
	}
	if err := ValidateBareName(in.Repo); err != nil || isReservedRepo(in.Repo, selfRepo) {
		return ResolvedDispatch{}, errors.New("repository is excluded")
	}
	repoKey := strings.ToLower(in.Repo)
	if _, excluded := cfg.excludeLower[repoKey]; excluded {
		return ResolvedDispatch{}, errors.New("repository is excluded")
	}
	repoCfg := cfg.Default
	if canonical, ok := cfg.reposLower[repoKey]; ok {
		if in.Repo != canonical {
			return ResolvedDispatch{}, errors.New("repository casing does not match repos override")
		}
		repoCfg = cfg.Repos[canonical]
	}
	if in.HeadSHA != "" && !isLowerHex40(in.HeadSHA) {
		return ResolvedDispatch{}, errors.New("invalid head_sha")
	}
	if in.PR != "" {
		if !isPositiveDigits(in.PR) {
			return ResolvedDispatch{}, errors.New("invalid pr")
		}
		if _, err := strconv.Atoi(in.PR); err != nil {
			return ResolvedDispatch{}, errors.New("invalid pr")
		}
	}
	if in.CommentID != "" {
		if !isPositiveDigits(in.CommentID) {
			return ResolvedDispatch{}, errors.New("invalid comment_id")
		}
		if _, err := strconv.ParseInt(in.CommentID, 10, 64); err != nil {
			return ResolvedDispatch{}, errors.New("invalid comment_id")
		}
	}
	if in.MergeGroupHead != "" && !isLowerHex40(in.MergeGroupHead) {
		return ResolvedDispatch{}, errors.New("invalid merge_group_head")
	}
	if in.BaseRef != "" {
		if err := validateBranchRef(in.BaseRef, true); err != nil {
			return ResolvedDispatch{}, fmt.Errorf("invalid base_ref: %w", err)
		}
	}

	res := ResolvedDispatch{
		Mode:           in.Mode,
		Repo:           in.Repo,
		HeadSHA:        in.HeadSHA,
		PR:             in.PR,
		CommentID:      in.CommentID,
		BaseRef:        in.BaseRef,
		MergeGroupHead: in.MergeGroupHead,
		Config:         repoCfg,
	}
	switch in.Mode {
	case "reconcile":
		if in.HeadSHA == "" || in.PR != "" || in.CommentID != "" || in.BaseRef != "" || in.MergeGroupHead != "" {
			return ResolvedDispatch{}, errors.New("reconcile requires only head_sha")
		}
		res.RunOwners = true
		res.RunMergeQueue = true
		res.ConcurrencyKey = repoKey + "-" + in.HeadSHA
	case "merge-queue":
		if in.BaseRef != "" || in.MergeGroupHead != "" {
			return ResolvedDispatch{}, errors.New("merge-queue does not accept base_ref or merge_group_head")
		}
		switch {
		case in.CommentID != "":
			if in.PR == "" || in.HeadSHA != "" {
				return ResolvedDispatch{}, errors.New("merge-queue with comment_id requires pr without head_sha")
			}
			res.ConcurrencyKey = repoKey + "-pr-" + in.PR
		case in.HeadSHA != "":
			if in.PR != "" {
				return ResolvedDispatch{}, errors.New("merge-queue with head_sha does not accept pr")
			}
			res.ConcurrencyKey = repoKey + "-" + in.HeadSHA
		default:
			return ResolvedDispatch{}, errors.New("merge-queue requires head_sha or pr with comment_id")
		}
		res.RunMergeQueue = true
	case "merge-group":
		if in.BaseRef == "" || in.MergeGroupHead == "" || in.HeadSHA != "" || in.PR != "" || in.CommentID != "" {
			return ResolvedDispatch{}, errors.New("merge-group requires only base_ref and merge_group_head")
		}
		res.RunOwners = true
		res.ConcurrencyKey = repoKey + "-mg-" + in.MergeGroupHead
	case "sweep":
		if in.HeadSHA != "" || in.PR != "" || in.CommentID != "" || in.BaseRef != "" || in.MergeGroupHead != "" {
			return ResolvedDispatch{}, errors.New("sweep accepts no target fields")
		}
		res.RunOwners = true
		res.RunMergeQueue = true
		res.ConcurrencyKey = repoKey + "-sweep"
	default:
		return ResolvedDispatch{}, errors.New("unsupported mode")
	}
	return res, nil
}

// OutputPairs formats a validated dispatch for GITHUB_OUTPUT.
func (r ResolvedDispatch) OutputPairs() [][2]string {
	return [][2]string{
		{"mode", r.Mode},
		{"repo", r.Repo},
		{"head_sha", r.HeadSHA},
		{"pr", r.PR},
		{"comment_id", r.CommentID},
		{"base_ref", r.BaseRef},
		{"merge_group_head", r.MergeGroupHead},
		{"branches", r.Config.Branches},
		{"default_branch", r.Config.DefaultBranch},
		{"auto_merge", strconv.FormatBool(r.Config.AutoMerge)},
		{"merge_method", r.Config.MergeMethod},
		{"run_owners", strconv.FormatBool(r.RunOwners)},
		{"run_merge_queue", strconv.FormatBool(r.RunMergeQueue)},
		{"concurrency_key", r.ConcurrencyKey},
	}
}

// ValidateSince accepts "0s" or a positive integer duration in s, m, or h up to 24h.
func ValidateSince(s string) error {
	if s == "0s" {
		return nil
	}
	if len(s) < 2 {
		return errors.New("expected 0s or positive duration in s, m, or h")
	}
	unit := s[len(s)-1]
	digits := s[:len(s)-1]
	if !isPositiveDigits(digits) {
		return errors.New("expected 0s or positive duration in s, m, or h")
	}
	var mult uint64
	switch unit {
	case 's':
		mult = 1
	case 'm':
		mult = 60
	case 'h':
		mult = 3600
	default:
		return errors.New("expected 0s or positive duration in s, m, or h")
	}
	val, err := strconv.ParseUint(digits, 10, 64)
	if err != nil || val > maxSweepSeconds/mult {
		return errors.New("exceeds 24h cap")
	}
	return nil
}

// WriteGitHubOutput writes validated single-line key=value pairs.
func WriteGitHubOutput(w io.Writer, pairs [][2]string) error {
	var buf bytes.Buffer
	for _, p := range pairs {
		k, v := p[0], p[1]
		if k == "" || strings.ContainsAny(k, "=\r\n\x00") {
			return fmt.Errorf("invalid output key %q", k)
		}
		if err := validateSingleLine(v); err != nil {
			return fmt.Errorf("invalid output value for %q: %w", k, err)
		}
		fmt.Fprintf(&buf, "%s=%s\n", k, v)
	}
	_, err := w.Write(buf.Bytes())
	return err
}

func isReservedRepo(name, selfRepo string) bool {
	if strings.EqualFold(name, selfRepo) {
		return true
	}
	for _, reserved := range reservedRepos {
		if strings.EqualFold(name, reserved) {
			return true
		}
	}
	return false
}

func validateConfigurableRepoName(name, selfRepo, reason string) error {
	if err := ValidateBareName(name); err != nil {
		return err
	}
	if strings.EqualFold(name, selfRepo) {
		return fmt.Errorf("runner repository %s", reason)
	}
	for _, reserved := range reservedRepos {
		if strings.EqualFold(name, reserved) {
			return fmt.Errorf("reserved repository %q %s", reserved, reason)
		}
	}
	return nil
}

// ValidateBareName accepts a single ASCII GitHub owner or repository path segment.
func ValidateBareName(name string) error {
	if name == "" || name == "." || name == ".." {
		return errors.New("must be a bare repository name")
	}
	if strings.HasSuffix(strings.ToLower(name), ".git") {
		return errors.New("must not end with .git")
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !isRepoChar(c) {
			return errors.New("contains disallowed characters")
		}
	}
	return nil
}

func validateBranchRef(ref string, allowHeadsPrefix bool) error {
	if err := validateSingleLine(ref); err != nil {
		return err
	}
	if allowHeadsPrefix {
		ref = strings.TrimPrefix(ref, "refs/heads/")
	}
	if strings.HasPrefix(ref, "refs/") {
		return errors.New("invalid branch reference")
	}
	if ref == "" || strings.HasPrefix(ref, "/") || strings.HasSuffix(ref, "/") || strings.HasSuffix(ref, ".lock") {
		return errors.New("invalid branch reference")
	}
	if strings.Contains(ref, "..") || strings.Contains(ref, "//") {
		return errors.New("invalid branch reference")
	}
	for _, seg := range strings.Split(ref, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return errors.New("invalid branch reference")
		}
	}
	for _, r := range ref {
		if unicode.IsSpace(r) || r > unicode.MaxASCII || (!isRepoChar(byte(r)) && r != '/') {
			return errors.New("invalid branch reference")
		}
	}
	return nil
}

func validateSingleLine(s string) error {
	for _, r := range s {
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf) {
			return errors.New("must be a single line without control characters")
		}
	}
	return nil
}

func isRepoChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-'
}

func isLowerHex40(s string) bool {
	if len(s) != 40 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func isPositiveDigits(s string) bool {
	if len(s) == 0 || s[0] < '1' || s[0] > '9' {
		return false
	}
	for i := 1; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
