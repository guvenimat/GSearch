package search

import (
	"bytes"
	"context"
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

type shard struct {
	analyzer   Analyzer
	dir        string
	mapping    map[string]FieldType
	flushBytes int64

	ctx        context.Context
	cancel     context.CancelFunc
	wake       chan struct{}
	mergeMu    sync.Mutex
	mergeSlots chan struct{}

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

func createShard(dir string, mapping map[string]FieldType) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	m := manifest{Version: manifestVersion, Mapping: mapping}
	m.WAL = m.nextFile("wal")
	w, err := createWAL(filepath.Join(dir, m.WAL))
	if err != nil {
		return err
	}
	return errors.Join(w.file.Close(), writeManifest(dir, m), syncDir(dir))
}

func openShard(dir string, flushBytes int64) (*shard, error) {
	m, err := readManifest(dir)
	if err != nil {
		return nil, err
	}
	if err := removeOrphans(dir, m); err != nil {
		return nil, err
	}
	sh := &shard{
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
	sh.ctx, sh.cancel = context.WithCancel(context.Background())
	for _, entry := range m.Segments {
		s, err := sh.loadSegment(entry.File)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", entry.File, err)
		}
		s.applyDeadBits(entry.Dead)
		for doc := range s.docs {
			if s.live(uint32(doc)) {
				sh.ids[s.docs[doc].id] = location{segment: s, doc: uint32(doc)}
			}
		}
		sh.frozen = append(sh.frozen, s)
	}
	w, ops, dropped, err := openWAL(filepath.Join(dir, m.WAL))
	if err != nil {
		return nil, err
	}
	if dropped > 0 {
		log.Printf("%s: dropped %d bytes of incomplete data at the end of the WAL", dir, dropped)
	}
	sh.wal = w
	for _, op := range ops {
		if op.kind == opDelete {
			sh.applyDelete(op.id)
			continue
		}
		values, err := sh.parse(op.source)
		if err != nil {
			w.file.Close()
			return nil, fmt.Errorf("replay document %q: %w", op.id, err)
		}
		sh.applyPut(op.id, bytes.Clone(op.source), values)
	}
	return sh, nil
}

func (sh *shard) loadSegment(file string) (*segment, error) {
	path := filepath.Join(sh.dir, file)
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var s *segment
	if isOldSegment(data) {
		if s, err = sh.reindexSegment(data); err != nil {
			return nil, err
		}
		data = encodeSegment(s)
		if err := replaceFile(path, data); err != nil {
			return nil, fmt.Errorf("upgrade segment: %w", err)
		}
		log.Printf("%s: upgraded to the current segment format", path)
	} else if s, err = decodeSegment(data); err != nil {
		return nil, err
	}
	s.file = file
	s.size = int64(len(data))
	return s, nil
}

func (sh *shard) reindexSegment(data []byte) (*segment, error) {
	docs, err := decodeOldDocuments(data)
	if err != nil {
		return nil, err
	}
	s := newSegment(sh.mapping)
	for _, d := range docs {
		var values []fieldValue
		if d.source != nil {
			if values, err = sh.parse(d.source); err != nil {
				return nil, fmt.Errorf("reindex document %q: %w", d.id, err)
			}
		}
		s.add(d.id, d.source, values)
	}
	s.freeze(s.termLists())
	return s, nil
}

func (sh *shard) putMany(docs []Doc) []PutResult {
	results := make([]PutResult, len(docs))
	parsed := make([][]fieldValue, len(docs))
	ops := make([]operation, 0, len(docs))
	for i, doc := range docs {
		results[i].ID = doc.ID
		if parsed[i], results[i].Err = sh.parse(doc.Source); results[i].Err == nil {
			ops = append(ops, operation{kind: opPut, id: doc.ID, source: doc.Source})
		}
	}
	if len(ops) == 0 {
		return results
	}

	sh.writeMu.Lock()
	defer sh.writeMu.Unlock()
	err := sh.log(ops)
	for i, doc := range docs {
		if results[i].Err != nil {
			continue
		}
		if err != nil {
			results[i].Err = err
			continue
		}
		results[i].Created = sh.applyPut(doc.ID, bytes.Clone(doc.Source), parsed[i])
	}
	if err == nil {
		sh.flushIfFull()
	}
	return results
}

func (sh *shard) get(id string) (json.RawMessage, error) {
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	at, ok := sh.ids[id]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrDocNotFound, id)
	}
	return at.segment.docs[at.doc].source, nil
}

