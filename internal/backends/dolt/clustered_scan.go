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
	"io"
	"strings"

	"github.com/dolthub/dolt/go/store/prolly"
	"github.com/dolthub/dolt/go/store/val"

	"github.com/dolthub/dumbodb/internal/backends"
	idxpkg "github.com/dolthub/dumbodb/internal/index"
	"github.com/dolthub/dumbodb/internal/types"
	"github.com/dolthub/dumbodb/internal/util/must"
)

// clusteredBounds is the primary key range [start, stop) an _id condition
// bounds, either side open when nil.
type clusteredBounds struct {
	start, stop []byte
}

// narrow intersects b with o.
func (b clusteredBounds) narrow(o clusteredBounds) clusteredBounds {
	if o.start != nil && bytes.Compare(o.start, b.start) > 0 {
		b.start = o.start
	}
	if o.stop != nil && (b.stop == nil || bytes.Compare(o.stop, b.stop) < 0) {
		b.stop = o.stop
	}
	return b
}

// clusteredIDBounds returns the bounds the _id condition of filter sets, from
// the operators that set any. ok is false when none does or once ctx ends.
func clusteredIDBounds(ctx context.Context, filter *types.Document) (bounds clusteredBounds, ok bool) {
	if filter == nil {
		return clusteredBounds{}, false
	}
	if id, ok := simpleIDEquality(filter); ok {
		key, err := primaryKey(id)
		if err != nil {
			return clusteredBounds{}, false
		}
		return clusteredBounds{start: key, stop: keySuccessor(key)}, true
	}
	v, err := filter.Get("_id")
	if err != nil {
		return clusteredBounds{}, false
	}
	ops, isDoc := v.(*types.Document)
	if isDoc && ops.Len() == 1 && ops.Keys()[0] == "$eq" {
		v, _ = ops.Get("$eq")
	}
	if v == types.Null {
		return nullIDBounds(), true
	}
	if !isDoc || !isOperatorDoc(ops) {
		return clusteredBounds{}, false
	}
	comparisons := types.MakeDocument(ops.Len())
	for _, op := range ops.Keys() {
		operand := must.NotFail(ops.Get(op))
		switch op {
		case "$in":
			in, bounded := clusteredInBounds(ctx, operand)
			if ctx.Err() != nil {
				return clusteredBounds{}, false
			}
			if bounded {
				bounds, ok = bounds.narrow(in), true
			}
		case "$eq", "$gt", "$gte", "$lt", "$lte":
			comparisons.Set(op, operand)
		}
	}
	if start, stop, bounded := indexBoundsForFilterValue(comparisons); bounded {
		bounds, ok = bounds.narrow(clusteredBounds{start: idxpkg.ValueBound(start), stop: idxpkg.ValueBound(stop)}), true
	}
	return bounds, ok
}

// nullIDBounds starts at undefined, which sorts just before null, so the
// downstream filter decides whether null matches it.
func nullIDBounds() clusteredBounds {
	return clusteredBounds{start: idxpkg.EncodeValue(types.Undefined), stop: keySuccessor(idxpkg.EncodeValue(types.Null))}
}

// clusteredInBounds spans the least to the greatest of an $in's values.
func clusteredInBounds(ctx context.Context, in any) (bounds clusteredBounds, ok bool) {
	arr, isArr := in.(*types.Array)
	if !isArr || arr.Len() == 0 {
		return clusteredBounds{}, false
	}
	for i := 0; i < arr.Len(); i++ {
		// Encoding a small Decimal128 can take hundreds of microseconds, so a
		// large $in checks for maxTimeMS and disconnects as it goes.
		if i%256 == 255 && ctx.Err() != nil {
			return clusteredBounds{}, false
		}
		v, err := arr.Get(i)
		if err != nil {
			return clusteredBounds{}, false
		}
		var value clusteredBounds
		switch v.(type) {
		case nil, types.NullType:
			value = nullIDBounds()
		case *types.Array, types.Regex:
			return clusteredBounds{}, false
		default:
			if doc, isDoc := v.(*types.Document); isDoc && doc.Len() > 0 && strings.HasPrefix(doc.Keys()[0], "$") {
				return clusteredBounds{}, false
			}
			key, err := primaryKey(v)
			if err != nil {
				return clusteredBounds{}, false
			}
			value = clusteredBounds{start: key, stop: keySuccessor(key)}
		}
		if i == 0 || bytes.Compare(value.start, bounds.start) < 0 {
			bounds.start = value.start
		}
		if i == 0 || bytes.Compare(value.stop, bounds.stop) > 0 {
			bounds.stop = value.stop
		}
	}
	return bounds, true
}

