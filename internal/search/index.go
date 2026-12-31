package search

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sync"
)

type FieldType string

const (
	Text    FieldType = "text"
	Keyword FieldType = "keyword"
	Number  FieldType = "number"
)

const (
	maxIDLength       = 512
	defaultFlushBytes = 16 << 20
)

type location struct {
	segment *segment
	doc     uint32
}

type Index struct {
	analyzer   Analyzer
	dir        string
	mapping    map[string]FieldType
	flushBytes int64

	ctx     context.Context
	cancel  context.CancelFunc
	wake    chan struct{}
	mergeMu sync.Mutex

	writeMu  sync.Mutex
	manifest manifest
	wal      *wal
	flushAt  int64
	readOnly bool

	mu     sync.RWMutex
	frozen []*segment
	active *segment
	ids    map[string]location
}

type Doc struct {
	ID     string
	Source []byte
}

type PutResult struct {
	ID      string
	Created bool
	Err     error
}

func validateMapping(mapping map[string]FieldType) error {
	if len(mapping) == 0 {
		return fmt.Errorf("%w: mapping must define at least one field", ErrInvalid)
	}
	for name, typ := range mapping {
		if name == "" {
			return fmt.Errorf("%w: field name must not be empty", ErrInvalid)
		}
		switch typ {
		case Text, Keyword, Number:
		default:
			return fmt.Errorf("%w: field %q has unknown type %q, expected text, keyword or number", ErrInvalid, name, typ)
		}
	}
	return nil
}

func createIndex(dir string, mapping map[string]FieldType, flushBytes int64) (*Index, error) {
	if err := validateMapping(mapping); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	m := manifest{Version: manifestVersion, Mapping: mapping}
	m.WAL = m.nextFile("wal")
	w, err := createWAL(filepath.Join(dir, m.WAL))
	if err != nil {
		return nil, err
	}
	err = writeManifest(dir, m)
	if err == nil {
		err = errors.Join(syncDir(dir), syncDir(filepath.Dir(dir)))
	}
	if err = errors.Join(err, w.file.Close()); err != nil {
		return nil, err
	}
	return openIndex(dir, flushBytes)
}

func openIndex(dir string, flushBytes int64) (*Index, error) {
	m, err := readManifest(dir)
	if err != nil {
		return nil, err
	}
	if err := removeOrphans(dir, m); err != nil {
		return nil, err
	}
	ix := &Index{
		analyzer:   StandardAnalyzer{},
		dir:        dir,
		mapping:    m.Mapping,
		flushBytes: flushBytes,
		flushAt:    flushBytes,
		manifest:   m,
		active:     newSegment(m.Mapping),
		ids:        map[string]location{},
		wake:       make(chan struct{}, 1),
	}
	ix.ctx, ix.cancel = context.WithCancel(context.Background())
	for _, entry := range m.Segments {
		data, err := os.ReadFile(filepath.Join(dir, entry.File))
		if err != nil {
			return nil, err
		}
		s, err := decodeSegment(data)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", entry.File, err)
		}
		s.file = entry.File
		s.size = int64(len(data))
		s.applyDeadBits(entry.Dead)
		for doc := range s.docs {
			if s.live(uint32(doc)) {
				ix.ids[s.docs[doc].id] = location{segment: s, doc: uint32(doc)}
			}
		}
		ix.frozen = append(ix.frozen, s)
	}
	w, ops, dropped, err := openWAL(filepath.Join(dir, m.WAL))
	if err != nil {
		return nil, err
	}
	if dropped > 0 {
		log.Printf("%s: dropped %d bytes of incomplete data at the end of the WAL", dir, dropped)
	}
	ix.wal = w
	for _, op := range ops {
		if op.kind == opDelete {
			ix.applyDelete(op.id)
			continue
		}
		values, err := ix.parse(op.source)
		if err != nil {
			w.file.Close()
			return nil, fmt.Errorf("replay document %q: %w", op.id, err)
		}
		ix.applyPut(op.id, bytes.Clone(op.source), values)
	}
	return ix, nil
}

func (ix *Index) Put(id string, source []byte) (string, bool, error) {
	results, err := ix.PutMany([]Doc{{ID: id, Source: source}})
	if err != nil {
		return "", false, err
	}
	return results[0].ID, results[0].Created, results[0].Err
}

