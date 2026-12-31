package search

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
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
	mu         sync.RWMutex
	indexes    map[string]*Index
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
	e := &Engine{dir: dir, lock: lock, flushBytes: flushBytes, indexes: map[string]*Index{}}
	if err := e.load(); err != nil {
		for _, ix := range e.indexes {
			ix.stopMerging()
			ix.wal.file.Close()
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
		ix, err := openIndex(filepath.Join(e.dir, entry.Name()), e.flushBytes)
		if errors.Is(err, fs.ErrNotExist) && !manifestExists(filepath.Join(e.dir, entry.Name())) {
			log.Printf("skipping %s: it has no manifest, index creation did not finish", entry.Name())
			continue
		}
		if err != nil {
			return fmt.Errorf("open index %q: %w", name, err)
		}
		e.indexes[name] = ix
		log.Printf("opened index %q: %d documents, %d segments", name, len(ix.ids), len(ix.frozen))
		ix.startMerging()
	}
	return nil
}

func manifestExists(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, manifestFile))
	return !errors.Is(err, fs.ErrNotExist)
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

func (e *Engine) CreateIndex(name string, mapping map[string]FieldType) error {
	if !indexName.MatchString(name) {
		return fmt.Errorf("%w: index name %q must match %s", ErrInvalid, name, indexName)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.indexes[name]; ok {
		return fmt.Errorf("%w: %q", ErrIndexExists, name)
	}
	ix, err := createIndex(filepath.Join(e.dir, indexDirPrefix+name), mapping, e.flushBytes)
	if err != nil {
		return err
	}
	e.indexes[name] = ix
	ix.startMerging()
	return nil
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