// keySuccessor is the least key past key; value encodings are prefix-free.
func keySuccessor(key []byte) []byte {
	return append(bytes.Clone(key), 0x00)
}

// sortIsID reports whether sort is {_id: 1} or {_id: -1}, and which.
func sortIsID(sort *types.Document) (isID, descending bool) {
	if sort == nil || sort.Len() != 1 || sort.Keys()[0] != "_id" {
		return false, false
	}
	return true, !sortDirectionAscending(sort)
}

// clusteredScan reads the primary map over bounds in key order, or reverse key
// order. Like MongoDB's clustered scan, it counts the document past the far
// bound as examined.
func clusteredScan(ctx context.Context, state *dbState, m prolly.Map, bounds clusteredBounds, reverse bool, params *backends.QueryParams) (types.DocumentsIterator, error) {
	start, stop := bounds.start, bounds.stop
	var iter prolly.MapIter
	var err error
	if reverse {
		iter, err = newReverseKeyIter(ctx, m, stop)
	} else {
		var ok bool
		if iter, ok, err = idxpkg.SeekKeyRange(ctx, m, start, nil); err == nil && !ok {
			return newEmptyIter(), nil
		}
	}
	if err != nil {
		return nil, err
	}
	mi := &mapIter{ctx: ctx, ns: state.ns, iter: iter, limit: params.Limit, onlyRecordID: params.OnlyRecordIDs}
	if !params.OnlyRecordIDs && !params.Collated {
		mi.prefilter = buildScanPrefilter(params.Filter)
		mi.prefixReject = buildScanPrefixRejecter(params.Filter)
	}
	mi.fields = params.Fields
	mi.lazy = params.LazyDocuments && params.Fields == nil
	switch {
	case reverse && start != nil:
		mi.outside = func(key []byte) bool { return bytes.Compare(key, start) < 0 }
	case !reverse && stop != nil:
		mi.outside = func(key []byte) bool { return bytes.Compare(key, stop) >= 0 }
	}
	if state.backend != nil && state.backend.backgroundRP != nil {
		mi.release = state.backend.backgroundRP.pinRoot(state.name, m.HashOf())
	}
	return mi, nil
}

// reverseKeyIter reads a map's entries before stop, or all of them when stop
// is nil, in reverse key order, a chunk of ordinals at a time.
type reverseKeyIter struct {
	m     prolly.Map
	hi    uint64
	chunk uint64
	buf   [][2]val.Tuple
}

func newReverseKeyIter(ctx context.Context, m prolly.Map, stop []byte) (*reverseKeyIter, error) {
	count, err := m.Count()
	if err != nil {
		return nil, err
	}
	hi := uint64(count)
	if stop != nil {
		key, err := buildKey(stop)
		if err != nil {
			return nil, err
		}
		if hi, err = m.GetOrdinalForKey(ctx, key); err != nil {
			return nil, err
		}
	}
	return &reverseKeyIter{m: m, hi: hi, chunk: 16}, nil
}

func (it *reverseKeyIter) Next(ctx context.Context) (val.Tuple, val.Tuple, error) {
	if len(it.buf) == 0 {
		if it.hi == 0 {
			return nil, nil, io.EOF
		}
		from := it.hi - min(it.hi, it.chunk)
		entries, err := it.m.IterOrdinalRange(ctx, from, it.hi)
		if err != nil {
			return nil, nil, err
		}
		for {
			k, v, err := entries.Next(ctx)
			if err == io.EOF || (err == nil && len(k) == 0) {
				break
			}
			if err != nil {
				return nil, nil, err
			}
			it.buf = append(it.buf, [2]val.Tuple{k, v})
		}
		it.hi = from
		it.chunk = min(it.chunk*2, 1024)
		if len(it.buf) == 0 {
			return nil, nil, io.EOF
		}
	}
	last := it.buf[len(it.buf)-1]
	it.buf = it.buf[:len(it.buf)-1]
	return last[0], last[1], nil
}