func (ix *Index) PutMany(docs []Doc) ([]PutResult, error) {
	results := make([]PutResult, len(docs))
	parsed := make([][]fieldValue, len(docs))
	ops := make([]operation, 0, len(docs))
	for i, doc := range docs {
		results[i].ID = doc.ID
		if len(doc.ID) > maxIDLength {
			results[i].Err = fmt.Errorf("%w: document id is longer than %d bytes", ErrInvalid, maxIDLength)
			continue
		}
		if parsed[i], results[i].Err = ix.parse(doc.Source); results[i].Err != nil {
			continue
		}
		if doc.ID == "" {
			results[i].ID = rand.Text()
		}
		ops = append(ops, operation{kind: opPut, id: results[i].ID, source: doc.Source})
	}
	if len(ops) == 0 {
		return results, nil
	}

	ix.writeMu.Lock()
	defer ix.writeMu.Unlock()
	if err := ix.log(ops); err != nil {
		return nil, err
	}
	for i, doc := range docs {
		if results[i].Err == nil {
			results[i].Created = ix.applyPut(results[i].ID, bytes.Clone(doc.Source), parsed[i])
		}
	}
	ix.flushIfFull()
	return results, nil
}

func (ix *Index) Get(id string) (json.RawMessage, error) {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	at, ok := ix.ids[id]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrDocNotFound, id)
	}
	return at.segment.docs[at.doc].source, nil
}

func (ix *Index) Delete(id string) error {
	ix.writeMu.Lock()
	defer ix.writeMu.Unlock()
	if _, ok := ix.ids[id]; !ok {
		return fmt.Errorf("%w: %q", ErrDocNotFound, id)
	}
	if err := ix.log([]operation{{kind: opDelete, id: id}}); err != nil {
		return err
	}
	ix.applyDelete(id)
	ix.flushIfFull()
	return nil
}

func (ix *Index) close() error {
	ix.stopMerging()
	ix.writeMu.Lock()
	defer ix.writeMu.Unlock()
	var err error
	if !ix.readOnly && !ix.wal.empty() {
		err = ix.flush()
	}
	ix.readOnly = true
	return errors.Join(err, ix.wal.file.Close())
}

func (ix *Index) log(ops []operation) error {
	if ix.readOnly {
		return ErrReadOnly
	}
	if err := ix.wal.append(ops); err != nil {
		ix.fail("write WAL", err)
		return ErrReadOnly
	}
	return nil
}

func (ix *Index) fail(action string, err error) {
	log.Printf("%s: %s: %v; index is now read-only", ix.dir, action, err)
	ix.readOnly = true
}

func (ix *Index) applyPut(id string, source json.RawMessage, values []fieldValue) bool {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	replaced := ix.drop(id)
	ix.ids[id] = location{segment: ix.active, doc: ix.active.add(id, source, values)}
	return !replaced
}

func (ix *Index) applyDelete(id string) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	ix.drop(id)
}

func (ix *Index) drop(id string) bool {
	at, ok := ix.ids[id]
	if !ok {
		return false
	}
	if at.segment == ix.active {
		values, err := ix.parse(at.segment.docs[at.doc].source)
		if err != nil {
			panic(fmt.Sprintf("stored document %q no longer parses: %v", id, err))
		}
		at.segment.remove(at.doc, values)
	} else {
		at.segment.kill(at.doc)
		ix.wakeMerger()
	}
	delete(ix.ids, id)
	return true
}

func (ix *Index) flushIfFull() {
	if ix.wal.size < ix.flushAt || ix.readOnly {
		return
	}
	if err := ix.flush(); err != nil {
		log.Printf("%s: flush: %v; keeping the current WAL", ix.dir, err)
		ix.flushAt = ix.wal.size + ix.flushBytes
	}
}

func (ix *Index) flush() error {
	next := ix.manifest
	next.Segments = segmentEntries(ix.frozen)
	frozen := ix.frozen
	if ix.active.liveCount() > 0 {
		file := next.nextFile("seg")
		data := encodeSegment(ix.active)
		if err := replaceFile(filepath.Join(ix.dir, file), data); err != nil {
			return err
		}
		ix.active.file = file
		ix.active.size = int64(len(data))
		next.Segments = append(next.Segments, segmentEntry{File: file})
		frozen = append(slices.Clone(frozen), ix.active)
	}
	next.WAL = next.nextFile("wal")
	w, err := createWAL(filepath.Join(ix.dir, next.WAL))
	if err != nil {
		return err
	}
	if err := ix.commitManifest(next); err != nil {
		w.file.Close()
		return err
	}

	old, oldFile := ix.wal, ix.manifest.WAL
	ix.wal, ix.manifest, ix.flushAt = w, next, ix.flushBytes
	ix.mu.Lock()
	for _, f := range ix.active.fields {
		f.ordOf = nil
	}
	ix.frozen = frozen
	ix.active = newSegment(ix.mapping)
	ix.mu.Unlock()
	old.file.Close()
	removeFile(filepath.Join(ix.dir, oldFile))
	ix.wakeMerger()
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
		typ, ok := ix.mapping[name]
		if !ok {
			return nil, fmt.Errorf("%w: field %q is not in the mapping", ErrInvalid, name)
		}
		if value == nil {
			continue
		}
		fv := fieldValue{name: name}
		if typ == Number {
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
			if typ == Text {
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
