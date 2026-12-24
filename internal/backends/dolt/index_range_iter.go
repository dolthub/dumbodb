// Copyright 2026 Dolthub, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package dolt

import (
	"bytes"
	"context"
	"slices"
	"strings"

	"github.com/dolthub/dolt/go/store/prolly"
	"github.com/dolthub/dolt/go/store/prolly/tree"

	"github.com/dolthub/dumbodb/internal/backends"
	idxpkg "github.com/dolthub/dumbodb/internal/index"
	"github.com/dolthub/dumbodb/internal/types"
	"github.com/dolthub/dumbodb/internal/util/iterator"
	"github.com/dolthub/dumbodb/internal/util/must"
)

// indexStreamWorthReading reports whether streaming choice's ranges, one point
// lookup per entry, beats a collection scan: always under a hint, for a sparse
// index (see anySparseIndex), when the read is covered by the index so it
// looks nothing up, or under a limit when every filter field is a key of the
// index so each entry read is a match; otherwise only when the ranges hold at
// most half the collection. It reads ahead into ids to size a narrow range.
func indexStreamWorthReading(ctx context.Context, primary prolly.Map, idxMaps []prolly.Map, choice indexRangeChoice, info backends.IndexInfo, params *backends.QueryParams, ids *indexIDStream) (bool, error) {
	if params.Hint != nil || info.Sparse || coveredKeysFor(info, params.Fields) != nil ||
		(params.LimitHint > 0 && filterFieldsAreIndexKeys(params.Filter, info)) {
		return true, nil
	}
	return indexRangesWithinHalf(primary, ids.holdsAtMost, func() (uint64, error) {
		return indexRangeEntries(ctx, idxMaps, choice)
	})
}

// pinRoots keeps maps' chunks from background GC until the returned release
// runs; it returns nil when nothing collects them.
func pinRoots(state *dbState, maps ...prolly.Map) func() {
	if state.backend == nil || state.backend.backgroundRP == nil {
		return nil
	}
	releases := make([]func(), len(maps))
	for i, m := range maps {
		releases[i] = state.backend.backgroundRP.pinRoot(state.name, m.HashOf())
	}
	return func() {
		for _, release := range releases {
			release()
		}
	}
}

// indexRangeIter fetches the documents of an index id stream, one point
// lookup per id as it is read.
type indexRangeIter struct {
	recordKeys recordKeyCache
	ctx        context.Context
	ns         tree.NodeStore
	primary    prolly.Map
	ids        idStream
	fields     []string
	// covered, when set, builds documents from their index entries.
	covered *coveredKeys
	release func()
}

// newIndexRangeIter keeps primary and pinned, the maps ids reads, from
// background GC until it is closed.
func newIndexRangeIter(ctx context.Context, state *dbState, primary prolly.Map, ids idStream, fields []string, pinned ...prolly.Map) *indexRangeIter {
	return &indexRangeIter{ctx: ctx, ns: state.ns, primary: primary, ids: ids, fields: fields, release: pinRoots(state, append(pinned[:len(pinned):len(pinned)], primary)...)}
}

// idList is an idStream of ids already read.
type idList [][]byte

func (l *idList) next() (indexEntry, error) {
	if len(*l) == 0 {
		return indexEntry{}, nil
	}
	id := (*l)[0]
	*l = (*l)[1:]
	return indexEntry{id: id}, nil
}

func (it *indexRangeIter) Next() (struct{}, *types.Document, error) {
	for {
		e, err := it.ids.next()
		if err != nil {
			return struct{}{}, nil, err
		}
		if e.id == nil {
			return struct{}{}, nil, iterator.ErrIteratorDone
		}
		doc, err := entryDocument(it.ctx, it.primary, it.ns, e, it.fields, it.covered, it.recordKeys.wanted(it.ctx))
		if err != nil {
			return struct{}{}, nil, err
		}
		if doc != nil {
			return struct{}{}, doc, nil
		}
	}
}

// entryDocument returns the document of index entry e: built from the entry
// when covered can, otherwise fetched, nil when it is gone.
func entryDocument(ctx context.Context, primary prolly.Map, ns tree.NodeStore, e indexEntry, fields []string, covered *coveredKeys, wantKeys bool) (*types.Document, error) {
	doc, ok := covered.document(e)
	if !ok {
		var err error
		if doc, err = lookupDocFromPrimary(ctx, primary, ns, e.id, fields); err != nil || doc == nil {
			return nil, err
		}
	}
	doc.SetRecordID(keyBytesToRecordID(e.id))
	if wantKeys {
		doc.SetRecordKey(bytes.Clone(e.id))
	}
	return doc, nil
}

// indexEntry is an index entry as streams yield it: its encoded values, their
// type tags, and its document's primary id, nil after the last entry.
type indexEntry struct {
	values, tags, id []byte
	// gapKeys are the keys examined outside the ranges before this entry.
	gapKeys int
}

// coveredKeys builds a document's requested fields from its index entry, as
// MongoDB's PROJECTION_COVERED reads no document.
type coveredKeys struct {
	keys   int
	fields []string
	// fetchNull reads the document for a null key, as MongoDB does when the
	// filter tests for null: the key cannot tell null from a missing field.
	fetchNull bool
	// positions holds each field's position among the index keys.
	positions []int
}

