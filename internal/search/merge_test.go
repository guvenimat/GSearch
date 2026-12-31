package search

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"
)

func checkIDs(t *testing.T, ix *shard) {
	t.Helper()
	live := 0
	for _, s := range append(slices.Clone(ix.frozen), ix.active) {
		for doc, d := range s.docs {
			if d.source == nil {
				continue
			}
			live++
			if at := ix.ids[d.id]; at.segment != s || at.doc != uint32(doc) {
				t.Errorf("document %s is live but the id map points elsewhere", d.id)
			}
		}
	}
	if live != len(ix.ids) {
		t.Errorf("%d live documents, %d ids", live, len(ix.ids))
	}
}

func segmentFiles(t *testing.T, dir string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.seg*"))
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func fragmented(t *testing.T) *shard {
	ix := newTestIndex(t)
	for i, doc := range []string{
		`{"title":"old red text","brand":"Old","price":1}`,
		`{"title":"red red gone","brand":"Gone","price":2}`,
		`{"title":"red wool hat","brand":"Globex","price":20}`,
		`{"title":"green tent","brand":"Globex","price":300}`,
		`{"price":50}`,
	} {
		put(t, ix, fmt.Sprint(i+1), doc)
		flush(t, ix)
	}
	put(t, ix, "1", `{"title":"red running shoes","brand":"Acme","price":50}`)
	if err := ix.Delete("2"); err != nil {
		t.Fatal(err)
	}
	return ix
}

func TestForceMergeMatchesFreshIndex(t *testing.T) {
	t.Parallel()
	ix := fragmented(t)
	if n, err := ix.ForceMerge(); err != nil || n != 1 {
		t.Fatalf("segments = %d, err = %v", n, err)
	}
	fresh := newTestIndex(t)
	put(t, fresh, "3", `{"title":"red wool hat","brand":"Globex","price":20}`)
	put(t, fresh, "4", `{"title":"green tent","brand":"Globex","price":300}`)
	put(t, fresh, "5", `{"price":50}`)
	put(t, fresh, "1", `{"title":"red running shoes","brand":"Acme","price":50}`)
	if !bytes.Equal(encodeSegment(ix.frozen[0]), encodeSegment(fresh.active)) {
		t.Errorf("merged segment differs from a fresh index")
	}
	checkIDs(t, ix)
	if files := segmentFiles(t, ix.dir); len(files) != 1 {
		t.Errorf("files = %v", files)
	}
	reopened := reopen(t, crash(ix))
	for _, query := range append(comparedQueries, `{"term":{"brand":"Gone"}}`, `{"match":{"title":"old"}}`) {
		want := searchFor(t, fresh, query)
		if got := searchFor(t, ix, query); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: merged = %+v, want %+v", query, got, want)
		}
		if got := searchFor(t, reopened, query); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: reopened = %+v, want %+v", query, got, want)
		}
	}
}

func TestWritesDuringMergeSurvive(t *testing.T) {
	t.Parallel()
	ix := fragmented(t)
	flush(t, ix)
	job := ix.prepareMerge(func() []*segment { return ix.frozen })
	put(t, ix, "3", `{"title":"changed before build"}`)
	if err := ix.buildMerge(job); err != nil {
		t.Fatal(err)
	}
	if err := ix.Delete("4"); err != nil {
		t.Fatal(err)
	}
	put(t, ix, "6", `{"title":"added during merge"}`)
	flush(t, ix)
	put(t, ix, "5", `{"title":"changed after flush"}`)
	want := contents(ix)
	if err := ix.commitMerge(job); err != nil {
		t.Fatal(err)
	}
	if len(ix.frozen) != 2 || job.merged.dead != 3 {
		t.Errorf("segments = %d, dead in merged = %d", len(ix.frozen), job.merged.dead)
	}
	if len(want) != 4 || !maps.Equal(contents(ix), want) {
		t.Errorf("contents = %v, want %v", contents(ix), want)
	}
	checkIDs(t, ix)
	if got := searchFor(t, ix, `{"bool":{}}`); got.Total != 4 {
		t.Errorf("total = %d, want 4", got.Total)
	}
	if got := contents(reopen(t, crash(ix))); !maps.Equal(got, want) {
		t.Errorf("after restart = %v, want %v", got, want)
	}
}

