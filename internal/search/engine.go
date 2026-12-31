package search

import (
	"errors"
	"fmt"
	"regexp"
	"sync"
)

var (
	ErrInvalid       = errors.New("invalid request")
	ErrIndexExists   = errors.New("index already exists")
	ErrIndexNotFound = errors.New("index not found")
	ErrDocNotFound   = errors.New("document not found")
)

var indexName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,99}$`)

type Engine struct {
	mu      sync.RWMutex
	indexes map[string]*Index
}

func NewEngine() *Engine {
	return &Engine{indexes: map[string]*Index{}}
}

func (e *Engine) CreateIndex(name string, mapping map[string]FieldType) error {
	if !indexName.MatchString(name) {
		return fmt.Errorf("%w: index name %q must match %s", ErrInvalid, name, indexName)
	}
	ix, err := newIndex(mapping, StandardAnalyzer{})
	if err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.indexes[name]; ok {
		return fmt.Errorf("%w: %q", ErrIndexExists, name)
	}
	e.indexes[name] = ix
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
