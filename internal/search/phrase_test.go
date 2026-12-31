package search

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func encodeOldSegment(s *segment) []byte {
	out := []byte(oldSegmentMagic)
	out = binary.AppendUvarint(out, uint64(len(s.docs)))
	for _, d := range s.docs {
		out = appendBytes(out, d.id)
		out = appendBytes(out, d.source)
	}
	out = append(out, "old field data"...)
	return binary.LittleEndian.AppendUint32(out, crc32.ChecksumIEEE(out))
}

func TestPhraseQueries(t *testing.T) {
	t.Parallel()
	ix := newTestIndex(t,
		`{"title":"Red running shoes","brand":"Acme"}`,
		`{"title":"shoes, red","brand":"red shoes"}`,
		`{"title":"red shoes and more red-shoes","price":5}`,
		`{"title":"red red red"}`,
		`{"brand":"Acme"}`,
	)
	for query, want := range map[string][]string{
		`{"match_phrase":{"title":"red shoes"}}`:                         {"3"},
		`{"match_phrase":{"title":{"query":"RUNNING shoes"}}}`:           {"1"},
		`{"match_phrase":{"title":"shoes red"}}`:                         {"2"},
		`{"match_phrase":{"title":"red red"}}`:                           {"4"},
		`{"match_phrase":{"title":"red red red red"}}`:                   {},
		`{"match_phrase":{"title":"red missing"}}`:                       {},
		`{"match_phrase":{"title":"..."}}`:                               {},
		`{"match_phrase":{"brand":"red shoes"}}`:                         {"2"},
		`{"match_phrase":{"price":5}}`:                                   {"3"},
		`{"bool":{"must_not":{"match_phrase":{"title":"red shoes"}}}}`:   {"1", "2", "4", "5"},
		`{"bool":{"filter":[{"match_phrase":{"title":"more red"}}]}}`:    {"3"},
		`{"bool":{"should":[{"match_phrase":{"title":"red running"}}]}}`: {"1"},
	} {
		if got := hitIDs(searchFor(t, ix, query)); !slices.Equal(got, want) {
			t.Errorf("%s: ids = %v, want %v", query, got, want)
		}
	}
	for _, query := range []string{
		`{"match_phrase":{"title":{"query":"a","operator":"and"}}}`,
		`{"match_phrase":{"title":{"query":"a","slop":1}}}`,
		`{"match_phrase":{"title":{}}}`,
		`{"match_phrase":{"title":["a"]}}`,
	} {
		if _, err := ParseQuery([]byte(query)); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v", query, err)
		}
	}
}

func TestPhraseScoreMatchesHandComputedValue(t *testing.T) {
	t.Parallel()
	ix := newTestIndex(t, `{"title":"a b a b"}`, `{"title":"b a"}`)
	result := searchFor(t, ix, `{"match_phrase":{"title":"a b"}}`)
	if len(result.Hits) != 1 || !near(result.Hits[0].Score, 0.4584084857) {
		t.Errorf("hits = %+v", result.Hits)
	}
	phrase := searchFor(t, ix, `{"match_phrase":{"title":"b"}}`)
	if match := searchFor(t, ix, `{"match":{"title":"b"}}`); !reflect.DeepEqual(phrase, match) {
		t.Errorf("one word phrase = %+v, match = %+v", phrase, match)
	}
}

func TestRandomPhrasesMatchNaiveSearch(t *testing.T) {
	t.Parallel()
	for _, shards := range []int{1, 3} {
		random := rand.New(rand.NewPCG(7, uint64(shards)))
		words := func(n int) string {
			picked := make([]string, n)
			for i := range picked {
				picked[i] = string(rune('a' + random.IntN(3)))
			}
			return strings.Join(picked, " ")
		}
		ix := newSharded(t, shards)
		texts := map[string]string{}
		check := func(stage string) {
			t.Helper()
			for n := 1; n <= 5; n++ {
				phrase := words(n)
				want := []string{}
				for id, text := range texts {
					if strings.Contains(" "+text+" ", " "+phrase+" ") {
						want = append(want, id)
					}
				}
				q, err := ParseQuery(fmt.Appendf(nil, `{"match_phrase":{"title":%q}}`, phrase))
				if err != nil {
					t.Fatal(err)
				}
				result, err := ix.Search(SearchRequest{Query: q, Size: 1000})
				if err != nil {
					t.Fatal(err)
				}
				got := hitIDs(result)
				slices.Sort(got)
				slices.Sort(want)
				if !slices.Equal(got, want) {
					t.Fatalf("%d shards, %s: %q matched %v, want %v", shards, stage, phrase, got, want)
				}
			}
		}
		for step := range 270 {
			id := fmt.Sprint(random.IntN(80))
			if _, exists := texts[id]; exists && random.IntN(3) == 0 {
				if err := ix.Delete(id); err != nil {
					t.Fatal(err)
				}
				delete(texts, id)
			} else {
				texts[id] = words(random.IntN(12))
				if _, _, err := ix.Put(id, fmt.Appendf(nil, `{"title":%q}`, texts[id])); err != nil {
					t.Fatal(err)
				}
			}
			if step%90 == 89 {
				for _, sh := range ix.shards {
					flush(t, sh)
				}
				check("flushed")
			}
			if step%10 == 0 {
				check("active")
			}
		}
		if _, err := ix.ForceMerge(); err != nil {
			t.Fatal(err)
		}
		check("merged")
		reopened := &Index{mapping: ix.mapping, shards: make([]*shard, shards), limits: ix.limits}
		for i, sh := range ix.shards {
			reopened.shards[i] = reopen(t, copyDir(t, sh.dir))
		}
		ix = reopened
		check("reopened")
	}
}

