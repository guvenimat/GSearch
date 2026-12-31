package search

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
)

const MaxResultWindow = 10000

type Hit struct {
	ID     string
	Score  float64
	Source json.RawMessage
}

type Result struct {
	Total    int
	MaxScore float64
	Hits     []Hit
}

type hit struct {
	doc   uint32
	score float64
}

func (ix *Index) Search(q Query, from, size int) (Result, error) {
	if from < 0 || size < 0 || from > MaxResultWindow || size > MaxResultWindow || from+size > MaxResultWindow {
		return Result{}, fmt.Errorf("%w: from and size must not be negative and from+size must be at most %d", ErrInvalid, MaxResultWindow)
	}
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	hits, err := ix.run(q)
	if err != nil {
		return Result{}, err
	}
	slices.SortFunc(hits, func(a, b hit) int {
		return cmp.Or(cmp.Compare(b.score, a.score), cmp.Compare(a.doc, b.doc))
	})
	result := Result{Total: len(hits), Hits: []Hit{}}
	if len(hits) > 0 {
		result.MaxScore = hits[0].score
	}
	start := min(from, len(hits))
	end := min(from+size, len(hits))
	for _, h := range hits[start:end] {
		doc := ix.docs[h.doc]
		result.Hits = append(result.Hits, Hit{ID: doc.id, Score: h.score, Source: doc.source})
	}
	return result, nil
}

func (ix *Index) run(q Query) ([]hit, error) {
	switch {
	case q.Match != nil:
		return ix.runMatch(q.Match)
	case q.Term != nil:
		return ix.runTerm(q.Term)
	case q.Range != nil:
		return ix.runRange(q.Range)
	case q.Bool != nil:
		return ix.runBool(q.Bool)
	}
	return nil, fmt.Errorf("%w: query is empty", ErrInvalid)
}

func (ix *Index) runMatch(q *MatchQuery) ([]hit, error) {
	f, err := ix.queryField(q.Field)
	if err != nil {
		return nil, err
	}
	if f.typ != Text {
		return ix.runTerm(&TermQuery{Field: q.Field, Value: q.Value})
	}
	text, ok := q.Value.(string)
	if !ok {
		return nil, fmt.Errorf("%w: field %q expects a string", ErrInvalid, q.Field)
	}
	var hits []hit
	for i, token := range ix.analyzer.Analyze(text) {
		matches := f.scoreTerm(token)
		switch {
		case i == 0:
			hits = matches
		case q.And:
			hits = intersect(hits, matches)
		default:
			hits = union(hits, matches)
		}
	}
	return hits, nil
}

func (ix *Index) runTerm(q *TermQuery) ([]hit, error) {
	f, err := ix.queryField(q.Field)
	if err != nil {
		return nil, err
	}
	if f.typ == Number {
		n, ok := q.Value.(float64)
		if !ok {
			return nil, fmt.Errorf("%w: field %q expects a number", ErrInvalid, q.Field)
		}
		return f.filterNumbers(func(v float64) bool { return v == n }), nil
	}
	term, ok := q.Value.(string)
	if !ok {
		return nil, fmt.Errorf("%w: field %q expects a string", ErrInvalid, q.Field)
	}
	return f.scoreTerm(term), nil
}

func (ix *Index) runRange(q *RangeQuery) ([]hit, error) {
	f, err := ix.queryField(q.Field)
	if err != nil {
		return nil, err
	}
	if f.typ != Number {
		return nil, fmt.Errorf("%w: range needs a number field, %q is %s", ErrInvalid, q.Field, f.typ)
	}
	return f.filterNumbers(func(v float64) bool {
		return (q.GT == nil || v > *q.GT) &&
			(q.GTE == nil || v >= *q.GTE) &&
			(q.LT == nil || v < *q.LT) &&
			(q.LTE == nil || v <= *q.LTE)
	}), nil
}

