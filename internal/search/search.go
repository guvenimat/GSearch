package search

import (
	"cmp"
	"encoding/json"
	"fmt"
	"sync"
)

const MaxResultWindow = 10000

type Hit struct {
	ID         string
	Score      float64
	Source     json.RawMessage
	Sort       []any
	Highlights map[string]string
}

type SearchRequest struct {
	Query     Query
	From      int
	Size      int
	Sort      []SortKey
	Aggs      map[string]Aggregation
	Highlight *Highlight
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
	mapping  Mapping
	segments []*segment
	mu       sync.Mutex
	stats    map[termKey]termStats
	similar  map[fuzzyKey]similarTerms
}

type shardResult struct {
	first, end int
	total      int
	maxScore   float64
	ranked     ranking
	partials   map[string]*partialResult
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
	if err := ix.checkHighlight(request.Highlight); err != nil {
		return Result{}, err
	}
	result, err := ix.execute(request)
	if err != nil || request.Highlight == nil {
		return result, err
	}
	return result, ix.highlight(request, result.Hits)
}

func (ix *Index) execute(request SearchRequest) (Result, error) {
	from, size := request.From, request.Size
	for _, sh := range ix.shards {
		sh.mu.RLock()
		defer sh.mu.RUnlock()
	}
	shared := &searcher{mapping: ix.mapping, stats: map[termKey]termStats{}, similar: map[fuzzyKey]similarTerms{}}
	results := make([]shardResult, len(ix.shards))
	for i, sh := range ix.shards {
		results[i].first = len(shared.segments)
		shared.segments = append(append(shared.segments, sh.frozen...), sh.active)
		results[i].end = len(shared.segments)
	}
	limit := from + size
	if size == 0 {
		limit = 0
	}
	ranked := newRanking(request.Sort, shared.segments, limit)
	errs := parallel(len(ix.shards), func(i int) error {
		ix.limits.search <- struct{}{}
		defer func() { <-ix.limits.search }()
		results[i].ranked = *ranked
		return results[i].collect(shared, request)
	})
	if err := cmp.Or(errs...); err != nil {
		return Result{}, err
	}

	partials := map[string]*partialResult{}
	result := Result{Hits: []Hit{}}
	for _, r := range results {
		result.Total += r.total
		result.MaxScore = max(result.MaxScore, r.maxScore)
		for _, h := range r.ranked.items {
			ranked.add(h)
		}
		mergePartials(partials, r.partials)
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
	var err error
	if result.Aggs, err = finishAggregations(request.Aggs, partials, &budget); err != nil {
		return Result{}, err
	}
	return result, nil
}

func (r *shardResult) collect(shared *searcher, request SearchRequest) error {
	r.partials = map[string]*partialResult{}
	for i := r.first; i < r.end; i++ {
		segment := shared.segments[i]
		hits, err := segmentSearcher{shared, segment}.run(request.Query)
		if err != nil {
			return err
		}
		r.total += len(hits)
		for _, h := range hits {
			r.maxScore = max(r.maxScore, h.score)
			r.ranked.add(rankedHit{hit: h, segment: i})
		}
		if len(request.Aggs) == 0 {
			continue
		}
		docs := make([]uint32, len(hits))
		for j, h := range hits {
			docs[j] = h.doc
		}
		partial, err := segment.aggregate(request.Aggs, docs)
		if err != nil {
			return err
		}
		mergePartials(r.partials, partial)
	}
	r.ranked.prune()
	return nil
}

func (s segmentSearcher) run(q Query) ([]hit, error) {
	switch {
	case q.Match != nil:
		return s.runMatch(q.Match)
	case q.Term != nil:
		return s.runTerm(q.Term)
	case q.Prefix != nil:
		return s.runPrefix(q.Prefix)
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
	loose := q.Prefix || q.Fuzziness != 0
	if f.typ == Number && loose {
		return nil, fmt.Errorf("%w: prefix and fuzzy matching need a text or keyword field, %q is number", ErrInvalid, q.Field)
	}
	if f.typ != Text && !loose {
		return s.runTerm(&TermQuery{Field: q.Field, Value: q.Value})
	}
	text, ok := q.Value.(string)
	if !ok {
		return nil, fmt.Errorf("%w: field %q expects a string", ErrInvalid, q.Field)
	}
	tokens := []Token{{Term: text, End: len(text)}}
	if f.typ == Text {
		tokens = s.mapping[q.Field].analyzer().Analyze(text)
	}
	if q.Fuzziness != 0 && len(tokens) > maxFuzzyWords {
		return nil, fmt.Errorf("%w: a fuzzy match can have at most %d words", ErrInvalid, maxFuzzyWords)
	}
	if q.Phrase {
		return s.scorePhrase(q.Field, tokens), nil
	}
	var hits []hit
	for i, token := range tokens {
		var matches []hit
		if q.Prefix && i == len(tokens)-1 {
			matches = s.scorePrefix(f, token.Term)
		} else if edits := q.edits(token.Term, text[token.Start:token.End]); edits > 0 {
			matches = s.scoreSimilar(q.Field, token.Term, edits)
		} else {
			matches = s.scoreTerm(q.Field, token.Term)
		}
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
	if len(f.postings[term]) == 0 {
		return nil
	}
	return s.scorePostings(f, term, s.termStats(name, term))
}

func (s segmentSearcher) scorePostings(f *field, term string, stats termStats) []hit {
	list := f.postings[term]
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
	s.mu.Lock()
	defer s.mu.Unlock()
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
