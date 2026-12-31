package search

import (
	"encoding/json"
	"fmt"
	"slices"
)

const MaxResultWindow = 10000

type Hit struct {
	ID     string
	Score  float64
	Source json.RawMessage
	Sort   []any
}

type SearchRequest struct {
	Query Query
	From  int
	Size  int
	Sort  []SortKey
	Aggs  map[string]Aggregation
}

type Result struct {
	Total    int
	MaxScore float64
	Hits     []Hit
	Aggs     map[string]AggregationResult
}

type hit struct {
	doc   uint32
	score float64
}

type termKey struct {
	field, term string
}

type termStats struct {
	idf           float64
	averageLength float64
}

type searcher struct {
	analyzer Analyzer
	segments []*segment
	stats    map[termKey]termStats
}

type segmentSearcher struct {
	*searcher
	segment *segment
}

func (ix *Index) Search(request SearchRequest) (Result, error) {
	from, size := request.From, request.Size
	if from < 0 || size < 0 || from > MaxResultWindow || size > MaxResultWindow || from+size > MaxResultWindow {
		return Result{}, fmt.Errorf("%w: from and size must not be negative and from+size must be at most %d", ErrInvalid, MaxResultWindow)
	}
	if err := ix.checkSort(request.Sort); err != nil {
		return Result{}, err
	}
	if err := ix.checkAggregations(request.Aggs); err != nil {
		return Result{}, err
	}

	ix.mu.RLock()
	defer ix.mu.RUnlock()
	shared := &searcher{analyzer: ix.analyzer, stats: map[termKey]termStats{}}
	shared.segments = append(slices.Clone(ix.frozen), ix.active)
	limit := from + size
	if size == 0 {
		limit = 0
	}
	ranked := newRanking(request.Sort, shared.segments, limit)
	partials := map[string]*partialResult{}
	result := Result{Hits: []Hit{}}
	for i, segment := range shared.segments {
		hits, err := segmentSearcher{shared, segment}.run(request.Query)
		if err != nil {
			return Result{}, err
		}
		result.Total += len(hits)
		for _, h := range hits {
			result.MaxScore = max(result.MaxScore, h.score)
			ranked.add(rankedHit{hit: h, segment: i})
		}
		if len(request.Aggs) > 0 {
			docs := make([]uint32, len(hits))
			for j, h := range hits {
				docs[j] = h.doc
			}
			partial, err := segment.aggregate(request.Aggs, docs)
			if err != nil {
				return Result{}, err
			}
			mergePartials(partials, partial)
		}
	}

	ranked.prune()
	for _, h := range ranked.items[min(from, len(ranked.items)):] {
		doc := shared.segments[h.segment].docs[h.doc]
		found := Hit{ID: doc.id, Score: h.score, Source: doc.source}
		if len(request.Sort) > 0 {
			found.Sort = ranked.sortValues(h)
		}
		result.Hits = append(result.Hits, found)
	}
	budget := maxBuckets
	aggs, err := finishAggregations(request.Aggs, partials, &budget)
	if err != nil {
		return Result{}, err
	}
	result.Aggs = aggs
	return result, nil
}

func (s segmentSearcher) run(q Query) ([]hit, error) {
	switch {
	case q.Match != nil:
		return s.runMatch(q.Match)
	case q.Term != nil:
		return s.runTerm(q.Term)
	case q.Range != nil:
		return s.runRange(q.Range)
	case q.Bool != nil:
		return s.runBool(q.Bool)
	}
	return nil, fmt.Errorf("%w: query is empty", ErrInvalid)
}

