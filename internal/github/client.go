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

// Package github provides a minimal GitHub REST and GraphQL API client
package github

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	defaultBaseURL    = "https://api.github.com"
	defaultGraphQLURL = "https://api.github.com/graphql"
	defaultUserAgent  = "agent-substrate-github-automation"
	apiVersion        = "2022-11-28"

	// GitHub REST /pulls/{n}/files caps at 3000 files; fail closed at that boundary.
	MaxPRFiles = 3000

	maxResponseBodyBytes = 20 << 20
	defaultMaxAttempts   = 3
	defaultRetryDelay    = 250 * time.Millisecond
	maxRetryDelay        = 10 * time.Second
)

// ErrNoMergeQueue reports that the target branch has no configured merge queue.
var ErrNoMergeQueue = errors.New("no merge queue found for branch")

var errCrossOriginRedirect = errors.New("refusing cross-origin redirect")

// Client talks to GitHub's REST and GraphQL APIs
type Client struct {
	httpClient                *http.Client
	baseURL                   string
	graphqlURL                string
	token                     string
	maxResponseBody           int64
	maxAttempts               int
	retryBaseDelay            time.Duration
	sleepFn                   func(context.Context, time.Duration) error
	coreRateLimitRemaining    atomic.Int64
	coreRateLimitLimit        atomic.Int64
	graphqlRateLimitRemaining atomic.Int64
	graphqlRateLimitLimit     atomic.Int64
}

// Option configures a Client
type Option func(*Client)

// WithBaseURL overrides the REST API base URL (used in tests)
func WithBaseURL(u string) Option {
	return func(c *Client) { c.baseURL = strings.TrimRight(u, "/") }
}

// WithGraphQLURL overrides the GraphQL endpoint URL (used in tests)
func WithGraphQLURL(u string) Option {
	return func(c *Client) { c.graphqlURL = u }
}

// WithHTTPClient overrides the underlying http.Client
func WithHTTPClient(hc *http.Client) Option {
	return func(c *Client) { c.httpClient = hc }
}

// NewClient constructs a GitHub API client authenticated with token
func NewClient(token string, opts ...Option) *Client {
	c := &Client{
		httpClient:      &http.Client{Timeout: 30 * time.Second, CheckRedirect: sameOriginRedirect},
		baseURL:         defaultBaseURL,
		graphqlURL:      defaultGraphQLURL,
		token:           token,
		maxResponseBody: maxResponseBodyBytes,
		maxAttempts:     defaultMaxAttempts,
		retryBaseDelay:  defaultRetryDelay,
		sleepFn:         sleepContext,
	}
	for _, opt := range opts {
		opt(c)
	}
	c.coreRateLimitRemaining.Store(-1)
	c.coreRateLimitLimit.Store(-1)
	c.graphqlRateLimitRemaining.Store(-1)
	c.graphqlRateLimitLimit.Store(-1)
	if c.httpClient.CheckRedirect == nil {
		cloned := *c.httpClient
		cloned.CheckRedirect = sameOriginRedirect
		c.httpClient = &cloned
	}
	return c
}

// ValidateEndpointURL requires https for all non-loopback GitHub endpoint URLs.
func ValidateEndpointURL(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid endpoint URL %q: %w", rawURL, err)
	}
	if u.Host == "" {
		return fmt.Errorf("endpoint URL %q must include a host", rawURL)
	}
	if u.User != nil {
		return fmt.Errorf("endpoint URL %q must not contain userinfo", rawURL)
	}
	if u.Scheme == "https" {
		return nil
	}
	if u.Scheme == "http" && isLoopbackHost(u.Hostname()) {
		return nil
	}
	return fmt.Errorf("endpoint URL %q must use https for non-loopback host %q", rawURL, u.Hostname())
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}

func sameOriginRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	origin := via[0].URL
	if !strings.EqualFold(req.URL.Scheme, origin.Scheme) || !strings.EqualFold(req.URL.Host, origin.Host) {
		return fmt.Errorf("%w from %s://%s to %s://%s", errCrossOriginRedirect, origin.Scheme, origin.Host, req.URL.Scheme, req.URL.Host)
	}
	return nil
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func parseRetryAfter(retryAfter string) (time.Duration, bool) {
	v := strings.TrimSpace(retryAfter)
	if v == "" {
		return 0, false
	}
	if secs, err := strconv.Atoi(v); err == nil && secs >= 0 {
		return time.Duration(secs) * time.Second, true
	}
	if when, err := http.ParseTime(v); err == nil {
		d := time.Until(when)
		if d < 0 {
			return 0, true
		}
		return d, true
	}
	return 0, false
}

func (c *Client) backoffDelay(attempt int) time.Duration {
	base := c.retryBaseDelay
	if base <= 0 {
		return 0
	}
	d := base << attempt
	if d <= 0 || d > maxRetryDelay {
		return maxRetryDelay
	}
	return d
}

// retryDelayForResponse returns the delay to wait before retrying an HTTP response.
// Rate-limit responses (429/403) retry only when Retry-After is present and within maxRetryDelay,
// so secondary rate-limit windows are never hammered early.
func (c *Client) retryDelayForResponse(code int, hdr http.Header, attempt int) (time.Duration, bool) {
	if code == http.StatusTooManyRequests || code == http.StatusForbidden {
		d, ok := parseRetryAfter(hdr.Get("Retry-After"))
		if !ok || d > maxRetryDelay {
			return 0, false
		}
		return d, true
	}
	if code >= http.StatusInternalServerError {
		if d, ok := parseRetryAfter(hdr.Get("Retry-After")); ok {
			if d > maxRetryDelay {
				return 0, false
			}
			return d, true
		}
		return c.backoffDelay(attempt), true
	}
	return 0, false
}

func isRetryableTransportError(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	return !errors.Is(err, context.Canceled) &&
		!errors.Is(err, context.DeadlineExceeded) &&
		!errors.Is(err, errCrossOriginRedirect)
}

// APIError represents a non-2xx HTTP response from GitHub
type APIError struct {
	StatusCode int
	Method     string
	URL        string
	Message    string
	RetryAfter string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("github api %s %s returned %d: %s", e.Method, e.URL, e.StatusCode, e.Message)
}

// GraphQLError represents one or more GraphQL errors returned by GitHub
type GraphQLError struct {
	Types    []string
	Messages []string
}

func (e *GraphQLError) Error() string {
	return fmt.Sprintf("github graphql error: %s", strings.Join(e.Messages, "; "))
}

// IsNotFound reports whether err is a GitHub 404 response
func (c *Client) IsNotFound(err error) bool {
	return IsNotFound(err)
}

// IsNotFound reports whether err wraps a 404 APIError
func IsNotFound(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound
}

// IsRateLimitError reports whether err indicates a primary or secondary GitHub rate limit
func IsRateLimitError(err error) bool {
	if err == nil {
		return false
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		if apiErr.StatusCode == http.StatusTooManyRequests {
			return true
		}
		if apiErr.StatusCode == http.StatusForbidden {
			if strings.TrimSpace(apiErr.RetryAfter) != "" || strings.Contains(strings.ToLower(apiErr.Message), "rate limit") {
				return true
			}
		}
		return false
	}
	var gqlErr *GraphQLError
	if errors.As(err, &gqlErr) {
		for _, typ := range gqlErr.Types {
			if strings.EqualFold(typ, "RATE_LIMITED") {
				return true
			}
		}
		for _, msg := range gqlErr.Messages {
			if strings.Contains(strings.ToLower(msg), "rate limit") {
				return true
			}
		}
	}
	return false
}

