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
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	gh "github.com/agent-substrate/github-automation/internal/github"
)

// Config represents a single OWNERS file
// No OWNERS_ALIASES or GitHub teams are supported.
// EmeritusApprovers and EmeritusReviewers are documentary only and grant no permissions.
type Config struct {
	Approvers         []string
	Reviewers         []string
	EmeritusApprovers []string
	EmeritusReviewers []string
	Options           Options
}

// Options configures inheritance for a single OWNERS file
type Options struct {
	NoParentOwners bool
}

const (
	maxOwnersFileBytes = 1 << 20 // 1 MiB
	// cap cumulative raw blob bytes per GraphQL batch so worst-case 6x JSON escaping stays below github's 20 MiB response limit
	maxGraphQLBatchBytes = 2 << 20 // 2 MiB
)

// GitHub usernames are 1-39 chars, alphanumeric or single hyphens, no leading/trailing hyphen.
// We also allow underscores for enterprise-managed user handles, while rejecting
// slashes (teams), @ prefixes, brackets (bots), and whitespace.
var validUsernameRE = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9_-]{0,37}[a-zA-Z0-9])?$`)

type parseSection int

const (
	sectionNone parseSection = iota
	sectionApprovers
	sectionReviewers
	sectionEmeritusApprovers
	sectionEmeritusReviewers
	sectionOptions
)

// Parse parses and validates a single OWNERS document using a strict YAML subset.
// Supports only top-level approvers, reviewers, emeritus_approvers, emeritus_reviewers,
// and options (no_parent_owners), rejecting anchors, aliases, merge keys, multi-document
// files, tabs, duplicate keys, and unknown fields.
func Parse(data []byte) (Config, error) {
	if len(data) > maxOwnersFileBytes {
		return Config{}, fmt.Errorf("OWNERS file exceeds %d bytes", maxOwnersFileBytes)
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return Config{}, errors.New("OWNERS file contains NUL byte")
	}
	if !utf8.Valid(data) {
		return Config{}, errors.New("OWNERS file must be valid UTF-8")
	}
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	if strings.ContainsRune(text, '\r') {
		return Config{}, errors.New("OWNERS file contains bare carriage return")
	}
	for _, r := range text {
		if (unicode.IsControl(r) && r != '\n' && r != '\t') || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp) {
			return Config{}, errors.New("OWNERS file contains disallowed control or format character")
		}
	}

	var (
		cfg                   Config
		section               = sectionNone
		sectionAllowsBlock    bool
		seqIndent             = -1
		optIndent             = -1
		seenDocStart          bool
		seenDocEnd            bool
		seenAnyContent        bool
		seenApprovers         bool
		seenReviewers         bool
		seenEmeritusApprovers bool
		seenEmeritusReviewers bool
		seenOptions           bool
		seenNoParent          bool
	)

	lines := strings.Split(text, "\n")
	for i, rawLine := range lines {
		lineNum := i + 1
		if strings.Trim(rawLine, " \t") == "" {
			continue
		}
		indent := 0
		for indent < len(rawLine) && rawLine[indent] == ' ' {
			indent++
		}
		if indent < len(rawLine) && rawLine[indent] == '\t' {
			return Config{}, fmt.Errorf("failed to parse OWNERS line %d: tabs are not allowed for indentation", lineNum)
		}
		trimmed := rawLine[indent:]
		if trimmed[0] == '#' {
			continue
		}
		if seenDocEnd {
			return Config{}, fmt.Errorf("OWNERS file must contain a single yaml document (unexpected content on line %d)", lineNum)
		}
		if indent == 0 && isDocMarker(trimmed, "---") {
			if seenDocStart || seenAnyContent {
				return Config{}, errors.New("OWNERS file must contain a single yaml document")
			}
			if !isBlankOrComment(trimmed[3:]) {
				return Config{}, fmt.Errorf("failed to parse OWNERS line %d: unexpected content after ---", lineNum)
			}
			seenDocStart = true
			continue
		}
		if indent == 0 && isDocMarker(trimmed, "...") {
			if !isBlankOrComment(trimmed[3:]) {
				return Config{}, fmt.Errorf("failed to parse OWNERS line %d: unexpected content after document end marker", lineNum)
			}
			seenDocEnd = true
			continue
		}
		seenAnyContent = true

		// Block sequence item ("- handle").
		if trimmed[0] == '-' && (len(trimmed) == 1 || trimmed[1] == ' ' || trimmed[1] == '\t') {
			isHandleSection := section == sectionApprovers || section == sectionReviewers ||
				section == sectionEmeritusApprovers || section == sectionEmeritusReviewers
			if !sectionAllowsBlock || !isHandleSection {
				return Config{}, fmt.Errorf("failed to parse OWNERS line %d: unexpected list item", lineNum)
			}
			if seqIndent == -1 {
				seqIndent = indent
			} else if indent != seqIndent {
				return Config{}, fmt.Errorf("failed to parse OWNERS line %d: inconsistent list indentation", lineNum)
			}
			if len(trimmed) == 1 {
				return Config{}, fmt.Errorf("failed to parse OWNERS line %d: empty list item", lineNum)
			}
			if trimmed[1] == '\t' {
				return Config{}, fmt.Errorf("failed to parse OWNERS line %d: tab after '-' is not allowed", lineNum)
			}
			handle, err := parseScalarHandle(trimmed[1:])
			if err != nil {
				return Config{}, fmt.Errorf("failed to parse OWNERS line %d: %w", lineNum, err)
			}
			switch section {
			case sectionApprovers:
				cfg.Approvers = append(cfg.Approvers, handle)
			case sectionReviewers:
				cfg.Reviewers = append(cfg.Reviewers, handle)
			case sectionEmeritusApprovers:
				cfg.EmeritusApprovers = append(cfg.EmeritusApprovers, handle)
			case sectionEmeritusReviewers:
				cfg.EmeritusReviewers = append(cfg.EmeritusReviewers, handle)
			}
			continue
		}

		// Indented key under options:.
		if indent > 0 {
			if !sectionAllowsBlock || section != sectionOptions {
				return Config{}, fmt.Errorf("failed to parse OWNERS line %d: unexpected indentation", lineNum)
			}
			if optIndent == -1 {
				optIndent = indent
			} else if indent != optIndent {
				return Config{}, fmt.Errorf("failed to parse OWNERS line %d: inconsistent options indentation", lineNum)
			}
			key, val, ok := strings.Cut(trimmed, ":")
			if !ok {
				return Config{}, fmt.Errorf("failed to parse OWNERS line %d: expected key: value under options", lineNum)
			}
			if val != "" && val[0] != ' ' && val[0] != '\t' {
				return Config{}, fmt.Errorf("failed to parse OWNERS line %d: expected space after ':'", lineNum)
			}
			if key != "no_parent_owners" {
				return Config{}, fmt.Errorf("failed to parse OWNERS line %d: unknown option %q", lineNum, key)
			}
			if seenNoParent {
				return Config{}, fmt.Errorf("failed to parse OWNERS line %d: duplicate option %q", lineNum, key)
			}
			seenNoParent = true
			rawBool := strings.Trim(stripInlineComment(val), " \t")
			switch rawBool {
			case "true":
				cfg.Options.NoParentOwners = true
			case "false":
				cfg.Options.NoParentOwners = false
			default:
				return Config{}, fmt.Errorf("failed to parse OWNERS line %d: invalid boolean %q for no_parent_owners", lineNum, rawBool)
			}
			continue
		}

		// Top-level mapping key (indent == 0).
		sectionAllowsBlock = false
		seqIndent = -1
		optIndent = -1

		key, val, ok := strings.Cut(trimmed, ":")
		if !ok {
			return Config{}, fmt.Errorf("failed to parse OWNERS line %d: expected top-level key", lineNum)
		}
		if val != "" && val[0] != ' ' && val[0] != '\t' {
			return Config{}, fmt.Errorf("failed to parse OWNERS line %d: expected space after ':'", lineNum)
		}
		val = strings.TrimLeft(val, " \t")

		switch key {
		case "approvers":
			if seenApprovers {
				return Config{}, fmt.Errorf("failed to parse OWNERS line %d: duplicate field %q", lineNum, key)
			}
			seenApprovers = true
			section = sectionApprovers
			if isBlankOrComment(val) {
				sectionAllowsBlock = true
			} else if strings.HasPrefix(val, "[") {
				handles, err := parseFlowHandles(val)
				if err != nil {
					return Config{}, fmt.Errorf("failed to parse OWNERS line %d: %w", lineNum, err)
				}
				cfg.Approvers = handles
			} else {
				return Config{}, fmt.Errorf("failed to parse OWNERS line %d: invalid value for approvers", lineNum)
			}
		case "reviewers":
			if seenReviewers {
				return Config{}, fmt.Errorf("failed to parse OWNERS line %d: duplicate field %q", lineNum, key)
			}
			seenReviewers = true
			section = sectionReviewers
			if isBlankOrComment(val) {
				sectionAllowsBlock = true
			} else if strings.HasPrefix(val, "[") {
				handles, err := parseFlowHandles(val)
				if err != nil {
					return Config{}, fmt.Errorf("failed to parse OWNERS line %d: %w", lineNum, err)
				}
				cfg.Reviewers = handles
			} else {
				return Config{}, fmt.Errorf("failed to parse OWNERS line %d: invalid value for reviewers", lineNum)
			}
		case "emeritus_approvers":
			if seenEmeritusApprovers {
				return Config{}, fmt.Errorf("failed to parse OWNERS line %d: duplicate field %q", lineNum, key)
			}
			seenEmeritusApprovers = true
			section = sectionEmeritusApprovers
			if isBlankOrComment(val) {
				sectionAllowsBlock = true
			} else if strings.HasPrefix(val, "[") {
				handles, err := parseFlowHandles(val)
				if err != nil {
					return Config{}, fmt.Errorf("failed to parse OWNERS line %d: %w", lineNum, err)
				}
				cfg.EmeritusApprovers = handles
			} else {
				return Config{}, fmt.Errorf("failed to parse OWNERS line %d: invalid value for emeritus_approvers", lineNum)
			}
		case "emeritus_reviewers":
			if seenEmeritusReviewers {
				return Config{}, fmt.Errorf("failed to parse OWNERS line %d: duplicate field %q", lineNum, key)
			}
			seenEmeritusReviewers = true
			section = sectionEmeritusReviewers
			if isBlankOrComment(val) {
				sectionAllowsBlock = true
			} else if strings.HasPrefix(val, "[") {
				handles, err := parseFlowHandles(val)
				if err != nil {
					return Config{}, fmt.Errorf("failed to parse OWNERS line %d: %w", lineNum, err)
				}
				cfg.EmeritusReviewers = handles
			} else {
				return Config{}, fmt.Errorf("failed to parse OWNERS line %d: invalid value for emeritus_reviewers", lineNum)
			}
		case "options":
			if seenOptions {
				return Config{}, fmt.Errorf("failed to parse OWNERS line %d: duplicate field %q", lineNum, key)
			}
			seenOptions = true
			section = sectionOptions
			if isBlankOrComment(val) {
				sectionAllowsBlock = true
			} else if strings.HasPrefix(val, "{") {
				if err := parseEmptyFlowMap(val); err != nil {
					return Config{}, fmt.Errorf("failed to parse OWNERS line %d: %w", lineNum, err)
				}
			} else {
				return Config{}, fmt.Errorf("failed to parse OWNERS line %d: invalid value for options", lineNum)
			}
		default:
			return Config{}, fmt.Errorf("failed to parse OWNERS line %d: unknown field %q", lineNum, key)
		}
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
	cfg.EmeritusApprovers, err = normalizeHandles("emeritus_approvers", cfg.EmeritusApprovers)
	if err != nil {
		return Config{}, err
	}
	cfg.EmeritusReviewers, err = normalizeHandles("emeritus_reviewers", cfg.EmeritusReviewers)
	if err != nil {
		return Config{}, err
	}
	if cfg.Options.NoParentOwners && len(cfg.Approvers) == 0 {
		return Config{}, fmt.Errorf("OWNERS file with no_parent_owners must list at least one approver")
	}
	return cfg, nil
}

func isBlankOrComment(s string) bool {
	s = strings.TrimLeft(s, " \t")
	return s == "" || s[0] == '#'
}

func isDocMarker(s, marker string) bool {
	return strings.HasPrefix(s, marker) && (len(s) == len(marker) || s[len(marker)] == ' ' || s[len(marker)] == '\t')
}

func stripInlineComment(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] == '#' && (i == 0 || s[i-1] == ' ' || s[i-1] == '\t') {
			return s[:i]
		}
	}
	return s
}

func validTrailingAfterToken(after string) bool {
	if after == "" {
		return true
	}
	return (after[0] == ' ' || after[0] == '\t') && isBlankOrComment(after)
}

func parseScalarHandle(raw string) (string, error) {
	s := strings.TrimLeft(raw, " \t")
	if s == "" || s[0] == '#' {
		return "", errors.New("empty list item")
	}
	if s[0] == '"' || s[0] == '\'' {
		quote := s[0]
		end := strings.IndexByte(s[1:], quote)
		if end < 0 {
			return "", errors.New("unterminated quoted string")
		}
		val := s[1 : 1+end]
		if !validTrailingAfterToken(s[2+end:]) {
			return "", errors.New("unexpected trailing content after quoted handle")
		}
		return val, nil
	}
	val := strings.TrimRight(stripInlineComment(s), " \t")
	if val == "" {
		return "", errors.New("empty list item")
	}
	if isYAMLNull(val) {
		return "", fmt.Errorf("unquoted null value %q is not allowed", val)
	}
	return val, nil
}

func isYAMLNull(s string) bool {
	return s == "null" || s == "Null" || s == "NULL" || s == "~"
}

func parseFlowHandles(raw string) ([]string, error) {
	i := 1 // skip '['
	for i < len(raw) && (raw[i] == ' ' || raw[i] == '\t') {
		i++
	}
	if i < len(raw) && raw[i] == ']' {
		if !validTrailingAfterToken(raw[i+1:]) {
			return nil, errors.New("unexpected trailing content after flow sequence")
		}
		return nil, nil
	}
	var out []string
	for {
		for i < len(raw) && (raw[i] == ' ' || raw[i] == '\t') {
			i++
		}
		if i >= len(raw) {
			return nil, errors.New("unterminated flow sequence")
		}
		var val string
		if raw[i] == '"' || raw[i] == '\'' {
			quote := raw[i]
			end := strings.IndexByte(raw[i+1:], quote)
			if end < 0 {
				return nil, errors.New("unterminated quoted handle in flow sequence")
			}
			val = raw[i+1 : i+1+end]
			i += 2 + end
		} else {
			start := i
			for i < len(raw) && raw[i] != ',' && raw[i] != ']' {
				if raw[i] == '[' || raw[i] == '{' || raw[i] == '}' || raw[i] == '"' || raw[i] == '\'' || raw[i] == '#' {
					return nil, errors.New("unexpected syntax in flow sequence")
				}
				i++
			}
			val = strings.TrimRight(raw[start:i], " \t")
			if val == "" {
				return nil, errors.New("empty entry in flow sequence")
			}
			if isYAMLNull(val) {
				return nil, fmt.Errorf("unquoted null value %q in flow sequence is not allowed", val)
			}
		}
		out = append(out, val)
		for i < len(raw) && (raw[i] == ' ' || raw[i] == '\t') {
			i++
		}
		if i >= len(raw) {
			return nil, errors.New("unterminated flow sequence")
		}
		switch raw[i] {
		case ',':
			i++
		case ']':
			if !validTrailingAfterToken(raw[i+1:]) {
				return nil, errors.New("unexpected trailing content after flow sequence")
			}
			return out, nil
		default:
			return nil, errors.New("unexpected character in flow sequence")
		}
	}
}

func parseEmptyFlowMap(raw string) error {
	i := 1 // skip '{'
	for i < len(raw) && (raw[i] == ' ' || raw[i] == '\t') {
		i++
	}
	if i >= len(raw) || raw[i] != '}' {
		return errors.New("only empty flow mapping {} is supported for options")
	}
	if !validTrailingAfterToken(raw[i+1:]) {
		return errors.New("unexpected trailing content after options mapping")
	}
	return nil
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

type unloadedOwnerFile struct {
	path string
	sha  string
	size int64
}

// Tree holds all parsed OWNERS files for a repository snapshot
type Tree struct {
	// byDir maps cleaned posix directory ("." for root) to parsed OWNERS config.
	byDir map[string]Config
	// owner, repo, baseSHA, truncated, and unloadedOwners record metadata from LoadFromSHA so
	// LookupAnyMember can lazily inspect sibling OWNERS files without re-listing the tree.
	owner          string
	repo           string
	baseSHA        string
	truncated      bool
	unloadedOwners []unloadedOwnerFile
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
	if c == "OWNERS" {
		return true
	}
	return isOwnersAliasOrNonTerminalPath(c)
}

// IsOwnersPath reports whether filePath is an active OWNERS file, OWNERS_ALIASES,
// or beneath a non-terminal OWNERS directory segment outside ignored vendor paths.
// Non-canonical paths fail closed as true.
func IsOwnersPath(filePath string) bool {
	c, err := CleanPath(filePath)
	if err != nil {
		return true
	}
	if isActiveOwnersFilePath(c) {
		return true
	}
	return isOwnersAliasOrNonTerminalPath(c)
}

func isOwnersAliasOrNonTerminalPath(clean string) bool {
	if clean == "OWNERS_ALIASES" || strings.HasPrefix(clean, "OWNERS_ALIASES/") {
		return true
	}
	segs := strings.Split(clean, "/")
	// non-terminal OWNERS directory segments stay root-only; terminal <dir>/OWNERS outside .github follows directory ownership
	for i := 0; i < len(segs)-1; i++ {
		if segs[i] == "OWNERS" && !isIgnoredOwnersDir(strings.Join(segs[:i], "/")) {
			return true
		}
	}
	return false
}

func isActiveOwnersFilePath(clean string) bool {
	return path.Base(clean) == "OWNERS" && !isIgnoredOwnersDir(path.Dir(clean))
}

// isIgnoredOwnersDir reports whether OWNERS files under cleaned directory dir are ignored.
// Skips OWNERS files inside vendor/<subdir>/... at any depth (while honoring vendor/OWNERS
// and <dir>/vendor/OWNERS) and anywhere under node_modules/.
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

	if isActiveOwnersFilePath(c) {
		// root approvers can always edit or recover any OWNERS file, even under no_parent_owners
		for _, a := range t.byDir["."].Approvers {
			seen[a] = struct{}{}
		}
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

// IsAnyApprover reports whether login appears as an approver in any loaded OWNERS file
func (t *Tree) IsAnyApprover(login string) bool {
	lower := strings.ToLower(login)
	for _, cfg := range t.byDir {
		if slices.Contains(cfg.Approvers, lower) {
			return true
		}
	}
	return false
}

// IsAnyMember reports whether login appears as an approver or reviewer in any loaded OWNERS file
func (t *Tree) IsAnyMember(login string) bool {
	lower := strings.ToLower(login)
	for _, cfg := range t.byDir {
		if slices.Contains(cfg.Approvers, lower) || slices.Contains(cfg.Reviewers, lower) {
			return true
		}
	}
	return false
}

// FileReader reads a file at an immutable commit SHA.
type FileReader interface {
	GetFileRaw(ctx context.Context, owner, repo, ref, filePath string) ([]byte, error)
}

// BlobBatchReader optionally fetches multiple git blobs by immutable blob SHA in batched GraphQL queries.
type BlobBatchReader interface {
	GetBlobsBySHA(ctx context.Context, owner, repo string, shas []string) (map[string]gh.BlobObject, error)
}

// BlobFileReader optionally caches raw file reads by immutable blob SHA across commits.
type BlobFileReader interface {
	GetFileRawByBlob(ctx context.Context, owner, repo, ref, filePath, blobSHA string) ([]byte, error)
}

// MemberLookupResult reports the outcome of LookupAnyMember.
type MemberLookupResult struct {
	Matched   bool // true when at least one login matched an active OWNERS file
	Truncated bool // true when the git tree listing was truncated so unloaded siblings could not be scanned
	Capped    bool // true when unloaded sibling scanning stopped at Limit without a match
	Limit     int  // cap applied when Capped is true
}

// LookupAnyMember checks whether any login in logins appears as an approver or reviewer
// in any active OWNERS file at the commit this tree was loaded from.
// Already-loaded OWNERS files are checked in memory first. If none match, remaining
// active 100644 OWNERS files within maxOwnersFileBytes from the initial tree listing are
// fetched remotely from the recorded (owner, repo, baseSHA) via r (shallowest first,
// capped at MaxPeerOwnersFiles) without re-listing the git tree, stopping on the first
// match. When r also implements BlobBatchReader and tree entries carry blob SHAs,
// siblings are fetched in GraphQL batches bounded by gh.MaxGraphQLBlobBatch and
// maxGraphQLBatchBytes (falling back to GetFileRaw for truncated, null-text,
// byte-size-mismatched, or SHA-less entries; using BlobFileReader when available). On
// truncated git trees or past MaxPeerOwnersFiles, lookup fails closed to already-checked
// files and sets Truncated or Capped on the returned result. Unrelated sibling OWNERS
// files with invalid syntax or binary content are skipped so they grant no membership
// without breaking directory isolation; API/transport errors and nil readers for unloaded
// siblings fail closed.
func (t *Tree) LookupAnyMember(ctx context.Context, r FileReader, logins []string) (MemberLookupResult, error) {
	if len(logins) == 0 {
		return MemberLookupResult{}, nil
	}
	needles := make([]string, 0, len(logins))
	seen := make(map[string]struct{}, len(logins))
	for _, raw := range logins {
		if raw == "" {
			continue
		}
		lower := strings.ToLower(raw)
		if _, dup := seen[lower]; dup {
			continue
		}
		seen[lower] = struct{}{}
		if t.IsAnyMember(lower) {
			return MemberLookupResult{Matched: true}, nil
		}
		needles = append(needles, lower)
	}
	if len(needles) == 0 {
		return MemberLookupResult{}, nil
	}
	if t.truncated {
		return MemberLookupResult{Truncated: true}, nil
	}
	if t.baseSHA == "" || len(t.unloadedOwners) == 0 {
		return MemberLookupResult{}, nil
	}
	if t.owner == "" || t.repo == "" {
		return MemberLookupResult{}, fmt.Errorf("tree repository metadata is required to check unloaded OWNERS files at %s", t.baseSHA)
	}
	if r == nil {
		return MemberLookupResult{}, fmt.Errorf("file reader is required to check unloaded OWNERS files at %s", t.baseSHA)
	}

	limit := len(t.unloadedOwners)
	capped := false
	if limit > MaxPeerOwnersFiles {
		limit = MaxPeerOwnersFiles
		capped = true
	}
	targets := t.unloadedOwners[:limit]

	matchesAny := func(data []byte) bool {
		cfg, err := Parse(data)
		if err != nil {
			// skip malformed unrelated sibling OWNERS files (fail closed for membership)
			return false
		}
		for _, lower := range needles {
			if slices.Contains(cfg.Approvers, lower) || slices.Contains(cfg.Reviewers, lower) {
				return true
			}
		}
		return false
	}

	var blobFileReader BlobFileReader
	if bfr, ok := r.(BlobFileReader); ok {
		blobFileReader = bfr
	}
	readRaw := func(f unloadedOwnerFile) ([]byte, error) {
		if blobFileReader != nil && f.sha != "" {
			return blobFileReader.GetFileRawByBlob(ctx, t.owner, t.repo, t.baseSHA, f.path, f.sha)
		}
		return r.GetFileRaw(ctx, t.owner, t.repo, t.baseSHA, f.path)
	}

	checkedSHAs := make(map[string]struct{})
	if br, ok := r.(BlobBatchReader); ok {
		for start := 0; start < len(targets); {
			var (
				batchSHAs  []string
				batchBytes int64
				end        = start
			)
			batchSeen := make(map[string]struct{})
			for end < len(targets) {
				f := targets[end]
				if f.sha != "" {
					_, alreadyChecked := checkedSHAs[f.sha]
					_, dupInBatch := batchSeen[f.sha]
					if !alreadyChecked && !dupInBatch {
						// Charge missing/zero sizes conservatively so omitted tree sizes cannot pack past the 20 MiB response limit.
						size := f.size
						if size <= 0 {
							size = maxOwnersFileBytes
						}
						if len(batchSHAs) >= gh.MaxGraphQLBlobBatch || (len(batchSHAs) > 0 && batchBytes+size > maxGraphQLBatchBytes) {
							break
						}
						batchSeen[f.sha] = struct{}{}
						batchSHAs = append(batchSHAs, f.sha)
						batchBytes += size
					}
				}
				end++
				if len(batchSHAs) == 0 && end-start >= gh.MaxGraphQLBlobBatch {
					break
				}
			}
			chunk := targets[start:end]
			start = end

			var blobs map[string]gh.BlobObject
			if len(batchSHAs) > 0 {
				var err error
				blobs, err = br.GetBlobsBySHA(ctx, t.owner, t.repo, batchSHAs)
				if err != nil {
					return MemberLookupResult{}, fmt.Errorf("failed to batch-read OWNERS blobs at %s: %w", t.baseSHA, err)
				}
			}

			for _, f := range chunk {
				if f.sha != "" {
					if _, alreadyChecked := checkedSHAs[f.sha]; alreadyChecked {
						continue
					}
					checkedSHAs[f.sha] = struct{}{}
					blob, exists := blobs[f.sha]
					if !exists {
						return MemberLookupResult{}, fmt.Errorf("missing blob %q for %q at %s", f.sha, f.path, t.baseSHA)
					}
					if blob.ByteSize > maxOwnersFileBytes || blob.IsBinary {
						continue
					}
					if blob.HasText && !blob.IsTruncated && int64(len(blob.Text)) == blob.ByteSize {
						if matchesAny([]byte(blob.Text)) {
							return MemberLookupResult{Matched: true}, nil
						}
						continue
					}
				}
				data, err := readRaw(f)
				if err != nil {
					return MemberLookupResult{}, fmt.Errorf("failed to read %q at %s: %w", f.path, t.baseSHA, err)
				}
				if matchesAny(data) {
					return MemberLookupResult{Matched: true}, nil
				}
			}
		}
	} else {
		for _, f := range targets {
			if f.sha != "" {
				if _, alreadyChecked := checkedSHAs[f.sha]; alreadyChecked {
					continue
				}
				checkedSHAs[f.sha] = struct{}{}
			}
			data, err := readRaw(f)
			if err != nil {
				return MemberLookupResult{}, fmt.Errorf("failed to read %q at %s: %w", f.path, t.baseSHA, err)
			}
			if matchesAny(data) {
				return MemberLookupResult{Matched: true}, nil
			}
		}
	}
	if capped {
		return MemberLookupResult{Capped: true, Limit: MaxPeerOwnersFiles}, nil
	}
	return MemberLookupResult{}, nil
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

	var (
		ownersPaths    []string
		unloadedOwners []unloadedOwnerFile
	)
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
		unloadedInTree := make(map[string]unloadedOwnerFile)
		for _, entry := range entries {
			if entry.Type == "tree" {
				continue
			}
			if isRootOwnersAliasesPath(entry.Path) {
				return nil, fmt.Errorf("OWNERS_ALIASES is not supported (%q at %s)", entry.Path, sha)
			}
			if !isOwnersEntryPath(entry.Path) {
				continue
			}
			approx := strings.TrimLeft(path.Clean(entry.Path), "/")
			if _, needed := candidateSet[approx]; !needed {
				if clean, err := CleanPath(entry.Path); err == nil && !isIgnoredOwnersDir(path.Dir(clean)) && entry.Mode == "100644" && entry.Size >= 0 && entry.Size <= maxOwnersFileBytes {
					unloadedInTree[clean] = unloadedOwnerFile{path: clean, sha: entry.SHA, size: entry.Size}
				}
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
		if len(unloadedInTree) > 0 {
			unloadedOwners = make([]unloadedOwnerFile, 0, len(unloadedInTree))
			for _, f := range unloadedInTree {
				unloadedOwners = append(unloadedOwners, f)
			}
			// check shallower OWNERS files first so common area files match before deep leaves
			slices.SortFunc(unloadedOwners, func(a, b unloadedOwnerFile) int {
				if da, db := strings.Count(a.path, "/"), strings.Count(b.path, "/"); da != db {
					return da - db
				}
				return strings.Compare(a.path, b.path)
			})
		}
	default:
		ownersInTree := make(map[string]struct{})
		for _, entry := range entries {
			if entry.Type == "tree" {
				continue
			}
			if isRootOwnersAliasesPath(entry.Path) {
				return nil, fmt.Errorf("OWNERS_ALIASES is not supported (%q at %s)", entry.Path, sha)
			}
			if !isOwnersEntryPath(entry.Path) {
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
	tree.owner = owner
	tree.repo = repo
	tree.baseSHA = sha
	tree.truncated = truncated
	tree.unloadedOwners = unloadedOwners
	return tree, nil
}

const (
	// MaxValidateChangedOwners caps how many active OWNERS files a single PR or merge-group
	// commit can modify so one PR cannot exhaust the shared installation API rate limit.
	MaxValidateChangedOwners = 200
	// MaxPeerOwnersFiles caps how many unloaded sibling OWNERS files HasAnyMember fetches
	// lazily when checking second-person review membership on self-approved PRs.
	MaxPeerOwnersFiles = 200
	// MaxValidateChangedOwnersDepth caps the maximum directory depth (slash count) of any
	// changed active OWNERS path validated at PR head or merge-group commit.
	MaxValidateChangedOwnersDepth = 32
	// maxValidateChangedOwnersDirLookups caps distinct directory tree lookups per validation call.
	maxValidateChangedOwnersDirLookups = 500
)

// ValidationError indicates a deterministic PR-content OWNERS validation failure
// (invalid syntax, unsupported OWNERS_ALIASES, wrong git mode, deleted/empty root OWNERS,
// or exceeding MaxValidateChangedOwners/depth limits), as opposed to a transient API or transport error.
type ValidationError struct {
	Msg string
}

func (e *ValidationError) Error() string { return e.Msg }

type dirTreeLoader struct {
	r                RepoReader
	owner            string
	repo             string
	rootSHA          string
	ignoreSymlinkDir bool
	maxLookups       int
	lookups          int
	dirCache         map[string]map[string]gh.TreeEntry
}

func newDirTreeLoader(r RepoReader, owner, repo, rootSHA string, ignoreSymlinkDir bool, maxLookups int) *dirTreeLoader {
	return &dirTreeLoader{
		r:                r,
		owner:            owner,
		repo:             repo,
		rootSHA:          rootSHA,
		ignoreSymlinkDir: ignoreSymlinkDir,
		maxLookups:       maxLookups,
		dirCache:         make(map[string]map[string]gh.TreeEntry),
	}
}

func (l *dirTreeLoader) loadDir(ctx context.Context, dir string) (map[string]gh.TreeEntry, bool, error) {
	if cached, seen := l.dirCache[dir]; seen {
		return cached, cached != nil, nil
	}
	treeSHA := l.rootSHA
	if dir != "" {
		parent, name := "", dir
		if idx := strings.LastIndexByte(dir, '/'); idx >= 0 {
			parent, name = dir[:idx], dir[idx+1:]
		}
		parentEntries, exists, err := l.loadDir(ctx, parent)
		if err != nil || !exists {
			if err == nil {
				l.dirCache[dir] = nil
			}
			return nil, false, err
		}
		entry, ok := parentEntries[name]
		if !ok {
			l.dirCache[dir] = nil
			return nil, false, nil
		}
		if entry.Mode == "120000" {
			if l.ignoreSymlinkDir {
				l.dirCache[dir] = nil
				return nil, false, nil
			}
			return nil, false, fmt.Errorf("ancestor directory %q at %s is a symlink", dir, l.rootSHA)
		}
		if entry.Type != "tree" {
			l.dirCache[dir] = nil
			return nil, false, nil
		}
		if entry.SHA == "" {
			return nil, false, fmt.Errorf("directory tree entry %q at %s has empty sha", dir, l.rootSHA)
		}
		treeSHA = entry.SHA
	}
	if l.maxLookups > 0 && l.lookups >= l.maxLookups {
		return nil, false, &ValidationError{Msg: fmt.Sprintf("changed OWNERS directory lookups exceed %d cap", l.maxLookups)}
	}
	l.lookups++
	entries, truncated, err := l.r.ListTreeNonRecursive(ctx, l.owner, l.repo, treeSHA)
	if err != nil {
		return nil, false, fmt.Errorf("failed to list git tree for %q at %s: %w", dir, l.rootSHA, err)
	}
	if truncated {
		return nil, false, fmt.Errorf("git tree for directory %q at %s was truncated", dir, l.rootSHA)
	}
	byName := make(map[string]gh.TreeEntry, len(entries))
	for _, entry := range entries {
		if _, dup := byName[entry.Path]; dup {
			return nil, false, fmt.Errorf("duplicate git tree entry %q in %q at %s", entry.Path, dir, l.rootSHA)
		}
		byName[entry.Path] = entry
	}
	l.dirCache[dir] = byName
	return byName, true, nil
}

func resolveTruncatedOwners(ctx context.Context, r RepoReader, owner, repo, rootSHA string, candidates []string) ([]string, error) {
	loader := newDirTreeLoader(r, owner, repo, rootSHA, false, 0)
	var found []string
	for _, cand := range candidates {
		dir := path.Dir(cand)
		if dir == "." {
			dir = ""
		}
		entries, exists, err := loader.loadDir(ctx, dir)
		if err != nil {
			return nil, err
		}
		if !exists {
			continue
		}
		if dir == "" {
			if aliasEntry, ok := entries["OWNERS_ALIASES"]; ok && aliasEntry.Type != "tree" {
				return nil, fmt.Errorf("OWNERS_ALIASES is not supported (\"OWNERS_ALIASES\" at %s)", rootSHA)
			}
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

// ChangedOwnersPaths returns the sorted, deduplicated active OWNERS and root OWNERS_ALIASES
// paths present in changedPaths without making any repository API calls.
func ChangedOwnersPaths(changedPaths []string) ([]string, error) {
	var targets []string
	seen := make(map[string]struct{})
	for _, raw := range changedPaths {
		clean, err := CleanPath(raw)
		if err != nil {
			return nil, err
		}
		if !isRootOwnersAliasesPath(clean) && !isActiveOwnersFilePath(clean) {
			continue
		}
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		targets = append(targets, clean)
	}
	slices.Sort(targets)
	return targets, nil
}

// ValidateChangedOwners verifies any active OWNERS or OWNERS_ALIASES paths in changedPaths at sha
// so a PR cannot land invalid OWNERS syntax, symlinks, OWNERS_ALIASES, or delete root OWNERS.
// Deterministic content/syntax rejections return *ValidationError; API or transport failures return a plain error.
func ValidateChangedOwners(ctx context.Context, r RepoReader, owner, repo, sha string, changedPaths []string) error {
	if sha == "" {
		return fmt.Errorf("sha is required")
	}
	targets, err := ChangedOwnersPaths(changedPaths)
	if err != nil {
		return err
	}
	if len(targets) == 0 {
		return nil
	}
	if len(targets) > MaxValidateChangedOwners {
		return &ValidationError{Msg: fmt.Sprintf("PR touches %d active OWNERS files (exceeds %d cap)", len(targets), MaxValidateChangedOwners)}
	}
	for _, target := range targets {
		if strings.Count(target, "/") > MaxValidateChangedOwnersDepth {
			return &ValidationError{Msg: fmt.Sprintf("OWNERS path %q exceeds maximum directory depth (%d)", target, MaxValidateChangedOwnersDepth)}
		}
	}
	loader := newDirTreeLoader(r, owner, repo, sha, true, maxValidateChangedOwnersDirLookups)
	for _, target := range targets {
		dir := path.Dir(target)
		if dir == "." {
			dir = ""
		}
		base := path.Base(target)
		entries, exists, err := loader.loadDir(ctx, dir)
		if err != nil {
			return err
		}
		var entry gh.TreeEntry
		var present bool
		if exists {
			entry, present = entries[base]
		}
		if isRootOwnersAliasesPath(target) {
			if present && entry.Type != "tree" {
				return &ValidationError{Msg: fmt.Sprintf("OWNERS_ALIASES is not supported (%q at %s)", target, sha)}
			}
			continue
		}
		if !present || entry.Type == "tree" {
			if target == "OWNERS" {
				return &ValidationError{Msg: fmt.Sprintf("root OWNERS file cannot be deleted (at %s)", sha)}
			}
			continue
		}
		if entry.Mode != "100644" {
			return &ValidationError{Msg: fmt.Sprintf("OWNERS entry %q at %s has mode %q, expected 100644", target, sha, entry.Mode)}
		}
		data, err := r.GetFileRaw(ctx, owner, repo, sha, target)
		if err != nil {
			return fmt.Errorf("failed to read %q at %s: %w", target, sha, err)
		}
		cfg, err := Parse(data)
		if err != nil {
			return &ValidationError{Msg: fmt.Sprintf("invalid %q at %s: %v", target, sha, err)}
		}
		if target == "OWNERS" && len(cfg.Approvers) == 0 {
			return &ValidationError{Msg: fmt.Sprintf("root OWNERS at %s must list at least one approver", sha)}
		}
	}
	return nil
}

func isOwnersEntryPath(p string) bool {
	return path.Base(p) == "OWNERS"
}

func isRootOwnersAliasesPath(p string) bool {
	return p == "OWNERS_ALIASES"
}

// LoadFromLocalDir loads OWNERS files from a local directory tree for dry-run testing
func LoadFromLocalDir(rootDir string) (*Tree, error) {
	files := make(map[string][]byte)
	err := filepath.WalkDir(rootDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			rel, err := filepath.Rel(rootDir, p)
			if err != nil {
				return err
			}
			if rel == "." {
				return nil
			}
			if d.Name() == ".git" || isIgnoredOwnersDir(filepath.ToSlash(rel)) {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() == "OWNERS_ALIASES" {
			rel, err := filepath.Rel(rootDir, p)
			if err != nil {
				return err
			}
			if filepath.ToSlash(rel) == "OWNERS_ALIASES" {
				return fmt.Errorf("OWNERS_ALIASES is not supported (%q)", filepath.ToSlash(rel))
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
