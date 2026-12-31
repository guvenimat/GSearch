package search

import (
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"testing"
)

func newSharded(t *testing.T, shards int) *Index {
	t.Helper()
	ix, err := createIndex(t.TempDir(), testMapping, shards, defaultFlushBytes, newLimits())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ix.abandon)
	return ix
}

func shardedContents(ix *Index) map[string]string {
	all := map[string]string{}
	for _, sh := range ix.shards {
		maps.Copy(all, contents(sh))
	}
	return all
}

func TestRoutingIsStable(t *testing.T) {
	t.Parallel()
	ix := &Index{shards: make([]*shard, 4)}
	for id, want := range map[string]int{"": 1, "a": 0, "foobar": 0} {
		if got := ix.route(id); got != want {
			t.Errorf("route(%q) = %d, want %d", id, got, want)
		}
	}
}

func TestShardCountDoesNotChangeResults(t *testing.T) {
	t.Parallel()
	random := rand.New(rand.NewPCG(5, 6))
	words := []string{"red", "blue", "running", "shoes", "hat", "tent"}
	batches := make([][]Doc, 4)
	for b := range batches {
		for range 150 {
			title := ""
			for range 1 + random.IntN(6) {
				title += words[random.IntN(len(words))] + " "
			}
			id := random.IntN(400)
			batches[b] = append(batches[b], Doc{ID: fmt.Sprint(id),
				Source: fmt.Appendf(nil, `{"title":%q,"brand":"b%d","price":%d}`, title, random.IntN(9), id)})
		}
	}
	build := func(shards int) *Index {
		ix := newSharded(t, shards)
		for _, batch := range batches {
			for i, result := range ix.PutMany(batch) {
				if result.Err != nil || result.ID != batch[i].ID {
					t.Fatalf("result %d = %+v, want id %s", i, result, batch[i].ID)
				}
			}
		}
		for id := range 40 {
			if err := ix.Delete(fmt.Sprint(id * 10)); err != nil && !errors.Is(err, ErrDocNotFound) {
				t.Fatal(err)
			}
		}
		if _, err := ix.ForceMerge(); err != nil {
			t.Fatal(err)
		}
		return ix
	}
	requests := []SearchRequest{
		request(t, `{"match":{"title":"red shoes"}}`, `["_score",{"price":"asc"}]`, ""),
		request(t, `{"bool":{"must":{"match":{"title":"hat"}},"should":{"term":{"brand":"b3"}},"must_not":{"match":{"title":"tent"}}}}`, `["_score","price"]`, ""),
		request(t, `{"range":{"price":{"gte":50,"lt":300}}}`, `[{"brand":"desc"},"price"]`,
			`{"b":{"terms":{"field":"brand","size":4},"aggs":{"p":{"stats":{"field":"price"}}}},"h":{"histogram":{"field":"price","interval":40}}}`),
	}
	requests = append(requests,
		request(t, `{"match":{"title":{"query":"runing sheos","fuzziness":"auto"}}}`, `["_score","price"]`, ""),
		request(t, `{"match_bool_prefix":{"title":"blue sh"}}`, `["_score","price"]`, ""),
	)
	requests[1].From, requests[1].Size = 7, 13
	single := build(1)
	for _, shards := range []int{2, 5} {
		ix := build(shards)
		for i, r := range requests {
			want, err := single.Search(r)
			if err != nil {
				t.Fatal(err)
			}
			got, err := ix.Search(r)
			if err != nil {
				t.Fatal(err)
			}
			if want.Total == 0 || !reflect.DeepEqual(got, want) {
				t.Errorf("%d shards, request %d: result differs from one shard", shards, i)
			}
		}
	}
}

func TestBrokenShardFailsOnlyItsDocuments(t *testing.T) {
	t.Parallel()
	ix := newSharded(t, 3)
	ix.shards[1].wal.file.Close()
	docs := make([]Doc, 30)
	for i := range docs {
		docs[i] = Doc{ID: fmt.Sprint(i), Source: []byte(`{"title":"red"}`)}
	}
	docs[4].Source = []byte(`{"title":4}`)
	failed := 0
	for i, result := range ix.PutMany(docs) {
		switch {
		case i == 4:
			if !errors.Is(result.Err, ErrInvalid) {
				t.Errorf("doc 4: err = %v", result.Err)
			}
		case ix.route(docs[i].ID) == 1:
			failed++
			if !errors.Is(result.Err, ErrReadOnly) {
				t.Errorf("doc %d: err = %v", i, result.Err)
			}
		case result.Err != nil || !result.Created:
			t.Errorf("doc %d: %+v", i, result)
		}
	}
	result, err := ix.Search(SearchRequest{Query: Query{Bool: &BoolQuery{}}})
	if err != nil || failed == 0 || result.Total != 29-failed {
		t.Errorf("total = %d with %d failed, err = %v", result.Total, failed, err)
	}
}