func TestOldSegmentsAreUpgraded(t *testing.T) {
	t.Parallel()
	ix := newTestIndex(t)
	put(t, ix, "gone", `{"title":"red running boots","brand":"Acme","price":1}`)
	put(t, ix, "1", `{"title":"red running shoes","brand":"Acme","price":50}`)
	put(t, ix, "2", `{"title":"running red shoes","brand":"Globex"}`)
	if err := ix.Delete("gone"); err != nil {
		t.Fatal(err)
	}
	put(t, ix, "3", `{"title":"red shoes","price":7}`)
	flush(t, ix)
	put(t, ix, "4", `{"title":"red shoes and socks","brand":"Acme"}`)
	flush(t, ix)
	if err := ix.Delete("3"); err != nil {
		t.Fatal(err)
	}
	flush(t, ix)
	put(t, ix, "5", `{"title":"more red shoes"}`)

	dir := copyDir(t, ix.dir)
	current := map[string][]byte{}
	for _, path := range segmentFiles(t, dir) {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		s, err := decodeSegment(data)
		if err != nil {
			t.Fatal(err)
		}
		current[path] = data
		if err := os.WriteFile(path, encodeOldSegment(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if len(current) != 2 {
		t.Fatalf("segments = %d, want 2", len(current))
	}
	check := func(stage string, upgraded *shard) {
		t.Helper()
		checkIDs(t, upgraded)
		for _, query := range append(slices.Clone(comparedQueries), `{"match_phrase":{"title":"red shoes"}}`) {
			want := searchFor(t, ix, query)
			if got := searchFor(t, upgraded, query); !reflect.DeepEqual(got, want) {
				t.Errorf("%s: %s: got %+v, want %+v", stage, query, got, want)
			}
		}
	}
	upgraded := reopen(t, dir)
	check("upgraded", upgraded)
	for path, want := range current {
		if got, err := os.ReadFile(path); err != nil || !slices.Equal(got, want) {
			t.Errorf("%s was not rewritten in the current format, err = %v", filepath.Base(path), err)
		}
	}
	upgraded = reopen(t, crash(upgraded))
	check("reopened", upgraded)
	if n, err := upgraded.ForceMerge(); err != nil || n != 1 {
		t.Fatalf("segments = %d, err = %v", n, err)
	}
}

func TestCorruptOldSegmentIsRejected(t *testing.T) {
	t.Parallel()
	ix := catalog(t)
	flush(t, ix)
	data := encodeOldSegment(ix.frozen[0])
	data[len(data)/2] ^= 1
	path := filepath.Join(crash(ix), ix.frozen[0].file)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := openTestShard(ix.dir, defaultFlushBytes); !errors.Is(err, errCorrupt) {
		t.Errorf("err = %v", err)
	}
	if after, err := os.ReadFile(path); err != nil || !slices.Equal(after, data) {
		t.Errorf("corrupt file was changed, err = %v", err)
	}
}

func TestHighlight(t *testing.T) {
	t.Parallel()
	ix := newTestIndex(t, `{"title":"Red shoes, İÇTİM red RED-shoes!","brand":"red"}`, `{"brand":"red"}`)
	for query, want := range map[string]string{
		`{"match":{"title":"red"}}`:              `<em>Red</em> shoes, İÇTİM <em>red</em> <em>RED</em>-shoes!`,
		`{"match":{"title":"red shoes"}}`:        `<em>Red</em> <em>shoes</em>, İÇTİM <em>red</em> <em>RED</em>-<em>shoes</em>!`,
		`{"match_phrase":{"title":"red shoes"}}`: `<em>Red shoes</em>, İÇTİM red <em>RED-shoes</em>!`,
		`{"term":{"title":"içtim"}}`:             `Red shoes, <em>İÇTİM</em> red RED-shoes!`,
		`{"bool":{"must":[{"match_phrase":{"title":"red red"}},{"match_phrase":{"title":"red shoes"}}]}}`:   `<em>Red shoes</em>, İÇTİM <em>red RED-shoes</em>!`,
		`{"bool":{"filter":{"match":{"title":"shoes"}},"must_not":{"match_phrase":{"title":"shoes red"}}}}`: `Red <em>shoes</em>, İÇTİM red RED-<em>shoes</em>!`,
		`{"term":{"brand":"red"}}`: ``,
	} {
		q, err := ParseQuery([]byte(query))
		if err != nil {
			t.Fatal(err)
		}
		h, err := ParseHighlight([]byte(`{"fields":{"title":{}}}`))
		if err != nil {
			t.Fatal(err)
		}
		result, err := ix.Search(SearchRequest{Query: q, Size: 10, Highlight: h})
		if err != nil {
			t.Fatal(err)
		}
		if len(result.Hits) == 0 {
			t.Errorf("%s: no hits", query)
			continue
		}
		if got := result.Hits[0].Highlights["title"]; got != want {
			t.Errorf("%s: highlight = %q, want %q", query, got, want)
		}
	}
	for _, body := range []string{
		`{}`, `[]`, `{"fields":{}}`, `{"fields":["title"]}`, `{"fields":{"title":{"x":1}}}`,
		`{"fields":{"title":{}},"pre_tag":1}`, `{"fields":{"title":{}},"post_tag":null}`, `{"fields":{"title":{}},"x":1}`,
	} {
		if _, err := ParseHighlight([]byte(body)); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v", body, err)
		}
	}
	for _, name := range []string{"brand", "price", "missing"} {
		request := SearchRequest{Query: Query{Bool: &BoolQuery{}}, Highlight: &Highlight{Fields: []string{name}}}
		if _, err := ix.Search(request); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}
