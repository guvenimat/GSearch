package search

import (
	"errors"
	"log"
	"math"
	"path/filepath"
	"slices"
	"time"
)

const (
	mergeFactor     = 4
	maxDeadPercent  = 30
	mergeRetryDelay = time.Minute
	relocateBatch   = 4096
	droppedDoc      = math.MaxUint32
)

type mergeInput struct {
	segment *segment
	docs    []document
	remap   []uint32
}

type mergeJob struct {
	inputs []mergeInput
	file   string
	merged *segment
}

func (ix *Index) startMerging() {
	go ix.mergeLoop()
	ix.wakeMerger()
}

func (ix *Index) wakeMerger() {
	select {
	case ix.wake <- struct{}{}:
	default:
	}
}

func (ix *Index) mergeLoop() {
	for {
		select {
		case <-ix.ctx.Done():
			return
		case <-ix.wake:
		}
		for {
			ix.mergeMu.Lock()
			merged, err := ix.merge(ix.pickSegments)
			ix.mergeMu.Unlock()
			if ix.ctx.Err() != nil {
				return
			}
			if err != nil {
				log.Printf("%s: merge: %v; retrying in %s", ix.dir, err, mergeRetryDelay)
				select {
				case <-ix.ctx.Done():
					return
				case <-time.After(mergeRetryDelay):
				}
				continue
			}
			if !merged {
				break
			}
		}
	}
}

func (ix *Index) ForceMerge() (int, error) {
	ix.mergeMu.Lock()
	defer ix.mergeMu.Unlock()
	ix.writeMu.Lock()
	var err error
	if ix.readOnly {
		err = ErrReadOnly
	} else if !ix.wal.empty() {
		err = ix.flush()
	}
	ix.writeMu.Unlock()
	if err != nil {
		return 0, err
	}
	_, err = ix.merge(func() []*segment {
		if len(ix.frozen) == 1 && ix.frozen[0].dead == 0 {
			return nil
		}
		return ix.frozen
	})
	if ix.ctx.Err() != nil {
		return 0, ErrReadOnly
	}
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	return len(ix.frozen), err
}

func (ix *Index) merge(pick func() []*segment) (bool, error) {
	job := ix.prepareMerge(pick)
	if job == nil {
		return false, nil
	}
	if err := ix.buildMerge(job); err != nil {
		return false, err
	}
	return true, ix.commitMerge(job)
}

func (ix *Index) pickSegments() []*segment {
	tiers := map[int][]*segment{}
	for _, s := range ix.frozen {
		if s.dead > 0 && s.dead*100 > maxDeadPercent*(s.dead+s.liveCount()) {
			return []*segment{s}
		}
		tier := ix.tier(s.size)
		tiers[tier] = append(tiers[tier], s)
		if len(tiers[tier]) == mergeFactor {
			return tiers[tier]
		}
	}
	return nil
}

func (ix *Index) tier(size int64) int {
	tier := 0
	for limit := max(ix.flushBytes/256, 1) * mergeFactor; size >= limit; limit *= mergeFactor {
		tier++
	}
	return tier
}

func (ix *Index) prepareMerge(pick func() []*segment) *mergeJob {
	ix.writeMu.Lock()
	defer ix.writeMu.Unlock()
	if ix.readOnly {
		return nil
	}
	segments := pick()
	if len(segments) == 0 {
		return nil
	}
	job := &mergeJob{file: ix.manifest.nextFile("seg")}
	for _, s := range segments {
		job.inputs = append(job.inputs, mergeInput{segment: s, docs: slices.Clone(s.docs)})
	}
	return job
}