func TestShardedReopen(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	e, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.CreateIndex("many", testMapping, 4); err != nil {
		t.Fatal(err)
	}
	ix, _ := e.Index("many")
	for i := range 40 {
		if _, _, err := ix.Put(fmt.Sprint(i), fmt.Appendf(nil, `{"price":%d}`, i)); err != nil {
			t.Fatal(err)
		}
	}
	want := shardedContents(ix)
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}

	unfinished := filepath.Join(dir, "index-half")
	if err := createShard(shardDir(unfinished, 0), testMapping); err != nil {
		t.Fatal(err)
	}
	if e, err = Open(dir); err != nil {
		t.Fatal(err)
	}
	ix, _ = e.Index("many")
	if got := shardedContents(ix); len(ix.shards) != 4 || !maps.Equal(got, want) {
		t.Errorf("%d shards, contents = %v", len(ix.shards), got)
	}
	if _, err := e.Index("half"); !errors.Is(err, ErrIndexNotFound) {
		t.Errorf("unfinished index: err = %v", err)
	}
	if err := e.CreateIndex("half", testMapping, 2); err != nil {
		t.Errorf("create over unfinished index: %v", err)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}

	if err := os.RemoveAll(shardDir(filepath.Join(dir, "index-many"), 2)); err != nil {
		t.Fatal(err)
	}
	if e, err = Open(dir); err == nil {
		e.Close()
		t.Error("engine opened an index with a missing shard")
	}
}

func TestIndexWithoutShardDirectories(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dir := filepath.Join(root, "index-old")
	if err := createShard(dir, testMapping); err != nil {
		t.Fatal(err)
	}
	sh, err := openTestShard(dir, defaultFlushBytes)
	if err != nil {
		t.Fatal(err)
	}
	put(t, sh, "1", `{"title":"from an older version"}`)
	flush(t, sh)
	crash(sh)
	e, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	ix, err := e.Index("old")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ix.Get("1"); err != nil || ix.Shards() != 1 {
		t.Errorf("shards = %d, err = %v", ix.Shards(), err)
	}
}

func TestConcurrentShardedUse(t *testing.T) {
	t.Parallel()
	ix := newSharded(t, 4)
	for _, sh := range ix.shards {
		sh.flushBytes, sh.flushAt = 4<<10, 4<<10
	}
	ix.startMerging()
	r := request(t, `{"match":{"title":"shared"}}`, `"price"`, `{"b":{"terms":{"field":"brand"}}}`)
	r.Size = 1000
	var wg sync.WaitGroup
	for w := range 4 {
		wg.Go(func() {
			for round := range 40 {
				var docs []Doc
				for i := range 20 {
					docs = append(docs, Doc{ID: fmt.Sprintf("%d-%d", w, i), Source: fmt.Appendf(nil, `{"title":"shared","brand":"b%d","price":%d}`, w, round)})
				}
				for _, result := range ix.PutMany(docs) {
					if result.Err != nil {
						t.Error(result.Err)
					}
				}
				if err := ix.Delete(fmt.Sprintf("%d-%d", w, round%20)); err != nil {
					t.Error(err)
				}
			}
		})
		wg.Go(func() {
			for range 100 {
				result, err := ix.Search(r)
				if err != nil {
					t.Error(err)
					return
				}
				counted := 0
				for _, b := range result.Aggs["b"].Buckets {
					counted += b.Count
				}
				sorted := slices.IsSortedFunc(result.Hits, func(a, b Hit) int { return int(a.Sort[0].(float64) - b.Sort[0].(float64)) })
				if counted != result.Total || len(result.Hits) != result.Total || !sorted {
					t.Errorf("total %d, hits %d, counted %d, sorted %v", result.Total, len(result.Hits), counted, sorted)
				}
			}
		})
	}
	wg.Wait()
	if n, err := ix.ForceMerge(); err != nil || n != 4 {
		t.Errorf("segments = %d, err = %v", n, err)
	}
	if got := len(shardedContents(ix)); got != 76 {
		t.Errorf("documents = %d, want 76", got)
	}
}