// IsTransientError reports whether err looks like a temporary transport, 5xx, or rate-limit failure
func IsTransientError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, errCrossOriginRedirect) {
		return false
	}
	if IsRateLimitError(err) {
		return true
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode >= http.StatusInternalServerError
	}
	var gqlErr *GraphQLError
	if errors.As(err, &gqlErr) {
		for _, typ := range gqlErr.Types {
			if strings.EqualFold(typ, "SERVICE_UNAVAILABLE") || strings.EqualFold(typ, "INTERNAL") {
				return true
			}
		}
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	if errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ETIMEDOUT) {
		return true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return dnsErr.Temporary() || dnsErr.Timeout()
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func (c *Client) newRequest(ctx context.Context, method, rawURL string, body io.Reader, accept string) (*http.Request, error) {
	if err := ValidateEndpointURL(rawURL); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, body)
	if err != nil {
		return nil, err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if accept == "" {
		accept = "application/vnd.github+json"
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("X-GitHub-Api-Version", apiVersion)
	req.Header.Set("User-Agent", defaultUserAgent)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

func (c *Client) doWithRetry(ctx context.Context, method, rawURL string, reqBody any, accept string, retryable bool) ([]byte, http.Header, error) {
	var bodyBytes []byte
	if reqBody != nil {
		var err error
		bodyBytes, err = json.Marshal(reqBody)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to marshal request body: %w", err)
		}
	}
	limit := c.maxResponseBody
	if limit <= 0 {
		limit = maxResponseBodyBytes
	}
	attempts := 1
	if retryable && c.maxAttempts > 1 {
		attempts = c.maxAttempts
	}
	for attempt := 0; attempt < attempts; attempt++ {
		var bodyReader io.Reader
		if bodyBytes != nil {
			bodyReader = bytes.NewReader(bodyBytes)
		}
		req, err := c.newRequest(ctx, method, rawURL, bodyReader, accept)
		if err != nil {
			return nil, nil, err
		}
		resp, err := c.httpClient.Do(req)
		if err != nil {
			if retryable && attempt+1 < attempts && isRetryableTransportError(ctx, err) {
				delay := c.backoffDelay(attempt)
				if sleepErr := c.sleepFn(ctx, delay); sleepErr != nil {
					return nil, nil, sleepErr
				}
				continue
			}
			return nil, nil, err
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, limit+1))
		_ = resp.Body.Close()
		c.recordRateLimit(rawURL, resp.Header)
		if readErr != nil {
			return nil, resp.Header, fmt.Errorf("failed to read response body: %w", readErr)
		}
		if int64(len(data)) > limit {
			return nil, resp.Header, fmt.Errorf("response body from %s exceeded %d-byte limit", rawURL, limit)
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return data, resp.Header, nil
		}
		if retryable && attempt+1 < attempts {
			if delay, ok := c.retryDelayForResponse(resp.StatusCode, resp.Header, attempt); ok {
				if err := c.sleepFn(ctx, delay); err != nil {
					return nil, nil, err
				}
				continue
			}
		}
		msg := strings.TrimSpace(string(data))
		var ghErr struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(data, &ghErr) == nil && ghErr.Message != "" {
			msg = ghErr.Message
		}
		return nil, resp.Header, &APIError{
			StatusCode: resp.StatusCode,
			Method:     method,
			URL:        rawURL,
			Message:    msg,
			RetryAfter: strings.TrimSpace(resp.Header.Get("Retry-After")),
		}
	}
	return nil, nil, fmt.Errorf("request %s %s exhausted retries", method, rawURL)
}

// RateLimitSnapshot holds the last observed X-RateLimit-Remaining and X-RateLimit-Limit headers.
// Negative values indicate no response has been observed yet for that resource.
type RateLimitSnapshot struct {
	CoreRemaining    int
	CoreLimit        int
	GraphQLRemaining int
	GraphQLLimit     int
}

func (c *Client) recordRateLimit(rawURL string, hdr http.Header) {
	if hdr == nil {
		return
	}
	resource := strings.ToLower(strings.TrimSpace(hdr.Get("X-RateLimit-Resource")))
	if resource == "" {
		if rawURL == c.graphqlURL {
			resource = "graphql"
		} else {
			resource = "core"
		}
	}
	if rawRem := strings.TrimSpace(hdr.Get("X-RateLimit-Remaining")); rawRem != "" {
		if rem, err := strconv.ParseInt(rawRem, 10, 64); err == nil && rem >= 0 {
			switch resource {
			case "core":
				c.coreRateLimitRemaining.Store(rem)
			case "graphql":
				c.graphqlRateLimitRemaining.Store(rem)
			}
		}
	}
	if rawLim := strings.TrimSpace(hdr.Get("X-RateLimit-Limit")); rawLim != "" {
		if lim, err := strconv.ParseInt(rawLim, 10, 64); err == nil && lim > 0 {
			switch resource {
			case "core":
				c.coreRateLimitLimit.Store(lim)
			case "graphql":
				c.graphqlRateLimitLimit.Store(lim)
			}
		}
	}
}

// RateLimitStatus returns the last observed rate-limit headers for core REST and GraphQL APIs
func (c *Client) RateLimitStatus() RateLimitSnapshot {
	return RateLimitSnapshot{
		CoreRemaining:    int(c.coreRateLimitRemaining.Load()),
		CoreLimit:        int(c.coreRateLimitLimit.Load()),
		GraphQLRemaining: int(c.graphqlRateLimitRemaining.Load()),
		GraphQLLimit:     int(c.graphqlRateLimitLimit.Load()),
	}
}

func (c *Client) doJSON(ctx context.Context, method, rawURL string, reqBody, out any) (http.Header, error) {
	return c.doJSONWithRetry(ctx, method, rawURL, reqBody, out, method == http.MethodGet)
}

func (c *Client) doJSONWithRetry(ctx context.Context, method, rawURL string, reqBody, out any, retryable bool) (http.Header, error) {
	data, hdr, err := c.doWithRetry(ctx, method, rawURL, reqBody, "application/vnd.github+json", retryable)
	if err != nil {
		return hdr, err
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return hdr, fmt.Errorf("failed to decode response from %s: %w", rawURL, err)
		}
	}
	return hdr, nil
}

var nextLinkRE = regexp.MustCompile(`<([^>]+)>;\s*rel="next"`)

func parseNextLink(linkHeader, baseURL string) (string, error) {
	m := nextLinkRE.FindStringSubmatch(linkHeader)
	if len(m) < 2 {
		return "", nil
	}
	nextURL, err := url.Parse(m[1])
	if err != nil {
		return "", fmt.Errorf("invalid pagination link %q: %w", m[1], err)
	}
	base, err := url.Parse(baseURL)
	if err != nil {
		return "", err
	}
	// refuse cross-origin pagination links so we never forward the bearer token elsewhere
	if nextURL.Scheme != base.Scheme || nextURL.Host != base.Host {
		return "", fmt.Errorf("refusing cross-origin pagination link %q", m[1])
	}
	return nextURL.String(), nil
}

func getPaginated[T any](ctx context.Context, c *Client, firstURL string, maxPages int) ([]T, error) {
	var all []T
	next := firstURL
	for page := 0; next != ""; page++ {
		if maxPages > 0 && page >= maxPages {
			return nil, fmt.Errorf("pagination exceeded %d pages at %s", maxPages, next)
		}
		var batch []T
		hdr, err := c.doJSON(ctx, http.MethodGet, next, nil, &batch)
		if err != nil {
			return nil, err
		}
		all = append(all, batch...)
		next, err = parseNextLink(hdr.Get("Link"), c.baseURL)
		if err != nil {
			return nil, err
		}
	}
	return all, nil
}

// GraphQLQuery executes a read-only GitHub GraphQL query with bounded retries
func (c *Client) GraphQLQuery(ctx context.Context, query string, variables map[string]any, out any) error {
	return c.graphql(ctx, query, variables, out, true)
}

// GraphQLMutation executes a GitHub GraphQL mutation without retrying
func (c *Client) GraphQLMutation(ctx context.Context, query string, variables map[string]any, out any) error {
	return c.graphql(ctx, query, variables, out, false)
}