// clusteredQuery reads the primary map over bounds, in the order of an _id
// sort.
func clusteredQuery(ctx context.Context, state *dbState, m prolly.Map, params *backends.QueryParams, bounds clusteredBounds) (*backends.QueryResult, error) {
	idSort, descending := sortIsID(params.Sort)
	iter, err := clusteredScan(ctx, state, m, bounds, descending, params)
	if err != nil {
		return nil, err
	}
	return &backends.QueryResult{Iter: iter, Sorted: idSort}, nil
}

// clusteredPlan reads the primary map over bounds, unless a limited sort is
// met by reading an index in its order over fewer documents than bounds hold.
func (c *collection) clusteredPlan(ctx context.Context, state *dbState, m prolly.Map, idxInfos []backends.IndexInfo, idxMaps []prolly.Map, params *backends.QueryParams, bounds clusteredBounds) (*backends.QueryResult, *explainStage, error) { //nolint:lll // for readability
	if idSort, _ := sortIsID(params.Sort); params.Sort.Len() > 0 && !idSort && params.LimitHint > 0 {
		docs, err := idxpkg.RangeCardinality(ctx, m, bounds.start, bounds.stop)
		if err != nil {
			return nil, nil, err
		}
		var stage *explainStage
		iter, err := sortedWithin(ctx, params, docs, func() (iter types.DocumentsIterator, err error) {
			iter, stage, err = c.sortedByIndex(ctx, state, m, idxInfos, idxMaps, params)
			return iter, err
		})
		if err != nil {
			return nil, nil, err
		}
		if iter != nil {
			return &backends.QueryResult{Iter: iter, Sorted: true}, stage, nil
		}
	}
	res, err := clusteredQuery(ctx, state, m, params, bounds)
	return res, clusteredStage(), err
}

// clusteredSortWithin reads bounds in the order of params' _id sort, or
// returns nil when a limit is not met within entries documents, those a plan
// that sorts would read.
func clusteredSortWithin(ctx context.Context, state *dbState, m prolly.Map, params *backends.QueryParams, bounds clusteredBounds, entries uint64) (types.DocumentsIterator, error) { //nolint:lll // for readability
	idSort, descending := sortIsID(params.Sort)
	if !idSort || params.LimitHint <= 0 {
		return nil, nil
	}
	return sortedWithin(ctx, params, entries, func() (types.DocumentsIterator, error) {
		return clusteredScan(ctx, state, m, bounds, descending, params)
	})
}

// sortedWithin opens a plan in sort order and returns it once it has met
// params' limit by reading at most maxDocs documents, or nil when it does not.
// As in MongoDB, a losing plan's reads are not the operation's.
func sortedWithin(ctx context.Context, params *backends.QueryParams, maxDocs uint64, open func() (types.DocumentsIterator, error)) (types.DocumentsIterator, error) {
	examined := backends.ExaminedCountsFrom(ctx)
	keysBefore, docsBefore := examinedSoFar(examined)
	iter, err := open()
	if err != nil || iter == nil {
		return nil, err
	}
	sorted, run, err := runWalkWithin(iter, params, int(maxDocs))
	if err != nil {
		return nil, err
	}
	if run == walkReachedTarget {
		return sorted, nil
	}
	keysAfter, docsAfter := examinedSoFar(examined)
	examined.AddKeys(int(keysBefore - keysAfter))
	examined.AddDocs(int(docsBefore - docsAfter))
	examined.ResetEntries()
	return nil, nil
}

func examinedSoFar(counts *backends.ExaminedCounts) (keys, docs int64) {
	if counts == nil {
		return 0, 0
	}
	return counts.Keys(), counts.Docs()
}

// sortedByIndex returns an iterator reading an index in params' sort order,
// over the filter's range of it when that is in order, or nil when none can.
func (c *collection) sortedByIndex(ctx context.Context, state *dbState, m prolly.Map, idxInfos []backends.IndexInfo, idxMaps []prolly.Map, params *backends.QueryParams) (types.DocumentsIterator, *explainStage, error) { //nolint:lll // for readability
	if iter, info, ok, err := tryStreamSortedRange(ctx, state, m, idxInfos, idxMaps, params); err != nil || ok {
		if err != nil {
			return nil, nil, err
		}
		return iter, fetchStage(ixscanStage(info)), nil
	}
	walk, ok, err := c.trySortWalk(ctx, state, m, params)
	if err != nil || !ok {
		return nil, nil, err
	}
	return walk, walkStage(idxInfos, walk.index), nil
}
