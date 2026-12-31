package search

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"slices"
)

const (
	defaultTermsSize = 10
	maxBuckets       = 10000
	maxAggDepth      = 5
)

type Aggregation struct {
	Terms     *TermsAggregation
	Stats     *StatsAggregation
	Histogram *HistogramAggregation
	Aggs      map[string]Aggregation
}

type TermsAggregation struct {
	Field string `json:"field"`
	Size  int    `json:"size"`
}

type StatsAggregation struct {
	Field string `json:"field"`
}

type HistogramAggregation struct {
	Field    string  `json:"field"`
	Interval float64 `json:"interval"`
}

type AggregationResult struct {
	Stats     *Stats
	Buckets   []Bucket
	OtherDocs int
}

type Stats struct {
	Count    int
	Min, Max float64
	Sum      float64
}

type Bucket struct {
	Key   any
	Count int
	Aggs  map[string]AggregationResult
}

type bucketKey struct {
	text   string
	number float64
}

type partialBucket struct {
	count int
	aggs  map[string]*partialResult
}

type partialResult struct {
	stats   Stats
	buckets map[bucketKey]*partialBucket
}

func ParseAggregations(data []byte) (map[string]Aggregation, error) {
	return parseAggregations(data, 1)
}

func parseAggregations(data []byte, depth int) (map[string]Aggregation, error) {
	if depth > maxAggDepth {
		return nil, fmt.Errorf("%w: aggregations are nested deeper than %d levels", ErrInvalid, maxAggDepth)
	}
	definitions, err := object(data, "aggs")
	if err != nil {
		return nil, err
	}
	aggs := make(map[string]Aggregation, len(definitions))
	for name, raw := range definitions {
		if name == "" || name == "key" || name == "doc_count" {
			return nil, fmt.Errorf("%w: aggregation name %q is reserved or empty", ErrInvalid, name)
		}
		if aggs[name], err = parseAggregation(name, raw, depth); err != nil {
			return nil, err
		}
	}
	return aggs, nil
}

func parseAggregation(name string, data []byte, depth int) (Aggregation, error) {
	var a Aggregation
	sections, err := object(data, "aggregation "+name)
	if err != nil {
		return a, err
	}
	kinds := 0
	for key, raw := range sections {
		switch key {
		case "terms":
			kinds++
			a.Terms = &TermsAggregation{Size: defaultTermsSize}
			err = decodeOptions(raw, name, a.Terms)
			if err == nil && (a.Terms.Size < 1 || a.Terms.Size > maxBuckets) {
				err = fmt.Errorf("%w: aggregation %q: size must be between 1 and %d", ErrInvalid, name, maxBuckets)
			}
		case "stats":
			kinds++
			a.Stats = &StatsAggregation{}
			err = decodeOptions(raw, name, a.Stats)
		case "histogram":
			kinds++
			a.Histogram = &HistogramAggregation{}
			err = decodeOptions(raw, name, a.Histogram)
			if err == nil && a.Histogram.Interval <= 0 {
				err = fmt.Errorf("%w: aggregation %q: interval must be greater than 0", ErrInvalid, name)
			}
		case "aggs":
			a.Aggs, err = parseAggregations(raw, depth+1)
		default:
			err = fmt.Errorf("%w: aggregation %q: unknown section %q, expected terms, stats, histogram or aggs", ErrInvalid, name, key)
		}
		if err != nil {
			return a, err
		}
	}
	if kinds != 1 {
		return a, fmt.Errorf("%w: aggregation %q needs exactly one of terms, stats or histogram", ErrInvalid, name)
	}
	if a.Stats != nil && a.Aggs != nil {
		return a, fmt.Errorf("%w: aggregation %q: stats cannot contain aggs", ErrInvalid, name)
	}
	return a, nil
}

func decodeOptions(data []byte, name string, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return fmt.Errorf("%w: aggregation %q: %v", ErrInvalid, name, err)
	}
	return nil
}

func (ix *Index) checkAggregations(aggs map[string]Aggregation) error {
	for name, a := range aggs {
		field, want := "", Number
		switch {
		case a.Terms != nil:
			field, want = a.Terms.Field, Keyword
		case a.Stats != nil:
			field = a.Stats.Field
		case a.Histogram != nil:
			field = a.Histogram.Field
		default:
			return fmt.Errorf("%w: aggregation %q is empty", ErrInvalid, name)
		}
		mapped, ok := ix.mapping[field]
		if !ok {
			return fmt.Errorf("%w: aggregation %q: field %q is not in the mapping", ErrInvalid, name, field)
		}
		if mapped.Type != want {
			return fmt.Errorf("%w: aggregation %q needs a %s field, %q is %s", ErrInvalid, name, want, field, mapped.Type)
		}
		if err := ix.checkAggregations(a.Aggs); err != nil {
			return err
		}
	}
	return nil
}

func (s *segment) aggregate(aggs map[string]Aggregation, docs []uint32) (map[string]*partialResult, error) {
	if len(aggs) == 0 {
		return nil, nil
	}
	results := make(map[string]*partialResult, len(aggs))
	for name, a := range aggs {
		var err error
		switch {
		case a.Terms != nil:
			results[name], err = s.aggregateTerms(a, docs)
		case a.Histogram != nil:
			results[name], err = s.aggregateHistogram(a, docs)
		default:
			results[name] = &partialResult{stats: s.fields[a.Stats.Field].computeStats(docs)}
		}
		if err != nil {
			return nil, fmt.Errorf("aggregation %q: %w", name, err)
		}
	}
	return results, nil
}

func (f *field) computeStats(docs []uint32) Stats {
	var stats Stats
	for _, doc := range docs {
		if value, ok := f.number(doc); ok {
			stats.merge(Stats{Count: 1, Min: value, Max: value, Sum: value})
		}
	}
	return stats
}