func (s segmentSearcher) runMatch(q *MatchQuery) ([]hit, error) {
	f, err := s.queryField(q.Field)
	if err != nil {
		return nil, err
	}
	if f.typ != Text {
		return s.runTerm(&TermQuery{Field: q.Field, Value: q.Value})
	}
	text, ok := q.Value.(string)
	if !ok {
		return nil, fmt.Errorf("%w: field %q expects a string", ErrInvalid, q.Field)
	}
	var hits []hit
	for i, token := range s.analyzer.Analyze(text) {
		matches := s.scoreTerm(q.Field, token)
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

func (s segmentSearcher) runTerm(q *TermQuery) ([]hit, error) {
	f, err := s.queryField(q.Field)
	if err != nil {
		return nil, err
	}
	if f.typ == Number {
		n, ok := q.Value.(float64)
		if !ok {
			return nil, fmt.Errorf("%w: field %q expects a number", ErrInvalid, q.Field)
		}
		return s.filterNumbers(f, func(v float64) bool { return v == n }), nil
	}
	term, ok := q.Value.(string)
	if !ok {
		return nil, fmt.Errorf("%w: field %q expects a string", ErrInvalid, q.Field)
	}
	return s.scoreTerm(q.Field, term), nil
}

func (s segmentSearcher) runRange(q *RangeQuery) ([]hit, error) {
	f, err := s.queryField(q.Field)
	if err != nil {
		return nil, err
	}
	if f.typ != Number {
		return nil, fmt.Errorf("%w: range needs a number field, %q is %s", ErrInvalid, q.Field, f.typ)
	}
	return s.filterNumbers(f, func(v float64) bool {
		return (q.GT == nil || v > *q.GT) &&
			(q.GTE == nil || v >= *q.GTE) &&
			(q.LT == nil || v < *q.LT) &&
			(q.LTE == nil || v <= *q.LTE)
	}), nil
}

func (s segmentSearcher) runBool(q *BoolQuery) ([]hit, error) {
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
		matches, err := s.run(clause)
		if err != nil {
			return nil, err
		}
		require(matches)
	}
	for _, clause := range q.Filter {
		matches, err := s.run(clause)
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
		matches, err := s.run(clause)
		if err != nil {
			return nil, err
		}
		optional = union(optional, matches)
	}
	switch {
	case !started && len(q.Should) > 0:
		hits = optional
	case !started:
		hits = s.all()
	default:
		hits = addScores(hits, optional)
	}

	for _, clause := range q.MustNot {
		matches, err := s.run(clause)
		if err != nil {
			return nil, err
		}
		hits = subtract(hits, matches)
	}
	return hits, nil
}

func (s segmentSearcher) queryField(name string) (*field, error) {
	f, ok := s.segment.fields[name]
	if !ok {
		return nil, fmt.Errorf("%w: field %q is not in the mapping", ErrInvalid, name)
	}
	return f, nil
}

func (s segmentSearcher) all() []hit {
	var hits []hit
	for doc := range s.segment.docs {
		if s.segment.live(uint32(doc)) {
			hits = append(hits, hit{doc: uint32(doc)})
		}
	}
	return hits
}

func (s segmentSearcher) scoreTerm(name, term string) []hit {
	f := s.segment.fields[name]
	list := f.postings[term]
	if len(list) == 0 {
		return nil
	}
	stats := s.termStats(name, term)
	hits := make([]hit, 0, len(list))
	for _, p := range list {
		if !s.segment.live(p.Doc) {
			continue
		}
		ratio := 1.0
		if f.typ == Text {
			ratio = float64(f.lengths[p.Doc]) / stats.averageLength
		}
		hits = append(hits, hit{doc: p.Doc, score: bm25(stats.idf, float64(p.TF), ratio)})
	}
	return hits
}

func (s *searcher) termStats(name, term string) termStats {
	key := termKey{name, term}
	if stats, ok := s.stats[key]; ok {
		return stats
	}
	docCount, docFreq, totalLen := 0, 0, 0
	for _, segment := range s.segments {
		f := segment.fields[name]
		docCount += f.docCount
		docFreq += len(f.postings[term])
		totalLen += f.totalLen
	}
	stats := termStats{idf: idf(docCount, docFreq), averageLength: float64(totalLen) / float64(docCount)}
	s.stats[key] = stats
	return stats
}

func (s segmentSearcher) filterNumbers(f *field, keep func(float64) bool) []hit {
	var hits []hit
	for doc := range f.values {
		value, ok := f.number(uint32(doc))
		if ok && keep(value) && s.segment.live(uint32(doc)) {
			hits = append(hits, hit{doc: uint32(doc), score: 1})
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
