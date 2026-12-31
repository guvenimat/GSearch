package search

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"
)

func request(t *testing.T, query, sort, aggs string) SearchRequest {
	t.Helper()
	r := SearchRequest{Query: Query{Bool: &BoolQuery{}}, Size: 100}
	var err error
	if query != "" {
		if r.Query, err = ParseQuery([]byte(query)); err != nil {
			t.Fatal(err)
		}
	}
	if sort != "" {
		if r.Sort, err = ParseSort([]byte(sort)); err != nil {
			t.Fatal(err)
		}
	}
	if aggs != "" {
		if r.Aggs, err = ParseAggregations([]byte(aggs)); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

func run(t *testing.T, ix *shard, r SearchRequest) Result {
	t.Helper()
	result, err := ix.Search(r)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func shop(t *testing.T) *shard {
	return newTestIndex(t,
		`{"title":"red shoes","brand":"Acme","price":50}`,
		`{"title":"red jacket","brand":"Acme","price":120}`,
		`{"title":"red hat","brand":"Globex","price":20}`,
		`{"title":"blue tent","brand":"Globex","price":300}`,
		`{"title":"red socks","brand":"Initech","price":-5}`,
		`{"title":"red mystery"}`,
	)
}

func TestAggregationsByHand(t *testing.T) {
	t.Parallel()
	aggs := `{
		"brands":{"terms":{"field":"brand","size":2},"aggs":{"price":{"stats":{"field":"price"}}}},
		"price":{"stats":{"field":"price"}},
		"ranges":{"histogram":{"field":"price","interval":100},"aggs":{"brands":{"terms":{"field":"brand"}}}}}`
	r := request(t, `{"match":{"title":"red"}}`, "", aggs)
	r.Size = 0
	got := run(t, shop(t), r)
	if got.Total != 5 || len(got.Hits) != 0 {
		t.Errorf("total = %d, hits = %d", got.Total, len(got.Hits))
	}
	terms := func(buckets ...Bucket) map[string]AggregationResult {
		return map[string]AggregationResult{"brands": {Buckets: buckets}}
	}
	price := func(s Stats) map[string]AggregationResult {
		return map[string]AggregationResult{"price": {Stats: &s}}
	}
	want := map[string]AggregationResult{
		"price": {Stats: &Stats{Count: 4, Min: -5, Max: 120, Sum: 185}},
		"brands": {OtherDocs: 1, Buckets: []Bucket{
			{"Acme", 2, price(Stats{2, 50, 120, 170})},
			{"Globex", 1, price(Stats{1, 20, 20, 20})},
		}},
		"ranges": {Buckets: []Bucket{
			{-100.0, 1, terms(Bucket{Key: "Initech", Count: 1})},
			{0.0, 2, terms(Bucket{Key: "Acme", Count: 1}, Bucket{Key: "Globex", Count: 1})},
			{100.0, 1, terms(Bucket{Key: "Acme", Count: 1})},
		}},
	}
	if !reflect.DeepEqual(got.Aggs, want) {
		t.Errorf("aggs = %+v, want %+v", got.Aggs, want)
	}
}

func TestAggregationsWithoutMatches(t *testing.T) {
	t.Parallel()
	r := request(t, `{"match":{"title":"nothing"}}`, "", `{"b":{"terms":{"field":"brand"}},"s":{"stats":{"field":"price"}}}`)
	got := run(t, shop(t), r)
	want := map[string]AggregationResult{"b": {Buckets: []Bucket{}}, "s": {Stats: &Stats{}}}
	if !reflect.DeepEqual(got.Aggs, want) {
		t.Errorf("aggs = %+v", got.Aggs)
	}
}

func TestSort(t *testing.T) {
	t.Parallel()
	ix := shop(t)
	cases := []struct {
		sort string
		want []string
	}{
		{`"price"`, []string{"5", "3", "1", "2", "4", "6"}},
		{`[{"price":"desc"}]`, []string{"4", "2", "1", "3", "5", "6"}},
		{`[{"brand":{"order":"desc"}},{"price":"asc"}]`, []string{"5", "3", "4", "1", "2", "6"}},
		{`["_score",{"price":"desc"}]`, []string{"4", "2", "1", "3", "5", "6"}},
	}
	for _, c := range cases {
		if got := hitIDs(run(t, ix, request(t, "", c.sort, ""))); !slices.Equal(got, c.want) {
			t.Errorf("sort %s: ids = %v, want %v", c.sort, got, c.want)
		}
	}
	r := request(t, "", `[{"price":"asc"},"brand"]`, "")
	r.From, r.Size = 4, 2
	hits := run(t, ix, r).Hits
	if !reflect.DeepEqual(hits[0].Sort, []any{300.0, "Globex"}) || !reflect.DeepEqual(hits[1].Sort, []any{nil, nil}) {
		t.Errorf("sort values = %v, %v", hits[0].Sort, hits[1].Sort)
	}
}

func TestInvalidSortAndAggregations(t *testing.T) {
	t.Parallel()
	ix := shop(t)
	for _, sort := range []string{`"title"`, `"nope"`, `5`, `null`, `[5]`, `{"price":"up"}`, `{"price":{"mode":"max"}}`, `{"price":"asc","brand":"asc"}`} {
		keys, err := ParseSort([]byte(sort))
		if err == nil {
			_, err = ix.Search(SearchRequest{Query: Query{Bool: &BoolQuery{}}, Sort: keys})
		}
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("sort %s: err = %v", sort, err)
		}
	}
	nested := `{"stats":{"field":"price"}}`
	for range maxAggDepth {
		nested = `{"terms":{"field":"brand"},"aggs":{"n":` + nested + `}}`
	}
	for _, agg := range []string{
		`null`, `{}`, `{"terms":null}`, `{"terms":{"field":"title"}}`, `{"terms":{"field":"nope"}}`, `{"terms":{"field":"brand","size":0}}`,
		`{"terms":{"field":"brand","order":"x"}}`, `{"stats":{"field":"brand"}}`, `{"histogram":{"field":"price"}}`,
		`{"histogram":{"field":"price","interval":-1}}`, `{"histogram":{"field":"price","interval":1e-320}}`,
		`{"stats":{"field":"price"},"terms":{"field":"brand"}}`, `{"stats":{"field":"price"},"aggs":{}}`,
		`{"terms":{"field":"brand"},"aggs":{"key":{"stats":{"field":"price"}}}}`, `{"average":{"field":"price"}}`, nested,
	} {
		aggs, err := ParseAggregations([]byte(`{"a":` + agg + `}`))
		if err == nil {
			_, err = ix.Search(SearchRequest{Query: Query{Bool: &BoolQuery{}}, Aggs: aggs})
		}
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("agg %.80s: err = %v", agg, err)
		}
	}
}

func TestBucketLimit(t *testing.T) {
	t.Parallel()
	ix := newTestIndex(t)
	docs := make([]Doc, maxBuckets+1)
	for i := range docs {
		docs[i].Source = fmt.Appendf(nil, `{"brand":"b%d","price":%d}`, i, i)
	}
	if err := ix.PutMany(docs); err != nil {
		t.Fatal(err)
	}
	if _, err := ix.Search(request(t, "", "", `{"h":{"histogram":{"field":"price","interval":1}}}`)); !errors.Is(err, ErrInvalid) {
		t.Errorf("err = %v", err)
	}
	got := run(t, ix, request(t, "", "", `{"b":{"terms":{"field":"brand"}}}`))
	if b := got.Aggs["b"]; len(b.Buckets) != 10 || b.OtherDocs != maxBuckets+1-10 {
		t.Errorf("buckets = %d, other = %d", len(b.Buckets), b.OtherDocs)
	}
}

type row struct {
	id    string
	Title string   `json:"title"`
	Brand *string  `json:"brand,omitempty"`
	Price *float64 `json:"price,omitempty"`
}

func naiveAggregations(rows []row) map[string]AggregationResult {
	stats := func(rows []row) *Stats {
		var s Stats
		for _, r := range rows {
			if r.Price != nil {
				s.merge(Stats{1, *r.Price, *r.Price, *r.Price})
			}
		}
		return &s
	}
	byBrand := map[string][]row{}
	byPrice := map[float64][]row{}
	for _, r := range rows {
		if r.Brand != nil {
			byBrand[*r.Brand] = append(byBrand[*r.Brand], r)
		}
		if r.Price != nil {
			start := float64(int(*r.Price) / 25 * 25)
			byPrice[start] = append(byPrice[start], r)
		}
	}
	brands := AggregationResult{Buckets: []Bucket{}}
	for brand, group := range byBrand {
		brands.Buckets = append(brands.Buckets, Bucket{brand, len(group), map[string]AggregationResult{"p": {Stats: stats(group)}}})
	}
	slices.SortFunc(brands.Buckets, func(a, b Bucket) int {
		return cmp.Or(b.Count-a.Count, cmp.Compare(a.Key.(string), b.Key.(string)))
	})
	for _, b := range brands.Buckets[min(7, len(brands.Buckets)):] {
		brands.OtherDocs += b.Count
	}
	brands.Buckets = brands.Buckets[:min(7, len(brands.Buckets))]
	prices := AggregationResult{Buckets: []Bucket{}}
	for start, group := range byPrice {
		prices.Buckets = append(prices.Buckets, Bucket{start, len(group), map[string]AggregationResult{"p": {Stats: stats(group)}}})
	}
	slices.SortFunc(prices.Buckets, func(a, b Bucket) int { return cmp.Compare(a.Key.(float64), b.Key.(float64)) })
	return map[string]AggregationResult{"brands": brands, "prices": prices, "all": {Stats: stats(rows)}}
}

func TestRandomDataMatchesNaiveLoop(t *testing.T) {
	t.Parallel()
	random := rand.New(rand.NewPCG(1, 2))
	ix := newTestIndex(t)
	rows := map[string]row{}
	for batch := range 12 {
		var docs []Doc
		for range 100 {
			r := row{id: fmt.Sprint(random.IntN(700)), Title: []string{"red", "blue"}[random.IntN(2)]}
			if random.IntN(10) > 0 {
				brand := fmt.Sprintf("b%d", random.IntN(200)*random.IntN(2)+random.IntN(8))
				r.Brand = &brand
			}
			if random.IntN(10) > 0 {
				price := float64(random.IntN(500))
				r.Price = &price
			}
			source, err := json.Marshal(r)
			if err != nil {
				t.Fatal(err)
			}
			docs = append(docs, Doc{ID: r.id, Source: source})
			rows[r.id] = r
		}
		if err := ix.PutMany(docs); err != nil {
			t.Fatal(err)
		}
		for id := range rows {
			if random.IntN(20) == 0 {
				if err := ix.Delete(id); err != nil {
					t.Fatal(err)
				}
				delete(rows, id)
			}
		}
		if batch%3 == 2 {
			flush(t, ix)
		}
	}
	var red []row
	for _, r := range rows {
		if r.Title == "red" {
			red = append(red, r)
		}
	}
	slices.SortFunc(red, func(a, b row) int {
		if (a.Price == nil) != (b.Price == nil) {
			if a.Price == nil {
				return 1
			}
			return -1
		}
		if a.Price == nil {
			return 0
		}
		return cmp.Compare(*b.Price, *a.Price)
	})
	aggs := `{"all":{"stats":{"field":"price"}},
		"brands":{"terms":{"field":"brand","size":7},"aggs":{"p":{"stats":{"field":"price"}}}},
		"prices":{"histogram":{"field":"price","interval":25},"aggs":{"p":{"stats":{"field":"price"}}}}}`
	r := request(t, `{"term":{"title":"red"}}`, `{"price":"desc"}`, aggs)
	r.Size = 30
	check := func(stage string, ix *shard) {
		t.Helper()
		got := run(t, ix, r)
		if got.Total != len(red) || !reflect.DeepEqual(got.Aggs, naiveAggregations(red)) {
			t.Errorf("%s: total = %d, want %d, or aggregations differ from the naive loop", stage, got.Total, len(red))
		}
		for i, h := range got.Hits {
			if want := red[i].Price; want != nil && h.Sort[0] != *want {
				t.Errorf("%s: hit %d sort = %v, want %v", stage, i, h.Sort[0], *want)
			}
		}
	}
	if len(ix.frozen) < 3 {
		t.Fatalf("segments = %d", len(ix.frozen))
	}
	check("many segments", ix)
	check("replayed", reopen(t, copyDir(t, ix.dir)))
	if _, err := ix.ForceMerge(); err != nil {
		t.Fatal(err)
	}
	check("merged", ix)
	check("reopened", reopen(t, crash(ix)))
}

func TestRankingKeepsBestHits(t *testing.T) {
	t.Parallel()
	random := rand.New(rand.NewPCG(3, 4))
	for _, limit := range []int{0, 1, 7, 1000} {
		r := newRanking(nil, []*segment{{}}, limit)
		var all []rankedHit
		for doc := range 5000 {
			h := rankedHit{hit: hit{doc: uint32(doc), score: float64(random.IntN(300))}}
			all = append(all, h)
			r.add(h)
		}
		r.prune()
		slices.SortStableFunc(all, func(a, b rankedHit) int { return cmp.Compare(b.score, a.score) })
		if !slices.Equal(r.items, all[:limit]) {
			t.Errorf("limit %d: kept hits differ from a full sort", limit)
		}
	}
}
