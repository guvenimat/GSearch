package search

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
)

const scoreField = "_score"

type SortKey struct {
	Field string
	Desc  bool
}

type rankedHit struct {
	hit
	segment int
}

type ranking struct {
	keys    []SortKey
	columns [][]*field
	limit   int
	items   []rankedHit
	worst   *rankedHit
}

func ParseSort(data []byte) ([]SortKey, error) {
	entries := []json.RawMessage{data}
	if data[0] == '[' {
		entries = nil
		if err := json.Unmarshal(data, &entries); err != nil {
			return nil, fmt.Errorf("%w: sort: %v", ErrInvalid, err)
		}
	}
	keys := make([]SortKey, 0, len(entries))
	for _, entry := range entries {
		key, err := parseSortKey(entry)
		if err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, nil
}

func parseSortKey(data []byte) (SortKey, error) {
	if data[0] == '"' {
		var name string
		err := json.Unmarshal(data, &name)
		return SortKey{Field: name, Desc: name == scoreField}, err
	}
	name, body, err := singleKey(data, "sort entry")
	if err != nil {
		return SortKey{}, err
	}
	if body[0] == '{' {
		option, value, err := singleKey(body, "sort options")
		if err != nil {
			return SortKey{}, err
		}
		if option != "order" {
			return SortKey{}, fmt.Errorf("%w: unknown sort option %q", ErrInvalid, option)
		}
		body = value
	}
	var order string
	if json.Unmarshal(body, &order) != nil || (order != "asc" && order != "desc") {
		return SortKey{}, fmt.Errorf("%w: sort order for %q must be \"asc\" or \"desc\"", ErrInvalid, name)
	}
	return SortKey{Field: name, Desc: order == "desc"}, nil
}

func (ix *Index) checkSort(keys []SortKey) error {
	for _, key := range keys {
		if key.Field == scoreField {
			continue
		}
		mapped, ok := ix.mapping[key.Field]
		if !ok {
			return fmt.Errorf("%w: sort field %q is not in the mapping", ErrInvalid, key.Field)
		}
		if mapped.Type == Text {
			return fmt.Errorf("%w: cannot sort on text field %q, use a keyword or number field", ErrInvalid, key.Field)
		}
	}
	return nil
}

func newRanking(keys []SortKey, segments []*segment, limit int) *ranking {
	if len(keys) == 0 {
		keys = []SortKey{{Field: scoreField, Desc: true}}
	}
	r := &ranking{keys: keys, limit: limit, columns: make([][]*field, len(segments))}
	for i, s := range segments {
		for _, key := range keys {
			r.columns[i] = append(r.columns[i], s.fields[key.Field])
		}
	}
	return r
}

func (r *ranking) add(h rankedHit) {
	if r.limit == 0 || (r.worst != nil && r.compare(h, *r.worst) > 0) {
		return
	}
	r.items = append(r.items, h)
	if len(r.items) >= 2*r.limit+64 {
		r.prune()
		worst := r.items[r.limit-1]
		r.worst = &worst
	}
}

func (r *ranking) prune() {
	slices.SortFunc(r.items, r.compare)
	r.items = r.items[:min(len(r.items), r.limit)]
}

func (r *ranking) compare(a, b rankedHit) int {
	for i, key := range r.keys {
		order := 0
		if key.Field == scoreField {
			order = cmp.Compare(a.score, b.score)
		} else {
			var decided bool
			order, decided = compareValues(r.columns[a.segment][i], a.doc, r.columns[b.segment][i], b.doc)
			if decided {
				return order
			}
		}
		if key.Desc {
			order = -order
		}
		if order != 0 {
			return order
		}
	}
	return cmp.Or(cmp.Compare(a.segment, b.segment), cmp.Compare(a.doc, b.doc))
}

func compareValues(a *field, aDoc uint32, b *field, bDoc uint32) (int, bool) {
	order := 0
	var aOK, bOK bool
	if a.typ == Number {
		var x, y float64
		x, aOK = a.number(aDoc)
		y, bOK = b.number(bDoc)
		order = cmp.Compare(x, y)
	} else {
		var x, y string
		x, aOK = a.keyword(aDoc)
		y, bOK = b.keyword(bDoc)
		order = cmp.Compare(x, y)
	}
	switch {
	case aOK && bOK:
		return order, false
	case aOK:
		return -1, true
	case bOK:
		return 1, true
	}
	return 0, false
}

func (r *ranking) sortValues(h rankedHit) []any {
	values := make([]any, len(r.keys))
	for i, key := range r.keys {
		if key.Field == scoreField {
			values[i] = h.score
			continue
		}
		f := r.columns[h.segment][i]
		if f.typ == Number {
			if value, ok := f.number(h.doc); ok {
				values[i] = value
			}
		} else if value, ok := f.keyword(h.doc); ok {
			values[i] = value
		}
	}
	return values
}
