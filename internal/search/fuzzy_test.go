package search

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
)

func naiveDistance(a, b []rune) int {
	d := make([][]int, len(a)+1)
	for i := range d {
		d[i] = make([]int, len(b)+1)
		for j := range d[i] {
			switch {
			case i == 0 || j == 0:
				d[i][j] = i + j
			case a[i-1] == b[j-1]:
				d[i][j] = d[i-1][j-1]
			default:
				d[i][j] = 1 + min(d[i-1][j], d[i][j-1], d[i-1][j-1])
			}
			if i > 1 && j > 1 && a[i-1] == b[j-2] && a[i-2] == b[j-1] {
				d[i][j] = min(d[i][j], d[i-2][j-2]+1)
			}
		}
	}
	return d[len(a)][len(b)]
}

func naivelySimilar(query, term string, edits int) bool {
	a, b := []rune(query), []rune(term)
	distance := naiveDistance(a, b)
	return distance <= edits && distance < min(len(a), len(b))
}

func randomWord(random *rand.Rand, longest int) string {
	letters := []rune("abçı")
	word := make([]rune, 1+random.IntN(longest))
	for i := range word {
		word[i] = letters[random.IntN(len(letters))]
	}
	return string(word)
}

func TestTermLookupsMatchNaiveScan(t *testing.T) {
	t.Parallel()
	random := rand.New(rand.NewPCG(11, 12))
	f := newField(Text)
	for range 1500 {
		f.postings[randomWord(random, 8)] = []Posting{{TF: 1}}
	}
	frozen := newField(Text)
	frozen.postings = f.postings
	frozen.sorted = frozen.sortedTerms()
	for range 150 {
		query := randomWord(random, 8)
		for stage, f := range map[string]*field{"active": f, "frozen": frozen} {
			for edits := 1; edits <= 2; edits++ {
				got := map[string]int{}
				for term, distance := range f.similarTerms(newFuzzyMatcher(query, edits)) {
					got[term] = distance
				}
				for term := range f.postings {
					distance, ok := got[term]
					if want := naivelySimilar(query, term, edits); ok != want || ok && distance != naiveDistance([]rune(query), []rune(term)) {
						t.Fatalf("%s: %q and %q with %d edits: found = %v, want %v", stage, query, term, edits, ok, want)
					}
				}
			}
			got := slices.Sorted(f.termsWithPrefix(query))
			want := []string{}
			for _, term := range frozen.sorted {
				if strings.HasPrefix(term, query) {
					want = append(want, term)
				}
			}
			if !slices.Equal(got, want) {
				t.Fatalf("%s: prefix %q = %v, want %v", stage, query, got, want)
			}
		}
	}
}

func TestPrefixAndFuzzyQueries(t *testing.T) {
	t.Parallel()
	ix := newTestIndex(t,
		`{"title":"red running shoes","brand":"Acme","price":1}`,
		`{"title":"runner in the rain","brand":"Acorn","price":2}`,
		`{"title":"shoe rack","brand":"Globex"}`,
		`{"title":"İnce çorap"}`,
	)
	for query, want := range map[string][]string{
		`{"prefix":{"title":"run"}}`:                                                         {"1", "2"},
		`{"prefix":{"title":{"value":"sho"}}}`:                                               {"1", "3"},
		`{"prefix":{"title":"Run"}}`:                                                         {},
		`{"prefix":{"title":""}}`:                                                            {"1", "2", "3", "4"},
		`{"prefix":{"brand":"Ac"}}`:                                                          {"1", "2"},
		`{"match_bool_prefix":{"title":"RED Sho"}}`:                                          {"1", "3"},
		`{"match_bool_prefix":{"title":{"query":"red sho","operator":"and"}}}`:               {"1"},
		`{"match_bool_prefix":{"title":{"query":"rde sho","operator":"and"}}}`:               {},
		`{"match_bool_prefix":{"title":{"query":"rde sho","operator":"and","fuzziness":1}}}`: {"1"},
		`{"match_bool_prefix":{"brand":"Glo"}}`:                                              {"3"},
		`{"match_bool_prefix":{"title":"..."}}`:                                              {},
		`{"match":{"title":{"query":"runnign","fuzziness":1}}}`:                              {"1"},
		`{"match":{"title":{"query":"shoes","fuzziness":"auto"}}}`:                           {"1", "3"},
		`{"match":{"title":{"query":"shoes","fuzziness":0}}}`:                                {"1"},
		`{"match":{"title":{"query":"im","fuzziness":"auto"}}}`:                              {},
		`{"match":{"title":{"query":"im","fuzziness":1}}}`:                                   {"2"},
		`{"match":{"title":{"query":"x","fuzziness":2}}}`:                                    {},
		`{"match":{"title":{"query":"corap","fuzziness":"AUTO"}}}`:                           {"4"},
		`{"match":{"brand":{"query":"Acmr","fuzziness":1}}}`:                                 {"1"},
		`{"match":{"title":{"query":"` + strings.Repeat("a", 65) + `","fuzziness":2}}}`:      {},
		`{"bool":{"must_not":{"prefix":{"title":"r"}}}}`:                                     {"4"},
	} {
		got := hitIDs(searchFor(t, ix, query))
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s: ids = %v, want %v", query, got, want)
		}
	}
	for _, query := range []string{
		`{"match":{"title":{"query":"a","fuzziness":3}}}`,
		`{"match":{"title":{"query":"a","fuzziness":0.5}}}`,
		`{"match":{"title":{"query":"a","fuzziness":"2"}}}`,
		`{"match":{"title":{"query":"a","fuzziness":null}}}`,
		`{"match_phrase":{"title":{"query":"a","fuzziness":1}}}`,
		`{"prefix":{"title":{"query":"a"}}}`,
		`{"prefix":{"title":["a"]}}`,
	} {
		if _, err := ParseQuery([]byte(query)); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: parse err = %v", query, err)
		}
	}
	for _, query := range []string{
		`{"prefix":{"price":"1"}}`,
		`{"prefix":{"title":1}}`,
		`{"prefix":{"missing":"a"}}`,
		`{"match_bool_prefix":{"price":1}}`,
		`{"match":{"price":{"query":1,"fuzziness":1}}}`,
		`{"match":{"title":{"query":"` + strings.Repeat("a ", 65) + `","fuzziness":1}}}`,
	} {
		q, err := ParseQuery([]byte(query))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ix.Search(SearchRequest{Query: q, Size: 1}); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: search err = %v", query, err)
		}
	}
}