// coveredKeysFor returns the coveredKeys for reading fields, top-level fields
// the caller reads, from info's entries, or nil when some field is not a key
// or info is multikey.
func coveredKeysFor(info backends.IndexInfo, fields []string) *coveredKeys {
	if len(fields) == 0 || info.Multikey {
		return nil
	}
	// Geo, hashed and text keys hold no value the field had.
	for _, k := range info.Key {
		if isGeoKey(k) || k.Hashed || k.Text {
			return nil
		}
	}
	c := &coveredKeys{keys: len(info.Key), fields: fields}
	for _, f := range fields {
		pos := slices.IndexFunc(info.Key, func(k backends.IndexKeyPair) bool { return k.Field == f })
		if pos < 0 || strings.Contains(f, ".") {
			return nil
		}
		c.positions = append(c.positions, pos)
	}
	return c
}

// document builds e's document, or reports false when its entry cannot
// restore every field. A null key cannot tell a null from a missing field.
func (c *coveredKeys) document(e indexEntry) (*types.Document, bool) {
	if c == nil || len(e.tags) != c.keys {
		return nil, false
	}
	split, ok := idxpkg.SplitKeyValues(e.values, c.keys)
	if !ok {
		return nil, false
	}
	doc := types.MakeDocument(len(c.fields))
	for i, f := range c.fields {
		// A null key stands for null or a missing field, and a covered read
		// reports null for both, as MongoDB's does.
		v, ok := idxpkg.DecodeValue(split[c.positions[i]], e.tags[c.positions[i]])
		switch v.(type) {
		case types.UndefinedType:
			ok = false
		case types.NullType:
			ok = ok && !c.fetchNull
		}
		if !ok {
			return nil, false
		}
		doc.Set(f, v)
	}
	return doc, true
}

func (it *indexRangeIter) Close() {
	if it.release != nil {
		it.release()
		it.release = nil
	}
}

// indexIDStream yields the primary ids of index ranges lazily, in index order
// or reversed, counting each index key as it is consumed.
type indexIDStream struct {
	examined examinedCounter
	ctx      context.Context
	idxMap   prolly.Map
	ranges   [][2][]byte
	reverse  bool
	current  *idxpkg.RangeIDIter
	// buffered holds entries read ahead by holdsAtMost, yielded before
	// current's.
	buffered []indexEntry
	// seen holds the ids already yielded when an id can repeat: a multikey
	// index, or more than one range.
	seen map[string]struct{}
	gaps *intervalGaps
	// keys, when set, reads the entries in place of ranges.
	keys *keyScan
	// reading is the range current reads.
	reading [2][]byte
	// gapKeys are keys examined outside the ranges, carried by the next
	// entry read.
	gapKeys int
	// noGapKeys leaves keys outside the ranges uncounted, as mongod's SBE
	// scan of an aggregate's count does.
	noGapKeys bool
	// underOr counts the scan as the branch'th under an OR stage, which counts
	// the entries it returns itself.
	underOr bool
	branch  int
	// read is how many keys have been counted, a trial's work so far.
	read int
}

func newIndexIDStream(ctx context.Context, idxMap prolly.Map, ranges [][2][]byte, reverse, multikey bool) *indexIDStream {
	s := &indexIDStream{ctx: ctx, idxMap: idxMap, ranges: ranges, reverse: reverse, gaps: newIntervalGaps(ctx, idxMap, ranges, reverse),
		noGapKeys: backends.IsSBEScan(ctx)}
	if multikey || len(ranges) > 1 {
		s.seen = make(map[string]struct{})
	}
	return s
}

// stream reads choice's entries in idxMap, the map of info.
func (choice indexRangeChoice) stream(ctx context.Context, info backends.IndexInfo, idxMap prolly.Map) *indexIDStream {
	s := newIndexIDStream(ctx, idxMap, choice.ranges(), false, info.Multikey)
	if choice.bounds != nil {
		s.keys = &keyScan{idxMap: idxMap, bounds: choice.bounds}
	}
	return s
}

// holdsAtMost reads ahead up to n+1 entries and reports whether the ranges
// end within n.
func (s *indexIDStream) holdsAtMost(n int) (bool, error) {
	for len(s.buffered) <= n {
		e, err := s.readEntry()
		if err != nil || e.id == nil {
			s.gapKeys += e.gapKeys
			return e.id == nil, err
		}
		s.buffered = append(s.buffered, e)
	}
	return false, nil
}

// next returns the next entry whose id is not yet yielded, with a nil id
// after the last.
func (s *indexIDStream) next() (indexEntry, error) {
	for {
		var e indexEntry
		if len(s.buffered) > 0 {
			e = s.buffered[0]
			s.buffered = s.buffered[1:]
		} else {
			var err error
			if e, err = s.readEntry(); err != nil {
				return indexEntry{}, err
			}
		}
		if s.noGapKeys {
			e.gapKeys = 0
		}
		if e.id == nil {
			s.count(e.gapKeys, 0)
			return e, nil
		}
		if s.seen != nil {
			if _, dup := s.seen[string(e.id)]; dup {
				s.count(e.gapKeys+1, 0)
				if s.read%256 == 0 && s.ctx.Err() != nil {
					return indexEntry{}, s.ctx.Err()
				}
				continue
			}
			s.seen[string(e.id)] = struct{}{}
		}
		s.count(e.gapKeys+1, 1)
		return e, nil
	}
}