func (ix *Index) runBool(q *BoolQuery) ([]hit, error) {
	var hits []hit
	started := false
	require := func(matches []hit) {
		if started {
			hits = intersect(hits, matches)
		} else {
			hits = matches
			started = true
		}
	}
	for _, clause := range q.Must {
		matches, err := ix.run(clause)
		if err != nil {
			return nil, err
		}
		require(matches)
	}
	for _, clause := range q.Filter {
		matches, err := ix.run(clause)
		if err != nil {
			return nil, err
		}
		for i := range matches {
			matches[i].score = 0
		}
		require(matches)
	}

	var optional []hit
	for _, clause := range q.Should {
		matches, err := ix.run(clause)
		if err != nil {
			return nil, err
		}
		optional = union(optional, matches)
	}
	switch {
	case !started && len(q.Should) > 0:
		hits = optional
	case !started:
		hits = ix.all()
	default:
		hits = addScores(hits, optional)
	}

	for _, clause := range q.MustNot {
		matches, err := ix.run(clause)
		if err != nil {
			return nil, err
		}
		hits = subtract(hits, matches)
	}
	return hits, nil
}

func (ix *Index) queryField(name string) (*field, error) {
	f, ok := ix.fields[name]
	if !ok {
		return nil, fmt.Errorf("%w: field %q is not in the mapping", ErrInvalid, name)
	}
	return f, nil
}

func (ix *Index) all() []hit {
	hits := make([]hit, 0, len(ix.ids))
	for doc := range ix.docs {
		if ix.docs[doc].source != nil {
			hits = append(hits, hit{doc: uint32(doc)})
		}
	}
	return hits
}

func (f *field) scoreTerm(term string) []hit {
	list := f.postings[term]
	if len(list) == 0 {
		return nil
	}
	weight := idf(f.docCount, len(list))
	average := float64(f.totalLen) / float64(f.docCount)
	hits := make([]hit, len(list))
	for i, p := range list {
		ratio := 1.0
		if f.typ == Text {
			ratio = float64(f.lengths[p.Doc]) / average
		}
		hits[i] = hit{doc: p.Doc, score: bm25(weight, float64(p.TF), ratio)}
	}
	return hits
}

func (f *field) filterNumbers(keep func(float64) bool) []hit {
	var hits []hit
	for _, e := range f.numbers {
		if keep(e.value) {
			hits = append(hits, hit{doc: e.doc, score: 1})
		}
	}
	return hits
}

func intersect(a, b []hit) []hit {
	out := make([]hit, 0, min(len(a), len(b)))
	for i, j := 0, 0; i < len(a) && j < len(b); {
		switch {
		case a[i].doc < b[j].doc:
			i++
		case a[i].doc > b[j].doc:
			j++
		default:
			out = append(out, hit{doc: a[i].doc, score: a[i].score + b[j].score})
			i++
			j++
		}
	}
	return out
}

func union(a, b []hit) []hit {
	out := make([]hit, 0, len(a)+len(b))
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		switch {
		case a[i].doc < b[j].doc:
			out = append(out, a[i])
			i++
		case a[i].doc > b[j].doc:
			out = append(out, b[j])
			j++
		default:
			out = append(out, hit{doc: a[i].doc, score: a[i].score + b[j].score})
			i++
			j++
		}
	}
	out = append(out, a[i:]...)
	return append(out, b[j:]...)
}

func addScores(base, extra []hit) []hit {
	j := 0
	for i := range base {
		for j < len(extra) && extra[j].doc < base[i].doc {
			j++
		}
		if j < len(extra) && extra[j].doc == base[i].doc {
			base[i].score += extra[j].score
		}
	}
	return base
}

func subtract(a, b []hit) []hit {
	out := a[:0]
	j := 0
	for _, h := range a {
		for j < len(b) && b[j].doc < h.doc {
			j++
		}
		if j == len(b) || b[j].doc != h.doc {
			out = append(out, h)
		}
	}
	return out
}