func (s *Stats) merge(other Stats) {
	if other.Count == 0 {
		return
	}
	if s.Count == 0 {
		*s = other
		return
	}
	s.Count += other.Count
	s.Sum += other.Sum
	s.Min = min(s.Min, other.Min)
	s.Max = max(s.Max, other.Max)
}

func (s *segment) aggregateTerms(a Aggregation, docs []uint32) (*partialResult, error) {
	f := s.fields[a.Terms.Field]
	keys := make([]uint32, len(docs))
	if len(docs) >= len(f.terms) {
		for i, doc := range docs {
			keys[i] = f.ords[doc]
		}
		return s.buildBuckets(a.Aggs, docs, keys, len(f.terms), func(i int) bucketKey {
			return bucketKey{text: f.terms[i]}
		})
	}
	var seen []uint32
	local := map[uint32]uint32{}
	for i, doc := range docs {
		ord := f.ords[doc]
		if ord == 0 {
			continue
		}
		key, ok := local[ord]
		if !ok {
			seen = append(seen, ord)
			key = uint32(len(seen))
			local[ord] = key
		}
		keys[i] = key
	}
	return s.buildBuckets(a.Aggs, docs, keys, len(seen), func(i int) bucketKey {
		return bucketKey{text: f.terms[seen[i]-1]}
	})
}

func (s *segment) aggregateHistogram(a Aggregation, docs []uint32) (*partialResult, error) {
	f := s.fields[a.Histogram.Field]
	keys := make([]uint32, len(docs))
	var starts []float64
	local := map[float64]uint32{}
	for i, doc := range docs {
		value, ok := f.number(doc)
		if !ok {
			continue
		}
		start := math.Floor(value/a.Histogram.Interval)*a.Histogram.Interval + 0
		if math.IsInf(start, 0) || math.IsNaN(start) {
			return nil, fmt.Errorf("%w: interval %g does not fit the value %g", ErrInvalid, a.Histogram.Interval, value)
		}
		key, ok := local[start]
		if !ok {
			starts = append(starts, start)
			key = uint32(len(starts))
			local[start] = key
		}
		keys[i] = key
	}
	return s.buildBuckets(a.Aggs, docs, keys, len(starts), func(i int) bucketKey {
		return bucketKey{number: starts[i]}
	})
}

func (s *segment) buildBuckets(aggs map[string]Aggregation, docs, keys []uint32, n int, keyOf func(int) bucketKey) (*partialResult, error) {
	counts := make([]int, n+1)
	for _, key := range keys {
		counts[key]++
	}
	var grouped []uint32
	ends := make([]int, n+1)
	if len(aggs) > 0 {
		position := 0
		for key, count := range counts {
			ends[key] = position
			position += count
		}
		grouped = make([]uint32, len(docs))
		for i, doc := range docs {
			grouped[ends[keys[i]]] = doc
			ends[keys[i]]++
		}
	}
	result := &partialResult{buckets: map[bucketKey]*partialBucket{}}
	for key := 1; key <= n; key++ {
		count := counts[key]
		if count == 0 {
			continue
		}
		bucket := &partialBucket{count: count}
		if len(aggs) > 0 {
			var err error
			if bucket.aggs, err = s.aggregate(aggs, grouped[ends[key]-count:ends[key]]); err != nil {
				return nil, err
			}
		}
		result.buckets[keyOf(key-1)] = bucket
	}
	return result, nil
}

func mergePartials(into, from map[string]*partialResult) {
	for name, source := range from {
		target, ok := into[name]
		if !ok {
			into[name] = source
			continue
		}
		target.stats.merge(source.stats)
		for key, bucket := range source.buckets {
			existing, ok := target.buckets[key]
			if !ok {
				target.buckets[key] = bucket
				continue
			}
			existing.count += bucket.count
			mergePartials(existing.aggs, bucket.aggs)
		}
	}
}

func finishAggregations(aggs map[string]Aggregation, partials map[string]*partialResult, budget *int) (map[string]AggregationResult, error) {
	if len(aggs) == 0 {
		return nil, nil
	}
	results := make(map[string]AggregationResult, len(aggs))
	for name, a := range aggs {
		partial := partials[name]
		if a.Stats != nil {
			results[name] = AggregationResult{Stats: &partial.stats}
			continue
		}
		keys := make([]bucketKey, 0, len(partial.buckets))
		for key := range partial.buckets {
			keys = append(keys, key)
		}
		slices.SortFunc(keys, func(x, y bucketKey) int {
			if a.Histogram != nil {
				return cmp.Compare(x.number, y.number)
			}
			return cmp.Or(cmp.Compare(partial.buckets[y].count, partial.buckets[x].count), cmp.Compare(x.text, y.text))
		})
		result := AggregationResult{Buckets: []Bucket{}}
		if a.Terms != nil && len(keys) > a.Terms.Size {
			for _, key := range keys[a.Terms.Size:] {
				result.OtherDocs += partial.buckets[key].count
			}
			keys = keys[:a.Terms.Size]
		}
		if *budget -= len(keys); *budget < 0 {
			return nil, fmt.Errorf("%w: aggregations produce more than %d buckets, use a larger interval or a smaller size", ErrInvalid, maxBuckets)
		}
		for _, key := range keys {
			partialBucket := partial.buckets[key]
			nested, err := finishAggregations(a.Aggs, partialBucket.aggs, budget)
			if err != nil {
				return nil, err
			}
			bucket := Bucket{Key: key.text, Count: partialBucket.count, Aggs: nested}
			if a.Histogram != nil {
				bucket.Key = key.number
			}
			result.Buckets = append(result.Buckets, bucket)
		}
		results[name] = result
	}
	return results, nil
}
