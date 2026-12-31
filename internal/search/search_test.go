package search

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
)

var testMapping = Mapping{"title": {Type: Text}, "brand": {Type: Keyword}, "price": {Type: Number}}

func newTestIndex(t *testing.T, docs ...string) *shard {
	t.Helper()
	dir := t.TempDir()
	if err := createShard(dir, testMapping); err != nil {
		t.Fatal(err)
	}
	ix, err := openTestShard(dir, defaultFlushBytes)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ix.close() })
	for i, doc := range docs {
		put(t, ix, fmt.Sprint(i+1), doc)
	}
	return ix
}

func openTestShard(dir string, flushBytes int64) (*shard, error) {
	sh, err := openShard(dir, flushBytes)
	if err == nil {
		sh.mergeSlots = make(chan struct{}, 1)
	}
	return sh, err
}

func (sh *shard) asIndex() *Index {
	return &Index{mapping: sh.mapping, shards: []*shard{sh}, limits: newLimits()}
}

func (sh *shard) Put(id string, source []byte) (string, bool, error) {
	return sh.asIndex().Put(id, source)
}

func (sh *shard) PutMany(docs []Doc) error {
	for _, result := range sh.asIndex().PutMany(docs) {
		if result.Err != nil {
			return result.Err
		}
	}
	return nil
}

func (sh *shard) Get(id string) (json.RawMessage, error)       { return sh.get(id) }
func (sh *shard) Delete(id string) error                       { return sh.delete(id) }
func (sh *shard) ForceMerge() (int, error)                     { return sh.forceMerge() }
func (sh *shard) Search(request SearchRequest) (Result, error) { return sh.asIndex().Search(request) }

func put(t *testing.T, ix *shard, id, doc string) {
	t.Helper()
	if _, _, err := ix.Put(id, []byte(doc)); err != nil {
		t.Fatal(err)
	}
}

