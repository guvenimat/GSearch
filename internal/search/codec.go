package search

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"maps"
	"math"
	"math/bits"
	"slices"
)

const segmentMagic = "GSSEG001"

var errCorrupt = errors.New("corrupt data")

func appendBytes[T ~string | ~[]byte](out []byte, value T) []byte {
	out = binary.AppendUvarint(out, uint64(len(value)))
	return append(out, value...)
}

func encodeSegment(s *segment) []byte {
	out := []byte(segmentMagic)
	out = binary.AppendUvarint(out, uint64(len(s.docs)))
	for _, d := range s.docs {
		out = appendBytes(out, d.id)
		out = appendBytes(out, d.source)
	}
	out = binary.AppendUvarint(out, uint64(len(s.fields)))
	for _, name := range slices.Sorted(maps.Keys(s.fields)) {
		f := s.fields[name]
		out = appendBytes(out, name)
		out = appendBytes(out, string(f.typ))
		out = binary.AppendUvarint(out, uint64(f.docCount))
		out = binary.AppendUvarint(out, uint64(f.totalLen))
		out = binary.AppendUvarint(out, uint64(len(f.lengths)))
		for _, n := range f.lengths {
			out = binary.AppendUvarint(out, uint64(n))
		}
		out = binary.AppendUvarint(out, uint64(len(f.postings)))
		for _, term := range slices.Sorted(maps.Keys(f.postings)) {
			list := f.postings[term]
			out = appendBytes(out, term)
			out = binary.AppendUvarint(out, uint64(len(list)))
			previous := uint32(0)
			for _, p := range list {
				out = binary.AppendUvarint(out, uint64(p.Doc-previous))
				out = binary.AppendUvarint(out, uint64(p.TF))
				previous = p.Doc
			}
		}
		count := 0
		for _, word := range f.present {
			count += bits.OnesCount64(word)
		}
		out = binary.AppendUvarint(out, uint64(count))
		previous := 0
		for doc := range f.values {
			if value, ok := f.number(uint32(doc)); ok {
				out = binary.AppendUvarint(out, uint64(doc-previous))
				out = binary.LittleEndian.AppendUint64(out, math.Float64bits(value))
				previous = doc
			}
		}
	}
	return binary.LittleEndian.AppendUint32(out, crc32.ChecksumIEEE(out))
}

func decodeSegment(data []byte) (*segment, error) {
	if len(data) < len(segmentMagic)+4 || string(data[:len(segmentMagic)]) != segmentMagic {
		return nil, fmt.Errorf("%w: not a segment file", errCorrupt)
	}
	body := data[:len(data)-4]
	if crc32.ChecksumIEEE(body) != binary.LittleEndian.Uint32(data[len(body):]) {
		return nil, fmt.Errorf("%w: segment checksum mismatch", errCorrupt)
	}
	r := &reader{data: body[len(segmentMagic):]}
	s := &segment{fields: map[string]*field{}}
	s.docs = make([]document, r.count())
	for i := range s.docs {
		s.docs[i].id = string(r.bytes())
		if source := r.bytes(); len(source) > 0 {
			s.docs[i].source = slices.Clone(source)
		}
	}
	for range r.count() {
		name := string(r.bytes())
		f := &field{typ: FieldType(r.bytes()), postings: map[string][]Posting{}}
		f.docCount = int(r.uvarint())
		f.totalLen = int(r.uvarint())
		f.lengths = make([]uint32, r.count())
		for i := range f.lengths {
			f.lengths[i] = uint32(r.uvarint())
		}
		for range r.count() {
			term := string(r.bytes())
			list := make([]Posting, r.count())
			previous := uint32(0)
			for i := range list {
				previous += uint32(r.uvarint())
				list[i] = Posting{Doc: previous, TF: uint32(r.uvarint())}
			}
			f.postings[term] = list
		}
		if f.typ == Number {
			f.values = make([]float64, len(s.docs))
			f.present = make([]uint64, (len(s.docs)+63)/64)
		}
		doc := uint64(0)
		for range r.count() {
			doc += r.uvarint()
			value := r.float()
			if doc >= uint64(len(f.values)) {
				r.fail()
				break
			}
			f.setNumber(uint32(doc), value)
		}
		if f.typ == Keyword && !r.failed {
			f.buildOrdinals(len(s.docs))
		}
		s.fields[name] = f
	}
	if r.failed || len(r.data) != 0 {
		return nil, fmt.Errorf("%w: malformed segment", errCorrupt)
	}
	return s, nil
}

type reader struct {
	data   []byte
	failed bool
}

func (r *reader) uvarint() uint64 {
	value, n := binary.Uvarint(r.data)
	if n <= 0 {
		r.fail()
		return 0
	}
	r.data = r.data[n:]
	return value
}

func (r *reader) count() int {
	n := r.uvarint()
	if n > uint64(len(r.data)) {
		r.fail()
		return 0
	}
	return int(n)
}

func (r *reader) bytes() []byte {
	n := r.count()
	value := r.data[:n]
	r.data = r.data[n:]
	return value
}

func (r *reader) float() float64 {
	if len(r.data) < 8 {
		r.fail()
		return 0
	}
	value := math.Float64frombits(binary.LittleEndian.Uint64(r.data))
	r.data = r.data[8:]
	return value
}

func (r *reader) fail() {
	r.failed = true
	r.data = nil
}
