package search

import (
	"cmp"
	"fmt"
	"math/bits"
	"slices"
	"unicode/utf8"
)

const (
	autoFuzziness   = -1
	maxFuzzyLength  = 64
	maxFuzzyWords   = 64
	maxSimilarTerms = 50
)

type fuzzyMatcher struct {
	query []rune
	limit int
	seen  []rune
	rows  [][]int
}

type fuzzyKey struct {
	field, term string
	edits       int
}

type similarTerm struct {
	term     string
	distance int
	docFreq  int
	boost    float64
}

type similarTerms struct {
	terms []similarTerm
	stats termStats
}

func (q *MatchQuery) edits(term, word string) int {
	length := utf8.RuneCountInString(term)
	switch {
	case length > maxFuzzyLength:
		return 0
	case q.Fuzziness != autoFuzziness:
		return q.Fuzziness
	case length < 3:
		return 0
	case length < 5 || utf8.RuneCountInString(word) < 6:
		return 1
	}
	return 2
}

func newFuzzyMatcher(term string, edits int) *fuzzyMatcher {
	m := &fuzzyMatcher{query: []rune(term), limit: edits}
	first := make([]int, len(m.query)+1)
	for i := range first {
		first[i] = i
	}
	m.rows = append(m.rows, first)
	return m
}

func (m *fuzzyMatcher) distance(term string) (distance int, dead string) {
	depth, shared := 0, true
	for at, r := range term {
		if shared && depth < len(m.seen) && m.seen[depth] == r {
			depth++
			continue
		}
		if shared {
			m.seen = m.seen[:depth]
			shared = false
		}
		if !m.step(r) {
			return -1, term[:at+utf8.RuneLen(r)]
		}
		depth++
	}
	distance = m.rows[depth][len(m.query)]
	if distance > m.limit || distance >= min(depth, len(m.query)) {
		return -1, ""
	}
	return distance, ""
}

func (m *fuzzyMatcher) step(r rune) bool {
	depth := len(m.seen)
	if len(m.rows) == depth+1 {
		m.rows = append(m.rows, make([]int, len(m.query)+1))
	}
	above, row := m.rows[depth], m.rows[depth+1]
	row[0] = depth + 1
	best := row[0]
	for j := 1; j < len(row); j++ {
		cost := 1
		if m.query[j-1] == r {
			cost = 0
		}
		row[j] = min(above[j]+1, row[j-1]+1, above[j-1]+cost)
		if depth > 0 && j > 1 && m.query[j-2] == r && m.query[j-1] == m.seen[depth-1] {
			row[j] = min(row[j], m.rows[depth-1][j-2]+1)
		}
		best = min(best, row[j])
	}
	if best > m.limit {
		return false
	}
	m.seen = append(m.seen, r)
	return true
}

func (s *searcher) findSimilar(name, term string, edits int) similarTerms {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := fuzzyKey{name, term, edits}
	if found, ok := s.similar[key]; ok {
		return found
	}
	matcher := newFuzzyMatcher(term, edits)
	distances := map[string]int{}
	docCount, totalLen := 0, 0
	for _, segment := range s.segments {
		f := segment.fields[name]
		docCount += f.docCount
		totalLen += f.totalLen
		for candidate, distance := range f.similarTerms(matcher) {
			distances[candidate] = distance
		}
	}
	var found similarTerms
	for candidate, distance := range distances {
		docFreq := 0
		for _, segment := range s.segments {
			docFreq += len(segment.fields[name].postings[candidate])
		}
		length := min(len(matcher.query), utf8.RuneCountInString(candidate))
		boost := 1 - float64(distance)/float64(length)
		found.terms = append(found.terms, similarTerm{candidate, distance, docFreq, boost})
	}
	slices.SortFunc(found.terms, func(a, b similarTerm) int {
		return cmp.Or(cmp.Compare(a.distance, b.distance), cmp.Compare(b.docFreq, a.docFreq), cmp.Compare(a.term, b.term))
	})
	found.terms = found.terms[:min(len(found.terms), maxSimilarTerms)]
	docFreq := 0
	for _, t := range found.terms {
		docFreq = max(docFreq, t.docFreq)
	}
	if docCount > 0 {
		found.stats = termStats{idf: idf(docCount, docFreq), averageLength: float64(totalLen) / float64(docCount)}
	}
	s.similar[key] = found
	return found
}

func (s segmentSearcher) scoreSimilar(name, term string, edits int) []hit {
	f := s.segment.fields[name]
	found := s.findSimilar(name, term, edits)
	var hits []hit
	for _, t := range found.terms {
		start := len(hits)
		hits = append(hits, s.scorePostings(f, t.term, found.stats)...)
		for i := start; i < len(hits); i++ {
			hits[i].score *= t.boost
		}
	}
	slices.SortFunc(hits, func(a, b hit) int {
		return cmp.Or(cmp.Compare(a.doc, b.doc), cmp.Compare(b.score, a.score))
	})
	return slices.CompactFunc(hits, func(a, b hit) bool { return a.doc == b.doc })
}

func (s segmentSearcher) runPrefix(q *TermQuery) ([]hit, error) {
	f, err := s.queryField(q.Field)
	if err != nil {
		return nil, err
	}
	if f.typ == Number {
		return nil, fmt.Errorf("%w: prefix needs a text or keyword field, %q is number", ErrInvalid, q.Field)
	}
	prefix, ok := q.Value.(string)
	if !ok {
		return nil, fmt.Errorf("%w: field %q expects a string", ErrInvalid, q.Field)
	}
	return s.scorePrefix(f, prefix), nil
}

func (s segmentSearcher) scorePrefix(f *field, prefix string) []hit {
	matched := make([]uint64, (len(s.segment.docs)+63)/64)
	for term := range f.termsWithPrefix(prefix) {
		for _, p := range f.postings[term] {
			matched[p.Doc/64] |= 1 << (p.Doc % 64)
		}
	}
	var hits []hit
	for i, word := range matched {
		for ; word != 0; word &= word - 1 {
			doc := uint32(i*64 + bits.TrailingZeros64(word))
			if s.segment.live(doc) {
				hits = append(hits, hit{doc: doc, score: 1})
			}
		}
	}
	return hits
}
