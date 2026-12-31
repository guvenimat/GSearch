package search

import (
	"bytes"
	"encoding/json"
	"fmt"
)

const maxQueryDepth = 32

type Query struct {
	Match  *MatchQuery
	Term   *TermQuery
	Prefix *TermQuery
	Range  *RangeQuery
	Bool   *BoolQuery
}

type MatchQuery struct {
	Field  string
	Value  any
	And    bool
	Phrase bool
	Prefix bool

	Fuzziness int
}

type TermQuery struct {
	Field string
	Value any
}

type RangeQuery struct {
	Field            string
	GT, GTE, LT, LTE *float64
}

type BoolQuery struct {
	Must, Should, MustNot, Filter []Query
}

func ParseQuery(data []byte) (Query, error) {
	return parseQuery(data, 1)
}

func parseQuery(data []byte, depth int) (Query, error) {
	if depth > maxQueryDepth {
		return Query{}, fmt.Errorf("%w: query is nested deeper than %d levels", ErrInvalid, maxQueryDepth)
	}
	kind, body, err := singleKey(data, "query")
	if err != nil {
		return Query{}, err
	}
	switch kind {
	case "match", "match_phrase", "match_bool_prefix":
		m, err := parseMatch(body, kind)
		return Query{Match: m}, err
	case "term":
		t, err := parseTerm(body, kind)
		return Query{Term: t}, err
	case "prefix":
		t, err := parseTerm(body, kind)
		return Query{Prefix: t}, err
	case "range":
		r, err := parseRange(body)
		return Query{Range: r}, err
	case "bool":
		b, err := parseBool(body, depth)
		return Query{Bool: b}, err
	}
	return Query{}, fmt.Errorf("%w: unknown query type %q, expected match, match_phrase, match_bool_prefix, term, prefix, range or bool", ErrInvalid, kind)
}

func parseMatch(data []byte, kind string) (*MatchQuery, error) {
	name, body, err := singleKey(data, kind)
	if err != nil {
		return nil, err
	}
	m := &MatchQuery{Field: name, Phrase: kind == "match_phrase", Prefix: kind == "match_bool_prefix"}
	if body[0] != '{' {
		m.Value, err = scalar(body, kind)
		return m, err
	}
	options, err := object(body, kind)
	if err != nil {
		return nil, err
	}
	for key, raw := range options {
		if m.Phrase && (key == "operator" || key == "fuzziness") {
			return nil, fmt.Errorf("%w: match_phrase does not support %s", ErrInvalid, key)
		}
		switch key {
		case "query":
			if m.Value, err = scalar(raw, kind); err != nil {
				return nil, err
			}
		case "operator":
			var operator string
			if json.Unmarshal(raw, &operator) != nil || (operator != "and" && operator != "or") {
				return nil, fmt.Errorf("%w: match operator must be \"and\" or \"or\"", ErrInvalid)
			}
			m.And = operator == "and"
		case "fuzziness":
			if m.Fuzziness, err = parseFuzziness(raw); err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("%w: unknown %s option %q", ErrInvalid, kind, key)
		}
	}
	if m.Value == nil {
		return nil, fmt.Errorf("%w: %s on field %q needs a \"query\" value", ErrInvalid, kind, name)
	}
	return m, nil
}

func parseFuzziness(data []byte) (int, error) {
	value, err := scalar(data, "fuzziness")
	if err != nil {
		return 0, err
	}
	switch value {
	case "auto", "AUTO":
		return autoFuzziness, nil
	case 0.0, 1.0, 2.0:
		return int(value.(float64)), nil
	}
	return 0, fmt.Errorf("%w: fuzziness must be 0, 1, 2 or \"auto\"", ErrInvalid)
}

func parseTerm(data []byte, kind string) (*TermQuery, error) {
	name, body, err := singleKey(data, kind)
	if err != nil {
		return nil, err
	}
	if body[0] == '{' {
		key, value, err := singleKey(body, kind)
		if err != nil {
			return nil, err
		}
		if key != "value" {
			return nil, fmt.Errorf("%w: unknown %s option %q", ErrInvalid, kind, key)
		}
		body = value
	}
	value, err := scalar(body, kind)
	return &TermQuery{Field: name, Value: value}, err
}

func parseRange(data []byte) (*RangeQuery, error) {
	name, body, err := singleKey(data, "range")
	if err != nil {
		return nil, err
	}
	bounds, err := object(body, "range")
	if err != nil {
		return nil, err
	}
	if len(bounds) == 0 {
		return nil, fmt.Errorf("%w: range on field %q needs at least one of gt, gte, lt, lte", ErrInvalid, name)
	}
	r := &RangeQuery{Field: name}
	for key, raw := range bounds {
		value, err := scalar(raw, "range")
		if err != nil {
			return nil, err
		}
		n, ok := value.(float64)
		if !ok {
			return nil, fmt.Errorf("%w: range bound %q must be a number", ErrInvalid, key)
		}
		switch key {
		case "gt":
			r.GT = &n
		case "gte":
			r.GTE = &n
		case "lt":
			r.LT = &n
		case "lte":
			r.LTE = &n
		default:
			return nil, fmt.Errorf("%w: unknown range option %q, expected gt, gte, lt or lte", ErrInvalid, key)
		}
	}
	return r, nil
}

func parseBool(data []byte, depth int) (*BoolQuery, error) {
	sections, err := object(data, "bool")
	if err != nil {
		return nil, err
	}
	b := &BoolQuery{}
	for key, raw := range sections {
		clauses := []json.RawMessage{raw}
		if raw[0] == '[' {
			clauses = nil
			if err := json.Unmarshal(raw, &clauses); err != nil {
				return nil, fmt.Errorf("%w: bool %s: %v", ErrInvalid, key, err)
			}
		}
		queries := make([]Query, 0, len(clauses))
		for _, clause := range clauses {
			q, err := parseQuery(clause, depth+1)
			if err != nil {
				return nil, err
			}
			queries = append(queries, q)
		}
		switch key {
		case "must":
			b.Must = queries
		case "should":
			b.Should = queries
		case "must_not":
			b.MustNot = queries
		case "filter":
			b.Filter = queries
		default:
			return nil, fmt.Errorf("%w: unknown bool section %q, expected must, should, must_not or filter", ErrInvalid, key)
		}
	}
	return b, nil
}

func object(data []byte, what string) (map[string]json.RawMessage, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(data, &m); err != nil || m == nil {
		return nil, fmt.Errorf("%w: %s must be a JSON object", ErrInvalid, what)
	}
	return m, nil
}

func singleKey(data []byte, what string) (string, []byte, error) {
	m, err := object(data, what)
	if err != nil {
		return "", nil, err
	}
	if len(m) != 1 {
		return "", nil, fmt.Errorf("%w: %s must have exactly one key, got %d", ErrInvalid, what, len(m))
	}
	for key, value := range m {
		return key, bytes.TrimSpace(value), nil
	}
	panic("unreachable")
}

func scalar(data []byte, what string) (any, error) {
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		return nil, fmt.Errorf("%w: %s value: %v", ErrInvalid, what, err)
	}
	switch v.(type) {
	case string, float64:
		return v, nil
	}
	return nil, fmt.Errorf("%w: %s value must be a string or a number", ErrInvalid, what)
}
