package search

import (
	"bufio"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const crashDirEnv = "GSEARCH_CRASH_TEST_DIR"

func reopen(t *testing.T, dir string) *shard {
	t.Helper()
	ix, err := openTestShard(dir, defaultFlushBytes)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ix.wal.file.Close() })
	return ix
}

func crash(ix *shard) string {
	ix.wal.file.Close()
	return ix.dir
}

func flush(t *testing.T, ix *shard) {
	t.Helper()
	if err := ix.flush(); err != nil {
		t.Fatal(err)
	}
}

func contents(ix *shard) map[string]string {
	all := map[string]string{}
	for id, at := range ix.ids {
		all[id] = string(at.segment.docs[at.doc].source)
	}
	return all
}

func copyDir(t *testing.T, from string) string {
	t.Helper()
	to := t.TempDir()
	if err := os.CopyFS(to, os.DirFS(from)); err != nil {
		t.Fatal(err)
	}
	return to
}

var comparedQueries = []string{
	`{"match":{"title":"red running"}}`,
	`{"match_phrase":{"title":"running shoes"}}`,
	`{"prefix":{"title":"r"}}`,
	`{"match_bool_prefix":{"title":"running sho"}}`,
	`{"match":{"title":{"query":"rde runing","fuzziness":"auto"}}}`,
	`{"match":{"brand":{"query":"Acmee","fuzziness":1}}}`,
	`{"term":{"brand":"Acme"}}`,
	`{"range":{"price":{"gte":20,"lt":300}}}`,
	`{"bool":{"must":{"match":{"title":"red"}},"should":{"term":{"brand":"Acme"}},"must_not":{"term":{"price":20}}}}`,
	`{"bool":{}}`,
}

func TestSegmentsScoreLikeOneIndex(t *testing.T) {
	t.Parallel()
	single := catalog(t)
	split := newTestIndex(t)
	for i, doc := range []string{
		`{"title":"red running shoes","brand":"Acme","price":50}`,
		`{"title":"blue running jacket","brand":"Acme","price":120}`,
		`{"title":"red wool hat","brand":"Globex","price":20}`,
		`{"title":"green tent","brand":"Globex","price":300}`,
	} {
		put(t, split, fmt.Sprint(i+1), doc)
		if i < 3 {
			flush(t, split)
		}
	}
	if len(split.frozen) != 3 {
		t.Fatalf("segments = %d", len(split.frozen))
	}
	reopened := reopen(t, crash(split))
	for _, query := range comparedQueries {
		want := searchFor(t, single, query)
		if got := searchFor(t, split, query); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: split = %+v, want %+v", query, got, want)
		}
		if got := searchFor(t, reopened, query); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: reopened = %+v, want %+v", query, got, want)
		}
	}
}

func TestUpdatesAndDeletesOfFlushedDocuments(t *testing.T) {
	t.Parallel()
	ix := catalog(t)
	flush(t, ix)
	put(t, ix, "1", `{"title":"yellow boots","brand":"Initech","price":70}`)
	if err := ix.Delete("3"); err != nil {
		t.Fatal(err)
	}
	check := func(stage string, ix *shard) {
		t.Helper()
		for query, want := range map[string][]string{
			`{"match":{"title":"red"}}`:            {},
			`{"match":{"title":"yellow"}}`:         {"1"},
			`{"term":{"brand":"Globex"}}`:          {"4"},
			`{"range":{"price":{"lte":100}}}`:      {"1"},
			`{"bool":{"must_not":{"bool":{}}}}`:    {},
			`{"bool":{"filter":{"bool":{}}}}`:      {"2", "4", "1"},
			`{"match":{"title":"running jacket"}}`: {"2"},
		} {
			if got := hitIDs(searchFor(t, ix, query)); !slices.Equal(got, want) {
				t.Errorf("%s: %s: ids = %v, want %v", stage, query, got, want)
			}
		}
		if _, err := ix.Get("3"); !errors.Is(err, ErrDocNotFound) {
			t.Errorf("%s: deleted document is back: %v", stage, err)
		}
	}
	check("before restart", ix)
	recovered := reopen(t, copyDir(t, ix.dir))
	check("replayed from WAL", recovered)
	flush(t, ix)
	check("after second flush", ix)
	check("loaded from manifest", reopen(t, crash(ix)))
}

func TestFlushWithOnlyDeletes(t *testing.T) {
	t.Parallel()
	ix := catalog(t)
	flush(t, ix)
	if err := ix.Delete("2"); err != nil {
		t.Fatal(err)
	}
	flush(t, ix)
	if len(ix.frozen) != 1 {
		t.Errorf("segments = %d, want 1", len(ix.frozen))
	}
	want := contents(ix)
	if got := contents(reopen(t, crash(ix))); !maps.Equal(got, want) || len(got) != 3 {
		t.Errorf("contents = %v, want %v", got, want)
	}
}