func TestFuzzyScoreMatchesHandComputedValue(t *testing.T) {
	t.Parallel()
	ix := newTestIndex(t, `{"title":"shoes"}`, `{"title":"shoes"}`, `{"title":"shoe"}`, `{"title":"shoe shoes"}`)
	result := searchFor(t, ix, `{"match":{"title":{"query":"shoes","fuzziness":1}}}`)
	if got := hitIDs(result); !slices.Equal(got, []string{"1", "2", "3", "4"}) {
		t.Fatalf("ids = %v", got)
	}
	for i, want := range []float64{0.3884578597, 0.3884578597, 0.2913433948, 0.2863813418} {
		if got := result.Hits[i].Score; !near(got, want) {
			t.Errorf("score of %s = %v, want %v", result.Hits[i].ID, got, want)
		}
	}
	if prefix := searchFor(t, ix, `{"prefix":{"title":"sho"}}`); len(prefix.Hits) != 4 || prefix.MaxScore != 1 {
		t.Errorf("prefix result = %+v", prefix)
	}
}

func TestSimilarTermsKeepTheClosest(t *testing.T) {
	t.Parallel()
	ix := newTestIndex(t)
	for i := range 80 {
		put(t, ix, fmt.Sprint("far", i), fmt.Sprintf(`{"title":"kitte%c%c"}`, 'a'+rune(i%20), 'a'+rune(i/20)))
	}
	put(t, ix, "exact", `{"title":"kitten"}`)
	result := searchFor(t, ix, `{"match":{"title":{"query":"kitten","fuzziness":2}}}`)
	if result.Total != maxSimilarTerms || result.Hits[0].ID != "exact" {
		t.Errorf("total = %d, first = %+v", result.Total, result.Hits[0])
	}
}

func TestPrefixAndFuzzyHighlight(t *testing.T) {
	t.Parallel()
	ix := newTestIndex(t, `{"title":"Running shoes for runners, shoe"}`)
	for query, want := range map[string]string{
		`{"prefix":{"title":"run"}}`:                                   `[Running] shoes for [runners], shoe`,
		`{"match_bool_prefix":{"title":"for sh"}}`:                     `Running [shoes] [for] runners, [shoe]`,
		`{"match":{"title":{"query":"sheos","fuzziness":"auto"}}}`:     `Running [shoes] for runners, shoe`,
		`{"match":{"title":{"query":"runing sh","fuzziness":"auto"}}}`: `[Running] shoes for runners, shoe`,
	} {
		q, err := ParseQuery([]byte(query))
		if err != nil {
			t.Fatal(err)
		}
		result, err := ix.Search(SearchRequest{Query: q, Size: 1, Highlight: &Highlight{Fields: []string{"title"}, Pre: "[", Post: "]"}})
		if err != nil {
			t.Fatal(err)
		}
		if len(result.Hits) != 1 || result.Hits[0].Highlights["title"] != want {
			t.Errorf("%s: hits = %+v, want %q", query, result.Hits, want)
		}
	}
}
