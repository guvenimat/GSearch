package search

type phraseTerm struct {
	term string
	list []Posting
	at   []uint32
}

func (s segmentSearcher) scorePhrase(name string, tokens []Token) []hit {
	if len(tokens) == 0 {
		return nil
	}
	f := s.segment.fields[name]
	terms := make([]phraseTerm, len(tokens))
	for i, token := range tokens {
		terms[i] = phraseTerm{term: token.Term, list: f.postings[token.Term]}
		if len(terms[i].list) == 0 {
			return nil
		}
	}
	idf, averageLength := 0.0, 0.0
	for _, t := range terms {
		stats := s.termStats(name, t.term)
		idf += stats.idf
		averageLength = stats.averageLength
	}
	var hits []hit
	for _, p := range terms[0].list {
		if !s.segment.live(p.Doc) || !f.advance(terms, p.Doc) {
			continue
		}
		if count := countPhrase(terms); count > 0 {
			ratio := float64(f.lengths[p.Doc]) / averageLength
			hits = append(hits, hit{doc: p.Doc, score: bm25(idf, float64(count), ratio)})
		}
	}
	return hits
}

func (f *field) advance(terms []phraseTerm, doc uint32) bool {
	for i := range terms {
		t := &terms[i]
		for len(t.list) > 0 && t.list[0].Doc < doc {
			t.list = t.list[1:]
		}
		if len(t.list) == 0 || t.list[0].Doc != doc {
			return false
		}
		t.at = f.positionsOf(t.term, t.list[0])
	}
	return true
}

func countPhrase(terms []phraseTerm) int {
	count := 0
	for _, start := range terms[0].at {
		if followsFrom(terms, start) {
			count++
		}
	}
	return count
}

func followsFrom(terms []phraseTerm, start uint32) bool {
	for i := 1; i < len(terms); i++ {
		t := &terms[i]
		want := start + uint32(i)
		for len(t.at) > 0 && t.at[0] < want {
			t.at = t.at[1:]
		}
		if len(t.at) == 0 || t.at[0] != want {
			return false
		}
	}
	return true
}
