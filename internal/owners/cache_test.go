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
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	gh "github.com/agent-substrate/github-automation/internal/github"
)

type countingCacheReader struct {
	listCalls    atomic.Int32
	nonRecCalls  atomic.Int32
	fileCalls    atomic.Int32
	listEntered  chan struct{}
	fileEntered  chan struct{}
	gate         chan struct{}
	failFirst    atomic.Bool
	entries      []gh.TreeEntry
	fileContents []byte
}

func (r *countingCacheReader) GetBranchHeadSHA(context.Context, string, string, string) (string, error) {
	return "sha1", nil
}

func (r *countingCacheReader) ListTree(ctx context.Context, _, _, _ string) ([]gh.TreeEntry, bool, error) {
	if r.listEntered != nil {
		select {
		case r.listEntered <- struct{}{}:
		default:
		}
	}
	if r.gate != nil {
		select {
		case <-ctx.Done():
			return nil, false, ctx.Err()
		case <-r.gate:
		}
	}
	r.listCalls.Add(1)
	if r.failFirst.CompareAndSwap(true, false) {
		return nil, false, errors.New("transient tree error")
	}
	return r.entries, false, nil
}

func (r *countingCacheReader) ListTreeNonRecursive(context.Context, string, string, string) ([]gh.TreeEntry, bool, error) {
	r.nonRecCalls.Add(1)
	return r.entries, false, nil
}

func (r *countingCacheReader) GetFileRaw(ctx context.Context, _, _, _, _ string) ([]byte, error) {
	if r.fileEntered != nil {
		select {
		case r.fileEntered <- struct{}{}:
		default:
		}
	}
	if r.gate != nil {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-r.gate:
		}
	}
	r.fileCalls.Add(1)
	return r.fileContents, nil
}

func (r *countingCacheReader) IsNotFound(error) bool { return false }