func (c *Client) graphql(ctx context.Context, query string, variables map[string]any, out any, retryable bool) error {
	payload := map[string]any{
		"query":     query,
		"variables": variables,
	}
	var resp struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"errors"`
	}
	if _, err := c.doJSONWithRetry(ctx, http.MethodPost, c.graphqlURL, payload, &resp, retryable); err != nil {
		return err
	}
	if len(resp.Errors) > 0 {
		types := make([]string, 0, len(resp.Errors))
		msgs := make([]string, 0, len(resp.Errors))
		for _, e := range resp.Errors {
			if e.Type != "" {
				types = append(types, e.Type)
			}
			msgs = append(msgs, e.Message)
		}
		return &GraphQLError{Types: types, Messages: msgs}
	}
	trimmed := bytes.TrimSpace(resp.Data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return errors.New("github graphql response contained empty or null data")
	}
	if out != nil {
		if err := json.Unmarshal(trimmed, out); err != nil {
			return fmt.Errorf("failed to decode graphql data: %w", err)
		}
	}
	return nil
}

// User represents a GitHub user or bot account
type User struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
	Type  string `json:"type"`
}

// Label represents an issue or PR label
type Label struct {
	Name string `json:"name"`
}

// Repository holds GitHub repository metadata from payloads and listing endpoints
type Repository struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	FullName string `json:"full_name"`
	Owner    struct {
		Login string `json:"login"`
	} `json:"owner"`
	Private  bool `json:"private"`
	Archived bool `json:"archived"`
	Disabled bool `json:"disabled"`
}

// AutoMerge records GitHub auto-merge state from the pull request payload
type AutoMerge struct {
	MergeMethod string `json:"merge_method"`
}

// PullRequestRef describes a PR head or base ref
type PullRequestRef struct {
	Ref  string      `json:"ref"`
	SHA  string      `json:"sha"`
	Repo *Repository `json:"repo,omitempty"`
}

// PullRequest represents a GitHub pull request
type PullRequest struct {
	Number       int            `json:"number"`
	NodeID       string         `json:"node_id"`
	State        string         `json:"state"`
	Title        string         `json:"title"`
	Body         string         `json:"body"`
	Draft        bool           `json:"draft"`
	Merged       bool           `json:"merged"`
	CreatedAt    time.Time      `json:"created_at"`
	AutoMerge    *AutoMerge     `json:"auto_merge,omitempty"`
	User         User           `json:"user"`
	Head         PullRequestRef `json:"head"`
	Base         PullRequestRef `json:"base"`
	Labels       []Label        `json:"labels"`
	Commits      int            `json:"commits"`
	ChangedFiles int            `json:"changed_files"`
}

// HasLabel reports whether the PR carries label (case-insensitive)
func (p *PullRequest) HasLabel(name string) bool {
	for _, l := range p.Labels {
		if strings.EqualFold(l.Name, name) {
			return true
		}
	}
	return false
}

// PullRequestFile represents one changed file in a PR
type PullRequestFile struct {
	Filename         string `json:"filename"`
	PreviousFilename string `json:"previous_filename"`
	Status           string `json:"status"`
}

// CommitRef identifies a parent commit SHA
type CommitRef struct {
	SHA string `json:"sha"`
}

// Commit represents a commit in a comparison
type Commit struct {
	SHA     string            `json:"sha"`
	Parents []CommitRef       `json:"parents,omitempty"`
	Files   []PullRequestFile `json:"files,omitempty"`
}

// Review represents a pull request review
type Review struct {
	ID          int64  `json:"id"`
	User        User   `json:"user"`
	State       string `json:"state"`
	CommitID    string `json:"commit_id"`
	SubmittedAt string `json:"submitted_at"`
}

// Issue represents a GitHub issue (or PR when PullRequest != nil)
type Issue struct {
	Number      int             `json:"number"`
	State       string          `json:"state"`
	Title       string          `json:"title"`
	User        User            `json:"user"`
	Labels      []Label         `json:"labels"`
	PullRequest json.RawMessage `json:"pull_request"`
}

// IsPullRequest reports whether this issue object is actually a pull request
func (i *Issue) IsPullRequest() bool {
	trimmed := strings.TrimSpace(string(i.PullRequest))
	return trimmed != "" && trimmed != "null"
}

// HasLabel reports whether the issue carries label (case-insensitive)
func (i *Issue) HasLabel(name string) bool {
	for _, l := range i.Labels {
		if strings.EqualFold(l.Name, name) {
			return true
		}
	}
	return false
}

// IssueComment represents an issue or PR comment
type IssueComment struct {
	ID        int64  `json:"id"`
	IssueURL  string `json:"issue_url"`
	Body      string `json:"body"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
	User      User   `json:"user"`
}

// CheckRunOutput holds the title and markdown summary for a check run
type CheckRunOutput struct {
	Title   string `json:"title"`
	Summary string `json:"summary"`
}

// CheckRunRequest creates a GitHub Check Run
type CheckRunRequest struct {
	Name       string         `json:"name"`
	HeadSHA    string         `json:"head_sha"`
	DetailsURL string         `json:"details_url,omitempty"`
	Status     string         `json:"status"`
	Conclusion string         `json:"conclusion,omitempty"`
	StartedAt  string         `json:"started_at,omitempty"`
	Output     CheckRunOutput `json:"output"`
}

// CheckRun represents a GitHub Check Run
type CheckRun struct {
	ID          int64          `json:"id"`
	Name        string         `json:"name"`
	Status      string         `json:"status"`
	Conclusion  string         `json:"conclusion"`
	StartedAt   time.Time      `json:"started_at"`
	CompletedAt time.Time      `json:"completed_at"`
	Output      CheckRunOutput `json:"output"`
	App         *struct {
		ID   int64  `json:"id"`
		Slug string `json:"slug"`
	} `json:"app"`
}

// WorkflowRunPullRequest identifies a pull request linked to a workflow run
type WorkflowRunPullRequest struct {
	Number int `json:"number"`
}

// WorkflowRun represents a GitHub Actions workflow run
type WorkflowRun struct {
	ID             int64                    `json:"id"`
	Name           string                   `json:"name"`
	Status         string                   `json:"status"`
	Conclusion     string                   `json:"conclusion"`
	Event          string                   `json:"event"`
	HeadSHA        string                   `json:"head_sha"`
	HeadBranch     string                   `json:"head_branch"`
	HeadRepository *Repository              `json:"head_repository"`
	PullRequests   []WorkflowRunPullRequest `json:"pull_requests"`
	CreatedAt      time.Time                `json:"created_at"`
	Path           string                   `json:"path"`
}

// TreeEntry represents one entry in a Git tree response
type TreeEntry struct {
	Path string `json:"path"`
	Type string `json:"type"`
	Mode string `json:"mode"`
	SHA  string `json:"sha"`
}

// Comparison represents a GitHub commit comparison
type Comparison struct {
	Status       string   `json:"status"`
	TotalCommits int      `json:"total_commits"`
	Commits      []Commit `json:"commits"`
}

// HeadRefForcePush represents a head_ref_force_pushed timeline event on a PR
type HeadRefForcePush struct {
	CreatedAt       time.Time
	BeforeCommitOID string
}

// MergeQueueEntry represents an entry from GraphQL repository.mergeQueue.entries
type MergeQueueEntry struct {
	Position              int
	State                 string
	EnqueuedAt            time.Time
	HeadCommitOID         string
	HeadCommitCommittedAt time.Time
	BaseCommitOID         string
	PRNumber              int
	PRNodeID              string
	PRHeadRefOID          string
	PRState               string
}

// OpenPullRequestSummary is a lightweight summary returned by GraphQL open PR sweeps
type OpenPullRequestSummary struct {
	Number           int
	HeadRefOID       string
	BaseRefName      string
	UpdatedAt        time.Time
	IsDraft          bool
	AutoMergeEnabled bool
}