func TestWALCutAtEveryByte(t *testing.T) {
	t.Parallel()
	ix := newTestIndex(t)
	type state struct {
		size int64
		docs map[string]string
	}
	states := []state{{ix.wal.size, contents(ix)}}
	step := func() { states = append(states, state{ix.wal.size, contents(ix)}) }
	put(t, ix, "1", `{"title":"first"}`)
	step()
	put(t, ix, "2", `{"title":"second","price":2}`)
	step()
	put(t, ix, "1", `{"title":"first again"}`)
	step()
	if err := ix.Delete("2"); err != nil {
		t.Fatal(err)
	}
	step()
	name := ix.manifest.WAL
	dir := crash(ix)
	full, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	for cut := int(states[0].size); cut <= len(full); cut++ {
		want := states[0]
		for _, s := range states {
			if s.size <= int64(cut) {
				want = s
			}
		}
		for _, tail := range [][]byte{nil, make([]byte, 40)} {
			damaged := append(slices.Clone(full[:cut]), tail...)
			if err := os.WriteFile(filepath.Join(dir, name), damaged, 0o600); err != nil {
				t.Fatal(err)
			}
			recovered, err := openTestShard(dir, defaultFlushBytes)
			if err != nil {
				t.Fatalf("cut at %d: %v", cut, err)
			}
			if got := contents(recovered); !maps.Equal(got, want.docs) || recovered.wal.size != want.size {
				t.Fatalf("cut at %d with %d zero bytes: contents = %v, want %v", cut, len(tail), got, want.docs)
			}
			recovered.wal.file.Close()
		}
	}
}

func TestWritesContinueAfterTornTail(t *testing.T) {
	t.Parallel()
	ix := newTestIndex(t, `{"title":"kept"}`)
	path := filepath.Join(ix.dir, ix.manifest.WAL)
	dir := crash(ix)
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	file.Write([]byte{200, 0, 0, 0, 1, 2, 3, 4, 5, 6})
	file.Close()
	recovered := reopen(t, dir)
	put(t, recovered, "2", `{"title":"new"}`)
	want := map[string]string{"1": `{"title":"kept"}`, "2": `{"title":"new"}`}
	if got := contents(reopen(t, crash(recovered))); !maps.Equal(got, want) {
		t.Errorf("contents = %v, want %v", got, want)
	}
}

