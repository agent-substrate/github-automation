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
	"errors"
	"fmt"
	"slices"
	"sync"

	gh "github.com/agent-substrate/github-automation/internal/github"
)

type cachedTree struct {
	entries   []gh.TreeEntry
	truncated bool
}

func cloneCachedTree(t cachedTree) cachedTree {
	return cachedTree{entries: slices.Clone(t.entries), truncated: t.truncated}
}

type treeCacheKey struct {
	owner string
	repo  string
	sha   string
}

type fileCacheKey struct {
	owner    string
	repo     string
	ref      string
	filePath string
}

type blobCacheKey struct {
	owner string
	repo  string
	sha   string
}

type flightCall[V any] struct {
	done           chan struct{}
	val            V
	err            error
	leaderCanceled bool
}

var errCacheFlightPanicked = errors.New("cached read panicked")

type flightMap[K comparable, V any] struct {
	mu     sync.Mutex
	values map[K]V
	flight map[K]*flightCall[V]
}

func newFlightMap[K comparable, V any]() *flightMap[K, V] {
	return &flightMap[K, V]{
		values: make(map[K]V),
		flight: make(map[K]*flightCall[V]),
	}
}

func (fm *flightMap[K, V]) do(ctx context.Context, key K, fn func() (V, error), clone func(V) V) (V, error) {
	for {
		fm.mu.Lock()
		if v, ok := fm.values[key]; ok {
			fm.mu.Unlock()
			return clone(v), nil
		}
		if call, ok := fm.flight[key]; ok {
			fm.mu.Unlock()
			select {
			case <-ctx.Done():
				var zero V
				return zero, ctx.Err()
			case <-call.done:
				if call.err != nil {
					if call.leaderCanceled {
						if ctx.Err() == nil {
							continue
						}
						var zero V
						return zero, ctx.Err()
					}
					var zero V
					return zero, call.err
				}
				return clone(call.val), nil
			}
		}
		call := &flightCall[V]{done: make(chan struct{})}
		fm.flight[key] = call
		fm.mu.Unlock()

		var (
			val       V
			err       error
			completed bool
		)
		defer func() {
			if !completed {
				call.err = errCacheFlightPanicked
			}
			fm.mu.Lock()
			delete(fm.flight, key)
			if completed && err == nil {
				fm.values[key] = clone(val)
			}
			fm.mu.Unlock()
			close(call.done)
		}()

		val, err = fn()
		call.val = val
		call.err = err
		call.leaderCanceled = err != nil && ctx.Err() != nil && errors.Is(err, ctx.Err())
		completed = true

		if err != nil {
			var zero V
			return zero, err
		}
		return clone(val), nil
	}
}

// ReadCache memoizes immutable SHA-addressed git tree, raw file, and blob reads
// across concurrent callers using singleflight deduplication.
//
// Precondition: callers must pass immutable commit, tree, or blob SHAs for sha,
// treeSHA, and ref (never mutable branch or tag names). Errors are never cached.
type ReadCache struct {
	trees      *flightMap[treeCacheKey, cachedTree]
	nonRec     *flightMap[treeCacheKey, cachedTree]
	files      *flightMap[fileCacheKey, []byte]
	blobRaw    *flightMap[blobCacheKey, []byte]
	blobMu     sync.Mutex
	blobValues map[blobCacheKey]gh.BlobObject
	blobFlight map[blobCacheKey]*flightCall[gh.BlobObject]
}

// NewReadCache returns an empty thread-safe ReadCache.
func NewReadCache() *ReadCache {
	return &ReadCache{
		trees:      newFlightMap[treeCacheKey, cachedTree](),
		nonRec:     newFlightMap[treeCacheKey, cachedTree](),
		files:      newFlightMap[fileCacheKey, []byte](),
		blobRaw:    newFlightMap[blobCacheKey, []byte](),
		blobValues: make(map[blobCacheKey]gh.BlobObject),
		blobFlight: make(map[blobCacheKey]*flightCall[gh.BlobObject]),
	}
}

// ListTree caches recursive git tree listings keyed by immutable commit or tree SHA.
func (c *ReadCache) ListTree(ctx context.Context, r RepoReader, owner, repo, sha string) ([]gh.TreeEntry, bool, error) {
	t, err := c.trees.do(ctx, treeCacheKey{owner: owner, repo: repo, sha: sha}, func() (cachedTree, error) {
		entries, truncated, err := r.ListTree(ctx, owner, repo, sha)
		return cachedTree{entries: entries, truncated: truncated}, err
	}, cloneCachedTree)
	return t.entries, t.truncated, err
}

// ListTreeNonRecursive caches single-directory git tree listings keyed by immutable tree SHA.
func (c *ReadCache) ListTreeNonRecursive(ctx context.Context, r RepoReader, owner, repo, treeSHA string) ([]gh.TreeEntry, bool, error) {
	t, err := c.nonRec.do(ctx, treeCacheKey{owner: owner, repo: repo, sha: treeSHA}, func() (cachedTree, error) {
		entries, truncated, err := r.ListTreeNonRecursive(ctx, owner, repo, treeSHA)
		return cachedTree{entries: entries, truncated: truncated}, err
	}, cloneCachedTree)
	return t.entries, t.truncated, err
}