// GetRepository fetches metadata for owner/repo
func (c *Client) GetRepository(ctx context.Context, owner, repo string) (*Repository, error) {
	u := fmt.Sprintf("%s/repos/%s/%s", c.baseURL, url.PathEscape(owner), url.PathEscape(repo))
	var out Repository
	if _, err := c.doJSON(ctx, http.MethodGet, u, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListInstallationRepositories returns active public repositories owned by owner in the current App installation
func (c *Client) ListInstallationRepositories(ctx context.Context, owner string) ([]Repository, error) {
	next := fmt.Sprintf("%s/installation/repositories?per_page=100", c.baseURL)
	var all []Repository
	const maxPages = 20
	for page := 0; next != ""; page++ {
		if page >= maxPages {
			return nil, fmt.Errorf("pagination exceeded %d pages at %s", maxPages, next)
		}
		var resp struct {
			Repositories []Repository `json:"repositories"`
		}
		hdr, err := c.doJSON(ctx, http.MethodGet, next, nil, &resp)
		if err != nil {
			return nil, err
		}
		all = append(all, resp.Repositories...)
		next, err = parseNextLink(hdr.Get("Link"), c.baseURL)
		if err != nil {
			return nil, err
		}
	}
	return filterActiveOrgRepos(all, owner), nil
}

// ListOrgRepositories returns active public repositories owned by org
func (c *Client) ListOrgRepositories(ctx context.Context, org string) ([]Repository, error) {
	u := fmt.Sprintf("%s/orgs/%s/repos?type=public&per_page=100", c.baseURL, url.PathEscape(org))
	all, err := getPaginated[Repository](ctx, c, u, 20)
	if err != nil {
		return nil, err
	}
	return filterActiveOrgRepos(all, org), nil
}

func filterActiveOrgRepos(repos []Repository, owner string) []Repository {
	out := make([]Repository, 0, len(repos))
	for _, r := range repos {
		if !strings.EqualFold(r.Owner.Login, owner) || r.Private || r.Archived || r.Disabled {
			continue
		}
		out = append(out, r)
	}
	return out
}

// GitRef represents an entry returned by the Git matching-refs API
type GitRef struct {
	Ref    string `json:"ref"`
	Object struct {
		SHA string `json:"sha"`
	} `json:"object"`
}

// GetBranchHeadSHA resolves the live tip SHA of refs/heads/<branch>
func (c *Client) GetBranchHeadSHA(ctx context.Context, owner, repo, branch string) (string, error) {
	u := fmt.Sprintf("%s/repos/%s/%s/git/ref/heads/%s", c.baseURL, url.PathEscape(owner), url.PathEscape(repo), escapePathSegments(branch))
	var ref struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	if _, err := c.doJSON(ctx, http.MethodGet, u, nil, &ref); err != nil {
		return "", err
	}
	return ref.Object.SHA, nil
}

// ListMatchingRefs returns all git refs matching prefix across all pages
func (c *Client) ListMatchingRefs(ctx context.Context, owner, repo, prefix string) ([]GitRef, error) {
	u := fmt.Sprintf("%s/repos/%s/%s/git/matching-refs/%s?per_page=100",
		c.baseURL, url.PathEscape(owner), url.PathEscape(repo), escapePathSegments(prefix))
	return getPaginated[GitRef](ctx, c, u, 20)
}

func (c *Client) listTree(ctx context.Context, owner, repo, sha string, recursive bool) ([]TreeEntry, bool, error) {
	u := fmt.Sprintf("%s/repos/%s/%s/git/trees/%s", c.baseURL, url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(sha))
	if recursive {
		u += "?recursive=1"
	}
	var resp struct {
		Truncated bool        `json:"truncated"`
		Tree      []TreeEntry `json:"tree"`
	}
	if _, err := c.doJSON(ctx, http.MethodGet, u, nil, &resp); err != nil {
		return nil, false, err
	}
	return resp.Tree, resp.Truncated, nil
}

// ListTree returns all entries in the repository tree at sha recursively
func (c *Client) ListTree(ctx context.Context, owner, repo, sha string) ([]TreeEntry, bool, error) {
	return c.listTree(ctx, owner, repo, sha, true)
}

// ListTreeNonRecursive returns immediate entries in the git tree at treeSHA
func (c *Client) ListTreeNonRecursive(ctx context.Context, owner, repo, treeSHA string) ([]TreeEntry, bool, error) {
	return c.listTree(ctx, owner, repo, treeSHA, false)
}

// GetFileRaw fetches regular file contents at ref, rejecting symlinks, submodules, directories, and size mismatches
func (c *Client) GetFileRaw(ctx context.Context, owner, repo, ref, filePath string) ([]byte, error) {
	u := fmt.Sprintf("%s/repos/%s/%s/contents/%s?ref=%s",
		c.baseURL, url.PathEscape(owner), url.PathEscape(repo), escapePathSegments(filePath), url.QueryEscape(ref))
	var resp struct {
		Type     string `json:"type"`
		Encoding string `json:"encoding"`
		Content  string `json:"content"`
		Size     int64  `json:"size"`
	}
	if _, err := c.doJSON(ctx, http.MethodGet, u, nil, &resp); err != nil {
		return nil, err
	}
	if resp.Type != "file" {
		return nil, fmt.Errorf("repository path %q at %s has type %q, expected file", filePath, ref, resp.Type)
	}
	if resp.Size < 0 {
		return nil, fmt.Errorf("repository path %q at %s reported negative size %d", filePath, ref, resp.Size)
	}
	if resp.Size == 0 && resp.Content == "" {
		return nil, nil
	}
	if resp.Encoding != "base64" {
		return nil, fmt.Errorf("repository path %q at %s has unsupported encoding %q", filePath, ref, resp.Encoding)
	}
	data, err := base64.StdEncoding.DecodeString(resp.Content)
	if err != nil {
		return nil, fmt.Errorf("failed to decode content for %q at %s: %w", filePath, ref, err)
	}
	if resp.Size > 0 && int64(len(data)) != resp.Size {
		return nil, fmt.Errorf("repository path %q at %s decoded to %d bytes, expected %d", filePath, ref, len(data), resp.Size)
	}
	return data, nil
}

// GetPullRequest fetches a pull request by number
func (c *Client) GetPullRequest(ctx context.Context, owner, repo string, number int) (*PullRequest, error) {
	u := fmt.Sprintf("%s/repos/%s/%s/pulls/%d", c.baseURL, url.PathEscape(owner), url.PathEscape(repo), number)
	var pr PullRequest
	if _, err := c.doJSON(ctx, http.MethodGet, u, nil, &pr); err != nil {
		return nil, err
	}
	return &pr, nil
}

// ListOpenPullRequestsByHeadSHA returns every open PR number whose head commit matches headSHA
// Uses GraphQL pullRequests(states: OPEN) because REST /commits/{sha}/pulls and GraphQL
// associatedPullRequests return empty results for fork PR commits.
func (c *Client) ListOpenPullRequestsByHeadSHA(ctx context.Context, owner, repo, headSHA string) ([]int, error) {
	const q = `query($owner: String!, $repo: String!, $cursor: String) {
		repository(owner: $owner, name: $repo) {
			pullRequests(states: OPEN, first: 100, after: $cursor, orderBy: {field: CREATED_AT, direction: DESC}) {
				pageInfo { hasNextPage endCursor }
				nodes { number headRefOid }
			}
		}
	}`
	var (
		cursor  any
		matches []int
	)
	for page := 0; page < 50; page++ {
		var resp struct {
			Repository *struct {
				PullRequests struct {
					PageInfo struct {
						HasNextPage bool   `json:"hasNextPage"`
						EndCursor   string `json:"endCursor"`
					} `json:"pageInfo"`
					Nodes []struct {
						Number     int    `json:"number"`
						HeadRefOID string `json:"headRefOid"`
					} `json:"nodes"`
				} `json:"pullRequests"`
			} `json:"repository"`
		}
		vars := map[string]any{"owner": owner, "repo": repo, "cursor": cursor}
		if err := c.GraphQLQuery(ctx, q, vars, &resp); err != nil {
			return nil, fmt.Errorf("failed to list open PRs for %s: %w", headSHA, err)
		}
		if resp.Repository == nil {
			return nil, fmt.Errorf("repository %s/%s not found", owner, repo)
		}
		for _, n := range resp.Repository.PullRequests.Nodes {
			if strings.EqualFold(n.HeadRefOID, headSHA) {
				matches = append(matches, n.Number)
			}
		}
		if !resp.Repository.PullRequests.PageInfo.HasNextPage {
			return matches, nil
		}
		cursor = resp.Repository.PullRequests.PageInfo.EndCursor
	}
	return nil, fmt.Errorf("open PR pagination exceeded 50 pages looking for %s", headSHA)
}

// ListPullRequestFiles returns all changed files for a PR, failing closed at MaxPRFiles (3000)
func (c *Client) ListPullRequestFiles(ctx context.Context, owner, repo string, number int) ([]PullRequestFile, error) {
	u := fmt.Sprintf("%s/repos/%s/%s/pulls/%d/files?per_page=100", c.baseURL, url.PathEscape(owner), url.PathEscape(repo), number)
	files, err := getPaginated[PullRequestFile](ctx, c, u, 35)
	if err != nil {
		return nil, err
	}
	if len(files) >= MaxPRFiles {
		return nil, fmt.Errorf("PR #%d touches %d files (at or above GitHub's %d-file API cap); failing closed", number, len(files), MaxPRFiles)
	}
	return files, nil
}

// ListPullRequestReviews returns all reviews on a PR
func (c *Client) ListPullRequestReviews(ctx context.Context, owner, repo string, number int) ([]Review, error) {
	u := fmt.Sprintf("%s/repos/%s/%s/pulls/%d/reviews?per_page=100", c.baseURL, url.PathEscape(owner), url.PathEscape(repo), number)
	return getPaginated[Review](ctx, c, u, 50)
}

// LatestBaseRefChangedAt returns the timestamp of the latest base_ref_changed
// timeline event on a PR, or the zero time if none exists.
func (c *Client) LatestBaseRefChangedAt(ctx context.Context, owner, repo string, number int) (time.Time, error) {
	const q = `query($owner: String!, $repo: String!, $number: Int!) {
  repository(owner: $owner, name: $repo) {
    pullRequest(number: $number) {
      timelineItems(itemTypes: [BASE_REF_CHANGED_EVENT], last: 1) {
        nodes {
          __typename
          ... on BaseRefChangedEvent {
            createdAt
          }
        }
      }
    }
  }
}`
	type timelineNode struct {
		TypeName  string `json:"__typename"`
		CreatedAt string `json:"createdAt"`
	}
	var resp struct {
		Repository *struct {
			PullRequest *struct {
				TimelineItems *struct {
					Nodes []*timelineNode `json:"nodes"`
				} `json:"timelineItems"`
			} `json:"pullRequest"`
		} `json:"repository"`
	}
	vars := map[string]any{"owner": owner, "repo": repo, "number": number}
	if err := c.GraphQLQuery(ctx, q, vars, &resp); err != nil {
		return time.Time{}, fmt.Errorf("failed to query timeline items: %w", err)
	}
	if resp.Repository == nil {
		return time.Time{}, fmt.Errorf("repository %s/%s not found", owner, repo)
	}
	if resp.Repository.PullRequest == nil {
		return time.Time{}, fmt.Errorf("PR #%d not found", number)
	}
	items := resp.Repository.PullRequest.TimelineItems
	if items == nil {
		return time.Time{}, fmt.Errorf("PR #%d timelineItems missing; failing closed", number)
	}
	if items.Nodes == nil {
		return time.Time{}, fmt.Errorf("PR #%d timelineItems nodes missing; failing closed", number)
	}
	if len(items.Nodes) == 0 {
		return time.Time{}, nil
	}
	if len(items.Nodes) > 1 {
		return time.Time{}, fmt.Errorf("PR #%d returned %d base_ref_changed nodes for last: 1; failing closed", number, len(items.Nodes))
	}
	node := items.Nodes[0]
	if node == nil {
		return time.Time{}, fmt.Errorf("PR #%d returned null base_ref_changed node; failing closed", number)
	}
	if node.TypeName != "BaseRefChangedEvent" {
		return time.Time{}, fmt.Errorf("PR #%d returned unexpected timeline node type %q; failing closed", number, node.TypeName)
	}
	if node.CreatedAt == "" {
		return time.Time{}, fmt.Errorf("PR #%d base_ref_changed timeline event is missing createdAt; failing closed", number)
	}
	ts, err := time.Parse(time.RFC3339, node.CreatedAt)
	if err != nil {
		return time.Time{}, fmt.Errorf("PR #%d invalid base_ref_changed createdAt %q: %w", number, node.CreatedAt, err)
	}
	return ts, nil
}

// ListHeadRefForcePushes returns all head_ref_force_pushed timeline events on a PR.
// Fails closed on missing/null nodes, unexpected types, invalid timestamps, or pagination overflow.
func (c *Client) ListHeadRefForcePushes(ctx context.Context, owner, repo string, number int) ([]HeadRefForcePush, error) {
	const q = `query($owner: String!, $repo: String!, $number: Int!, $cursor: String) {
  repository(owner: $owner, name: $repo) {
    pullRequest(number: $number) {
      timelineItems(itemTypes: [HEAD_REF_FORCE_PUSHED_EVENT], first: 100, after: $cursor) {
        pageInfo {
          hasNextPage
          endCursor
        }
        nodes {
          __typename
          ... on HeadRefForcePushedEvent {
            createdAt
            beforeCommit {
              oid
            }
          }
        }
      }
    }
  }
}`
	type fpNode struct {
		TypeName     string `json:"__typename"`
		CreatedAt    string `json:"createdAt"`
		BeforeCommit *struct {
			OID string `json:"oid"`
		} `json:"beforeCommit"`
	}
	var (
		out    []HeadRefForcePush
		cursor string
	)
	for page := 0; page < 20; page++ {
		vars := map[string]any{"owner": owner, "repo": repo, "number": number}
		if cursor != "" {
			vars["cursor"] = cursor
		}
		var resp struct {
			Repository *struct {
				PullRequest *struct {
					TimelineItems *struct {
						PageInfo struct {
							HasNextPage bool   `json:"hasNextPage"`
							EndCursor   string `json:"endCursor"`
						} `json:"pageInfo"`
						Nodes []*fpNode `json:"nodes"`
					} `json:"timelineItems"`
				} `json:"pullRequest"`
			} `json:"repository"`
		}
		if err := c.GraphQLQuery(ctx, q, vars, &resp); err != nil {
			return nil, fmt.Errorf("failed to query force-push timeline items: %w", err)
		}
		if resp.Repository == nil {
			return nil, fmt.Errorf("repository %s/%s not found", owner, repo)
		}
		if resp.Repository.PullRequest == nil {
			return nil, fmt.Errorf("PR #%d not found", number)
		}
		items := resp.Repository.PullRequest.TimelineItems
		if items == nil {
			return nil, fmt.Errorf("PR #%d timelineItems missing; failing closed", number)
		}
		if items.Nodes == nil {
			return nil, fmt.Errorf("PR #%d timelineItems nodes missing; failing closed", number)
		}
		for _, node := range items.Nodes {
			if node == nil {
				return nil, fmt.Errorf("PR #%d returned null head_ref_force_pushed node; failing closed", number)
			}
			if node.TypeName != "HeadRefForcePushedEvent" {
				return nil, fmt.Errorf("PR #%d returned unexpected timeline node type %q; failing closed", number, node.TypeName)
			}
			if node.CreatedAt == "" {
				return nil, fmt.Errorf("PR #%d head_ref_force_pushed timeline event is missing createdAt; failing closed", number)
			}
			ts, err := time.Parse(time.RFC3339, node.CreatedAt)
			if err != nil {
				return nil, fmt.Errorf("PR #%d invalid head_ref_force_pushed createdAt %q: %w", number, node.CreatedAt, err)
			}
			ev := HeadRefForcePush{CreatedAt: ts}
			if node.BeforeCommit != nil {
				ev.BeforeCommitOID = node.BeforeCommit.OID
			}
			out = append(out, ev)
		}
		if !items.PageInfo.HasNextPage {
			return out, nil
		}
		if items.PageInfo.EndCursor == "" {
			return nil, fmt.Errorf("PR #%d head_ref_force_pushed pagination missing endCursor; failing closed", number)
		}
		cursor = items.PageInfo.EndCursor
	}
	return nil, fmt.Errorf("PR #%d head_ref_force_pushed timeline exceeded 20 pages; failing closed", number)
}

// LabelEventTimes records the latest labeled or unlabeled timeline timestamps for one label.
type LabelEventTimes struct {
	LatestAny        time.Time
	LatestAnyLabeled time.Time
	LatestHuman      time.Time
}

// LatestLabelEventTimes returns the latest labeled or unlabeled timeline timestamps
// matching labelName (case-insensitive) on a PR, tracking both all actors and non-bot actors.
// Fails closed on missing/null nodes, unexpected types, invalid timestamps, or pagination overflow.
func (c *Client) LatestLabelEventTimes(ctx context.Context, owner, repo string, number int, labelName string) (LabelEventTimes, error) {
	const q = `query($owner: String!, $repo: String!, $number: Int!, $cursor: String) {
  repository(owner: $owner, name: $repo) {
    pullRequest(number: $number) {
      timelineItems(itemTypes: [LABELED_EVENT, UNLABELED_EVENT], last: 100, before: $cursor) {
        pageInfo {
          hasPreviousPage
          startCursor
        }
        nodes {
          __typename
          ... on LabeledEvent {
            createdAt
            actor {
              __typename
            }
            label {
              name
            }
          }
          ... on UnlabeledEvent {
            createdAt
            actor {
              __typename
            }
            label {
              name
            }
          }
        }
      }
    }
  }
}`
	type labelNode struct {
		TypeName  string `json:"__typename"`
		CreatedAt string `json:"createdAt"`
		Actor     *struct {
			TypeName string `json:"__typename"`
		} `json:"actor"`
		Label *struct {
			Name string `json:"name"`
		} `json:"label"`
	}
	var (
		res    LabelEventTimes
		cursor string
	)
	for page := 0; page < 20; page++ {
		vars := map[string]any{"owner": owner, "repo": repo, "number": number}
		if cursor != "" {
			vars["cursor"] = cursor
		}
		var resp struct {
			Repository *struct {
				PullRequest *struct {
					TimelineItems *struct {
						PageInfo struct {
							HasPreviousPage bool   `json:"hasPreviousPage"`
							StartCursor     string `json:"startCursor"`
						} `json:"pageInfo"`
						Nodes []*labelNode `json:"nodes"`
					} `json:"timelineItems"`
				} `json:"pullRequest"`
			} `json:"repository"`
		}
		if err := c.GraphQLQuery(ctx, q, vars, &resp); err != nil {
			return LabelEventTimes{}, fmt.Errorf("failed to query label timeline items: %w", err)
		}
		if resp.Repository == nil {
			return LabelEventTimes{}, fmt.Errorf("repository %s/%s not found", owner, repo)
		}
		if resp.Repository.PullRequest == nil {
			return LabelEventTimes{}, fmt.Errorf("PR #%d not found", number)
		}
		items := resp.Repository.PullRequest.TimelineItems
		if items == nil {
			return LabelEventTimes{}, fmt.Errorf("PR #%d timelineItems missing; failing closed", number)
		}
		if items.Nodes == nil {
			return LabelEventTimes{}, fmt.Errorf("PR #%d timelineItems nodes missing; failing closed", number)
		}
		for _, node := range items.Nodes {
			if node == nil {
				return LabelEventTimes{}, fmt.Errorf("PR #%d returned null label timeline node; failing closed", number)
			}
			if node.TypeName != "LabeledEvent" && node.TypeName != "UnlabeledEvent" {
				return LabelEventTimes{}, fmt.Errorf("PR #%d returned unexpected label timeline node type %q; failing closed", number, node.TypeName)
			}
			if node.CreatedAt == "" {
				return LabelEventTimes{}, fmt.Errorf("PR #%d label timeline event is missing createdAt; failing closed", number)
			}
			ts, err := time.Parse(time.RFC3339Nano, node.CreatedAt)
			if err != nil {
				return LabelEventTimes{}, fmt.Errorf("PR #%d invalid label timeline createdAt %q: %w", number, node.CreatedAt, err)
			}
			if node.Label == nil || !strings.EqualFold(node.Label.Name, labelName) {
				continue
			}
			if ts.After(res.LatestAny) {
				res.LatestAny = ts
			}
			if node.TypeName == "LabeledEvent" && ts.After(res.LatestAnyLabeled) {
				res.LatestAnyLabeled = ts
			}
			isBot := node.Actor != nil && strings.EqualFold(node.Actor.TypeName, "Bot")
			if !isBot && ts.After(res.LatestHuman) {
				res.LatestHuman = ts
			}
		}
		if !res.LatestHuman.IsZero() && !res.LatestAnyLabeled.IsZero() {
			return res, nil
		}
		if !items.PageInfo.HasPreviousPage {
			return res, nil
		}
		if items.PageInfo.StartCursor == "" {
			return LabelEventTimes{}, fmt.Errorf("PR #%d label timeline pagination missing startCursor; failing closed", number)
		}
		cursor = items.PageInfo.StartCursor
	}
	return LabelEventTimes{}, fmt.Errorf("PR #%d label timeline exceeded 20 pages; failing closed", number)
}

// CreateCheckRun publishes a Check Run on req.HeadSHA, retrying transient 429/5xx responses
func (c *Client) CreateCheckRun(ctx context.Context, owner, repo string, req CheckRunRequest) (*CheckRun, error) {
	u := fmt.Sprintf("%s/repos/%s/%s/check-runs", c.baseURL, url.PathEscape(owner), url.PathEscape(repo))
	var cr CheckRun
	if _, err := c.doJSONWithRetry(ctx, http.MethodPost, u, req, &cr, true); err != nil {
		return nil, err
	}
	return &cr, nil
}

// UpdateCheckRun patches an existing Check Run, retrying transient 429/5xx responses
func (c *Client) UpdateCheckRun(ctx context.Context, owner, repo string, checkRunID int64, req CheckRunRequest) (*CheckRun, error) {
	u := fmt.Sprintf("%s/repos/%s/%s/check-runs/%d", c.baseURL, url.PathEscape(owner), url.PathEscape(repo), checkRunID)
	payload := struct {
		Name       string         `json:"name,omitempty"`
		DetailsURL string         `json:"details_url,omitempty"`
		Status     string         `json:"status,omitempty"`
		Conclusion string         `json:"conclusion,omitempty"`
		StartedAt  string         `json:"started_at,omitempty"`
		Output     CheckRunOutput `json:"output"`
	}{
		Name:       req.Name,
		DetailsURL: req.DetailsURL,
		Status:     req.Status,
		Conclusion: req.Conclusion,
		StartedAt:  req.StartedAt,
		Output:     req.Output,
	}
	var cr CheckRun
	if _, err := c.doJSONWithRetry(ctx, http.MethodPatch, u, payload, &cr, true); err != nil {
		return nil, err
	}
	return &cr, nil
}

// ListCheckRunsForRef lists latest check runs for ref filtered by checkName and appID when set
func (c *Client) ListCheckRunsForRef(ctx context.Context, owner, repo, ref, checkName string, appID int64) ([]CheckRun, error) {
	next := fmt.Sprintf("%s/repos/%s/%s/commits/%s/check-runs?per_page=100&filter=latest",
		c.baseURL, url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(ref))
	if checkName != "" {
		next += "&check_name=" + url.QueryEscape(checkName)
	}
	if appID > 0 {
		next += fmt.Sprintf("&app_id=%d", appID)
	}
	var all []CheckRun
	for page := 0; next != ""; page++ {
		if page >= 20 {
			return nil, fmt.Errorf("check runs pagination exceeded 20 pages for %s", ref)
		}
		var resp struct {
			CheckRuns []CheckRun `json:"check_runs"`
		}
		hdr, err := c.doJSON(ctx, http.MethodGet, next, nil, &resp)
		if err != nil {
			return nil, err
		}
		all = append(all, resp.CheckRuns...)
		next, err = parseNextLink(hdr.Get("Link"), c.baseURL)
		if err != nil {
			return nil, err
		}
	}
	return all, nil
}

// GetIssue fetches an issue by number
func (c *Client) GetIssue(ctx context.Context, owner, repo string, number int) (*Issue, error) {
	u := fmt.Sprintf("%s/repos/%s/%s/issues/%d", c.baseURL, url.PathEscape(owner), url.PathEscape(repo), number)
	var issue Issue
	if _, err := c.doJSON(ctx, http.MethodGet, u, nil, &issue); err != nil {
		return nil, err
	}
	return &issue, nil
}

// GetIssueComment fetches a single issue or PR comment by numeric ID
func (c *Client) GetIssueComment(ctx context.Context, owner, repo string, commentID int64) (*IssueComment, error) {
	u := fmt.Sprintf("%s/repos/%s/%s/issues/comments/%d", c.baseURL, url.PathEscape(owner), url.PathEscape(repo), commentID)
	var cm IssueComment
	if _, err := c.doJSON(ctx, http.MethodGet, u, nil, &cm); err != nil {
		return nil, err
	}
	return &cm, nil
}

// ListIssueComments lists comments on an issue or PR
func (c *Client) ListIssueComments(ctx context.Context, owner, repo string, number int) ([]IssueComment, error) {
	u := fmt.Sprintf("%s/repos/%s/%s/issues/%d/comments?per_page=100", c.baseURL, url.PathEscape(owner), url.PathEscape(repo), number)
	return getPaginated[IssueComment](ctx, c, u, 50)
}

// CreateIssueComment posts a new comment on an issue or PR
func (c *Client) CreateIssueComment(ctx context.Context, owner, repo string, number int, body string) (*IssueComment, error) {
	u := fmt.Sprintf("%s/repos/%s/%s/issues/%d/comments", c.baseURL, url.PathEscape(owner), url.PathEscape(repo), number)
	var cm IssueComment
	if _, err := c.doJSON(ctx, http.MethodPost, u, map[string]string{"body": body}, &cm); err != nil {
		return nil, err
	}
	return &cm, nil
}

// UpdateIssueComment edits an existing issue or PR comment
func (c *Client) UpdateIssueComment(ctx context.Context, owner, repo string, commentID int64, body string) (*IssueComment, error) {
	u := fmt.Sprintf("%s/repos/%s/%s/issues/comments/%d", c.baseURL, url.PathEscape(owner), url.PathEscape(repo), commentID)
	var cm IssueComment
	if _, err := c.doJSON(ctx, http.MethodPatch, u, map[string]string{"body": body}, &cm); err != nil {
		return nil, err
	}
	return &cm, nil
}

// ListRepoLabels lists all labels configured on a repository
func (c *Client) ListRepoLabels(ctx context.Context, owner, repo string) ([]Label, error) {
	u := fmt.Sprintf("%s/repos/%s/%s/labels?per_page=100", c.baseURL, url.PathEscape(owner), url.PathEscape(repo))
	return getPaginated[Label](ctx, c, u, 20)
}

// AddLabels applies one or more labels to an issue or pull request, retrying transient 429/5xx responses
func (c *Client) AddLabels(ctx context.Context, owner, repo string, number int, labels []string) error {
	if len(labels) == 0 {
		return nil
	}
	u := fmt.Sprintf("%s/repos/%s/%s/issues/%d/labels", c.baseURL, url.PathEscape(owner), url.PathEscape(repo), number)
	_, err := c.doJSONWithRetry(ctx, http.MethodPost, u, map[string][]string{"labels": labels}, nil, true)
	return err
}

// RemoveLabel removes a single label from an issue or pull request, retrying transient 429/5xx responses and ignoring 404
func (c *Client) RemoveLabel(ctx context.Context, owner, repo string, number int, name string) error {
	u := fmt.Sprintf("%s/repos/%s/%s/issues/%d/labels/%s", c.baseURL, url.PathEscape(owner), url.PathEscape(repo), number, url.PathEscape(name))
	_, err := c.doJSONWithRetry(ctx, http.MethodDelete, u, nil, nil, true)
	if err != nil && c.IsNotFound(err) {
		return nil
	}
	return err
}

// ClosePullRequest closes a pull request
func (c *Client) ClosePullRequest(ctx context.Context, owner, repo string, number int) error {
	u := fmt.Sprintf("%s/repos/%s/%s/pulls/%d", c.baseURL, url.PathEscape(owner), url.PathEscape(repo), number)
	_, err := c.doJSON(ctx, http.MethodPatch, u, map[string]string{"state": "closed"}, nil)
	return err
}

// ListWorkflowRunsForHeadSHA lists Actions workflow runs for headSHA
func (c *Client) ListWorkflowRunsForHeadSHA(ctx context.Context, owner, repo, headSHA string) ([]WorkflowRun, error) {
	var all []WorkflowRun
	next := fmt.Sprintf("%s/repos/%s/%s/actions/runs?head_sha=%s&per_page=100",
		c.baseURL, url.PathEscape(owner), url.PathEscape(repo), url.QueryEscape(headSHA))
	for page := 0; next != ""; page++ {
		if page >= 20 {
			return nil, fmt.Errorf("workflow runs pagination exceeded 20 pages for %s", headSHA)
		}
		var resp struct {
			WorkflowRuns []WorkflowRun `json:"workflow_runs"`
		}
		hdr, err := c.doJSON(ctx, http.MethodGet, next, nil, &resp)
		if err != nil {
			return nil, err
		}
		all = append(all, resp.WorkflowRuns...)
		next, err = parseNextLink(hdr.Get("Link"), c.baseURL)
		if err != nil {
			return nil, err
		}
	}
	return all, nil
}

// CancelWorkflowRun cancels an in-progress or queued workflow run
func (c *Client) CancelWorkflowRun(ctx context.Context, owner, repo string, runID int64) error {
	u := fmt.Sprintf("%s/repos/%s/%s/actions/runs/%d/cancel", c.baseURL, url.PathEscape(owner), url.PathEscape(repo), runID)
	_, err := c.doJSON(ctx, http.MethodPost, u, nil, nil)
	return err
}

// ListOpenPullRequests returns open PRs ordered by most recently updated.
// When updatedSince is non-zero, pagination stops once PRs are older than updatedSince.
func (c *Client) ListOpenPullRequests(ctx context.Context, owner, repo string, updatedSince time.Time) ([]OpenPullRequestSummary, error) {
	const q = `query($owner: String!, $repo: String!, $cursor: String) {
		repository(owner: $owner, name: $repo) {
			pullRequests(states: OPEN, first: 100, after: $cursor, orderBy: {field: UPDATED_AT, direction: DESC}) {
				pageInfo { hasNextPage endCursor }
				nodes { number headRefOid baseRefName updatedAt isDraft autoMergeRequest { mergeMethod } }
			}
		}
	}`
	var (
		cursor any
		out    []OpenPullRequestSummary
	)
	for page := 0; page < 50; page++ {
		var resp struct {
			Repository *struct {
				PullRequests struct {
					PageInfo struct {
						HasNextPage bool   `json:"hasNextPage"`
						EndCursor   string `json:"endCursor"`
					} `json:"pageInfo"`
					Nodes []struct {
						Number           int       `json:"number"`
						HeadRefOID       string    `json:"headRefOid"`
						BaseRefName      string    `json:"baseRefName"`
						UpdatedAt        time.Time `json:"updatedAt"`
						IsDraft          bool      `json:"isDraft"`
						AutoMergeRequest *struct {
							MergeMethod string `json:"mergeMethod"`
						} `json:"autoMergeRequest"`
					} `json:"nodes"`
				} `json:"pullRequests"`
			} `json:"repository"`
		}
		if err := c.GraphQLQuery(ctx, q, map[string]any{"owner": owner, "repo": repo, "cursor": cursor}, &resp); err != nil {
			return nil, fmt.Errorf("failed to list open PRs: %w", err)
		}
		if resp.Repository == nil {
			return nil, fmt.Errorf("repository %s/%s not found", owner, repo)
		}
		for _, n := range resp.Repository.PullRequests.Nodes {
			if !updatedSince.IsZero() && n.UpdatedAt.Before(updatedSince) {
				return out, nil
			}
			out = append(out, OpenPullRequestSummary{
				Number:           n.Number,
				HeadRefOID:       n.HeadRefOID,
				BaseRefName:      n.BaseRefName,
				UpdatedAt:        n.UpdatedAt,
				IsDraft:          n.IsDraft,
				AutoMergeEnabled: n.AutoMergeRequest != nil,
			})
		}
		if !resp.Repository.PullRequests.PageInfo.HasNextPage {
			return out, nil
		}
		cursor = resp.Repository.PullRequests.PageInfo.EndCursor
	}
	return nil, fmt.Errorf("open PR pagination exceeded 50 pages")
}

// RerunFailedJobs reruns failed jobs in a completed workflow run
func (c *Client) RerunFailedJobs(ctx context.Context, owner, repo string, runID int64) error {
	u := fmt.Sprintf("%s/repos/%s/%s/actions/runs/%d/rerun-failed-jobs", c.baseURL, url.PathEscape(owner), url.PathEscape(repo), runID)
	_, err := c.doJSON(ctx, http.MethodPost, u, nil, nil)
	return err
}

// RerunWorkflowRun reruns all jobs in a completed workflow run
func (c *Client) RerunWorkflowRun(ctx context.Context, owner, repo string, runID int64) error {
	u := fmt.Sprintf("%s/repos/%s/%s/actions/runs/%d/rerun", c.baseURL, url.PathEscape(owner), url.PathEscape(repo), runID)
	_, err := c.doJSON(ctx, http.MethodPost, u, nil, nil)
	return err
}

// ApproveWorkflowRun approves a fork pull request workflow run waiting in action_required
func (c *Client) ApproveWorkflowRun(ctx context.Context, owner, repo string, runID int64) error {
	u := fmt.Sprintf("%s/repos/%s/%s/actions/runs/%d/approve", c.baseURL, url.PathEscape(owner), url.PathEscape(repo), runID)
	_, err := c.doJSON(ctx, http.MethodPost, u, nil, nil)
	return err
}

// CompareCommits compares base...head across all pages
func (c *Client) CompareCommits(ctx context.Context, owner, repo, base, head string) (*Comparison, error) {
	var out *Comparison
	next := fmt.Sprintf("%s/repos/%s/%s/compare/%s...%s?per_page=100",
		c.baseURL, url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(base), url.PathEscape(head))
	for page := 0; next != ""; page++ {
		if page >= 20 {
			return nil, fmt.Errorf("commit comparison pagination exceeded 20 pages for %s...%s", base, head)
		}
		var batch Comparison
		hdr, err := c.doJSON(ctx, http.MethodGet, next, nil, &batch)
		if err != nil {
			return nil, err
		}
		if out == nil {
			out = &batch
		} else {
			out.Commits = append(out.Commits, batch.Commits...)
		}
		next, err = parseNextLink(hdr.Get("Link"), c.baseURL)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// GetCommitFiles returns changed files for a single commit, failing closed if omitted or at MaxPRFiles
func (c *Client) GetCommitFiles(ctx context.Context, owner, repo, sha string) ([]PullRequestFile, error) {
	var all []PullRequestFile
	next := fmt.Sprintf("%s/repos/%s/%s/commits/%s?per_page=100",
		c.baseURL, url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(sha))
	for page := 0; next != ""; page++ {
		if page >= 35 {
			return nil, fmt.Errorf("commit files pagination exceeded 35 pages for %s", sha)
		}
		var resp struct {
			Files []PullRequestFile `json:"files"`
		}
		hdr, err := c.doJSON(ctx, http.MethodGet, next, nil, &resp)
		if err != nil {
			return nil, err
		}
		if resp.Files == nil {
			return nil, fmt.Errorf("commit %s response omitted files on page %d; failing closed", sha, page+1)
		}
		all = append(all, resp.Files...)
		if len(all) >= MaxPRFiles {
			return nil, fmt.Errorf("commit %s touches %d files (at or above %d cap); failing closed", sha, len(all), MaxPRFiles)
		}
		next, err = parseNextLink(hdr.Get("Link"), c.baseURL)
		if err != nil {
			return nil, err
		}
	}
	return all, nil
}

// ListMergeQueueEntries returns all entries currently in the merge queue for branch
func (c *Client) ListMergeQueueEntries(ctx context.Context, owner, repo, branch string) ([]MergeQueueEntry, error) {
	const q = `query($owner: String!, $repo: String!, $branch: String!, $cursor: String) {
		repository(owner: $owner, name: $repo) {
			mergeQueue(branch: $branch) {
				entries(first: 100, after: $cursor) {
					pageInfo { hasNextPage endCursor }
					nodes {
						position
						state
						enqueuedAt
						headCommit { oid committedDate }
						baseCommit { oid }
						pullRequest { id number headRefOid state }
					}
				}
			}
		}
	}`
	var (
		cursor  any
		entries []MergeQueueEntry
	)
	for page := 0; page < 20; page++ {
		var resp struct {
			Repository *struct {
				MergeQueue *struct {
					Entries struct {
						PageInfo struct {
							HasNextPage bool   `json:"hasNextPage"`
							EndCursor   string `json:"endCursor"`
						} `json:"pageInfo"`
						Nodes []struct {
							Position   int    `json:"position"`
							State      string `json:"state"`
							EnqueuedAt string `json:"enqueuedAt"`
							HeadCommit *struct {
								OID           string `json:"oid"`
								CommittedDate string `json:"committedDate"`
							} `json:"headCommit"`
							BaseCommit *struct {
								OID string `json:"oid"`
							} `json:"baseCommit"`
							PullRequest *struct {
								ID         string `json:"id"`
								Number     int    `json:"number"`
								HeadRefOID string `json:"headRefOid"`
								State      string `json:"state"`
							} `json:"pullRequest"`
						} `json:"nodes"`
					} `json:"entries"`
				} `json:"mergeQueue"`
			} `json:"repository"`
		}
		vars := map[string]any{"owner": owner, "repo": repo, "branch": branch, "cursor": cursor}
		if err := c.GraphQLQuery(ctx, q, vars, &resp); err != nil {
			return nil, fmt.Errorf("failed to list merge queue entries for %q: %w", branch, err)
		}
		if resp.Repository == nil {
			return nil, fmt.Errorf("repository %s/%s not found", owner, repo)
		}
		if resp.Repository.MergeQueue == nil {
			return nil, fmt.Errorf("%w %q", ErrNoMergeQueue, branch)
		}
		for _, n := range resp.Repository.MergeQueue.Entries.Nodes {
			e := MergeQueueEntry{
				Position: n.Position,
				State:    n.State,
			}
			if n.EnqueuedAt != "" {
				if t, err := time.Parse(time.RFC3339, n.EnqueuedAt); err == nil {
					e.EnqueuedAt = t
				}
			}
			if n.HeadCommit != nil {
				e.HeadCommitOID = n.HeadCommit.OID
				if n.HeadCommit.CommittedDate != "" {
					if t, err := time.Parse(time.RFC3339, n.HeadCommit.CommittedDate); err == nil {
						e.HeadCommitCommittedAt = t
					}
				}
			}
			if n.BaseCommit != nil {
				e.BaseCommitOID = n.BaseCommit.OID
			}
			if n.PullRequest != nil {
				e.PRNodeID = n.PullRequest.ID
				e.PRNumber = n.PullRequest.Number
				e.PRHeadRefOID = n.PullRequest.HeadRefOID
				e.PRState = n.PullRequest.State
			}
			entries = append(entries, e)
		}
		if !resp.Repository.MergeQueue.Entries.PageInfo.HasNextPage {
			return entries, nil
		}
		cursor = resp.Repository.MergeQueue.Entries.PageInfo.EndCursor
	}
	return nil, fmt.Errorf("merge queue pagination exceeded 20 pages for %q", branch)
}

// EnqueuePullRequest adds a PR to its target branch's merge queue, pinned to expectedHeadOID
func (c *Client) EnqueuePullRequest(ctx context.Context, pullRequestNodeID, expectedHeadOID string) error {
	const m = `mutation($id: ID!, $oid: GitObjectID!) {
		enqueuePullRequest(input: {pullRequestId: $id, expectedHeadOid: $oid}) {
			mergeQueueEntry { id state }
		}
	}`
	return c.GraphQLMutation(ctx, m, map[string]any{"id": pullRequestNodeID, "oid": expectedHeadOID}, nil)
}

// DequeuePullRequest removes a PR from its merge queue
func (c *Client) DequeuePullRequest(ctx context.Context, pullRequestNodeID string) error {
	const m = `mutation($id: ID!) {
		dequeuePullRequest(input: {id: $id}) {
			mergeQueueEntry { id }
		}
	}`
	return c.GraphQLMutation(ctx, m, map[string]any{"id": pullRequestNodeID}, nil)
}

// EnablePullRequestAutoMerge enables GitHub auto-merge pinned to expectedHeadOID
func (c *Client) EnablePullRequestAutoMerge(ctx context.Context, pullRequestNodeID, expectedHeadOID, mergeMethod string) error {
	if mergeMethod == "" {
		mergeMethod = "SQUASH"
	}
	const m = `mutation($id: ID!, $oid: GitObjectID!, $method: PullRequestMergeMethod!) {
		enablePullRequestAutoMerge(input: {pullRequestId: $id, expectedHeadOid: $oid, mergeMethod: $method}) {
			pullRequest { id }
		}
	}`
	return c.GraphQLMutation(ctx, m, map[string]any{"id": pullRequestNodeID, "oid": expectedHeadOID, "method": mergeMethod}, nil)
}

// DisablePullRequestAutoMerge disables GitHub auto-merge on a PR
func (c *Client) DisablePullRequestAutoMerge(ctx context.Context, pullRequestNodeID string) error {
	const m = `mutation($id: ID!) {
		disablePullRequestAutoMerge(input: {pullRequestId: $id}) {
			pullRequest { id }
		}
	}`
	return c.GraphQLMutation(ctx, m, map[string]any{"id": pullRequestNodeID}, nil)
}

func escapePathSegments(p string) string {
	parts := strings.Split(strings.TrimLeft(p, "/"), "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}
