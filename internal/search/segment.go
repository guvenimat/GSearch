package search

import (
	"cmp"
	"encoding/json"
	"slices"
)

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

type segment struct {
	file   string
	size   int64
	dead   int
	fields map[string]*field
	docs   []document
}

type fieldValue struct {
	name   string
	terms  map[string]uint32
	length uint32
	number float64
}

func newSegment(mapping map[string]FieldType) *segment {
	s := &segment{fields: map[string]*field{}}
	for name, typ := range mapping {
		s.fields[name] = &field{typ: typ, postings: map[string][]Posting{}}
	}
	return s
}

func (s *segment) live(doc uint32) bool {
	return s.docs[doc].source != nil
}

func (s *segment) liveCount() int {
	count := 0
	for doc := range s.docs {
		if s.live(uint32(doc)) {
			count++
		}
	}
	return count
}

func (s *segment) deadBits() []byte {
	bits := make([]byte, (len(s.docs)+7)/8)
	for doc := range s.docs {
		if !s.live(uint32(doc)) {
			bits[doc/8] |= 1 << (doc % 8)
		}
	}
	return bits
}

func (s *segment) applyDeadBits(bits []byte) {
	for doc := range s.docs {
		if doc/8 < len(bits) && bits[doc/8]&(1<<(doc%8)) != 0 && s.live(uint32(doc)) {
			s.kill(uint32(doc))
		}
	}
}

func (s *segment) kill(doc uint32) {
	s.docs[doc] = document{}
	s.dead++
}

func (s *segment) add(id string, source json.RawMessage, values []fieldValue) uint32 {
	doc := uint32(len(s.docs))
	s.docs = append(s.docs, document{id: id, source: source})
	for _, f := range s.fields {
		if f.typ == Text {
			f.lengths = append(f.lengths, 0)
		}
	}
	for _, v := range values {
		f := s.fields[v.name]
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
	return doc
}

func (s *segment) remove(doc uint32, values []fieldValue) {
	for _, v := range values {
		f := s.fields[v.name]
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
	s.docs[doc] = document{}
}
