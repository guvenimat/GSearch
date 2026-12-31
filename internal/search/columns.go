package search

type column struct {
	values  []float64
	present []uint64
	terms   []string
	ords    []uint32
	ordOf   map[string]uint32
}

func (f *field) appendSlot() {
	switch f.typ {
	case Number:
		if len(f.values)%64 == 0 {
			f.present = append(f.present, 0)
		}
		f.values = append(f.values, 0)
	case Keyword:
		f.ords = append(f.ords, 0)
	}
}

func (f *field) number(doc uint32) (float64, bool) {
	return f.values[doc], f.present[doc/64]&(1<<(doc%64)) != 0
}

func (f *field) setNumber(doc uint32, value float64) {
	f.values[doc] = value
	f.present[doc/64] |= 1 << (doc % 64)
}

func (f *field) clearNumber(doc uint32) {
	f.values[doc] = 0
	f.present[doc/64] &^= 1 << (doc % 64)
}

func (f *field) keyword(doc uint32) (string, bool) {
	ord := f.ords[doc]
	if ord == 0 {
		return "", false
	}
	return f.terms[ord-1], true
}

func (f *field) setKeyword(doc uint32, term string) {
	ord, ok := f.ordOf[term]
	if !ok {
		f.terms = append(f.terms, term)
		ord = uint32(len(f.terms))
		if f.ordOf == nil {
			f.ordOf = map[string]uint32{}
		}
		f.ordOf[term] = ord
	}
	f.ords[doc] = ord
}

func (f *field) buildOrdinals(docs int) {
	f.ords = make([]uint32, docs)
	f.terms = make([]string, 0, len(f.postings))
	for term, list := range f.postings {
		f.terms = append(f.terms, term)
		for _, p := range list {
			f.ords[p.Doc] = uint32(len(f.terms))
		}
	}
}

func (s *segment) dropOrdinalLookup() {
	for _, f := range s.fields {
		f.ordOf = nil
	}
}
