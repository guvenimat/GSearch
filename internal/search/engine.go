package search

import (
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
)

var (
	ErrInvalid       = errors.New("invalid request")
	ErrIndexExists   = errors.New("index already exists")
	ErrIndexNotFound = errors.New("index not found")
	ErrDocNotFound   = errors.New("document not found")
	ErrReadOnly      = errors.New("index is read-only after a storage error or shutdown, see the server log")
)

const indexDirPrefix = "index-"

var indexName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,99}$`)

type Engine struct {
	dir        string
	lock       *os.File
	flushBytes int64
	limits     limits
	mu         sync.RWMutex
	indexes    map[string]*Index
}

type IndexInfo struct {
	Name    string
	Docs    int
	Shards  int
	Mapping map[string]FieldType
}

func Open(dir string) (*Engine, error) {
	return open(dir, defaultFlushBytes)
}

func open(dir string, flushBytes int64) (*Engine, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	lock, err := lockFile(filepath.Join(dir, "lock"))
	if err != nil {
		return nil, fmt.Errorf("lock data directory %s, is another server using it? %w", dir, err)
	}
	e := &Engine{dir: dir, lock: lock, flushBytes: flushBytes, limits: newLimits(), indexes: map[string]*Index{}}
	if err := e.load(); err != nil {
		for _, ix := range e.indexes {
			ix.abandon()
		}
		lock.Close()
		return nil, err
	}
	return e, nil
}

func (e *Engine) load() error {
	entries, err := os.ReadDir(e.dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name, ok := strings.CutPrefix(entry.Name(), indexDirPrefix)
		if !ok || !entry.IsDir() || !indexName.MatchString(name) {
			continue
		}
		dir := filepath.Join(e.dir, entry.Name())
		complete, err := isComplete(dir)
		if err != nil {
			return err
		}
		if !complete {
			log.Printf("skipping %s: index creation did not finish", entry.Name())
			continue
		}
		ix, err := openIndex(dir, e.flushBytes, e.limits)
		if err != nil {
			return fmt.Errorf("open index %q: %w", name, err)
		}
		e.indexes[name] = ix
		docs, segments := ix.counts()
		log.Printf("opened index %q: %d documents, %d shards, %d segments", name, docs, ix.Shards(), segments)
		ix.startMerging()
	}
	return nil
}

func (e *Engine) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	var err error
	for name, ix := range e.indexes {
		if closeErr := ix.close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close index %q: %w", name, closeErr))
		}
	}
	return errors.Join(err, e.lock.Close())
}

func (e *Engine) CreateIndex(name string, mapping map[string]FieldType, shards int) error {
	if !indexName.MatchString(name) {
		return fmt.Errorf("%w: index name %q must match %s", ErrInvalid, name, indexName)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.indexes[name]; ok {
		return fmt.Errorf("%w: %q", ErrIndexExists, name)
	}
	ix, err := createIndex(filepath.Join(e.dir, indexDirPrefix+name), mapping, shards, e.flushBytes, e.limits)
	if err != nil {
		return err
	}
	e.indexes[name] = ix
	ix.startMerging()
	return nil
}

func (e *Engine) Indexes() []IndexInfo {
	e.mu.RLock()
	defer e.mu.RUnlock()
	infos := make([]IndexInfo, 0, len(e.indexes))
	for _, name := range slices.Sorted(maps.Keys(e.indexes)) {
		ix := e.indexes[name]
		docs, _ := ix.counts()
		infos = append(infos, IndexInfo{Name: name, Docs: docs, Shards: ix.Shards(), Mapping: ix.mapping})
	}
	return infos
}

func (e *Engine) Index(name string) (*Index, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	ix, ok := e.indexes[name]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrIndexNotFound, name)
	}
	return ix, nil
}