func searchFor(t *testing.T, ix *shard, query string) Result {
	t.Helper()
	q, err := ParseQuery([]byte(query))
	if err != nil {
		t.Fatal(err)
	}
	result, err := ix.Search(SearchRequest{Query: q, From: 0, Size: 100})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func hitIDs(result Result) []string {
	ids := []string{}
	for _, h := range result.Hits {
		ids = append(ids, h.ID)
	}
	return ids
}

func near(a, b float64) bool {
	return math.Abs(a-b) < 1e-8
}

func catalog(t *testing.T) *shard {
	return newTestIndex(t,
		`{"title":"red running shoes","brand":"Acme","price":50}`,
		`{"title":"blue running jacket","brand":"Acme","price":120}`,
		`{"title":"red wool hat","brand":"Globex","price":20}`,
		`{"title":"green tent","brand":"Globex","price":300}`,
	)
}

func TestStandardAnalyzer(t *testing.T) {
	t.Parallel()
	cases := map[string][]string{
		"Quick, BROWN-fox 42!":   {"quick", "brown", "fox", "42"},
		"Çay İÇTİM Ankara'da":    {"çay", "içtim", "ankara", "da"},
		"ÜBER cafe\u0301 Москва": {"über", "cafe\u0301", "москва"},
		" ... ":                  nil,
	}
	for input, want := range cases {
		var got []string
		for _, token := range (StandardAnalyzer{}).Analyze(input) {
			got = append(got, token.Term)
			if original := (StandardAnalyzer{}).Analyze(input[token.Start:token.End]); len(original) != 1 || original[0].Term != token.Term {
				t.Errorf("Analyze(%q): offsets of %q point at %q", input, token.Term, input[token.Start:token.End])
			}
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("Analyze(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestBM25MatchesHandComputedScores(t *testing.T) {
	t.Parallel()
	ix := newTestIndex(t,
		`{"title":"red fox"}`,
		`{"title":"red red blue car"}`,
		`{"title":"blue sky over sea today now"}`,
		`{"brand":"no title, must not count"}`,
	)
	result := searchFor(t, ix, `{"match":{"title":"red"}}`)
	if got := hitIDs(result); !slices.Equal(got, []string{"2", "1"}) {
		t.Fatalf("ids = %v", got)
	}
	if got, want := result.Hits[0].Score, 0.646254990; !near(got, want) {
		t.Errorf("doc 2 score = %.9f, want %.9f", got, want)
	}
	if got, want := result.Hits[1].Score, 0.590861705; !near(got, want) {
		t.Errorf("doc 1 score = %.9f, want %.9f", got, want)
	}
}

func TestQueries(t *testing.T) {
	t.Parallel()
	ix := catalog(t)
	cases := []struct {
		name, query string
		want        []string
	}{
		{"match or", `{"match":{"title":"RED shoes"}}`, []string{"1", "3"}},
		{"match and", `{"match":{"title":{"query":"red shoes","operator":"and"}}}`, []string{"1"}},
		{"match without tokens", `{"match":{"title":"!!"}}`, []string{}},
		{"match on keyword", `{"match":{"brand":"Acme"}}`, []string{"1", "2"}},
		{"term keyword", `{"term":{"brand":"Globex"}}`, []string{"3", "4"}},
		{"term keyword is case sensitive", `{"term":{"brand":"globex"}}`, []string{}},
		{"term number", `{"term":{"price":{"value":120}}}`, []string{"2"}},
		{"term text is not analyzed", `{"term":{"title":"Red"}}`, []string{}},
		{"range inclusive", `{"range":{"price":{"gte":50,"lte":120}}}`, []string{"1", "2"}},
		{"range exclusive", `{"range":{"price":{"gt":50,"lt":300}}}`, []string{"2"}},
		{"range open ended", `{"range":{"price":{"gte":120}}}`, []string{"2", "4"}},
		{"bool must", `{"bool":{"must":[{"match":{"title":"running"}},{"match":{"title":"red"}}]}}`, []string{"1"}},
		{"bool filter", `{"bool":{"filter":{"term":{"brand":"Acme"}}}}`, []string{"1", "2"}},
		{"bool should alone requires a match", `{"bool":{"should":[{"term":{"price":20}},{"term":{"price":300}}]}}`, []string{"3", "4"}},
		{"bool should is optional next to must", `{"bool":{"must":{"term":{"brand":"Acme"}},"should":{"match":{"title":"jacket"}}}}`, []string{"2", "1"}},
		{"bool must_not alone", `{"bool":{"must_not":{"term":{"brand":"Acme"}}}}`, []string{"3", "4"}},
		{"bool nested", `{"bool":{"must":{"match":{"title":"red"}},"must_not":{"bool":{"filter":{"range":{"price":{"lt":30}}}}}}}`, []string{"1"}},
		{"bool empty matches all", `{"bool":{}}`, []string{"1", "2", "3", "4"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := hitIDs(searchFor(t, ix, c.query)); !slices.Equal(got, c.want) {
				t.Errorf("ids = %v, want %v", got, c.want)
			}
		})
	}
}

func TestFilterAndMustNotDoNotAffectScore(t *testing.T) {
	t.Parallel()
	ix := catalog(t)
	plain := searchFor(t, ix, `{"match":{"title":"red"}}`)
	filtered := searchFor(t, ix, `{"bool":{
		"must":{"match":{"title":"red"}},
		"filter":{"term":{"brand":"Acme"}},
		"must_not":{"match":{"title":"hat"}}}}`)
	if len(filtered.Hits) != 1 || filtered.Hits[0].ID != "1" {
		t.Fatalf("hits = %v", hitIDs(filtered))
	}
	if filtered.Hits[0].Score != plain.Hits[0].Score {
		t.Errorf("score = %v, want %v", filtered.Hits[0].Score, plain.Hits[0].Score)
	}
	only := searchFor(t, ix, `{"bool":{"filter":{"match":{"title":"red"}}}}`)
	if only.MaxScore != 0 {
		t.Errorf("filter-only max score = %v, want 0", only.MaxScore)
	}
}

func TestPagination(t *testing.T) {
	t.Parallel()
	ix := catalog(t)
	q := Query{Bool: &BoolQuery{}}
	result, err := ix.Search(SearchRequest{Query: q, From: 1, Size: 2})
	if err != nil {
		t.Fatal(err)
	}
	if got := hitIDs(result); result.Total != 4 || !slices.Equal(got, []string{"2", "3"}) {
		t.Errorf("total = %d, ids = %v", result.Total, got)
	}
	if result, err = ix.Search(SearchRequest{Query: q, From: 50, Size: 10}); err != nil || result.Total != 4 || len(result.Hits) != 0 {
		t.Errorf("past the end: %+v, %v", result, err)
	}
	for _, page := range [][2]int{{-1, 10}, {0, -1}, {9999, 2}, {math.MaxInt, 1}} {
		if _, err := ix.Search(SearchRequest{Query: q, From: page[0], Size: page[1]}); !errors.Is(err, ErrInvalid) {
			t.Errorf("from=%d size=%d: err = %v", page[0], page[1], err)
		}
	}
}

func TestUpdateAndDeleteKeepStatisticsExact(t *testing.T) {
	t.Parallel()
	changed := newTestIndex(t,
		`{"title":"old red red words","brand":"Old","price":1}`,
		`{"title":"red wool hat","brand":"Globex","price":20}`,
		`{"title":"red thing to delete","brand":"Gone","price":99}`,
	)
	put(t, changed, "1", `{"title":"red shoes","brand":"Acme","price":50}`)
	if err := changed.Delete("3"); err != nil {
		t.Fatal(err)
	}

	fresh := newTestIndex(t)
	put(t, fresh, "2", `{"title":"red wool hat","brand":"Globex","price":20}`)
	put(t, fresh, "1", `{"title":"red shoes","brand":"Acme","price":50}`)

	for _, query := range []string{
		`{"match":{"title":"red"}}`, `{"match":{"title":"old"}}`, `{"term":{"brand":"Old"}}`,
		`{"term":{"brand":"Acme"}}`, `{"range":{"price":{"gte":0}}}`, `{"bool":{}}`,
	} {
		if got, want := searchFor(t, changed, query), searchFor(t, fresh, query); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %+v, want %+v", query, got, want)
		}
	}
	if _, ok := changed.active.fields["title"].postings["old"]; ok {
		t.Error("term without documents is still in the dictionary")
	}
	if _, err := changed.Get("3"); !errors.Is(err, ErrDocNotFound) {
		t.Errorf("Get deleted: err = %v", err)
	}
	if err := changed.Delete("3"); !errors.Is(err, ErrDocNotFound) {
		t.Errorf("Delete twice: err = %v", err)
	}
}

func TestRejectedUpdateKeepsOldDocument(t *testing.T) {
	t.Parallel()
	ix := catalog(t)
	for _, doc := range []string{
		`{"title":5}`, `{"price":"5"}`, `{"brand":["a"]}`, `{"colour":"red"}`, `[]`, `null`, ``, `{"title":`, `{"price":1e999}`,
	} {
		if _, _, err := ix.Put("1", []byte(doc)); !errors.Is(err, ErrInvalid) {
			t.Errorf("Put(%s): err = %v", doc, err)
		}
	}
	if got := hitIDs(searchFor(t, ix, `{"match":{"title":"shoes"}}`)); !slices.Equal(got, []string{"1"}) {
		t.Errorf("ids = %v", got)
	}
}

func TestNullFieldIsNotIndexed(t *testing.T) {
	t.Parallel()
	ix := newTestIndex(t, `{"title":null,"price":null}`)
	if got := searchFor(t, ix, `{"range":{"price":{"gte":0}}}`); got.Total != 0 {
		t.Errorf("total = %d", got.Total)
	}
	if err := ix.Delete("1"); err != nil {
		t.Fatal(err)
	}
}

func TestInvalidQueries(t *testing.T) {
	t.Parallel()
	ix := catalog(t)
	deep := strings.Repeat(`{"bool":{"must":`, 40) + `{"bool":{}}` + strings.Repeat(`}}`, 40)
	for _, query := range []string{
		`null`, `[]`, `{}`, `{"fuzzy":{"title":"x"}}`, `{"match":{"title":"a","brand":"b"}}`,
		`{"match":{"nope":"a"}}`, `{"match":{"title":5}}`, `{"match":{"title":null}}`, `{"match":{"title":{}}}`,
		`{"match":{"title":{"query":"a","operator":"xor"}}}`, `{"term":{"price":"5"}}`, `{"term":{"brand":true}}`,
		`{"range":{"title":{"gte":1}}}`, `{"range":{"price":{}}}`, `{"range":{"price":{"gte":"1"}}}`,
		`{"range":{"price":{"above":1}}}`, `{"bool":{"maybe":[]}}`, `{"bool":null}`, `{"bool":{"must":null}}`, deep,
	} {
		q, err := ParseQuery([]byte(query))
		if err == nil {
			_, err = ix.Search(SearchRequest{Query: q, From: 0, Size: 10})
		}
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("%.60s: err = %v", query, err)
		}
	}
}

func TestEngineCreateIndex(t *testing.T) {
	t.Parallel()
	e, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	mapping := Mapping{"title": {Type: Text}}
	if err := e.CreateIndex("books", mapping, 1); err != nil {
		t.Fatal(err)
	}
	if err := e.CreateIndex("books", mapping, 1); !errors.Is(err, ErrIndexExists) {
		t.Errorf("duplicate: err = %v", err)
	}
	if err := e.CreateIndex("../Books", mapping, 1); !errors.Is(err, ErrInvalid) {
		t.Errorf("bad name: err = %v", err)
	}
	if err := e.CreateIndex("other", Mapping{"title": {Type: "date"}}, 1); !errors.Is(err, ErrInvalid) {
		t.Errorf("bad type: err = %v", err)
	}
	if _, err := e.Index("missing"); !errors.Is(err, ErrIndexNotFound) {
		t.Errorf("missing: err = %v", err)
	}
}

func TestConcurrentReadsAndWrites(t *testing.T) {
	t.Parallel()
	const writers, readers, rounds, keys = 4, 4, 300, 20
	ix := newTestIndex(t)
	ix.flushBytes, ix.flushAt = 8<<10, 8<<10
	ix.startMerging()
	q, err := ParseQuery([]byte(`{"bool":{"must":{"match":{"title":"shared"}},"filter":{"range":{"price":{"gte":0}}},"should":[{"prefix":{"title":"token1"}},{"match":{"title":{"query":"tokne12","fuzziness":"auto"}}},{"match_phrase":{"title":"shared token5"}}]}}`))
	if err != nil {
		t.Fatal(err)
	}
	aggs, err := ParseAggregations([]byte(`{"b":{"terms":{"field":"brand"},"aggs":{"p":{"stats":{"field":"price"}}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for w := range writers {
		wg.Go(func() {
			for i := range rounds {
				id := fmt.Sprintf("%d-%d", w, i%keys)
				doc := fmt.Sprintf(`{"title":"shared token%d","brand":"b%d","price":%d}`, i, w, i)
				if _, _, err := ix.Put(id, []byte(doc)); err != nil {
					t.Error(err)
				}
				if i%7 == 0 {
					if err := ix.Delete(id); err != nil {
						t.Error(err)
					}
				}
			}
		})
	}
	for range readers {
		wg.Go(func() {
			for range rounds {
				result, err := ix.Search(SearchRequest{Query: q, Size: 1000, Sort: []SortKey{{Field: "brand"}, {Field: "price", Desc: true}}, Aggs: aggs})
				if err != nil {
					t.Error(err)
					return
				}
				if result.Total != len(result.Hits) || result.Total > writers*keys {
					t.Errorf("inconsistent result: total %d, hits %d", result.Total, len(result.Hits))
				}
				counted := 0
				for _, b := range result.Aggs["b"].Buckets {
					counted += b.Count
				}
				if counted != result.Total {
					t.Errorf("aggregation counted %d documents, search found %d", counted, result.Total)
				}
				for _, h := range result.Hits {
					if h.ID == "" || h.Source == nil {
						t.Error("search returned a removed document")
					}
				}
			}
		})
	}
	wg.Wait()
	if got := searchFor(t, ix, `{"bool":{}}`).Total; got != len(ix.ids) {
		t.Errorf("total = %d, want %d", got, len(ix.ids))
	}
	if _, err := ix.ForceMerge(); err != nil {
		t.Fatal(err)
	}
	if ix.manifest.Next < 20 {
		t.Errorf("only %d files were created, expected many flushes and merges", ix.manifest.Next)
	}
	checkIDs(t, ix)
}
