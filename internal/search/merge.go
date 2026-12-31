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

func (sh *shard) startMerging() {
	go sh.mergeLoop()
	sh.wakeMerger()
}

func (sh *shard) wakeMerger() {
	select {
	case sh.wake <- struct{}{}:
	default:
	}
}

func (sh *shard) mergeLoop() {
	for {
		select {
		case <-sh.ctx.Done():
			return
		case <-sh.wake:
		}
		for {
			merged, err := sh.mergeInSlot(sh.pickSegments)
			if sh.ctx.Err() != nil {
				return
			}
			if err != nil {
				log.Printf("%s: merge: %v; retrying in %s", sh.dir, err, mergeRetryDelay)
				select {
				case <-sh.ctx.Done():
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

func (sh *shard) forceMerge() (int, error) {
	sh.writeMu.Lock()
	var err error
	if sh.readOnly {
		err = ErrReadOnly
	} else if !sh.wal.empty() {
		err = sh.flush()
	}
	sh.writeMu.Unlock()
	if err != nil {
		return 0, err
	}
	_, err = sh.mergeInSlot(func() []*segment {
		if len(sh.frozen) == 1 && sh.frozen[0].dead == 0 {
			return nil
		}
		return sh.frozen
	})
	if sh.ctx.Err() != nil {
		return 0, ErrReadOnly
	}
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	return len(sh.frozen), err
}

func (sh *shard) mergeInSlot(pick func() []*segment) (bool, error) {
	select {
	case <-sh.ctx.Done():
		return false, sh.ctx.Err()
	case sh.mergeSlots <- struct{}{}:
	}
	defer func() { <-sh.mergeSlots }()
	sh.mergeMu.Lock()
	defer sh.mergeMu.Unlock()
	return sh.merge(pick)
}

func (sh *shard) merge(pick func() []*segment) (bool, error) {
	job := sh.prepareMerge(pick)
	if job == nil {
		return false, nil
	}
	if err := sh.buildMerge(job); err != nil {
		return false, err
	}
	return true, sh.commitMerge(job)
}

func (sh *shard) pickSegments() []*segment {
	tiers := map[int][]*segment{}
	for _, s := range sh.frozen {
		if s.dead > 0 && s.dead*100 > maxDeadPercent*(s.dead+s.liveCount()) {
			return []*segment{s}
		}
		tier := sh.tier(s.size)
		tiers[tier] = append(tiers[tier], s)
		if len(tiers[tier]) == mergeFactor {
			return tiers[tier]
		}
	}
	return nil
}

func (sh *shard) tier(size int64) int {
	tier := 0
	for limit := max(sh.flushBytes/256, 1) * mergeFactor; size >= limit; limit *= mergeFactor {
		tier++
	}
	return tier
}

func (sh *shard) prepareMerge(pick func() []*segment) *mergeJob {
	sh.writeMu.Lock()
	defer sh.writeMu.Unlock()
	if sh.readOnly {
		return nil
	}
	segments := pick()
	if len(segments) == 0 {
		return nil
	}
	job := &mergeJob{file: sh.manifest.nextFile("seg")}
	for _, s := range segments {
		job.inputs = append(job.inputs, mergeInput{segment: s, docs: slices.Clone(s.docs)})
	}
	return job
}

func (sh *shard) buildMerge(job *mergeJob) error {
	out := newSegment(sh.mapping)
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
			if err := sh.ctx.Err(); err != nil {
				return err
			}
			target.appendRemapped(in.segment.fields[name], in.remap)
		}
		if target.typ == Keyword {
			target.buildOrdinals(len(out.docs))
		}
	}
	out.freeze(out.termLists())
	job.merged = out
	if len(out.docs) == 0 {
		return nil
	}
	data := encodeSegment(out)
	if err := sh.ctx.Err(); err != nil {
		return err
	}
	out.file = job.file
	out.size = int64(len(data))
	return replaceFile(filepath.Join(sh.dir, job.file), data)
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
		target, positions := f.postings[term], f.positions[term]
		before := len(target)
		for _, p := range list {
			if remap[p.Doc] == droppedDoc {
				continue
			}
			target = append(target, Posting{Doc: remap[p.Doc], TF: p.TF, Start: uint32(len(positions))})
			if f.typ == Text {
				positions = append(positions, from.positionsOf(term, p)...)
			}
		}
		if len(target) == before {
			continue
		}
		f.postings[term] = target
		if f.typ == Keyword {
			f.docCount += len(target) - before
			f.totalLen += len(target) - before
		} else {
			f.positions[term] = positions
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

func (sh *shard) commitMerge(job *mergeJob) error {
	sh.writeMu.Lock()
	defer sh.writeMu.Unlock()
	if sh.readOnly {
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
	for _, s := range sh.frozen {
		if !slices.ContainsFunc(job.inputs, func(in mergeInput) bool { return in.segment == s }) {
			frozen = append(frozen, s)
			continue
		}
		if !placed {
			frozen = append(frozen, job.merged)
			placed = true
		}
	}
	next := sh.manifest
	next.Segments = segmentEntries(frozen)
	if err := sh.commitManifest(next); err != nil {
		if !sh.readOnly {
			removeFile(filepath.Join(sh.dir, job.file))
		}
		return err
	}
	sh.manifest = next

	for start := 0; start < len(job.merged.docs); start += relocateBatch {
		sh.mu.Lock()
		for doc := start; doc < min(start+relocateBatch, len(job.merged.docs)); doc++ {
			if job.merged.live(uint32(doc)) {
				sh.ids[job.merged.docs[doc].id] = location{segment: job.merged, doc: uint32(doc)}
			}
		}
		sh.mu.Unlock()
	}
	sh.mu.Lock()
	sh.frozen = frozen
	sh.mu.Unlock()

	for _, in := range job.inputs {
		removeFile(filepath.Join(sh.dir, in.segment.file))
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

func (sh *shard) commitManifest(next manifest) error {
	if err := errors.Join(syncDir(sh.dir), writeManifest(sh.dir, next)); err != nil {
		return err
	}
	if err := syncDir(sh.dir); err != nil {
		sh.fail("sync directory", err)
		return err
	}
	return nil
}

func (sh *shard) stopMerging() {
	sh.cancel()
	sh.mergeMu.Lock()
	defer sh.mergeMu.Unlock()
}