// count counts keys read and entries returned.
func (s *indexIDStream) count(keys, returned int) {
	s.read += keys
	s.examined.keys(s.ctx, keys)
	if s.underOr {
		s.examined.branchKeys(s.ctx, s.branch, int64(keys), int64(returned))
		return
	}
	s.examined.entries(s.ctx, returned)
}

// readEntry reads the next entry across the ranges, with a nil id after the
// last.
func (s *indexIDStream) readEntry() (indexEntry, error) {
	if s.keys != nil {
		return s.keys.next(s.ctx)
	}
	for {
		if s.current == nil {
			if len(s.ranges) == 0 {
				return s.takeGapKeys(indexEntry{}), nil
			}
			var r [2][]byte
			if s.reverse {
				r, s.ranges = s.ranges[len(s.ranges)-1], s.ranges[:len(s.ranges)-1]
			} else {
				r, s.ranges = s.ranges[0], s.ranges[1:]
			}
			current, err := idxpkg.NewRangeIDIter(s.ctx, s.idxMap, r[0], r[1], s.reverse)
			if err != nil {
				return indexEntry{}, err
			}
			s.current, s.reading = current, r
		}
		values, tags, id, err := s.current.NextEntry(s.ctx)
		if err != nil || id != nil {
			return s.takeGapKeys(indexEntry{values: values, tags: tags, id: id}), err
		}
		s.current = nil
		outside, err := s.gaps.after(s.ctx, s.reading, s.ranges)
		if err != nil {
			return indexEntry{}, err
		}
		if outside {
			s.gapKeys++
		}
	}
}

func (s *indexIDStream) takeGapKeys(e indexEntry) indexEntry {
	e.gapKeys, s.gapKeys = s.gapKeys, 0
	return e
}

// coveredRead is coveredKeysFor the fields params reads. A null key stands
// for null or a missing field; the read reports null only when params' filter
// cannot tell the two apart, and otherwise fetches the document.
func coveredRead(info backends.IndexInfo, params *backends.QueryParams) *coveredKeys {
	if leadingKeyUnfiltered(info, params.Filter) {
		return nil
	}
	c := coveredKeysFor(info, params.Fields)
	if c != nil {
		c.fetchNull = !nullBlindFilter(params.Filter)
	}
	return c
}

// leadingKeyUnfiltered reports whether filter constrains documents without
// naming the index's leading field. mongod then reads the whole index and
// fetches each document to filter it, so the read is not covered; with no
// filter at all, it is, and a missing field reads as the key's null.
func leadingKeyUnfiltered(info backends.IndexInfo, filter *types.Document) bool {
	return filter.Len() > 0 && len(info.Key) > 0 && !filter.Has(info.Key[0].Field)
}

// nullBlindFilter reports whether filter treats a null field and a missing
// one alike: it holds only comparisons ($eq, $ne, ranges, $in, $nin) with
// values other than null and arrays, joined by $and or $or.
func nullBlindFilter(filter *types.Document) bool {
	if filter == nil {
		return true
	}
	for _, k := range filter.Keys() {
		v := must.NotFail(filter.Get(k))
		switch k {
		case "$and", "$or":
			arr, ok := v.(*types.Array)
			if !ok {
				return false
			}
			for i := 0; i < arr.Len(); i++ {
				sub, ok := must.NotFail(arr.Get(i)).(*types.Document)
				if !ok || !nullBlindFilter(sub) {
					return false
				}
			}
			continue
		}
		if strings.HasPrefix(k, "$") {
			return false
		}
		ops, ok := v.(*types.Document)
		if !ok {
			if !nullBlindValue(v) {
				return false
			}
			continue
		}
		if ops.Len() == 0 || !strings.HasPrefix(ops.Keys()[0], "$") {
			// An embedded document equality.
			continue
		}
		for _, op := range ops.Keys() {
			ov := must.NotFail(ops.Get(op))
			switch op {
			case "$eq", "$ne", "$gt", "$gte", "$lt", "$lte":
				if !nullBlindValue(ov) {
					return false
				}
			case "$in", "$nin":
				arr, ok := ov.(*types.Array)
				if !ok {
					return false
				}
				for i := 0; i < arr.Len(); i++ {
					if !nullBlindValue(must.NotFail(arr.Get(i))) {
						return false
					}
				}
			default:
				return false
			}
		}
	}
	return true
}

// nullBlindValue reports whether comparing with v gives a null field and a
// missing one the same result.
func nullBlindValue(v any) bool {
	switch v.(type) {
	case types.NullType, *types.Array:
		return false
	}
	return true
}

func isNull(v any) bool {
	switch v.(type) {
	case nil, types.NullType:
		return true
	}
	return false
}