func TestInterruptedFlushLeavesOldStateIntact(t *testing.T) {
	t.Parallel()
	ix := catalog(t)
	want := contents(ix)
	before := copyDir(t, ix.dir)
	flush(t, ix)
	for _, name := range []string{"000002.seg", "000003.wal"} {
		data, err := os.ReadFile(filepath.Join(ix.dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(before, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(before, "manifest.json.tmp"), []byte("{"), 0o600)
	os.WriteFile(filepath.Join(before, "notes.txt"), []byte("not ours"), 0o600)
	if got := contents(reopen(t, before)); !maps.Equal(got, want) {
		t.Errorf("contents = %v, want %v", got, want)
	}
	entries, _ := os.ReadDir(before)
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	if !slices.Equal(names, []string{"000001.wal", "manifest.json", "notes.txt"}) {
		t.Errorf("files = %v", names)
	}
}

func TestFailedFlushKeepsAcceptingWrites(t *testing.T) {
	t.Parallel()
	ix := catalog(t)
	blocker := filepath.Join(ix.dir, "manifest.json.tmp")
	if err := os.Mkdir(blocker, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := ix.flush(); err == nil {
		t.Fatal("flush succeeded unexpectedly")
	}
	put(t, ix, "5", `{"title":"after failure"}`)
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	flush(t, ix)
	if got := contents(reopen(t, crash(ix))); len(got) != 5 {
		t.Errorf("contents = %v", got)
	}
}

func TestWALFailureMakesIndexReadOnly(t *testing.T) {
	t.Parallel()
	ix := catalog(t)
	ix.wal.file.Close()
	if _, _, err := ix.Put("9", []byte(`{"title":"lost"}`)); !errors.Is(err, ErrReadOnly) {
		t.Errorf("Put: err = %v", err)
	}
	if err := ix.Delete("1"); !errors.Is(err, ErrReadOnly) {
		t.Errorf("Delete: err = %v", err)
	}
	if got := searchFor(t, ix, `{"bool":{}}`); got.Total != 4 {
		t.Errorf("total = %d, want 4", got.Total)
	}
}

func TestCorruptSegmentIsRejected(t *testing.T) {
	t.Parallel()
	ix := catalog(t)
	flush(t, ix)
	path := filepath.Join(ix.dir, ix.frozen[0].file)
	dir := crash(ix)
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	flipped := slices.Clone(original)
	flipped[len(flipped)/2] ^= 1
	for _, data := range [][]byte{flipped, original[:len(original)-1], nil} {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := openTestShard(dir, defaultFlushBytes); !errors.Is(err, errCorrupt) {
			t.Errorf("err = %v", err)
		}
	}
}

func TestEngineReopen(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	e, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.CreateIndex("con", testMapping, 1); err != nil {
		t.Fatal(err)
	}
	ix, _ := e.Index("con")
	put(t, ix.shards[0], "1", `{"title":"kept"}`)
	if second, err := Open(dir); err == nil {
		second.Close()
		t.Error("a second engine opened the same data directory")
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ix.Put("2", []byte(`{}`)); !errors.Is(err, ErrReadOnly) {
		t.Errorf("Put after Close: err = %v", err)
	}
	if err := os.Mkdir(filepath.Join(dir, "index-unfinished"), 0o700); err != nil {
		t.Fatal(err)
	}
	e, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if ix, err = e.Index("con"); err != nil {
		t.Fatal(err)
	}
	if sh := ix.shards[0]; len(sh.frozen) != 1 || !sh.wal.empty() {
		t.Errorf("clean shutdown left %d segments and a WAL of %d bytes", len(sh.frozen), sh.wal.size)
	}
	if got := searchFor(t, ix.shards[0], `{"match":{"title":"kept"}}`); got.Total != 1 {
		t.Errorf("total = %d", got.Total)
	}
	if err := e.CreateIndex("unfinished", testMapping, 1); err != nil {
		t.Errorf("create over unfinished directory: %v", err)
	}
}

func TestKilledProcessKeepsAcknowledgedWrites(t *testing.T) {
	if dir := os.Getenv(crashDirEnv); dir != "" {
		writeUntilKilled(dir)
		return
	}
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "data")
	acknowledged := map[string]string{}
	merged := false
	for round := range 5 {
		child := exec.Command(os.Args[0], "-test.run=^TestKilledProcessKeepsAcknowledgedWrites$")
		child.Env = append(os.Environ(), crashDirEnv+"="+dir, fmt.Sprintf("GSEARCH_CRASH_TEST_ROUND=%d", round))
		output, err := child.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		child.Stderr = os.Stderr
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		lines := bufio.NewScanner(output)
		for count := 0; lines.Scan(); count++ {
			id, value, ok := strings.Cut(lines.Text(), "=")
			if !ok {
				t.Fatalf("child: %s", lines.Text())
			}
			acknowledged[id] = value
			if count == 100+round*37 {
				child.Process.Kill()
			}
		}
		child.Wait()

		e, err := open(dir, 512)
		if err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		ix, err := e.Index("crash")
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, sh := range ix.shards {
			sh.stopMerging()
			for _, s := range sh.frozen {
				merged = merged || len(s.docs) > 24
			}
			maps.Copy(got, contents(sh))
		}
		unacknowledgedDeletes := 0
		for id, want := range acknowledged {
			source, exists := got[id]
			switch {
			case want == "deleted":
				if exists {
					t.Errorf("round %d: deleted document %s is back", round, id)
				}
			case !exists && strings.HasPrefix(id, fmt.Sprintf("%d-", round)):
				unacknowledgedDeletes++
				acknowledged[id] = "deleted"
			case source != want:
				t.Errorf("round %d: %s = %q, want %q", round, id, source, want)
			}
		}
		if unacknowledgedDeletes > 1 {
			t.Errorf("round %d: %d acknowledged documents are missing, at most 1 delete can be in flight", round, unacknowledgedDeletes)
		}
		ix.abandon()
		e.lock.Close()
	}
	if !merged {
		t.Error("no segments were merged between the kills")
	}
}

func writeUntilKilled(dir string) {
	round := os.Getenv("GSEARCH_CRASH_TEST_ROUND")
	e, err := open(dir, 512)
	if err != nil {
		fmt.Println(err)
		return
	}
	ix, err := e.Index("crash")
	if errors.Is(err, ErrIndexNotFound) {
		if err = e.CreateIndex("crash", testMapping, 3); err == nil {
			ix, err = e.Index("crash")
		}
	}
	if err != nil {
		fmt.Println(err)
		return
	}
	for i := 0; ; i++ {
		id := fmt.Sprintf("%s-%d", round, i)
		source := fmt.Sprintf(`{"title":"doc %d","price":%d}`, i, i)
		if _, _, err := ix.Put(id, []byte(source)); err != nil {
			fmt.Println(err)
			return
		}
		fmt.Printf("%s=%s\n", id, source)
		if i%5 == 4 {
			victim := fmt.Sprintf("%s-%d", round, i-4)
			if err := ix.Delete(victim); err != nil {
				fmt.Println(err)
				return
			}
			fmt.Printf("%s=deleted\n", victim)
		}
	}
}