// GetFileRaw caches raw file reads keyed by immutable commit SHA and path.
func (c *ReadCache) GetFileRaw(ctx context.Context, r FileReader, owner, repo, ref, filePath string) ([]byte, error) {
	return c.files.do(ctx, fileCacheKey{owner: owner, repo: repo, ref: ref, filePath: filePath}, func() ([]byte, error) {
		return r.GetFileRaw(ctx, owner, repo, ref, filePath)
	}, slices.Clone[[]byte])
}

// GetFileRawByBlob caches raw file reads keyed by immutable blob SHA when blobSHA is non-empty,
// so identical blobs across different parent commits reuse one GetFileRaw call.
func (c *ReadCache) GetFileRawByBlob(ctx context.Context, r FileReader, owner, repo, ref, filePath, blobSHA string) ([]byte, error) {
	if blobSHA == "" {
		return c.GetFileRaw(ctx, r, owner, repo, ref, filePath)
	}
	return c.blobRaw.do(ctx, blobCacheKey{owner: owner, repo: repo, sha: blobSHA}, func() ([]byte, error) {
		return r.GetFileRaw(ctx, owner, repo, ref, filePath)
	}, slices.Clone[[]byte])
}

// GetBlobsBySHA caches git blob reads keyed by immutable blob SHA across concurrent callers,
// batching only uncached, non-in-flight SHAs into r.GetBlobsBySHA.
func (c *ReadCache) GetBlobsBySHA(ctx context.Context, r BlobBatchReader, owner, repo string, shas []string) (map[string]gh.BlobObject, error) {
	if len(shas) == 0 {
		return map[string]gh.BlobObject{}, nil
	}
	unique := make([]string, 0, len(shas))
	seen := make(map[string]struct{}, len(shas))
	for _, sha := range shas {
		if sha == "" {
			return nil, fmt.Errorf("blob sha is empty")
		}
		if _, dup := seen[sha]; dup {
			continue
		}
		seen[sha] = struct{}{}
		unique = append(unique, sha)
	}

	out := make(map[string]gh.BlobObject, len(unique))
	for remaining := unique; len(remaining) > 0; {
		var (
			toFetch    []string
			ownedCalls map[string]*flightCall[gh.BlobObject]
			waitOrder  []string
			waitCalls  map[string]*flightCall[gh.BlobObject]
		)

		c.blobMu.Lock()
		for _, sha := range remaining {
			key := blobCacheKey{owner: owner, repo: repo, sha: sha}
			if blob, ok := c.blobValues[key]; ok {
				out[sha] = blob
				continue
			}
			if call, ok := c.blobFlight[key]; ok {
				if waitCalls == nil {
					waitCalls = make(map[string]*flightCall[gh.BlobObject])
				}
				waitOrder = append(waitOrder, sha)
				waitCalls[sha] = call
				continue
			}
			call := &flightCall[gh.BlobObject]{done: make(chan struct{})}
			c.blobFlight[key] = call
			toFetch = append(toFetch, sha)
			if ownedCalls == nil {
				ownedCalls = make(map[string]*flightCall[gh.BlobObject])
			}
			ownedCalls[sha] = call
		}
		c.blobMu.Unlock()

		if len(toFetch) > 0 {
			var (
				fetched        map[string]gh.BlobObject
				fetchErr       error
				leaderCanceled bool
				completed      bool
			)
			func() {
				defer func() {
					c.blobMu.Lock()
					for _, sha := range toFetch {
						key := blobCacheKey{owner: owner, repo: repo, sha: sha}
						call := ownedCalls[sha]
						delete(c.blobFlight, key)
						switch {
						case !completed:
							call.err = errCacheFlightPanicked
						case fetchErr != nil:
							call.err = fetchErr
							call.leaderCanceled = leaderCanceled
						default:
							blob, ok := fetched[sha]
							if !ok {
								call.err = fmt.Errorf("missing blob %q in batch response for %s/%s", sha, owner, repo)
							} else {
								call.val = blob
								c.blobValues[key] = blob
							}
						}
						close(call.done)
					}
					c.blobMu.Unlock()
				}()
				fetched, fetchErr = r.GetBlobsBySHA(ctx, owner, repo, toFetch)
				leaderCanceled = fetchErr != nil && ctx.Err() != nil && errors.Is(fetchErr, ctx.Err())
				completed = true
			}()
			if fetchErr != nil {
				return nil, fetchErr
			}
			for _, sha := range toFetch {
				call := ownedCalls[sha]
				if call.err != nil {
					return nil, call.err
				}
				out[sha] = call.val
			}
		}

		var retrySHAs []string
		for _, sha := range waitOrder {
			call := waitCalls[sha]
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-call.done:
				if call.err != nil {
					if call.leaderCanceled {
						if ctx.Err() == nil {
							retrySHAs = append(retrySHAs, sha)
							continue
						}
						return nil, ctx.Err()
					}
					return nil, call.err
				}
				out[sha] = call.val
			}
		}
		remaining = retrySHAs
	}
	return out, nil
}