func (sh *shard) delete(id string) error {
	sh.writeMu.Lock()
	defer sh.writeMu.Unlock()
	if _, ok := sh.ids[id]; !ok {
		return fmt.Errorf("%w: %q", ErrDocNotFound, id)
	}
	if err := sh.log([]operation{{kind: opDelete, id: id}}); err != nil {
		return err
	}
	sh.applyDelete(id)
	sh.flushIfFull()
	return nil
}

func (sh *shard) close() error {
	sh.stopMerging()
	sh.writeMu.Lock()
	defer sh.writeMu.Unlock()
	var err error
	if !sh.readOnly && !sh.wal.empty() {
		err = sh.flush()
	}
	sh.readOnly = true
	return errors.Join(err, sh.wal.file.Close())
}

func (sh *shard) log(ops []operation) error {
	if sh.readOnly {
		return ErrReadOnly
	}
	if err := sh.wal.append(ops); err != nil {
		sh.fail("write WAL", err)
		return ErrReadOnly
	}
	return nil
}

func (sh *shard) fail(action string, err error) {
	log.Printf("%s: %s: %v; index is now read-only", sh.dir, action, err)
	sh.readOnly = true
}

func (sh *shard) applyPut(id string, source json.RawMessage, values []fieldValue) bool {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	replaced := sh.drop(id)
	sh.ids[id] = location{segment: sh.active, doc: sh.active.add(id, source, values)}
	return !replaced
}

func (sh *shard) applyDelete(id string) {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	sh.drop(id)
}

func (sh *shard) drop(id string) bool {
	at, ok := sh.ids[id]
	if !ok {
		return false
	}
	if at.segment == sh.active {
		values, err := sh.parse(at.segment.docs[at.doc].source)
		if err != nil {
			panic(fmt.Sprintf("stored document %q no longer parses: %v", id, err))
		}
		at.segment.remove(at.doc, values)
	} else {
		at.segment.kill(at.doc)
		sh.wakeMerger()
	}
	delete(sh.ids, id)
	return true
}

func (sh *shard) flushIfFull() {
	if sh.wal.size < sh.flushAt || sh.readOnly {
		return
	}
	if err := sh.flush(); err != nil {
		log.Printf("%s: flush: %v; keeping the current WAL", sh.dir, err)
		sh.flushAt = sh.wal.size + sh.flushBytes
	}
}

func (sh *shard) flush() error {
	next := sh.manifest
	next.Segments = segmentEntries(sh.frozen)
	frozen := sh.frozen
	if sh.active.liveCount() > 0 {
		file := next.nextFile("seg")
		data := encodeSegment(sh.active)
		if err := replaceFile(filepath.Join(sh.dir, file), data); err != nil {
			return err
		}
		sh.active.file = file
		sh.active.size = int64(len(data))
		next.Segments = append(next.Segments, segmentEntry{File: file})
		frozen = append(slices.Clone(frozen), sh.active)
	}
	next.WAL = next.nextFile("wal")
	w, err := createWAL(filepath.Join(sh.dir, next.WAL))
	if err != nil {
		return err
	}
	if err := sh.commitManifest(next); err != nil {
		w.file.Close()
		return err
	}

	terms := sh.active.termLists()
	old, oldFile := sh.wal, sh.manifest.WAL
	sh.wal, sh.manifest, sh.flushAt = w, next, sh.flushBytes
	sh.mu.Lock()
	sh.active.freeze(terms)
	sh.frozen = frozen
	sh.active = newSegment(sh.mapping)
	sh.mu.Unlock()
	old.file.Close()
	removeFile(filepath.Join(sh.dir, oldFile))
	sh.wakeMerger()
	return nil
}

func (sh *shard) parse(source []byte) ([]fieldValue, error) {
	var raw map[string]any
	if err := json.Unmarshal(source, &raw); err != nil {
		return nil, fmt.Errorf("%w: document must be a valid JSON object: %v", ErrInvalid, err)
	}
	if raw == nil {
		return nil, fmt.Errorf("%w: document must be a JSON object", ErrInvalid)
	}
	values := make([]fieldValue, 0, len(raw))
	for name, value := range raw {
		typ, ok := sh.mapping[name]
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
			if typ == Keyword {
				fv.terms = []string{s}
			} else {
				tokens := sh.analyzer.Analyze(s)
				fv.terms = make([]string, len(tokens))
				for i, token := range tokens {
					fv.terms[i] = token.Term
				}
			}
		}
		values = append(values, fv)
	}
	return values, nil
}
