package search

import (
	"iter"
	"maps"
	"slices"
	"strings"
)

func (f *field) sortedTerms() []string {
	if f.sorted != nil {
		return f.sorted
	}
	return slices.Sorted(maps.Keys(f.postings))
}

func (s *segment) termLists() map[string][]string {
	lists := map[string][]string{}
	for name, f := range s.fields {
		lists[name] = f.sortedTerms()
	}
	return lists
}

func (s *segment) freeze(terms map[string][]string) {
	for name, f := range s.fields {
		f.sorted = terms[name]
		f.ordOf = nil
	}
}

func (f *field) termsWithPrefix(prefix string) iter.Seq[string] {
	return func(yield func(string) bool) {
		if f.sorted == nil {
			for term := range f.postings {
				if strings.HasPrefix(term, prefix) && !yield(term) {
					return
				}
			}
			return
		}
		start, _ := slices.BinarySearch(f.sorted, prefix)
		for _, term := range f.sorted[start:] {
			if !strings.HasPrefix(term, prefix) || !yield(term) {
				return
			}
		}
	}
}

func (f *field) similarTerms(m *fuzzyMatcher) iter.Seq2[string, int] {
	return func(yield func(string, int) bool) {
		if f.sorted == nil {
			for term := range f.postings {
				if distance, _ := m.distance(term); distance >= 0 && !yield(term, distance) {
					return
				}
			}
			return
		}
		for i := 0; i < len(f.sorted); {
			distance, dead := m.distance(f.sorted[i])
			if distance >= 0 && !yield(f.sorted[i], distance) {
				return
			}
			i++
			if dead != "" {
				i += skipPrefix(f.sorted[i:], dead)
			}
		}
	}
}

func skipPrefix(terms []string, prefix string) int {
	low, step := 0, 1
	for low+step <= len(terms) && strings.HasPrefix(terms[low+step-1], prefix) {
		low += step
		step *= 2
	}
	high := min(low+step-1, len(terms))
	for low < high {
		middle := (low + high) / 2
		if strings.HasPrefix(terms[middle], prefix) {
			low = middle + 1
		} else {
			high = middle
		}
	}
	return low
}
