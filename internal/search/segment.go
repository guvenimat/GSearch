package search

import (
	"cmp"
	"encoding/json"
	"slices"
)

type Posting struct {
	Doc   uint32
	TF    uint32
	Start uint32
}

type field struct {
	typ       FieldType
	postings  map[string][]Posting
	positions map[string][]uint32
	sorted    []string
	lengths   []uint32
	totalLen  int
	docCount  int
	column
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
	terms  []string
	number float64
}

func newSegment(mapping map[string]FieldType) *segment {
	s := &segment{fields: map[string]*field{}}
	for name, typ := range mapping {
		s.fields[name] = newField(typ)
	}
	return s
}

func newField(typ FieldType) *field {
	return &field{typ: typ, postings: map[string][]Posting{}, positions: map[string][]uint32{}}
}

func (f *field) positionsOf(term string, p Posting) []uint32 {
	return f.positions[term][p.Start : p.Start+p.TF]
}

func (f *field) addText(doc uint32, terms []string) {
	for position, term := range terms {
		list, positions := f.postings[term], f.positions[term]
		if len(list) > 0 && list[len(list)-1].Doc == doc {
			list[len(list)-1].TF++
		} else {
			f.postings[term] = append(list, Posting{Doc: doc, TF: 1, Start: uint32(len(positions))})
		}
		f.positions[term] = append(positions, uint32(position))
	}
	f.lengths[doc] = uint32(len(terms))
}

func (f *field) removeTerm(doc uint32, term string) {
	list := f.postings[term]
	i, found := slices.BinarySearchFunc(list, doc, func(p Posting, d uint32) int { return cmp.Compare(p.Doc, d) })
	if !found {
		return
	}
	if len(list) == 1 {
		delete(f.postings, term)
		delete(f.positions, term)
		return
	}
	if f.typ == Text {
		removed := list[i]
		f.positions[term] = slices.Delete(f.positions[term], int(removed.Start), int(removed.Start+removed.TF))
		for j := i + 1; j < len(list); j++ {
			list[j].Start -= removed.TF
		}
	}
	f.postings[term] = slices.Delete(list, i, i+1)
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
		f.appendSlot()
	}
	for _, v := range values {
		f := s.fields[v.name]
		if f.typ == Number {
			f.setNumber(doc, v.number)
			continue
		}
		if f.typ == Text {
			f.addText(doc, v.terms)
		} else {
			term := v.terms[0]
			f.postings[term] = append(f.postings[term], Posting{Doc: doc, TF: 1})
			f.setKeyword(doc, term)
		}
		if len(v.terms) > 0 {
			f.docCount++
			f.totalLen += len(v.terms)
		}
	}
	return doc
}

func (s *segment) remove(doc uint32, values []fieldValue) {
	for _, v := range values {
		f := s.fields[v.name]
		if f.typ == Number {
			f.clearNumber(doc)
			continue
		}
		for _, term := range v.terms {
			f.removeTerm(doc, term)
		}
		if len(v.terms) > 0 {
			f.docCount--
			f.totalLen -= len(v.terms)
		}
		if f.typ == Text {
			f.lengths[doc] = 0
		} else {
			f.ords[doc] = 0
		}
	}
	s.docs[doc] = document{}
}