func (ix *Index) buildMerge(job *mergeJob) error {
	out := newSegment(ix.mapping)
	for i := range job.inputs {
		in := &job.inputs[i]
		in.remap = make([]uint32, len(in.docs))
		for doc, d := range in.docs {
			in.remap[doc] = droppedDoc
			if d.source != nil {
				in.remap[doc] = uint32(len(out.docs))
				out.docs = append(out.docs, d)
			}
		}
	}
	for name, target := range out.fields {
		for _, in := range job.inputs {
			if err := ix.ctx.Err(); err != nil {
				return err
			}
			target.appendRemapped(in.segment.fields[name], in.remap)
		}
		if target.typ == Keyword {
			target.buildOrdinals(len(out.docs))
		}
	}
	job.merged = out
	if len(out.docs) == 0 {
		return nil
	}
	data := encodeSegment(out)
	if err := ix.ctx.Err(); err != nil {
		return err
	}
	out.file = job.file
	out.size = int64(len(data))
	return replaceFile(filepath.Join(ix.dir, job.file), data)
}

func (f *field) appendRemapped(from *field, remap []uint32) {
	for doc, length := range from.lengths {
		if remap[doc] == droppedDoc {
			continue
		}
		f.lengths = append(f.lengths, length)
		if length > 0 {
			f.docCount++
			f.totalLen += int(length)
		}
	}
	for term, list := range from.postings {
		target := f.postings[term]
		before := len(target)
		for _, p := range list {
			if remap[p.Doc] != droppedDoc {
				target = append(target, Posting{Doc: remap[p.Doc], TF: p.TF})
			}
		}
		if len(target) == before {
			continue
		}
		f.postings[term] = target
		if f.typ == Keyword {
			f.docCount += len(target) - before
			f.totalLen += len(target) - before
		}
	}
	for doc := range from.values {
		if remap[doc] == droppedDoc {
			continue
		}
		f.appendSlot()
		if value, ok := from.number(uint32(doc)); ok {
			f.setNumber(remap[doc], value)
		}
	}
}

func (ix *Index) commitMerge(job *mergeJob) error {
	ix.writeMu.Lock()
	defer ix.writeMu.Unlock()
	if ix.readOnly {
		return ErrReadOnly
	}
	for _, in := range job.inputs {
		for doc, target := range in.remap {
			if target != droppedDoc && !in.segment.live(uint32(doc)) {
				job.merged.kill(target)
			}
		}
	}

	var frozen []*segment
	placed := job.merged.liveCount() == 0
	for _, s := range ix.frozen {
		if !slices.ContainsFunc(job.inputs, func(in mergeInput) bool { return in.segment == s }) {
			frozen = append(frozen, s)
			continue
		}
		if !placed {
			frozen = append(frozen, job.merged)
			placed = true
		}
	}
	next := ix.manifest
	next.Segments = segmentEntries(frozen)
	if err := ix.commitManifest(next); err != nil {
		if !ix.readOnly {
			removeFile(filepath.Join(ix.dir, job.file))
		}
		return err
	}
	ix.manifest = next

	for start := 0; start < len(job.merged.docs); start += relocateBatch {
		ix.mu.Lock()
		for doc := start; doc < min(start+relocateBatch, len(job.merged.docs)); doc++ {
			if job.merged.live(uint32(doc)) {
				ix.ids[job.merged.docs[doc].id] = location{segment: job.merged, doc: uint32(doc)}
			}
		}
		ix.mu.Unlock()
	}
	ix.mu.Lock()
	ix.frozen = frozen
	ix.mu.Unlock()

	for _, in := range job.inputs {
		removeFile(filepath.Join(ix.dir, in.segment.file))
	}
	return nil
}

func segmentEntries(segments []*segment) []segmentEntry {
	entries := make([]segmentEntry, 0, len(segments))
	for _, s := range segments {
		entries = append(entries, segmentEntry{File: s.file, Dead: s.deadBits()})
	}
	return entries
}

func (ix *Index) commitManifest(next manifest) error {
	if err := errors.Join(syncDir(ix.dir), writeManifest(ix.dir, next)); err != nil {
		return err
	}
	if err := syncDir(ix.dir); err != nil {
		ix.fail("sync directory", err)
		return err
	}
	return nil
}

func (ix *Index) stopMerging() {
	ix.cancel()
	ix.mergeMu.Lock()
	defer ix.mergeMu.Unlock()
}
