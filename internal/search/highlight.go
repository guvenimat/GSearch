package search

import (
	"encoding/json"
	"fmt"
	"strings"
)

type Highlight struct {
	Fields    []string
	Pre, Post string
}

type highlighter struct {
	analyzer Analyzer
	field    string
	phrases  map[string][][]string
	prefixes []string
	fuzzy    []*fuzzyMatcher
	known    map[string]bool
}

type span struct {
	start, end int
}

func ParseHighlight(data []byte) (*Highlight, error) {
	options, err := object(data, "highlight")
	if err != nil {
		return nil, err
	}
	h := &Highlight{Pre: "<em>", Post: "</em>"}
	for key, raw := range options {
		switch key {
		case "fields":
			fields, err := object(raw, "highlight fields")
			if err != nil {
				return nil, err
			}
			for name, body := range fields {
				settings, err := object(body, "highlight field")
				if err != nil {
					return nil, err
				}
				if len(settings) > 0 {
					return nil, fmt.Errorf("%w: highlight field %q does not take options", ErrInvalid, name)
				}
				h.Fields = append(h.Fields, name)
			}
		case "pre_tag", "post_tag":
			var tag *string
			if json.Unmarshal(raw, &tag) != nil || tag == nil {
				return nil, fmt.Errorf("%w: highlight %s must be a string", ErrInvalid, key)
			}
			if key == "pre_tag" {
				h.Pre = *tag
			} else {
				h.Post = *tag
			}
		default:
			return nil, fmt.Errorf("%w: unknown highlight option %q, expected fields, pre_tag or post_tag", ErrInvalid, key)
		}
	}
	if len(h.Fields) == 0 {
		return nil, fmt.Errorf("%w: highlight needs at least one field", ErrInvalid)
	}
	return h, nil
}

func (ix *Index) checkHighlight(h *Highlight) error {
	if h == nil {
		return nil
	}
	for _, name := range h.Fields {
		mapped, ok := ix.mapping[name]
		if !ok {
			return fmt.Errorf("%w: field %q is not in the mapping", ErrInvalid, name)
		}
		if mapped.Type != Text {
			return fmt.Errorf("%w: highlight needs a text field, %q is %s", ErrInvalid, name, mapped.Type)
		}
	}
	return nil
}

func (ix *Index) highlight(request SearchRequest, hits []Hit) error {
	highlighters := make([]*highlighter, len(request.Highlight.Fields))
	for i, name := range request.Highlight.Fields {
		highlighters[i] = &highlighter{analyzer: ix.mapping[name].analyzer(), field: name, phrases: map[string][][]string{}, known: map[string]bool{}}
		highlighters[i].collect(request.Query)
	}
	for i := range hits {
		var source map[string]any
		if err := json.Unmarshal(hits[i].Source, &source); err != nil {
			return fmt.Errorf("highlight document %q: %w", hits[i].ID, err)
		}
		hits[i].Highlights = map[string]string{}
		for _, h := range highlighters {
			text, _ := source[h.field].(string)
			if spans := h.find(text); len(spans) > 0 {
				hits[i].Highlights[h.field] = mark(text, spans, request.Highlight)
			}
		}
	}
	return nil
}

func (h *highlighter) collect(q Query) {
	switch {
	case q.Match != nil && q.Match.Field == h.field:
		text, _ := q.Match.Value.(string)
		var terms []string
		tokens := h.analyzer.Analyze(text)
		for _, token := range tokens {
			terms = append(terms, token.Term)
		}
		if q.Match.Phrase {
			h.add(terms)
			return
		}
		for i := range terms {
			if q.Match.Prefix && i == len(terms)-1 {
				h.prefixes = append(h.prefixes, terms[i])
			} else if edits := q.Match.edits(terms[i], text[tokens[i].Start:tokens[i].End]); edits > 0 {
				h.fuzzy = append(h.fuzzy, newFuzzyMatcher(terms[i], edits))
			} else {
				h.add(terms[i : i+1])
			}
		}
	case q.Term != nil && q.Term.Field == h.field:
		if term, ok := q.Term.Value.(string); ok {
			h.add([]string{term})
		}
	case q.Prefix != nil && q.Prefix.Field == h.field:
		if prefix, ok := q.Prefix.Value.(string); ok {
			h.prefixes = append(h.prefixes, prefix)
		}
	case q.Bool != nil:
		for _, clauses := range [][]Query{q.Bool.Must, q.Bool.Filter, q.Bool.Should} {
			for _, clause := range clauses {
				h.collect(clause)
			}
		}
	}
}

func (h *highlighter) add(phrase []string) {
	if len(phrase) > 0 {
		h.phrases[phrase[0]] = append(h.phrases[phrase[0]], phrase)
	}
}

func (h *highlighter) find(text string) []span {
	var spans []span
	tokens := h.analyzer.Analyze(text)
	for i, token := range tokens {
		longest := 0
		for _, phrase := range h.phrases[token.Term] {
			if len(phrase) > longest && startsWith(tokens[i:], phrase) {
				longest = len(phrase)
			}
		}
		if longest == 0 && h.resembles(token.Term) {
			longest = 1
		}
		if longest == 0 {
			continue
		}
		found := span{start: token.Start, end: tokens[i+longest-1].End}
		if last := len(spans) - 1; last >= 0 && found.start < spans[last].end {
			spans[last].end = max(spans[last].end, found.end)
		} else {
			spans = append(spans, found)
		}
	}
	return spans
}

func (h *highlighter) resembles(term string) bool {
	matched, ok := h.known[term]
	if ok {
		return matched
	}
	for _, prefix := range h.prefixes {
		matched = matched || strings.HasPrefix(term, prefix)
	}
	for _, m := range h.fuzzy {
		if !matched {
			distance, _ := m.distance(term)
			matched = distance >= 0
		}
	}
	h.known[term] = matched
	return matched
}

func startsWith(tokens []Token, phrase []string) bool {
	if len(tokens) < len(phrase) {
		return false
	}
	for i, term := range phrase {
		if tokens[i].Term != term {
			return false
		}
	}
	return true
}

func mark(text string, spans []span, h *Highlight) string {
	var out strings.Builder
	end := 0
	for _, s := range spans {
		out.WriteString(text[end:s.start])
		out.WriteString(h.Pre)
		out.WriteString(text[s.start:s.end])
		out.WriteString(h.Post)
		end = s.end
	}
	out.WriteString(text[end:])
	return out.String()
}