func TestCrashAroundMergeCommit(t *testing.T) {
	t.Parallel()
	ix := fragmented(t)
	want := contents(ix)
	inputs := copyDir(t, ix.dir)
	job := ix.prepareMerge(func() []*segment { return ix.frozen })
	if err := ix.buildMerge(job); err != nil {
		t.Fatal(err)
	}
	beforeCommit := copyDir(t, ix.dir)
	if err := ix.commitMerge(job); err != nil {
		t.Fatal(err)
	}
	afterCommit := copyDir(t, ix.dir)
	for _, file := range segmentFiles(t, inputs) {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(afterCommit, filepath.Base(file)), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for dir, segments := range map[string]int{beforeCommit: 5, afterCommit: 1} {
		recovered := reopen(t, dir)
		if got := contents(recovered); !maps.Equal(got, want) {
			t.Errorf("contents = %v, want %v", got, want)
		}
		if files := segmentFiles(t, dir); len(files) != segments || len(recovered.frozen) != segments {
			t.Errorf("files = %v, segments = %d, want %d", files, len(recovered.frozen), segments)
		}
	}
}

func TestFailedMergeKeepsOldSegments(t *testing.T) {
	t.Parallel()
	ix := fragmented(t)
	want := contents(ix)
	job := ix.prepareMerge(func() []*segment { return ix.frozen })
	if err := ix.buildMerge(job); err != nil {
		t.Fatal(err)
	}
	blocker := filepath.Join(ix.dir, "manifest.json.tmp")
	if err := os.Mkdir(blocker, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := ix.commitMerge(job); err == nil {
		t.Fatal("commit succeeded unexpectedly")
	}
	os.Remove(blocker)
	if len(ix.frozen) != 5 || len(segmentFiles(t, ix.dir)) != 5 || !maps.Equal(contents(ix), want) {
		t.Errorf("segments = %d, files = %v", len(ix.frozen), segmentFiles(t, ix.dir))
	}
	checkIDs(t, ix)
	if n, err := ix.ForceMerge(); err != nil || n != 1 {
		t.Errorf("retry: segments = %d, err = %v", n, err)
	}
}

func TestPickSegments(t *testing.T) {
	t.Parallel()
	ix := &shard{flushBytes: 256 * 100}
	build := func(size int64, live, dead int) *segment {
		s := &segment{size: size, dead: dead, docs: make([]document, live+dead)}
		for i := range live {
			s.docs[i].source = []byte("{}")
		}
		return s
	}
	small := func() *segment { return build(100, 10, 0) }
	big := build(100_000, 10, 0)
	halfDead := build(100, 5, 5)
	a, b, c, d := small(), small(), small(), small()
	cases := []struct {
		name         string
		frozen, want []*segment
	}{
		{"nothing", nil, nil},
		{"too few of one size", []*segment{a, big, b, c}, nil},
		{"four of one size", []*segment{a, big, b, c, d}, []*segment{a, b, c, d}},
		{"many deletes", []*segment{a, halfDead}, []*segment{halfDead}},
		{"few deletes", []*segment{build(100, 7, 3)}, nil},
	}
	for _, c := range cases {
		ix.frozen = c.frozen
		if got := ix.pickSegments(); !slices.Equal(got, c.want) {
			t.Errorf("%s: picked %d segments, want %d", c.name, len(got), len(c.want))
		}
	}
}

func TestBackgroundMerge(t *testing.T) {
	t.Parallel()
	ix := newTestIndex(t)
	ix.startMerging()
	for i := range 4 {
		put(t, ix, fmt.Sprint(i), `{"title":"red"}`)
		ix.writeMu.Lock()
		err := ix.flush()
		ix.writeMu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
	}
	segments := func() int {
		ix.mu.RLock()
		defer ix.mu.RUnlock()
		return len(ix.frozen)
	}
	for deadline := time.Now().Add(10 * time.Second); segments() != 1; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("segments = %d, want 1", segments())
		}
	}
	if err := ix.close(); err != nil {
		t.Fatal(err)
	}
	if _, err := ix.ForceMerge(); !errors.Is(err, ErrReadOnly) {
		t.Errorf("ForceMerge after close: err = %v", err)
	}
}
