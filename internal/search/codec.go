package search

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"maps"
	"math"
	"math/bits"
	"slices"
)

const (
	segmentMagic    = "GSSEG002"
	oldSegmentMagic = "GSSEG001"
)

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
		for _, term := range f.sortedTerms() {
			list := f.postings[term]
			out = appendBytes(out, term)
			out = binary.AppendUvarint(out, uint64(len(list)))
			previous := uint32(0)
			for _, p := range list {
				out = binary.AppendUvarint(out, uint64(p.Doc-previous))
				out = binary.AppendUvarint(out, uint64(p.TF))
				previous = p.Doc
				if f.typ != Text {
					continue
				}
				last := uint32(0)
				for _, position := range f.positionsOf(term, p) {
					out = binary.AppendUvarint(out, uint64(position-last))
					last = position
				}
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

func segmentReader(data []byte, magic string) (*reader, error) {
	if len(data) < len(magic)+4 || string(data[:len(magic)]) != magic {
		return nil, fmt.Errorf("%w: not a segment file", errCorrupt)
	}
	body := data[:len(data)-4]
	if crc32.ChecksumIEEE(body) != binary.LittleEndian.Uint32(data[len(body):]) {
		return nil, fmt.Errorf("%w: segment checksum mismatch", errCorrupt)
	}
	return &reader{data: body[len(magic):]}, nil
}

func isOldSegment(data []byte) bool {
	return bytes.HasPrefix(data, []byte(oldSegmentMagic))
}

func decodeOldDocuments(data []byte) ([]document, error) {
	r, err := segmentReader(data, oldSegmentMagic)
	if err != nil {
		return nil, err
	}
	docs := r.documents()
	if r.failed {
		return nil, fmt.Errorf("%w: malformed segment", errCorrupt)
	}
	return docs, nil
}

func decodeSegment(data []byte) (*segment, error) {
	r, err := segmentReader(data, segmentMagic)
	if err != nil {
		return nil, err
	}
	s := &segment{docs: r.documents(), fields: map[string]*field{}}
	for range r.count() {
		name := string(r.bytes())
		f := newField(FieldType(r.bytes()))
		f.docCount = int(r.uvarint())
		f.totalLen = int(r.uvarint())
		f.lengths = make([]uint32, r.count())
		for i := range f.lengths {
			f.lengths[i] = uint32(r.uvarint())
		}
		for range r.count() {
			term := string(r.bytes())
			list := make([]Posting, r.count())
			var positions []uint32
			if f.typ == Text {
				positions = make([]uint32, 0, len(list))
			}
			previous := uint32(0)
			for i := range list {
				previous += uint32(r.uvarint())
				list[i] = Posting{Doc: previous, TF: uint32(r.uvarint()), Start: uint32(len(positions))}
				if f.typ != Text {
					continue
				}
				last := uint32(0)
				for range list[i].TF {
					if r.failed {
						break
					}
					last += uint32(r.uvarint())
					positions = append(positions, last)
				}
			}
			f.postings[term] = list
			f.sorted = append(f.sorted, term)
			if f.typ == Text {
				f.positions[term] = positions
			}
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

func (r *reader) documents() []document {
	docs := make([]document, r.count())
	for i := range docs {
		docs[i].id = string(r.bytes())
		if source := r.bytes(); len(source) > 0 {
			docs[i].source = slices.Clone(source)
		}
	}
	return docs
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