func TestReadCache(t *testing.T) {
	cache := NewReadCache()
	reader := &countingCacheReader{
		listEntered:  make(chan struct{}, 1),
		fileEntered:  make(chan struct{}, 1),
		gate:         make(chan struct{}),
		entries:      []gh.TreeEntry{{Path: "OWNERS", Type: "blob", Mode: "100644"}},
		fileContents: []byte("approvers:\n  - alice\n"),
	}

	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers*2)
	// Start leaders first and wait until both enter the underlying reader so waiters join in-flight calls.
	wg.Add(2)
	go func() {
		defer wg.Done()
		entries, _, err := cache.ListTree(context.Background(), reader, "o", "r", "sha1")
		if err != nil {
			errs <- err
			return
		}
		entries[0].Path = "MUTATED"
	}()
	go func() {
		defer wg.Done()
		data, err := cache.GetFileRaw(context.Background(), reader, "o", "r", "sha1", "OWNERS")
		if err != nil {
			errs <- err
			return
		}
		data[0] = 'X'
	}()
	<-reader.listEntered
	<-reader.fileEntered

	for i := 1; i < workers; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			entries, _, err := cache.ListTree(context.Background(), reader, "o", "r", "sha1")
			if err != nil {
				errs <- err
				return
			}
			// Mutate returned slice to verify clone isolation.
			entries[0].Path = "MUTATED"
		}()
		go func() {
			defer wg.Done()
			data, err := cache.GetFileRaw(context.Background(), reader, "o", "r", "sha1", "OWNERS")
			if err != nil {
				errs <- err
				return
			}
			data[0] = 'X'
		}()
	}
	close(reader.gate)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("unexpected concurrent cache error: %v", err)
	}
	if got := reader.listCalls.Load(); got != 1 {
		t.Fatalf("expected 1 singleflight ListTree call, got %d", got)
	}
	if got := reader.fileCalls.Load(); got != 1 {
		t.Fatalf("expected 1 singleflight GetFileRaw call, got %d", got)
	}

	// Verify cached values were not mutated by callers.
	entries, _, err := cache.ListTree(context.Background(), reader, "o", "r", "sha1")
	if err != nil || entries[0].Path != "OWNERS" {
		t.Fatalf("expected isolated ListTree cache entry, got %+v err=%v", entries, err)
	}
	data, err := cache.GetFileRaw(context.Background(), reader, "o", "r", "sha1", "OWNERS")
	if err != nil || string(data) != "approvers:\n  - alice\n" {
		t.Fatalf("expected isolated GetFileRaw cache entry, got %q err=%v", string(data), err)
	}

	// GetFileRawByBlob caches identical blob SHA across distinct commit refs and falls back when blobSHA is empty.
	readerBlob := &countingCacheReader{fileContents: []byte("reviewers:\n  - bob\n")}
	d1, err := cache.GetFileRawByBlob(context.Background(), readerBlob, "o", "r", "commit1", "a/OWNERS", "blob-bob")
	if err != nil || string(d1) != "reviewers:\n  - bob\n" {
		t.Fatalf("GetFileRawByBlob commit1 failed: %q err=%v", string(d1), err)
	}
	d1[0] = 'Z'
	d2, err := cache.GetFileRawByBlob(context.Background(), readerBlob, "o", "r", "commit2", "a/OWNERS", "blob-bob")
	if err != nil || string(d2) != "reviewers:\n  - bob\n" {
		t.Fatalf("GetFileRawByBlob commit2 failed: %q err=%v", string(d2), err)
	}
	if got := readerBlob.fileCalls.Load(); got != 1 {
		t.Fatalf("expected 1 GetFileRaw call across distinct commits for same blob SHA, got %d", got)
	}
	if _, err := cache.GetFileRawByBlob(context.Background(), readerBlob, "o", "r", "commit3", "a/OWNERS", ""); err != nil {
		t.Fatalf("GetFileRawByBlob with empty blobSHA failed: %v", err)
	}
	if got := readerBlob.fileCalls.Load(); got != 2 {
		t.Fatalf("expected empty blobSHA to fall through to GetFileRaw, got %d calls", got)
	}

	// Verify ListTreeNonRecursive caches independently and errors are not cached.
	reader2 := &countingCacheReader{entries: []gh.TreeEntry{{Path: "OWNERS", Type: "blob", Mode: "100644"}}}
	reader2.failFirst.Store(true)
	if _, _, err := cache.ListTree(context.Background(), reader2, "o", "r", "sha2"); err == nil {
		t.Fatal("expected first ListTree call on sha2 to fail")
	}
	if _, _, err := cache.ListTree(context.Background(), reader2, "o", "r", "sha2"); err != nil {
		t.Fatalf("expected second ListTree call after error not to be cached, got %v", err)
	}
	if got := reader2.listCalls.Load(); got != 2 {
		t.Fatalf("expected 2 ListTree calls across error + retry, got %d", got)
	}
	if _, _, err := cache.ListTreeNonRecursive(context.Background(), reader2, "o", "r", "tree1"); err != nil {
		t.Fatalf("ListTreeNonRecursive failed: %v", err)
	}
	if _, _, err := cache.ListTreeNonRecursive(context.Background(), reader2, "o", "r", "tree1"); err != nil {
		t.Fatalf("cached ListTreeNonRecursive failed: %v", err)
	}
	if got := reader2.nonRecCalls.Load(); got != 1 {
		t.Fatalf("expected 1 cached ListTreeNonRecursive call, got %d", got)
	}
}

