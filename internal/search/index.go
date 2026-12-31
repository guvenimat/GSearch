package search

import (
	"cmp"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sync"
)

const (
	MaxShards        = 64
	indexFile        = "index.json"
	indexFileVersion = 1
)

type Index struct {
	mapping map[string]FieldType
	shards  []*shard
	limits  limits
}

type indexSettings struct {
	Version int `json:"version"`
	Shards  int `json:"shards"`
}

type limits struct {
	search chan struct{}
	merge  chan struct{}
}

func newLimits() limits {
	processors := runtime.GOMAXPROCS(0)
	return limits{
		search: make(chan struct{}, processors),
		merge:  make(chan struct{}, max(1, processors/2)),
	}
}

func parallel(n int, task func(i int) error) []error {
	if n == 1 {
		return []error{task(0)}
	}
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { errs[i] = task(i) })
	}
	wg.Wait()
	return errs
}

func createIndex(dir string, mapping map[string]FieldType, shards int, flushBytes int64, limits limits) (*Index, error) {
	if err := validateMapping(mapping); err != nil {
		return nil, err
	}
	if shards < 1 || shards > MaxShards {
		return nil, fmt.Errorf("%w: shards must be between 1 and %d", ErrInvalid, MaxShards)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	errs := parallel(shards, func(i int) error { return createShard(shardDir(dir, i), mapping) })
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	data, err := json.Marshal(indexSettings{Version: indexFileVersion, Shards: shards})
	if err != nil {
		return nil, err
	}
	if err := replaceFile(filepath.Join(dir, indexFile), data); err != nil {
		return nil, err
	}
	if err := errors.Join(syncDir(dir), syncDir(filepath.Dir(dir))); err != nil {
		return nil, err
	}
	return openIndex(dir, flushBytes, limits)
}

func openIndex(dir string, flushBytes int64, limits limits) (*Index, error) {
	dirs, err := shardDirs(dir)
	if err != nil {
		return nil, err
	}
	ix := &Index{shards: make([]*shard, len(dirs)), limits: limits}
	errs := parallel(len(dirs), func(i int) error {
		sh, err := openShard(dirs[i], flushBytes)
		if err != nil {
			return fmt.Errorf("shard %d: %w", i, err)
		}
		sh.mergeSlots = limits.merge
		ix.shards[i] = sh
		return nil
	})
	if err := errors.Join(errs...); err != nil {
		ix.abandon()
		return nil, err
	}
	ix.mapping = ix.shards[0].mapping
	return ix, nil
}

func shardDir(dir string, i int) string {
	return filepath.Join(dir, fmt.Sprintf("shard-%d", i))
}

func shardDirs(dir string) ([]string, error) {
	data, err := os.ReadFile(filepath.Join(dir, indexFile))
	if errors.Is(err, fs.ErrNotExist) {
		return []string{dir}, nil
	}
	if err != nil {
		return nil, err
	}
	var settings indexSettings
	if err := json.Unmarshal(data, &settings); err != nil {
		return nil, fmt.Errorf("%w: %s: %v", errCorrupt, indexFile, err)
	}
	if settings.Version != indexFileVersion {
		return nil, fmt.Errorf("unsupported index version %d", settings.Version)
	}
	if settings.Shards < 1 || settings.Shards > MaxShards {
		return nil, fmt.Errorf("%w: %s has %d shards", errCorrupt, indexFile, settings.Shards)
	}
	dirs := make([]string, settings.Shards)
	for i := range dirs {
		dirs[i] = shardDir(dir, i)
	}
	return dirs, nil
}

func isComplete(dir string) (bool, error) {
	for _, name := range []string{indexFile, manifestFile} {
		_, err := os.Stat(filepath.Join(dir, name))
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return false, err
		}
	}
	return false, nil
}

func (ix *Index) route(id string) int {
	h := fnv.New32a()
	h.Write([]byte(id))
	return int(h.Sum32() % uint32(len(ix.shards)))
}

func (ix *Index) Shards() int {
	return len(ix.shards)
}

func (ix *Index) Put(id string, source []byte) (string, bool, error) {
	result := ix.PutMany([]Doc{{ID: id, Source: source}})[0]
	return result.ID, result.Created, result.Err
}

func (ix *Index) PutMany(docs []Doc) []PutResult {
	results := make([]PutResult, len(docs))
	routed := make([][]Doc, len(ix.shards))
	positions := make([][]int, len(ix.shards))
	for i, doc := range docs {
		if len(doc.ID) > maxIDLength {
			results[i] = PutResult{ID: doc.ID, Err: fmt.Errorf("%w: document id is longer than %d bytes", ErrInvalid, maxIDLength)}
			continue
		}
		if doc.ID == "" {
			doc.ID = rand.Text()
		}
		target := ix.route(doc.ID)
		routed[target] = append(routed[target], doc)
		positions[target] = append(positions[target], i)
	}
	parallel(len(ix.shards), func(s int) error {
		if len(routed[s]) == 0 {
			return nil
		}
		for i, result := range ix.shards[s].putMany(routed[s]) {
			position := positions[s][i]
			if result.Err != nil {
				result.ID = docs[position].ID
			}
			results[position] = result
		}
		return nil
	})
	return results
}

func (ix *Index) Get(id string) (json.RawMessage, error) {
	return ix.shards[ix.route(id)].get(id)
}

func (ix *Index) Delete(id string) error {
	return ix.shards[ix.route(id)].delete(id)
}

func (ix *Index) ForceMerge() (int, error) {
	segments := make([]int, len(ix.shards))
	errs := parallel(len(ix.shards), func(i int) (err error) {
		segments[i], err = ix.shards[i].forceMerge()
		return err
	})
	total := 0
	for _, n := range segments {
		total += n
	}
	return total, cmp.Or(errs...)
}

func (ix *Index) startMerging() {
	for _, sh := range ix.shards {
		sh.startMerging()
	}
}

func (ix *Index) close() error {
	errs := parallel(len(ix.shards), func(i int) error {
		if err := ix.shards[i].close(); err != nil {
			return fmt.Errorf("shard %d: %w", i, err)
		}
		return nil
	})
	return errors.Join(errs...)
}

func (ix *Index) abandon() {
	for _, sh := range ix.shards {
		if sh != nil {
			sh.stopMerging()
			sh.wal.file.Close()
		}
	}
}

func (ix *Index) counts() (docs, segments int) {
	for _, sh := range ix.shards {
		sh.mu.RLock()
		docs += len(sh.ids)
		segments += len(sh.frozen)
		sh.mu.RUnlock()
	}
	return docs, segments
}
