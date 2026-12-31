package search

import (
	"bytes"
	"cmp"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
)

type FieldType string

const (
	Text    FieldType = "text"
	Keyword FieldType = "keyword"
	Number  FieldType = "number"
)

const maxIDLength = 512

type Posting struct {
	Doc uint32
	TF  uint32
}

type numEntry struct {
	doc   uint32
	value float64
}

type field struct {
	typ      FieldType
	postings map[string][]Posting
	lengths  []uint32
	totalLen int
	docCount int
	numbers  []numEntry
}

type document struct {
	id     string
	source json.RawMessage
}

type Index struct {
	analyzer Analyzer
	mu       sync.RWMutex
	fields   map[string]*field
	docs     []document
	ids      map[string]uint32
}

type fieldValue struct {
	field  *field
	terms  map[string]uint32
	length uint32
	number float64
}

func newIndex(mapping map[string]FieldType, analyzer Analyzer) (*Index, error) {
	if len(mapping) == 0 {
		return nil, fmt.Errorf("%w: mapping must define at least one field", ErrInvalid)
	}
	ix := &Index{analyzer: analyzer, fields: map[string]*field{}, ids: map[string]uint32{}}
	for name, typ := range mapping {
		if name == "" {
			return nil, fmt.Errorf("%w: field name must not be empty", ErrInvalid)
		}
		switch typ {
		case Text, Keyword, Number:
			ix.fields[name] = &field{typ: typ, postings: map[string][]Posting{}}
		default:
			return nil, fmt.Errorf("%w: field %q has unknown type %q, expected text, keyword or number", ErrInvalid, name, typ)
		}
	}
	return ix, nil
}

func (ix *Index) Put(id string, source []byte) (string, bool, error) {
	if len(id) > maxIDLength {
		return "", false, fmt.Errorf("%w: document id is longer than %d bytes", ErrInvalid, maxIDLength)
	}
	values, err := ix.parse(source)
	if err != nil {
		return "", false, err
	}
	if id == "" {
		id = rand.Text()
	}
	source = bytes.Clone(source)

	ix.mu.Lock()
	defer ix.mu.Unlock()
	old, exists := ix.ids[id]
	if exists {
		ix.remove(old)
	}
	ix.add(id, source, values)
	return id, !exists, nil
}

func (ix *Index) Get(id string) (json.RawMessage, error) {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	doc, ok := ix.ids[id]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrDocNotFound, id)
	}
	return ix.docs[doc].source, nil
}

func (ix *Index) Delete(id string) error {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	doc, ok := ix.ids[id]
	if !ok {
		return fmt.Errorf("%w: %q", ErrDocNotFound, id)
	}
	ix.remove(doc)
	return nil
}

func (ix *Index) parse(source []byte) ([]fieldValue, error) {
	var raw map[string]any
	if err := json.Unmarshal(source, &raw); err != nil {
		return nil, fmt.Errorf("%w: document must be a valid JSON object: %v", ErrInvalid, err)
	}
	if raw == nil {
		return nil, fmt.Errorf("%w: document must be a JSON object", ErrInvalid)
	}
	values := make([]fieldValue, 0, len(raw))
	for name, value := range raw {
		f, ok := ix.fields[name]
		if !ok {
			return nil, fmt.Errorf("%w: field %q is not in the mapping", ErrInvalid, name)
		}
		if value == nil {
			continue
		}
		fv := fieldValue{field: f}
		if f.typ == Number {
			n, ok := value.(float64)
			if !ok {
				return nil, fmt.Errorf("%w: field %q expects a number", ErrInvalid, name)
			}
			fv.number = n
		} else {
			s, ok := value.(string)
			if !ok {
				return nil, fmt.Errorf("%w: field %q expects a string", ErrInvalid, name)
			}
			tokens := []string{s}
			if f.typ == Text {
				tokens = ix.analyzer.Analyze(s)
			}
			fv.length = uint32(len(tokens))
			fv.terms = make(map[string]uint32, len(tokens))
			for _, token := range tokens {
				fv.terms[token]++
			}
		}
		values = append(values, fv)
	}
	return values, nil
}

func (ix *Index) add(id string, source json.RawMessage, values []fieldValue) {
	doc := uint32(len(ix.docs))
	ix.docs = append(ix.docs, document{id: id, source: source})
	ix.ids[id] = doc
	for _, f := range ix.fields {
		if f.typ == Text {
			f.lengths = append(f.lengths, 0)
		}
	}
	for _, v := range values {
		f := v.field
		if f.typ == Number {
			f.numbers = append(f.numbers, numEntry{doc: doc, value: v.number})
			continue
		}
		for term, tf := range v.terms {
			f.postings[term] = append(f.postings[term], Posting{Doc: doc, TF: tf})
		}
		if v.length > 0 {
			f.docCount++
			f.totalLen += int(v.length)
		}
		if f.typ == Text {
			f.lengths[doc] = v.length
		}
	}
}

func (ix *Index) remove(doc uint32) {
	old := ix.docs[doc]
	values, err := ix.parse(old.source)
	if err != nil {
		panic(fmt.Sprintf("stored document %q no longer parses: %v", old.id, err))
	}
	for _, v := range values {
		f := v.field
		if f.typ == Number {
			i, _ := slices.BinarySearchFunc(f.numbers, doc, func(e numEntry, d uint32) int { return cmp.Compare(e.doc, d) })
			f.numbers = slices.Delete(f.numbers, i, i+1)
			continue
		}
		for term := range v.terms {
			list := f.postings[term]
			if len(list) == 1 {
				delete(f.postings, term)
				continue
			}
			i, _ := slices.BinarySearchFunc(list, doc, func(p Posting, d uint32) int { return cmp.Compare(p.Doc, d) })
			f.postings[term] = slices.Delete(list, i, i+1)
		}
		if v.length > 0 {
			f.docCount--
			f.totalLen -= int(v.length)
		}
		if f.typ == Text {
			f.lengths[doc] = 0
		}
	}
	delete(ix.ids, old.id)
	ix.docs[doc] = document{}
}