func TestReadCacheLeaderCancelDoesNotPoisonLiveWaiter(t *testing.T) {
	cache := NewReadCache()
	reader := &countingCacheReader{
		fileEntered:  make(chan struct{}, 2),
		gate:         make(chan struct{}),
		fileContents: []byte("approvers:\n  - alice\n"),
	}

	ctxLeader, cancelLeader := context.WithCancel(context.Background())
	leaderDone := make(chan error, 1)
	go func() {
		_, err := cache.GetFileRaw(ctxLeader, reader, "o", "r", "sha-cancel", "OWNERS")
		leaderDone <- err
	}()
	<-reader.fileEntered

	// Waiter with its own canceled context unblocks without canceling the leader.
	ctxShort, cancelShort := context.WithCancel(context.Background())
	cancelShort()
	if _, err := cache.GetFileRaw(ctxShort, reader, "o", "r", "sha-cancel", "OWNERS"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled waiter to return context.Canceled, got %v", err)
	}

	// Start live waiters while leader is still in flight, then cancel leader and open gate for retry.
	var wg sync.WaitGroup
	waiterErrs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := cache.GetFileRaw(context.Background(), reader, "o", "r", "sha-cancel", "OWNERS")
			if err != nil {
				waiterErrs <- err
				return
			}
			if string(got) != "approvers:\n  - alice\n" {
				waiterErrs <- errors.New("unexpected content")
			}
		}()
	}
	cancelLeader()
	if err := <-leaderDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled leader to return context.Canceled, got %v", err)
	}
	close(reader.gate)
	wg.Wait()
	close(waiterErrs)
	for err := range waiterErrs {
		t.Fatalf("live waiter should retry instead of inheriting leader cancel, got: %v", err)
	}
	if got := reader.fileCalls.Load(); got != 1 {
		t.Fatalf("expected 1 successful retry fetch across live waiters, got %d", got)
	}
}

type countingBlobReader struct {
	mu          sync.Mutex
	calls       int
	batches     [][]string
	fetchedSHAs []string
	onFetch     func(ctx context.Context, shas []string) (map[string]gh.BlobObject, error)
	gate        chan struct{}
	failOnce    bool
	omitSHA     string
	blobs       map[string]gh.BlobObject
}

func (r *countingBlobReader) GetBlobsBySHA(ctx context.Context, _, _ string, shas []string) (map[string]gh.BlobObject, error) {
	if r.onFetch != nil {
		return r.onFetch(ctx, shas)
	}
	if r.gate != nil {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-r.gate:
		}
	}
	r.mu.Lock()
	r.calls++
	r.batches = append(r.batches, slices.Clone(shas))
	r.fetchedSHAs = append(r.fetchedSHAs, shas...)
	fail := r.failOnce
	r.failOnce = false
	omit := r.omitSHA
	r.mu.Unlock()
	if fail {
		return nil, errors.New("transient graphql error")
	}
	out := make(map[string]gh.BlobObject, len(shas))
	for _, s := range shas {
		if s == omit {
			continue
		}
		if b, ok := r.blobs[s]; ok {
			out[s] = b
		}
	}
	return out, nil
}

func TestReadCacheBlobs(t *testing.T) {
	// Deterministic in-flight singleflight dedupe + leader-cancellation recovery:
	// Caller A claims [b1, b2] and blocks; Caller B requests [b2, b3] and can only enter
	// onFetch with [b3] after seeing b2 already in blobFlight. When Caller A cancels,
	// Caller B retries only [b2] with its live context and returns both b2 and b3.
	t.Run("in-flight singleflight deduplication and live waiter recovery on leader cancel", func(t *testing.T) {
		cache := NewReadCache()
		blobs := map[string]gh.BlobObject{
			"b1": {ByteSize: 7, Text: "text-b1", HasText: true},
			"b2": {ByteSize: 7, Text: "text-b2", HasText: true},
			"b3": {ByteSize: 7, Text: "text-b3", HasText: true},
		}
		enteredA := make(chan []string, 1)
		enteredB := make(chan []string, 1)
		gateB := make(chan struct{})
		var (
			mu      sync.Mutex
			batches [][]string
		)
		reader := &countingBlobReader{
			onFetch: func(ctx context.Context, shas []string) (map[string]gh.BlobObject, error) {
				mu.Lock()
				batches = append(batches, slices.Clone(shas))
				mu.Unlock()
				if slices.Equal(shas, []string{"b1", "b2"}) {
					enteredA <- slices.Clone(shas)
					<-ctx.Done()
					return nil, ctx.Err()
				}
				if slices.Equal(shas, []string{"b3"}) {
					enteredB <- slices.Clone(shas)
					<-gateB
				}
				out := make(map[string]gh.BlobObject, len(shas))
				for _, s := range shas {
					out[s] = blobs[s]
				}
				return out, nil
			},
		}

		ctxA, cancelA := context.WithCancel(context.Background())
		errA := make(chan error, 1)
		go func() {
			_, err := cache.GetBlobsBySHA(ctxA, reader, "o", "r", []string{"b1", "b2", "b1"})
			errA <- err
		}()
		if got := <-enteredA; !slices.Equal(got, []string{"b1", "b2"}) {
			t.Fatalf("unexpected caller A batch: %v", got)
		}

		// Waiter with already-canceled context fails immediately on <-ctx.Done() without unblocking A.
		ctxCanceled, cancelWaiter := context.WithCancel(context.Background())
		cancelWaiter()
		if _, err := cache.GetBlobsBySHA(ctxCanceled, reader, "o", "r", []string{"b2"}); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected canceled waiter to return context.Canceled, got %v", err)
		}

		resB := make(chan map[string]gh.BlobObject, 1)
		errB := make(chan error, 1)
		go func() {
			got, err := cache.GetBlobsBySHA(context.Background(), reader, "o", "r", []string{"b2", "b3"})
			resB <- got
			errB <- err
		}()
		// Caller B entering with only ["b3"] deterministically proves b2 joined Caller A's in-flight call.
		if got := <-enteredB; !slices.Equal(got, []string{"b3"}) {
			t.Fatalf("expected caller B to fetch only [b3] while b2 is in flight, got %v", got)
		}

		close(gateB)
		cancelA()
		if err := <-errA; !errors.Is(err, context.Canceled) {
			t.Fatalf("expected caller A to return context.Canceled, got %v", err)
		}
		if err := <-errB; err != nil {
			t.Fatalf("expected live caller B to recover b2 after A canceled, got %v", err)
		}
		gotB := <-resB
		if gotB["b2"].Text != "text-b2" || gotB["b3"].Text != "text-b3" {
			t.Fatalf("unexpected caller B result: %+v", gotB)
		}
		mu.Lock()
		gotBatches := slices.Clone(batches)
		mu.Unlock()
		if len(gotBatches) != 3 || !slices.Equal(gotBatches[2], []string{"b2"}) {
			t.Fatalf("expected 3 batches ([b1 b2], [b3], retry [b2]), got %v", gotBatches)
		}
	})

	t.Run("partial hits, partial omission, panic unwinding, and error non-caching", func(t *testing.T) {
		cache := NewReadCache()
		reader := &countingBlobReader{
			blobs: map[string]gh.BlobObject{
				"b1": {ByteSize: 7, Text: "text-b1", HasText: true},
				"b2": {ByteSize: 7, Text: "text-b2", HasText: true},
				"b4": {ByteSize: 7, Text: "text-b4", HasText: true},
				"b5": {ByteSize: 7, Text: "text-b5", HasText: true},
				"b6": {ByteSize: 7, Text: "text-b6", HasText: true},
			},
		}

		// Partial omission: b1 is cached while omitted b6 returns an error and is retried on next call.
		reader.omitSHA = "b6"
		if _, err := cache.GetBlobsBySHA(context.Background(), reader, "o", "r", []string{"b1", "b6"}); err == nil {
			t.Fatal("expected omitted blob in batch response to fail closed")
		}
		reader.omitSHA = ""
		reader.fetchedSHAs = nil
		got, err := cache.GetBlobsBySHA(context.Background(), reader, "o", "r", []string{"b1", "b6"})
		if err != nil || got["b1"].Text != "text-b1" || got["b6"].Text != "text-b6" {
			t.Fatalf("expected partial omission retry to succeed, got=%+v err=%v", got, err)
		}
		if !slices.Equal(reader.fetchedSHAs, []string{"b6"}) {
			t.Fatalf("expected cached b1 to be reused and only omitted b6 fetched, got %v", reader.fetchedSHAs)
		}

		// Partial hit only fetches the new SHA.
		reader.fetchedSHAs = nil
		got, err = cache.GetBlobsBySHA(context.Background(), reader, "o", "r", []string{"b1", "b4"})
		if err != nil || got["b1"].Text != "text-b1" || got["b4"].Text != "text-b4" {
			t.Fatalf("partial hit failed: got=%+v err=%v", got, err)
		}
		if !slices.Equal(reader.fetchedSHAs, []string{"b4"}) {
			t.Fatalf("expected only uncached b4 to be fetched, got %v", reader.fetchedSHAs)
		}

		// Errors fail closed and are not cached.
		reader.failOnce = true
		if _, err := cache.GetBlobsBySHA(context.Background(), reader, "o", "r", []string{"b5"}); err == nil {
			t.Fatal("expected first b5 fetch to fail")
		}
		if got, err := cache.GetBlobsBySHA(context.Background(), reader, "o", "r", []string{"b5"}); err != nil || got["b5"].Text != "text-b5" {
			t.Fatalf("expected b5 retry after error to succeed, got=%+v err=%v", got, err)
		}
		if _, err := cache.GetBlobsBySHA(context.Background(), reader, "o", "r", []string{""}); err == nil {
			t.Fatal("expected empty blob SHA to fail closed")
		}

		// Panic unwinding cleans up blobFlight, unblocks waiters with errCacheFlightPanicked, and allows retry.
		enteredPanic := make(chan struct{}, 1)
		releasePanic := make(chan struct{})
		waiterEntered := make(chan struct{}, 1)
		panicReader := &countingBlobReader{
			onFetch: func(_ context.Context, shas []string) (map[string]gh.BlobObject, error) {
				if slices.Equal(shas, []string{"bp1"}) {
					enteredPanic <- struct{}{}
					<-releasePanic
					panic("boom")
				}
				if slices.Equal(shas, []string{"bp2"}) {
					waiterEntered <- struct{}{}
				}
				return map[string]gh.BlobObject{"bp2": {ByteSize: 3, Text: "ok2", HasText: true}}, nil
			},
		}
		panicked := make(chan any, 1)
		go func() {
			defer func() { panicked <- recover() }()
			_, _ = cache.GetBlobsBySHA(context.Background(), panicReader, "o", "r", []string{"bp1"})
		}()
		<-enteredPanic

		waiterErr := make(chan error, 1)
		go func() {
			_, err := cache.GetBlobsBySHA(context.Background(), panicReader, "o", "r", []string{"bp1", "bp2"})
			waiterErr <- err
		}()
		<-waiterEntered
		close(releasePanic)
		if r := <-panicked; r != "boom" {
			t.Fatalf("expected leader panic to propagate, got %v", r)
		}
		if err := <-waiterErr; !errors.Is(err, errCacheFlightPanicked) {
			t.Fatalf("expected waiter to receive errCacheFlightPanicked, got %v", err)
		}
		// Subsequent call after panic unwinds cleanly.
		reader.blobs["bp1"] = gh.BlobObject{ByteSize: 3, Text: "ok1", HasText: true}
		if got, err := cache.GetBlobsBySHA(context.Background(), reader, "o", "r", []string{"bp1"}); err != nil || got["bp1"].Text != "ok1" {
			t.Fatalf("expected retry after panic to succeed, got=%+v err=%v", got, err)
		}
	})
}
