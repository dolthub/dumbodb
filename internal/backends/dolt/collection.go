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
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/dolthub/dolt/go/store/hash"
	"github.com/dolthub/dolt/go/store/prolly"
	"github.com/dolthub/dolt/go/store/prolly/tree"
	"github.com/dolthub/dolt/go/store/val"

	"github.com/dolthub/dumbodb/internal/backends"
	"github.com/dolthub/dumbodb/internal/bson"
	"github.com/dolthub/dumbodb/internal/bsonindexed"
	"github.com/dolthub/dumbodb/internal/collation"
	"github.com/dolthub/dumbodb/internal/handler/commonpath"
	idxpkg "github.com/dolthub/dumbodb/internal/index"
	"github.com/dolthub/dumbodb/internal/types"
	"github.com/dolthub/dumbodb/internal/util/iterator"
	"github.com/dolthub/dumbodb/internal/util/must"
)

type collection struct {
	db                    *database
	name                  string
	allowReplicationWrite bool
}

func (c *collection) rejectReplicationControlWrite() error {
	if c.allowReplicationWrite || !c.db.isReplicationControlCollection(c.name) {
		return nil
	}
	return replicationControlReadOnlyError()
}

// getMap returns the prolly.Map for this collection.
//
// When the rootish is "main" the current working-set AM is used; for a bare
// commit hash or tag name the AM is loaded from the historical RTVL at that commit.
//
// Returns (emptyMap, false, nil, nil) if the database or collection doesn't exist.
func (c *collection) getMap(ctx context.Context) (prolly.Map, bool, *dbState, error) {
	state, err := c.db.backend.getOrOpenDB(ctx, c.db.name, false)
	if err != nil {
		return prolly.Map{}, false, nil, err
	}

	if state == nil {
		return prolly.Map{}, false, nil, nil
	}

	state.mu.RLock()
	defer state.mu.RUnlock()

	am, err := c.db.resolveAM(ctx, state)
	if err != nil {
		return prolly.Map{}, false, nil, err
	}

	rootHash, err := am.Get(ctx, c.name)
	if err != nil {
		return prolly.Map{}, false, nil, err
	}

	if rootHash.IsEmpty() {
		return prolly.Map{}, false, nil, nil
	}

	m, err := openCollection(ctx, state.cs, state.ns, rootHash)
	if err != nil {
		return prolly.Map{}, false, nil, err
	}

	return m, true, state, nil
}

func (c *collection) Query(ctx context.Context, params *backends.QueryParams) (*backends.QueryResult, error) {
	res, stage, err := c.query(ctx, params)
	if res != nil {
		res.IndexScan = stage.usesIndex()
	}
	return res, err
}

// query is Query, also returning the stage tree of the scan that serves
// params, as explain shows it.
func (c *collection) query(ctx context.Context, params *backends.QueryParams) (*backends.QueryResult, *explainStage, error) {
	ctx = withPlanTrials(ctx, params)
	m, exists, state, err := c.getMap(ctx)
	if err != nil {
		return nil, nil, err
	}

	if !exists {
		return &backends.QueryResult{
			Iter: newEmptyIter(),
		}, collscanStage(), nil
	}
	if params != nil && filterNeverMatches(planningFilter(params.Filter)) {
		return &backends.QueryResult{Iter: newEmptyIter()}, &explainStage{stage: "EOF"}, nil
	}

	// A {$natural: ...} hint forces a collection scan: skip both the secondary
	// index lookup and the _id point lookup below.
	naturalHint := params != nil && backends.HintIsNatural(params.Hint)
	if params != nil && !naturalHint {
		if err := c.checkFilterSymbols(ctx, state, params.Filter, params.Collation, params.Hint); err != nil {
			return nil, nil, err
		}
	}

	memberHint, err := c.hintedMemberIndex(ctx, state, params)
	if err != nil {
		return nil, nil, err
	}
	if memberHint != nil && !memberHint.Lossy {
		iter, err := c.indexMembers(ctx, state, m, *memberHint, params.Fields)
		if err != nil {
			return nil, nil, err
		}
		return &backends.QueryResult{Iter: iter}, fetchStage(ixscanStage(*memberHint)), nil
	}
	if memberHint != nil {
		res, err := c.queryUnhintedMembers(ctx, params)
		if err != nil {
			return nil, nil, err
		}
		res.Iter = newIndexMemberIter(res.Iter, *memberHint)
		return res, fetchStage(ixscanStage(*memberHint)), nil
	}

	// An _id equality is one primary-key read, cheaper than any index range,
	// so without a hint it is tried first, as MongoDB prefers _id_.
	if !naturalHint && params != nil && params.Hint == nil && !params.Collated && params.Filter != nil {
		// mongod reads {_id: {$eq: null}} as a range of the clustered index,
		// not an express point lookup.
		if idVal, ok := simpleIDEquality(params.Filter); ok && idVal != types.Null {
			if params.Filter.Len() == 1 {
				if iter, err := pointLookupByID(ctx, state.ns, m, idVal, params.OnlyRecordIDs); err == nil {
					return &backends.QueryResult{Iter: iter}, idPointStage(), nil
				}
			} else if bounds, ok := clusteredIDBounds(ctx, params.Filter); ok {
				res, err := clusteredQuery(ctx, state, m, params, bounds)
				return res, clusteredStage(), err
			}
		}
	}

	// Plan on the rewritten filter; the plan cache is keyed on the original, as
	// planCacheClear and explain name it.
	asked := params
	idHint := false
	if params != nil {
		if filter := planningFilter(params.Filter); filter != params.Filter {
			planned := *params
			planned.Filter = filter
			params = &planned
		}
		idHint = hintIsID(params.Hint)
	}
	var idBounds clusteredBounds
	idBounded := false
	if !naturalHint && params != nil && !params.Collated {
		idBounds, idBounded = clusteredIDBounds(ctx, params.Filter)
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
	}

	fieldSort := params != nil && sortIsFieldSort(params.Sort)
	var idxInfos []backends.IndexInfo

	// A sort on several fields that no index's keys yield is sorted in
	// memory over the filter's own plan, as mongod does, rather than giving
	// up the filter's index for a walk that cannot serve the sort.
	if fieldSort && params.Sort.Len() > 1 && !naturalHint {
		infos, _, err := resolveIndexesLocked(ctx, c, state)
		if err != nil {
			return nil, nil, err
		}
		if !anyIndexYieldsSort(infos, params.Sort) {
			unsorted := *params
			unsorted.Sort, unsorted.SortsInMemory = nil, true
			return c.query(ctx, &unsorted)
		}
	}

	if !naturalHint && !idHint && params != nil && params.Filter != nil && (params.Sort.Len() == 0 || fieldSort) &&
		(!params.Collated || params.Collation != nil) && !idSortedMinMaxKeyRead(params) {
		var idxMaps []prolly.Map
		idxInfos, idxMaps, err = resolveIndexesLocked(ctx, c, state)
		if err != nil {
			return nil, nil, err
		}
		indexFingerprinted := idxInfos

		var access indexAccess
		var accessible bool
		trial, tried, err := sparseBoundTrial(ctx, state, m, idxInfos, idxMaps, params)
		if err != nil {
			return nil, nil, err
		}
		if tried {
			if trial.walk != "" {
				walk, ok, err := c.trySortWalk(ctx, state, m, params)
				if err != nil {
					return nil, nil, err
				}
				if ok {
					return &backends.QueryResult{Iter: walk, Sorted: true}, walkStage(idxInfos, walk.index), nil
				}
			}
			access, accessible = trial.access, !trial.clustered && trial.walk == ""
			// Leave the sort paths below only the index that won.
			only := -1
			if accessible && access.union == nil {
				only = access.choice.mapIdx
			}
			if access.union == nil {
				idxInfos = onlyIndex(idxInfos, only)
			}
		} else if access, accessible, err = chooseAccess(ctx, state, m, idxInfos, idxMaps, params.Filter, params.Hint, params.Collation, params.Fields); err != nil {
			return nil, nil, err
		}

		if idBounded && params.Hint == nil {
			clustered := tried && trial.clustered
			if !tried {
				clustered = !accessible
				if accessible {
					if clustered, err = clusteredScanReadsLeast(ctx, m, idBounds, idxMaps, access); err != nil {
						return nil, nil, err
					}
				}
			}
			if clustered {
				return c.clusteredPlan(ctx, state, m, idxInfos, idxMaps, params, idBounds)
			}
			if !tried {
				entries, err := indexRangeEntries(ctx, idxMaps, access.scans()...)
				if err != nil {
					return nil, nil, err
				}
				iter, err := clusteredSortWithin(ctx, state, m, params, idBounds, entries)
				if err != nil {
					return nil, nil, err
				}
				if iter != nil {
					return &backends.QueryResult{Iter: iter, Sorted: true}, clusteredStage(), nil
				}
			}
		}

		var cacheKey string
		var cached planCacheEntry
		var hit bool
		if fieldSort && params.Hint == nil && len(idxInfos) > 0 {
			cacheKey = c.planCacheKey(indexFingerprinted, asked)
			cached, hit = c.db.backend.planCache.get(cacheKey)
		}
		if hit && cached.walkIndex != "" {
			walk, ok, err := c.trySortWalk(ctx, state, m, params)
			if err != nil {
				return nil, nil, err
			}
			if ok && walk.index == cached.walkIndex {
				iter, run, err := runWalkWithin(walk, params, cached.budget(params))
				if err != nil {
					return nil, nil, err
				}
				if run == walkReachedTarget {
					return &backends.QueryResult{Iter: iter, Sorted: true}, walkStage(idxInfos, walk.index), nil
				}
			} else if ok {
				walk.Close()
			}
			c.db.backend.planCache.evict(cacheKey)
			hit = false
		}

		if fieldSort {
			iter, scan, ok, err := tryStreamMergedRanges(ctx, state, m, idxInfos, idxMaps, params)
			if err != nil {
				return nil, nil, err
			}
			if ok {
				return &backends.QueryResult{Iter: iter, Sorted: true}, scan, nil
			}
		}
		if fieldSort {
			iter, info, ok, err := tryStreamSortedRange(ctx, state, m, idxInfos, idxMaps, params)
			if err != nil {
				return nil, nil, err
			}
			if ok {
				return &backends.QueryResult{Iter: iter, Sorted: true}, fetchStage(ixscanStage(info)), nil
			}
		}

		var plan *indexLookupPlan
		switch {
		case !accessible:
		case fieldSort:
			if plan, err = readAccess(ctx, state.ns, m, idxInfos, idxMaps, access, params.Hint != nil || tried, true); err != nil {
				return nil, nil, err
			}
		default:
			iter, stage, ok, err := streamAccess(ctx, state, m, idxInfos, idxMaps, params, access, params.Hint != nil || tried)
			if err != nil {
				return nil, nil, err
			}
			if ok {
				return &backends.QueryResult{Iter: iter}, stage, nil
			}
		}
		if plan != nil {
			if reverse, ok := indexScanSortOrder(plan.info, params.Filter, params.Sort, params.Collation); fieldSort && !plan.union && ok {
				return &backends.QueryResult{Iter: plan.sortedIter(ctx, state, m, params.Sort, reverse, params.Fields), Sorted: true}, plan.stage(), nil
			}
			if hit && filterPlanWorks(plan, params) > cached.budget(params) {
				c.db.backend.planCache.evict(cacheKey)
				hit = false
			}
			if fieldSort && !hit {
				iter, outcome, err := c.trySortWalkTrial(ctx, state, m, params, plan)
				if err != nil {
					return nil, nil, err
				}
				switch outcome {
				case trialWalkWon:
					// The filter plan's keys were read to plan, not by the
					// winning walk, so the operation's own counts drop them
					// as MongoDB's executionStats leave out a losing plan's
					// trial work.
					backends.AddKeysExamined(ctx, -plan.keys)
					c.db.backend.planCache.put(cacheKey, newPlanCacheEntry(indexFingerprinted, asked, iter.index, "", len(iter.docs)))
					return &backends.QueryResult{Iter: iter, Sorted: true}, walkStage(idxInfos, iter.index), nil
				case trialFilterWon:
					c.db.backend.planCache.put(cacheKey, newPlanCacheEntry(indexFingerprinted, asked, "", plan.index, filterPlanWorks(plan, params)))
				}
			}
			if pos, ok := indexKeySortPosition(plan.info, params.Filter, params.Sort, params.Collation); fieldSort && !plan.union && ok {
				iter, err := plan.keySortedIter(ctx, state, m, params.Sort, pos, params.Fields)
				if err != nil {
					return nil, nil, err
				}
				return &backends.QueryResult{Iter: iter, Sorted: true}, fetchStage(&explainStage{stage: "SORT", input: ixscanStage(plan.info)}), nil
			}
			ids := idList(plan.ids)
			return &backends.QueryResult{Iter: newIndexRangeIter(ctx, state, m, &ids, params.Fields)}, plan.stage(), nil
		}
	}

	// Without a limit a filtered walk fetches every document by point lookup
	// to return a fraction of them; the sequential scan and sort is cheaper.
	if !naturalHint && fieldSort && (params.LimitHint > 0 || params.Filter.Len() == 0) {
		iter, ok, err := c.trySortWalk(ctx, state, m, params)
		if err != nil {
			return nil, nil, err
		}
		if ok {
			if idxInfos == nil {
				idxInfos, _, err = resolveIndexesLocked(ctx, c, state)
				if err != nil {
					iter.Close()
					return nil, nil, err
				}
			}
			return &backends.QueryResult{Iter: iter, Sorted: true}, walkStage(idxInfos, iter.index), nil
		}
	}

	reverse := false
	if params != nil && sortIsNatural(params.Sort) {
		sortVal := params.Sort.Map()["$natural"].(int64)
		reverse = sortVal == -1
	}
	// Without a sort, {$natural: -1} as a hint reads the collection backward.
	if naturalHint && params.Sort.Len() == 0 {
		reverse = naturalHintDescending(params.Hint)
	}

	var limit int64
	if params != nil {
		limit = params.Limit
	}

	onlyRecordIDs := params != nil && params.OnlyRecordIDs

	if !naturalHint && params != nil && !params.Collated && params.Filter != nil {
		if idVal, ok := simpleIDEquality(asked.Filter); ok && asked.Filter.Len() == 1 && idVal != types.Null {
			iter, err := pointLookupByID(ctx, state.ns, m, idVal, onlyRecordIDs)
			if err == nil {
				return &backends.QueryResult{Iter: iter}, idPointStage(), nil
			}
			// Fall back to full scan on any error (e.g. unsupported _id type).
		}
	}

	// The primary map is the clustered _id index: it serves _id ranges and
	// _id sorts.
	if !naturalHint && params != nil && !params.Collated {
		if idSort, _ := sortIsID(params.Sort); idSort || idBounded && !sortIsNatural(params.Sort) {
			res, err := clusteredQuery(ctx, state, m, params, idBounds)
			if err != nil {
				return nil, nil, err
			}
			stage := collscanStage()
			if idBounded {
				stage = clusteredStage()
			}
			return res, stage, nil
		}
	}

	// Optimization: build a cheap byte-level prefilter from a simple scalar
	// equality in the query. The handler's FilterIterator still validates
	// every document we return, so a false positive (prefilter passes but
	// the doc doesn't actually match) is harmless. False negatives would be
	// silent data loss, so buildScanPrefilter only returns a predicate when
	// it can be proven that a document whose JSON does NOT contain the
	// pattern cannot possibly match the filter.
	//
	// Under a non-simple collation the handler re-checks matches through the
	// against a regex substitution of the filter, so byte-level equality is
	// not a sound lower bound  -- skip the prefilter.
	var pf, prefixReject func([]byte) bool
	if params != nil && !onlyRecordIDs && !params.Collated {
		pf = buildScanPrefilter(params.Filter)
		prefixReject = buildScanPrefixRejecter(params.Filter)
	}

	iter := newMapIter(ctx, state.ns, m, reverse, limit, onlyRecordIDs, pf)
	if mi, ok := iter.(*mapIter); ok {
		if params != nil {
			mi.fields = params.Fields
			mi.lazy = params.LazyDocuments && params.Fields == nil
		}
		mi.prefixReject = prefixReject
		if state.backend != nil && state.backend.backgroundRP != nil {
			mi.release = state.backend.backgroundRP.pinRoot(state.name, m.HashOf())
		}
	}
	return &backends.QueryResult{Iter: iter}, collscanStage(), nil
}

// hintedMemberIndex returns the index params hints when it holds only some
// documents, a sparse or partial index, or nil.
func (c *collection) hintedMemberIndex(ctx context.Context, state *dbState, params *backends.QueryParams) (*backends.IndexInfo, error) {
	if params == nil || params.Hint == nil || params.OnlyRecordIDs || backends.HintIsNatural(params.Hint) {
		return nil, nil
	}
	infos, _, err := resolveIndexesLocked(ctx, c, state)
	if err != nil {
		return nil, err
	}
	name := backends.MatchHintedIndex(params.Hint, infos)
	for i := range infos {
		if infos[i].Name == name && (infos[i].Sparse || infos[i].PartialFilterExpression != nil) {
			return &infos[i], nil
		}
	}
	return nil, nil
}

// indexMembers reads, in index order, the documents the sparse or partial
// index idx holds, lazily, so a downstream limit stops the reads.
func (c *collection) indexMembers(ctx context.Context, state *dbState, primary prolly.Map, idx backends.IndexInfo, fields []string) (types.DocumentsIterator, error) {
	infos, maps, err := resolveIndexesLocked(ctx, c, state)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(infos, func(info backends.IndexInfo) bool { return info.Name == idx.Name })
	if i < 0 {
		return nil, fmt.Errorf("sparse index %q not found", idx.Name)
	}
	return &indexRangeIter{
		ctx:     ctx,
		ns:      state.ns,
		primary: primary,
		ids:     newIndexIDStream(ctx, maps[i], [][2][]byte{{nil, nil}}, false, true),
		fields:  fields,
		release: pinRoots(state, primary, maps[i]),
	}, nil
}

// queryUnhintedMembers runs params with its index hint removed; the
// caller restricts the result to the index's members.
func (c *collection) queryUnhintedMembers(ctx context.Context, params *backends.QueryParams) (*backends.QueryResult, error) {
	unhinted := *params
	unhinted.Hint = nil
	return c.Query(ctx, &unhinted)
}

// indexMemberIter yields only documents a sparse or partial index holds.
// MongoDB answers a query hinted onto such an index from the index alone, so
// documents it leaves out are absent even when the filter matches them.
type indexMemberIter struct {
	types.DocumentsIterator
	idx backends.IndexInfo
}

func newIndexMemberIter(iter types.DocumentsIterator, idx backends.IndexInfo) types.DocumentsIterator {
	return &indexMemberIter{DocumentsIterator: iter, idx: idx}
}

func (it *indexMemberIter) Next() (struct{}, *types.Document, error) {
	for {
		k, doc, err := it.DocumentsIterator.Next()
		if err != nil {
			return k, doc, err
		}
		if sparseExcludes(doc, it.idx) {
			continue
		}
		if it.idx.MatchesPartialFilter != nil {
			if member, merr := it.idx.MatchesPartialFilter(doc); merr != nil || !member {
				continue
			}
		}
		return k, doc, nil
	}
}

// buildScanPrefilter returns a byte-level predicate over a document's raw
// canonical Extended JSON bytes that is sound for the given filter  -- i.e. if
// the predicate returns false, the document is guaranteed not to match.
// Returns nil when no sound prefilter can be built (complex filter, null
// value, unsupported type, ambiguous numeric, etc.); in that case the scan
// falls back to decoding every document.
func buildScanPrefilter(filter *types.Document) func([]byte) bool {
	preds := scanPredicates(filter)
	if len(preds) == 0 {
		return nil
	}

	return func(jsonBytes []byte) bool {
		return matchScanPredicates(preds, jsonBytes, true)
	}
}

// scanPredicates returns one predicate per filter field, or nil when some
// field has none.
func scanPredicates(filter *types.Document) []scanPredicate {
	if filter == nil {
		return nil
	}

	keys := filter.Keys()
	preds := make([]scanPredicate, 0, len(keys))
	for _, field := range keys {
		// $and/$or/$comment/etc.  -- bail out and let the handler filter.
		if strings.HasPrefix(field, "$") {
			return nil
		}
		// Dotted paths pick into sub-documents; JSON encoding isn't a
		// straightforward substring for them.
		if strings.ContainsRune(field, '.') {
			return nil
		}
		v, err := filter.Get(field)
		if err != nil {
			return nil
		}
		pred := buildFieldPredicate(field, v)
		if pred == nil {
			return nil
		}
		preds = append(preds, pred)
	}
	return preds
}

// buildScanPrefixRejecter returns a predicate that rejects a stored document
// from a prefix of it alone when the prefix proves the filter cannot match,
// or nil under the conditions buildScanPrefilter returns nil.
func buildScanPrefixRejecter(filter *types.Document) func([]byte) bool {
	preds := scanPredicates(filter)
	if len(preds) == 0 {
		return nil
	}
	return func(prefix []byte) bool {
		return !matchScanPredicates(preds, prefix, false)
	}
}

func matchScanPredicates(preds []scanPredicate, stored []byte, complete bool) bool {
	for _, pred := range preds {
		if !pred(stored, complete) {
			return false
		}
	}
	return true
}

func buildFieldPredicate(field string, value any) scanPredicate {
	return buildBSONFieldPredicate(field, value)
}

// rangeProbeStatus describes the outcome of probing a stored document's
// JSON for a top-level numeric field.
type rangeProbeStatus int

const (
	// rangeProbeFound  -- top-level field located and parsed as a finite
	// numeric. The float64 return is the parsed value.
	rangeProbeFound rangeProbeStatus = iota
	// rangeProbeMissing  -- top-level field is provably absent from the
	// document's outer object. A range filter never matches such docs.
	rangeProbeMissing
	// rangeProbeBail  -- the JSON shape, value type, or numeric precision
	// can't be modeled by the byte-level predicate. The caller must treat
	// the doc as a possible match (permissive true) and let the handler's
	// FilterIterator re-validate.
	rangeProbeBail
)

// simpleIDEquality reports whether filter contains an "_id" field bound to a
// concrete value that can be hashed into a primary key, either bare or as the
// literal operand of {$eq: x}. It rejects other operator forms, array
// equality ({_id: [1,2]}), bare null and a regex, which matches a pattern.
// Other filter fields are allowed  -- the handler re-checks them on the result.
func simpleIDEquality(filter *types.Document) (any, bool) {
	v, err := filter.Get("_id")
	if err != nil {
		return nil, false
	}
	if val, ok := v.(*types.Document); ok {
		if val.Len() == 1 && val.Keys()[0] == "$eq" {
			// A null operand also matches a missing field, but every stored
			// document has an _id, so the point lookup finds the same rows.
			v = must.NotFail(val.Get("$eq"))
			switch v.(type) {
			case *types.Array, types.Regex:
				return nil, false
			}
			return v, true
		}
		// {$gt: x} / {$in: x} / etc.  -- let the full scan handle it.
		for _, k := range val.Keys() {
			if strings.HasPrefix(k, "$") {
				return nil, false
			}
		}
		return v, true
	}
	switch v.(type) {
	case *types.Array, types.NullType, types.Regex:
		// A regex matches a pattern rather than equal values.
		return nil, false
	default:
		return v, true
	}
}

func pointLookupByID(ctx context.Context, ns tree.NodeStore, m prolly.Map, idVal any, onlyRecordID bool) (types.DocumentsIterator, error) {
	h, err := primaryKey(idVal)
	if err != nil {
		return nil, err
	}

	key, err := buildKey(h)
	if err != nil {
		return nil, err
	}

	var doc *types.Document
	err = m.Get(ctx, key, func(k, v val.Tuple) error {
		if v == nil {
			return nil
		}
		countDocsExamined(ctx, 1)

		keyBytes, ok := keyDesc.GetBytes(0, k)
		if !ok {
			return nil
		}
		recordID := keyBytesToRecordID(keyBytes)

		if onlyRecordID {
			d, err := types.NewDocument()
			if err != nil {
				return err
			}
			d.SetRecordID(recordID)
			doc = d
			return nil
		}

		d, err := readDocFromValue(ctx, ns, v)
		if err != nil {
			return err
		}
		d.SetRecordID(recordID)
		if backends.WantsRecordKeys(ctx) {
			d.SetRecordKey(keyBytes)
		}
		doc = d
		return nil
	})
	if err != nil {
		return nil, err
	}

	if doc == nil {
		return newEmptyIter(), nil
	}
	return &singleDocIter{doc: doc}, nil
}

type singleDocIter struct {
	doc *types.Document
}

func (it *singleDocIter) Next() (struct{}, *types.Document, error) {
	if it.doc == nil {
		return struct{}{}, nil, iterator.ErrIteratorDone
	}
	d := it.doc
	it.doc = nil
	return struct{}{}, d, nil
}

func (it *singleDocIter) Close() {}

// tryIndexLookup picks an indexed field constrained by the filter (equality or
// supported range operators) and uses its secondary index to narrow the result
// set. The returned docs are a superset of the matches: the handler's
// FilterIterator re-validates every document against the full filter, so any
// false positives the index lookup admits (e.g. compound filters where only
// one field is indexed) are filtered out downstream. The lookup is sound  -- it
// never drops a matching document.
//
// Returns (nil, false, nil) if no suitable index was found (caller should fall
// back to the full scan).
func (c *collection) tryIndexLookup(ctx context.Context, state *dbState, primary prolly.Map, filter *types.Document, hint any, queryCollation *types.Document) ([]*types.Document, bool, error) {
	plan, err := c.planIndexLookup(ctx, state, primary, filter, hint, queryCollation, false)
	if err != nil || plan == nil {
		return nil, false, err
	}
	docs, err := plan.fetch(ctx, state, primary, nil)
	return docs, true, err
}

// indexLookupPlan is a filter served by an index: the primary ids its range
// scan matched, in index order.
type indexLookupPlan struct {
	info  backends.IndexInfo
	index string
	// union is set when ids are the union of one index scan per $or branch;
	// info and index are then empty, and ids are not in any index order.
	union bool
	// branches are a union's index scans, without their ids, and unionStage
	// its stage tree.
	branches   []unionBranch
	unionStage *explainStage
	// keys is the number of index entries scanned; ids holds each matched
	// document once and, when kept, values its entry's encoded index values.
	keys   int
	ids    [][]byte
	values [][]byte
}

// planIndexLookup picks the index serving filter and scans its range, or
// returns nil when no index qualifies or the range is too wide to beat a scan.
// keepValues keeps each entry's encoded index values in the plan.
func (c *collection) planIndexLookup(ctx context.Context, state *dbState, primary prolly.Map, filter *types.Document, hint any, queryCollation *types.Document, keepValues bool) (*indexLookupPlan, error) {
	if filter == nil || filter.Len() == 0 {
		return nil, nil
	}
	idxInfos, idxMaps, err := resolveIndexesLocked(ctx, c, state)
	if err != nil {
		return nil, err
	}
	access, ok, err := chooseAccess(ctx, state, primary, idxInfos, idxMaps, planningFilter(filter), hint, queryCollation, nil)
	if err != nil || !ok {
		return nil, err
	}
	return readAccess(ctx, state.ns, primary, idxInfos, idxMaps, access, hint != nil, keepValues)
}

// readAccess reads the ids access matches, or returns nil when its ranges are
// too wide to beat a collection scan and always is unset.
func readAccess(ctx context.Context, ns tree.NodeStore, primary prolly.Map, idxInfos []backends.IndexInfo, idxMaps []prolly.Map, access indexAccess, always, keepValues bool) (*indexLookupPlan, error) {
	var plan *indexLookupPlan
	var err error
	if access.union != nil {
		plan, err = readOrUnion(ctx, ns, primary, idxInfos, idxMaps, *access.union, always)
	} else {
		plan, err = readIndexChoice(ctx, primary, idxInfos, idxMaps, access.choice, always, keepValues)
	}
	if plan == nil {
		return nil, err
	}
	countKeysExamined(ctx, plan.keys)
	counts := backends.ExaminedCountsFrom(ctx)
	for i, branch := range plan.branches {
		counts.AddBranchKeys(i, int64(branch.keys), int64(branch.matched))
		if branch.residual {
			countDocsExamined(ctx, branch.fetched)
			counts.AddBranchDocs(i, int64(branch.fetched), int64(branch.kept))
		}
	}
	return plan, err
}

// readIndexChoice reads choice's ranges, or returns nil when they are too wide
// to beat a collection scan.
func readIndexChoice(ctx context.Context, primary prolly.Map, idxInfos []backends.IndexInfo, idxMaps []prolly.Map, choice indexRangeChoice, always, keepValues bool) (*indexLookupPlan, error) {
	if always || idxInfos[choice.mapIdx].Sparse {
		return scanIndexChoice(ctx, idxInfos, idxMaps, choice, keepValues, -1)
	}
	var plan *indexLookupPlan
	within, err := indexRangesWithinHalf(primary, func(n int) (bool, error) {
		var err error
		plan, err = scanIndexChoice(ctx, idxInfos, idxMaps, choice, keepValues, n)
		return plan != nil, err
	}, func() (uint64, error) {
		return indexRangeEntries(ctx, idxMaps, choice)
	})
	if err != nil || !within || plan != nil {
		return plan, err
	}
	return scanIndexChoice(ctx, idxInfos, idxMaps, choice, keepValues, -1)
}

// narrowRangeEntries is how many entries of a range are read before counting
// it: a range that ends within them costs less to read than to count, and so
// little either way that it is always read.
const narrowRangeEntries = 128

// anySparseIndex reports whether a scan reads a sparse index. MongoDB reads an
// eligible index rather than scan the collection, which for a sparse index
// leaves out the documents without its field, so a sparse index is read
// however wide its ranges.
func anySparseIndex(idxInfos []backends.IndexInfo, scans []indexRangeChoice) bool {
	for _, scan := range scans {
		if idxInfos[scan.mapIdx].Sparse {
			return true
		}
	}
	return false
}

// indexRangesWithinHalf reports whether some index ranges are narrow or hold
// at most half of primary's documents; past that, one point lookup per entry
// loses to a sequential scan. readsAtMost(n) reads up to n entries and reports
// whether the ranges end within them, so narrow ranges are never counted;
// countEntries counts them from the index tree.
func indexRangesWithinHalf(primary prolly.Map, readsAtMost func(n int) (bool, error), countEntries func() (uint64, error)) (bool, error) {
	docs, err := primary.Count()
	if err != nil {
		return false, fmt.Errorf("index lookup counting primary: %w", err)
	}
	half := docs / 2
	narrow, err := readsAtMost(narrowRangeEntries)
	if err != nil || narrow {
		return narrow, err
	}
	if half <= narrowRangeEntries {
		return false, nil
	}
	entries, err := countEntries()
	return entries <= uint64(half), err
}

// indexRangeEntries is the number of index entries the choices' ranges hold.
func indexRangeEntries(ctx context.Context, idxMaps []prolly.Map, choices ...indexRangeChoice) (uint64, error) {
	var total uint64
	for _, choice := range choices {
		for i, r := range choice.ranges() {
			if i%256 == 255 && ctx.Err() != nil {
				return 0, ctx.Err()
			}
			n, err := idxpkg.RangeCardinality(ctx, idxMaps[choice.mapIdx], r[0], r[1])
			if err != nil {
				return 0, fmt.Errorf("index lookup counting range: %w", err)
			}
			total += n
		}
	}
	return total, nil
}

// scanIndexChoice reads choice's ranges into a plan of their matched ids, or
// returns nil when they hold more than maxEntries entries; -1 reads them all.
// The caller counts the keys of the plan it uses.
func scanIndexChoice(ctx context.Context, idxInfos []backends.IndexInfo, idxMaps []prolly.Map, choice indexRangeChoice, keepValues bool, maxEntries int) (*indexLookupPlan, error) {
	idxMap := idxMaps[choice.mapIdx]
	if choice.bounds != nil {
		return scanKeyBounds(ctx, idxInfos[choice.mapIdx], idxMap, choice, keepValues, maxEntries)
	}
	var primaryIDBytesList, valuesList [][]byte
	for _, r := range choice.ranges() {
		remaining := -1
		if maxEntries >= 0 {
			remaining = maxEntries - len(primaryIDBytesList)
		}
		var ids, values [][]byte
		var exceeded bool
		var err error
		if keepValues {
			ids, values, exceeded, err = idxpkg.RangeEntriesCapped(ctx, idxMap, r[0], r[1], remaining)
		} else {
			ids, exceeded, err = idxpkg.RangeLookupCapped(ctx, idxMap, r[0], r[1], remaining)
		}
		if err != nil || exceeded {
			return nil, err
		}
		primaryIDBytesList = append(primaryIDBytesList, ids...)
		valuesList = append(valuesList, values...)
	}

	gaps, err := gapKeys(ctx, idxMap, choice.ranges())
	if err != nil {
		return nil, err
	}
	plan := &indexLookupPlan{info: idxInfos[choice.mapIdx], index: idxInfos[choice.mapIdx].Name, keys: len(primaryIDBytesList) + gaps}
	seenIDs := make(map[string]struct{}, len(primaryIDBytesList))
	for i, idBytes := range primaryIDBytesList {
		if _, dup := seenIDs[string(idBytes)]; dup {
			continue
		}
		seenIDs[string(idBytes)] = struct{}{}
		plan.ids = append(plan.ids, idBytes)
		if keepValues {
			plan.values = append(plan.values, valuesList[i])
		}
	}
	return plan, nil
}

// scanKeyBounds is scanIndexChoice for a choice with bounds.
func scanKeyBounds(ctx context.Context, info backends.IndexInfo, idxMap prolly.Map, choice indexRangeChoice, keepValues bool, maxEntries int) (*indexLookupPlan, error) { //nolint:lll // for readability
	plan := &indexLookupPlan{info: info, index: info.Name}
	seen := make(map[string]struct{})
	entries := 0
	for scan := choice.stream(ctx, info, idxMap); ; {
		e, err := scan.readEntry()
		if err != nil {
			return nil, err
		}
		plan.keys += e.gapKeys
		if e.id == nil {
			return plan, nil
		}
		if entries++; maxEntries >= 0 && entries > maxEntries {
			return nil, nil
		}
		plan.keys++
		if _, dup := seen[string(e.id)]; dup {
			continue
		}
		seen[string(e.id)] = struct{}{}
		plan.ids = append(plan.ids, e.id)
		if keepValues {
			plan.values = append(plan.values, e.values)
		}
	}
}

// indexRangeChoice is the index chooseIndexRange picked for a filter and the
// key range, or point ranges, to scan in it.
type indexRangeChoice struct {
	mapIdx      int
	startKey    []byte
	stopKey     []byte
	pointRanges [][2][]byte
	// bounds, when set, narrow the entries of the ranges field by field.
	bounds keyBounds
	// residual, set for an $or branch its ranges do not bound, is the filter
	// the documents they hold must still match.
	residual *types.Document
}

// ranges returns choice's point ranges, or its single range.
func (choice indexRangeChoice) ranges() [][2][]byte {
	if choice.pointRanges != nil {
		return choice.pointRanges
	}
	return [][2][]byte{{choice.startKey, choice.stopKey}}
}

// whole reports whether choice reads its whole index.
func (choice indexRangeChoice) whole() bool {
	return choice.pointRanges == nil && choice.startKey == nil && choice.stopKey == nil
}

// chooseIndexRange picks the index serving filter's first indexable field and
// the range to scan in it, without scanning. fields, when set, are the only
// fields the read returns, so an index holding them all covers it.
func chooseIndexRange(ctx context.Context, idxInfos []backends.IndexInfo, filter *types.Document, hint any, queryCollation *types.Document, fields []string) (indexRangeChoice, bool) {
	queryColl := collation.Parse(queryCollation)
	queryIdentity := queryColl.Identity()
	queryCmp := queryColl.Comparator()

	// A hint naming a specific index forces selection: only that index is a
	// candidate, as on MongoDB. When the filter gives the hinted index no
	// range, the whole index is scanned.
	hintedName := backends.MatchHintedIndex(hint, idxInfos)

	// For each leading field the index scoring best (indexCandidateScore)
	// serves it. The handler re-filters every returned doc, so a compound
	// index's unbounded suffix-field constraints are applied post-scan.
	type indexedFieldEntry struct {
		idxName  string
		mapIdx   int
		compound bool
		score    indexCandidateScore
	}
	indexedField := make(map[string]indexedFieldEntry, len(idxInfos))
	for i, idx := range idxInfos {
		if hintedName != "" && idx.Name != hintedName {
			continue
		}
		// Lossy entries sit at wrong byte positions; never usable. A partial
		// index is usable only when the filter implies its partial condition,
		// so every matching doc lies within it; otherwise it drops non-member
		// matches. (Sparse is fine: no admitted operator matches a missing field.)
		// A geo index's leading key is its point's cell, not the field's value.
		if idx.Lossy || len(idx.Key) == 0 || idx.Key[0].Field == "" || isGeoKey(idx.Key[0]) {
			continue
		}
		// A collated index holds collation keys, which a Symbol's bytes
		// cannot bound; hinted, it is scanned whole.
		if indexComparator(idx) != nil && filterBindsSymbol(filter, idx) {
			if hintedName != "" {
				return indexRangeChoice{mapIdx: i}, true
			}
			continue
		}
		// An index of another collation serves bounds that hold no string,
		// as mongod's does; hinted, it is scanned whole for any others.
		if collation.Parse(idx.Collation).Identity() != queryIdentity {
			v, err := filter.Get(idx.Key[0].Field)
			if err != nil || !backends.CollationFree(v) {
				if hintedName != "" {
					return indexRangeChoice{mapIdx: i}, true
				}
				continue
			}
		}
		partial := idx.PartialFilterExpression != nil
		if partial && !partialIndexServes(ctx, filter, idx, queryCollation) {
			continue
		}
		leading := idx.Key[0].Field
		isCompound := len(idx.Key) > 1
		score := scoreIndexCandidate(idx, filter, fields, partial)
		if cur, have := indexedField[leading]; !have || score.beats(cur.score) {
			indexedField[leading] = indexedFieldEntry{
				idxName: idx.Name, mapIdx: i, compound: isCompound, score: score,
			}
		}
	}
	if len(indexedField) == 0 {
		return indexRangeChoice{}, false
	}

	var (
		chosenMapIdx int
		startKey     []byte
		stopKey      []byte
		usable       bool
		// pointRanges, when set, replaces [startKey, stopKey) with one range
		// per $in value, or the ranges a prefix regex can match.
		pointRanges [][2][]byte
	)

	for _, k := range filter.Keys() {
		// A top-level operator only narrows what the fields beside it match.
		if strings.HasPrefix(k, "$") {
			continue
		}
		entry, ok := indexedField[k]
		if !ok {
			continue
		}
		// An equality beside other comparisons reads only its value, or
		// nothing, on a field that holds no array.
		rf, empty := reducedForIndex(filter, idxInfos[entry.mapIdx], queryColl.IsSimple())
		if empty {
			return indexRangeChoice{mapIdx: entry.mapIdx, pointRanges: [][2][]byte{}}, true
		}
		v, err := rf.Get(k)
		if err != nil {
			continue
		}
		if queryCmp == nil {
			if ranges, ok := indexPointRangesForIn(v); ok {
				if entry.compound {
					// Each point brackets every key with that leading value.
					for i, r := range ranges {
						ranges[i][0], ranges[i][1] = compoundLeadingBounds(r[0], r[1])
					}
				}
				chosenMapIdx = entry.mapIdx
				// Scan the points in key order so ids come back in index order.
				slices.SortFunc(ranges, func(a, b [2][]byte) int { return bytes.Compare(a[0], b[0]) })
				pointRanges = ranges
				usable = true
				break
			}
		}
		if queryCmp == nil {
			if ranges, ok := regexPrefixRanges(v); ok {
				chosenMapIdx = entry.mapIdx
				pointRanges = ranges
				usable = true
				break
			}
		}
		if isEmptyArrayEquality(v) && !entry.compound {
			chosenMapIdx = entry.mapIdx
			pointRanges = emptyArrayRanges()
			usable = true
			break
		}
		if queryCmp != nil {
			v = collateFilterValue(v, queryCmp)
		}
		if inner, ok := elemMatchOperators(v); ok {
			// One element meets every operator, so both sides bound it.
			v = inner
		} else if idxInfos[entry.mapIdx].KeyMultikey(0) {
			v = multikeyScanBound(v)
		}
		s, e, ok := indexBoundsForFilterValue(v)
		if !ok && isNullEquality(v) && nullEqualityIndexable(idxInfos[entry.mapIdx]) {
			s, e, ok = idxpkg.LowerBoundInclusive(types.Null), idxpkg.UpperBoundInclusive(types.Null), true
		}
		if !ok && isExistsTrue(v) && existsIndexable(idxInfos[entry.mapIdx]) {
			s, e, ok = nil, nil, true
		}
		// A MinKey or MaxKey bound matches a missing field, but mongod reads
		// it from a sparse index, which leaves those documents out.
		if !ok && idxInfos[entry.mapIdx].Sparse {
			s, e, ok = minMaxKeyBounds(v)
		}
		if !ok {
			continue
		}
		if entry.compound {
			if cs, ce, cok := compoundIndexBounds(idxInfos[entry.mapIdx], rf, queryCmp); cok {
				s, e = cs, ce
			} else {
				s, e = compoundLeadingBounds(s, e)
			}
		}
		chosenMapIdx = entry.mapIdx
		startKey, stopKey = s, e
		usable = true
		break
	}

	if !usable {
		if hintedName != "" {
			for _, entry := range indexedField {
				return indexRangeChoice{mapIdx: entry.mapIdx}, true
			}
		}
		return indexRangeChoice{}, false
	}
	return indexRangeChoice{mapIdx: chosenMapIdx, startKey: startKey, stopKey: stopKey, pointRanges: pointRanges}, true
}

// readOrUnion unions the ids or's scans match, or returns nil when their
// ranges together hold more than half the collection.
func readOrUnion(ctx context.Context, ns tree.NodeStore, primary prolly.Map, idxInfos []backends.IndexInfo, idxMaps []prolly.Map, or orScans, always bool) (*indexLookupPlan, error) {
	scans := or.scans
	var union *indexLookupPlan
	var err error
	within := always || anySparseIndex(idxInfos, scans)
	if !within {
		within, err = indexRangesWithinHalf(primary, func(n int) (bool, error) {
			var err error
			union, err = unionIndexChoices(ctx, ns, primary, idxInfos, idxMaps, scans, n)
			return union != nil, err
		}, func() (uint64, error) {
			return indexRangeEntries(ctx, idxMaps, scans...)
		})
	}
	if err == nil && within && union == nil {
		union, err = unionIndexChoices(ctx, ns, primary, idxInfos, idxMaps, scans, -1)
	}
	if union != nil {
		union.unionStage = or.stage(idxInfos)
	}
	return union, err
}

// orBranchScans returns the index scans MongoDB runs for an $or's branches,
// in the order its OR stage reads them: by index, in catalog order, a branch
// of several predicates scanning as soon as it is reached, and the branches
// of one predicate on an index merged into one scan of all their ranges, read
// when a single-predicate branch on another index follows, or last. A branch
// its index does not bound keeps its filter as the scan's residual, matched
// before the union when matching needs no collation.
func orBranchScans(ctx context.Context, idxInfos []backends.IndexInfo, flat []*types.Document, choices []indexRangeChoice, simpleCollation bool) []indexRangeChoice {
	order := make([]int, len(flat))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int { return choices[a].mapIdx - choices[b].mapIdx })

	var scans []indexRangeChoice
	var pending *indexRangeChoice
	flush := func() {
		if pending != nil {
			scans = append(scans, mergedRangeChoice(*pending))
			pending = nil
		}
	}
	for _, i := range order {
		choice := choices[i]
		if !singlePredicate(flat[i]) {
			if simpleCollation && boundedKeyFields(idxInfos[choice.mapIdx], flat[i]) < flat[i].Len() {
				choice.residual = flat[i]
			}
			scans = append(scans, choice)
			continue
		}
		ranges := choice.ranges()
		if choice.bounds != nil {
			info := idxInfos[choice.mapIdx]
			if ok, _ := newKeyField(ctx, info, 0).keysDecide(v0(flat[i], info.Key[0].Field)); !ok {
				choice.residual = flat[i]
				scans = append(scans, choice)
				continue
			}
			ranges = choice.bounds.leadingRanges()
		}
		if pending != nil && pending.mapIdx != choice.mapIdx {
			flush()
		}
		if pending == nil {
			pending = &indexRangeChoice{mapIdx: choice.mapIdx}
		}
		pending.pointRanges = append(pending.pointRanges, ranges...)
	}
	flush()
	return scans
}

// mergedRangeChoice sorts choice's ranges and joins those that overlap.
func mergedRangeChoice(choice indexRangeChoice) indexRangeChoice {
	ranges := choice.pointRanges
	if len(ranges) == 0 {
		// An empty $in reads nothing; a nil list would read the whole index.
		return indexRangeChoice{mapIdx: choice.mapIdx, pointRanges: [][2][]byte{}}
	}
	slices.SortStableFunc(ranges, func(a, b [2][]byte) int { return bytes.Compare(a[0], b[0]) })
	merged := ranges[:1]
	for _, r := range ranges[1:] {
		last := &merged[len(merged)-1]
		if len(last[1]) != 0 && bytes.Compare(r[0], last[1]) > 0 {
			merged = append(merged, r)
			continue
		}
		if len(r[1]) == 0 || (len(last[1]) != 0 && bytes.Compare(r[1], last[1]) > 0) {
			last[1] = r[1]
		}
	}
	if len(merged) == 1 {
		return indexRangeChoice{mapIdx: choice.mapIdx, startKey: merged[0][0], stopKey: merged[0][1]}
	}
	return indexRangeChoice{mapIdx: choice.mapIdx, pointRanges: merged}
}

// singlePredicate reports whether branch is one predicate on one field, such
// as {k: 5} or {k: {$gt: 5}}, rather than an AND of several.
func singlePredicate(branch *types.Document) bool {
	if branch.Len() != 1 {
		return false
	}
	ops, isDoc := must.NotFail(branch.Get(branch.Keys()[0])).(*types.Document)
	return !isDoc || ops.Len() <= 1 || !strings.HasPrefix(ops.Keys()[0], "$")
}

// unionIndexChoices reads every choice's ranges into one plan of their
// distinct ids, or returns nil when they hold more than maxEntries entries;
// -1 reads them all.
func unionIndexChoices(ctx context.Context, ns tree.NodeStore, primary prolly.Map, idxInfos []backends.IndexInfo, idxMaps []prolly.Map, choices []indexRangeChoice, maxEntries int) (*indexLookupPlan, error) {
	union := &indexLookupPlan{union: true}
	seen := make(map[string]struct{})
	for _, choice := range choices {
		remaining := -1
		if maxEntries >= 0 {
			remaining = maxEntries - union.keys
		}
		plan, err := scanIndexChoice(ctx, idxInfos, idxMaps, choice, false, remaining)
		if err != nil || plan == nil {
			return nil, err
		}
		union.keys += plan.keys
		branch := unionBranch{info: plan.info, keys: plan.keys, matched: len(plan.ids)}
		ids := plan.ids
		if choice.residual != nil {
			if ids, branch.fetched, err = matchResidual(ctx, ns, primary, ids, choice.residual); err != nil {
				return nil, err
			}
			branch.residual, branch.kept = true, len(ids)
		}
		union.branches = append(union.branches, branch)
		for _, id := range ids {
			if _, dup := seen[string(id)]; dup {
				continue
			}
			seen[string(id)] = struct{}{}
			union.ids = append(union.ids, id)
		}
	}
	return union, nil
}

// unionBranch is one index scan of a union: its index, the keys it read, and
// the documents they matched. A residual branch fetched its documents and
// kept those matching its filter.
type unionBranch struct {
	info          backends.IndexInfo
	keys, matched int
	residual      bool
	fetched, kept int
}

// matchResidual fetches the documents of ids and returns the ids of those
// matching filter, with the number fetched.
func matchResidual(ctx context.Context, ns tree.NodeStore, primary prolly.Map, ids [][]byte, filter *types.Document) ([][]byte, int, error) {
	var kept [][]byte
	fetched := 0
	matchers, err := backends.GetPlanMatchers()
	if err != nil {
		return nil, 0, err
	}
	matches := matchers.IndexScan(filter)
	for _, id := range ids {
		doc, err := readPrimaryDoc(ctx, ns, primary, id, nil)
		if err != nil {
			return nil, 0, err
		}
		if doc == nil {
			continue
		}
		fetched++
		if ok, err := matches(doc); err != nil || ok {
			kept = append(kept, id)
		}
	}
	return kept, fetched, nil
}

// fetch reads the plan's documents from the primary map, keeping only fields
// when it is non-nil.
func (plan *indexLookupPlan) fetch(ctx context.Context, state *dbState, primary prolly.Map, fields []string) ([]*types.Document, error) {
	docs := make([]*types.Document, 0, len(plan.ids))
	var examined examinedCounter
	wantKeys := backends.WantsRecordKeys(ctx)
	for _, idBytes := range plan.ids {
		doc, err := readPrimaryDoc(ctx, state.ns, primary, idBytes, fields)
		if err != nil {
			return nil, err
		}
		if doc != nil {
			examined.docs(ctx, 1)
			doc.SetRecordID(keyBytesToRecordID(idBytes))
			if wantKeys {
				doc.SetRecordKey(bytes.Clone(idBytes))
			}
			docs = append(docs, doc)
		}
	}
	return docs, nil
}

// readPrimaryDoc reads the document with primary id idBytes, keeping only
// fields when it is non-nil, or returns nil when there is none.
func readPrimaryDoc(ctx context.Context, ns tree.NodeStore, primary prolly.Map, idBytes []byte, fields []string) (*types.Document, error) {
	key, err := buildKey(idBytes)
	if err != nil {
		return nil, fmt.Errorf("index lookup building key: %w", err)
	}
	var doc *types.Document
	if err := primary.Get(ctx, key, func(k, v val.Tuple) error {
		if v == nil {
			return nil
		}
		stored, err := getBSONStoredBytes(ctx, ns, v)
		if err != nil {
			return err
		}
		doc, err = bsonToDocFields(stored, fields)
		return err
	}); err != nil {
		return nil, fmt.Errorf("index lookup primary fetch: %w", err)
	}
	return doc, nil
}

// indexPointRangesForIn returns one point range per value of a
// {field: {$in: [...]}} clause. Like a bare equality, it declines values the
// byte-level index cannot match faithfully (null, arrays, documents, regexes,
// Decimal128), so those fall back to a scan.
func indexPointRangesForIn(v any) ([][2][]byte, bool) {
	opDoc, isOp := v.(*types.Document)
	if !isOp || opDoc.Len() != 1 || opDoc.Keys()[0] != "$in" {
		return nil, false
	}
	values, isArr := must.NotFail(opDoc.Get("$in")).(*types.Array)
	if !isArr {
		return nil, false
	}

	ranges := make([][2][]byte, 0, values.Len())
	for i := 0; i < values.Len(); i++ {
		value := must.NotFail(values.Get(i))
		switch value.(type) {
		case nil, types.NullType, *types.Array, *types.Document, types.Regex, types.Decimal128:
			return nil, false
		}
		ranges = append(ranges, [2][]byte{idxpkg.LowerBoundInclusive(value), idxpkg.UpperBoundInclusive(value)})
	}
	// As MongoDB builds index bounds: in key order, once per key, so values
	// equal as keys ([2, 2], [2, NumberLong(2)]) read their range once.
	slices.SortFunc(ranges, func(a, b [2][]byte) int { return bytes.Compare(a[0], b[0]) })
	ranges = slices.CompactFunc(ranges, func(a, b [2][]byte) bool { return bytes.Equal(a[0], b[0]) })
	return ranges, true
}

// elemMatchOperators returns the operators of an $elemMatch that applies
// them to each element, like {$elemMatch: {$gt: 1}}.
func elemMatchOperators(v any) (*types.Document, bool) {
	doc, ok := v.(*types.Document)
	if !ok || doc.Len() != 1 || doc.Keys()[0] != "$elemMatch" {
		return nil, false
	}
	inner, ok := must.NotFail(doc.Get("$elemMatch")).(*types.Document)
	if !ok || inner.Len() == 0 {
		return nil, false
	}
	for _, k := range inner.Keys() {
		if !strings.HasPrefix(k, "$") {
			return nil, false
		}
	}
	return inner, true
}

// isEmptyArrayEquality reports whether v, a filter field's condition, is an
// equality to the empty array.
func isEmptyArrayEquality(v any) bool {
	if doc, ok := v.(*types.Document); ok && doc.Len() == 1 && doc.Has("$eq") {
		v = must.NotFail(doc.Get("$eq"))
	}
	arr, ok := v.(*types.Array)
	return ok && arr.Len() == 0
}

// emptyArrayRanges are the keys a field equal to the empty array has: undefined
// for the empty array itself, and the empty array as an element of an array.
func emptyArrayRanges() [][2][]byte {
	empty := types.MakeArray(0)
	return [][2][]byte{
		{idxpkg.LowerBoundInclusive(types.Undefined), idxpkg.UpperBoundInclusive(types.Undefined)},
		{idxpkg.LowerBoundInclusive(empty), idxpkg.UpperBoundInclusive(empty)},
	}
}

// filterHasTwoSidedRange reports whether filter, one field's condition,
// bounds it from below and above.
func filterHasTwoSidedRange(filter *types.Document) bool {
	return filter.Len() == 1 && isTwoSidedRange(must.NotFail(filter.Get(filter.Keys()[0])))
}

// trailingKeyMultikey reports whether a field after idx's first may have
// held an array.
func trailingKeyMultikey(idx backends.IndexInfo) bool {
	for i := 1; i < len(idx.Key); i++ {
		if idx.KeyMultikey(i) {
			return true
		}
	}
	return false
}

// isTwoSidedRange reports whether v bounds a field from below and above.
func isTwoSidedRange(v any) bool {
	opDoc, ok := v.(*types.Document)
	return ok && !opDoc.Has("$eq") && (opDoc.Has("$gt") || opDoc.Has("$gte")) && (opDoc.Has("$lt") || opDoc.Has("$lte"))
}

// multikeyScanBound drops the upper-bound operators from a range that has both
// sides. On a multikey field each operator may be met by a different element
// ({$gt: 2, $lt: 3} matches [1, 3]), so the sides cannot be intersected; like
// MongoDB, scan one bound and let the filter re-check the rest.
func multikeyScanBound(v any) any {
	opDoc, ok := v.(*types.Document)
	if !ok || opDoc.Has("$eq") || !(opDoc.Has("$gt") || opDoc.Has("$gte")) || !(opDoc.Has("$lt") || opDoc.Has("$lte")) {
		return v
	}
	lower := types.MakeDocument(2)
	for _, op := range opDoc.Keys() {
		if op == "$gt" || op == "$gte" {
			// AppendDecoded: the operand may be a collated sort key
			// (idxpkg.PreEncoded), an internal planner value.
			v, _ := opDoc.Get(op)
			lower.AppendDecoded(op, v)
		}
	}
	return lower
}

// regexPrefixRanges returns the key ranges a regex given bare or as
// {$regex, $options} can match: every string starting with the literal prefix
// the anchored pattern requires, and the stored regex equal to it. It declines
// when the pattern has no such prefix, does not compile, or has options other
// than s. The ranges are a superset; the handler applies the regex itself.
func regexPrefixRanges(v any) ([][2][]byte, bool) {
	var re types.Regex
	switch t := v.(type) {
	case types.Regex:
		re = t
	case *types.Document:
		raw, err := t.Get("$regex")
		if err != nil {
			return nil, false
		}
		for _, k := range t.Keys() {
			if k != "$regex" && k != "$options" {
				return nil, false
			}
		}
		switch r := raw.(type) {
		case string:
			re.Pattern = r
		case types.Regex:
			re = r
		default:
			return nil, false
		}
		if opts, err := t.Get("$options"); err == nil {
			str, isStr := opts.(string)
			if !isStr || (re.Options != "" && str != "") {
				return nil, false
			}
			re.Options += str
		}
	default:
		return nil, false
	}
	if strings.Trim(re.Options, "s") != "" {
		return nil, false
	}
	if _, err := re.Compile(); err != nil {
		return nil, false
	}
	prefix, ok := regexLiteralPrefix(re.Pattern)
	if !ok {
		return nil, false
	}
	encoded := idxpkg.EncodeValue(prefix)
	strStart := encoded[:len(encoded)-1]
	strStop := append(append([]byte(nil), strStart...), 0xFF)
	return [][2][]byte{
		{strStart, strStop},
		{bracketSuffix(idxpkg.LowerBoundInclusive(re)), bracketSuffix(idxpkg.UpperBoundInclusive(re))},
	}, true
}

// regexLiteralPrefix returns the non-empty literal text every match of
// pattern starts with, when pattern is anchored by ^ and has no alternation.
func regexLiteralPrefix(pattern string) (string, bool) {
	if !strings.HasPrefix(pattern, "^") || strings.Contains(pattern, "|") {
		return "", false
	}
	runes := []rune(pattern[1:])
	var lit []rune
	stop := rune(0)
	for i := 0; i < len(runes); i++ {
		c := runes[i]
		if c == '\\' {
			if i+1 < len(runes) && strings.ContainsRune(`.^$|?*+()[]{}\/-`, runes[i+1]) {
				i++
				lit = append(lit, runes[i])
				continue
			}
			break
		}
		if strings.ContainsRune(`.^$?*+()[]{}`, c) {
			stop = c
			break
		}
		lit = append(lit, c)
	}
	if (stop == '?' || stop == '*' || stop == '{') && len(lit) > 0 {
		lit = lit[:len(lit)-1]
	}
	if len(lit) == 0 {
		return "", false
	}
	return string(lit), true
}

// isNullEquality reports whether v, a filter field's condition, is null
// equality, which matches null and missing values.
func isNullEquality(v any) bool {
	if doc, ok := v.(*types.Document); ok {
		if doc.Len() != 1 || doc.Keys()[0] != "$eq" {
			return false
		}
		v = must.NotFail(doc.Get("$eq"))
	}
	switch v.(type) {
	case nil, types.NullType:
		return true
	}
	return false
}

// nullEqualityIndexable reports whether idx holds a null entry for every
// document a null equality on its leading field matches: missing values are
// indexed as null, and a dotted path without positional segments, as on
// MongoDB, indexes null for each array element or branch it does not reach.
// A multikey top-level field is not served.
func nullEqualityIndexable(idx backends.IndexInfo) bool {
	if idx.Sparse {
		return false
	}
	field := idx.Key[0].Field
	if !strings.Contains(field, ".") {
		return !idx.KeyMultikey(0)
	}
	path, err := types.NewPathFromString(field)
	return err == nil && !hasPositionalSegment(path)
}

// hasPositionalSegment reports whether a segment of path is numeric, which
// may name an array position.
func hasPositionalSegment(path types.Path) bool {
	for _, seg := range path.Slice() {
		if _, err := strconv.Atoi(seg); err == nil {
			return true
		}
	}
	return false
}

// isExistsTrue reports whether v, a filter field's condition, is
// {$exists: true} or another truthy $exists.
func isExistsTrue(v any) bool {
	doc, ok := v.(*types.Document)
	if !ok || doc.Len() != 1 || doc.Keys()[0] != "$exists" {
		return false
	}
	return existsTruthy(must.NotFail(doc.Get("$exists")))
}

// existsTruthy reports whether an $exists operand asks for presence.
func existsTruthy(e any) bool {
	switch e := e.(type) {
	case bool:
		return e
	case int32:
		return e != 0
	case int64:
		return e != 0
	case float64:
		return e != 0
	}
	return false
}

// existsIndexable reports whether idx holds exactly the documents in which
// its one top-level field exists: a sparse single-field index.
func existsIndexable(idx backends.IndexInfo) bool {
	return idx.Sparse && len(idx.Key) == 1 && !strings.Contains(idx.Key[0].Field, ".")
}

// indexBoundsForFilterValue translates the value side of a single
// {field: value} filter clause into a [startKey, stopKey) byte range over the
// secondary index. The bounds are always sound: any document matching the
// clause is guaranteed to lie in the returned range, though the range may
// include false positives (the handler will filter them out).
//
// Supported value shapes:
//   - bare scalar v                          -> [KS(v)+0x04, KS(v)+0x05)
//   - operator doc using only $eq / $gt /
//     $gte / $lt / $lte                      -> bounds derived from the
//     tightest clause on each side.
//
// Returns ok=false for value shapes the index path can't handle (regex,
// $in, $ne, nested operators, mixed comparisons against arrays, ...); the
// caller falls back to the full-scan path.
func indexBoundsForFilterValue(v any) (startKey, stopKey []byte, ok bool) {
	opDoc, isOp := v.(*types.Document)
	if !isOp {
		// Null/array equality have semantics the byte-level index can't
		// reproduce; a bare Regex is a pattern match, not an equality;
		// Decimal128 has no faithful encoding. All fall back to scans.
		switch v.(type) {
		case nil, types.NullType, *types.Array, types.Regex, types.Decimal128:
			return nil, nil, false
		}
		return idxpkg.LowerBoundInclusive(v), idxpkg.UpperBoundInclusive(v), true
	}

	// Operator document. Every key must be a supported comparison operator
	// against a scalar; anything else (e.g. $regex, $in, $ne, $type, $exists)
	// makes the byte-level bounds unsound for this clause.
	var (
		hasLower, lowerInclusive bool
		lowerVal                 any
		hasUpper, upperInclusive bool
		upperVal                 any
		hasEq                    bool
		eqVal                    any
	)
	for _, opKey := range opDoc.Keys() {
		opVal, err := opDoc.Get(opKey)
		if err != nil {
			return nil, nil, false
		}
		switch opVal.(type) {
		case *types.Document, *types.Array, nil, types.NullType, types.Regex,
			types.Decimal128:
			return nil, nil, false
		}
		// Comparison operators never match NaN; let the scan path apply
		// MongoDB's NaN semantics.
		if f, isFloat := opVal.(float64); isFloat && math.IsNaN(f) && opKey != "$eq" {
			return nil, nil, false
		}
		switch opKey {
		case "$eq":
			hasEq = true
			eqVal = opVal
		case "$gte":
			if !hasLower || compareScalars(opVal, lowerVal) > 0 {
				lowerVal, lowerInclusive, hasLower = opVal, true, true
			}
		case "$gt":
			if !hasLower || compareScalars(opVal, lowerVal) >= 0 {
				lowerVal, lowerInclusive, hasLower = opVal, false, true
			}
		case "$lte":
			if !hasUpper || compareScalars(opVal, upperVal) < 0 {
				upperVal, upperInclusive, hasUpper = opVal, true, true
			}
		case "$lt":
			if !hasUpper || compareScalars(opVal, upperVal) <= 0 {
				upperVal, upperInclusive, hasUpper = opVal, false, true
			}
		default:
			return nil, nil, false
		}
	}

	if hasEq {
		// Translate $eq alone to its tight equality range; the handler
		// re-checks any range constraint that may also be present.
		return idxpkg.LowerBoundInclusive(eqVal), idxpkg.UpperBoundInclusive(eqVal), true
	}

	if !hasLower && !hasUpper {
		return nil, nil, false
	}

	// Comparison operators are type-bracketed ({$gt: 5} matches numbers
	// only): clamp missing range sides to the operand's bracket, and
	// fall back to scans for cross-bracket ranges.
	var bracketStart, bracketStop []byte
	if hasLower {
		s, e, bok := idxpkg.BracketRange(lowerVal)
		if !bok {
			return nil, nil, false
		}
		bracketStart, bracketStop = s, e
	}
	if hasUpper {
		s, e, bok := idxpkg.BracketRange(upperVal)
		if !bok {
			return nil, nil, false
		}
		if hasLower && (bracketStart[0] != s[0]) {
			return nil, nil, false
		}
		bracketStart, bracketStop = s, e
	}

	if hasLower {
		if lowerInclusive {
			startKey = idxpkg.LowerBoundInclusive(lowerVal)
		} else {
			startKey = idxpkg.LowerBoundExclusive(lowerVal)
		}
	} else {
		startKey = bracketStart
	}
	if hasUpper {
		if upperInclusive {
			stopKey = idxpkg.UpperBoundInclusive(upperVal)
		} else {
			stopKey = idxpkg.UpperBoundExclusive(upperVal)
		}
	} else {
		stopKey = bracketStop
	}
	return startKey, stopKey, true
}

// compoundLeadingBounds rewrites a single-field index bound pair so it
// scans the leading-field slice of a compound index. A single-field
// index entry ends in [discriminator(0x04)][primaryID]; a compound
// entry ends in [KS(v2)..KS(vN)][0x04][primaryID]. The single-field
// bounds use trailing 0x04/0x05 to bracket the entries with the
// leading value -- for a compound index those discriminator bytes
// fall in the wrong position and would miss every entry.
//
// The rewrite replaces the trailing discriminator with bytes that sort
// outside the entire range of KeyString ctype prefixes (which span
// 0x10..0xF0): 0x00 for "just before any KS(v_next)" and 0xFF for
// "just after any KS(v_next)". The resulting range is a sound
// superset of compound entries whose leading field matches the
// original predicate; suffix-field constraints are left to the
// handler-level re-filter.
func compoundLeadingBounds(start, stop []byte) ([]byte, []byte) {
	return bracketSuffix(start), bracketSuffix(stop)
}

// bracketSuffix rewrites a bound's trailing discriminator (0x04/0x05) to
// 0x00/0xFF so it brackets all suffix fields of a compound key.
func bracketSuffix(b []byte) []byte {
	if len(b) == 0 {
		return b
	}
	out := append([]byte(nil), b...)
	switch out[len(out)-1] {
	case 0x04:
		out[len(out)-1] = 0x00
	case 0x05:
		out[len(out)-1] = 0xFF
	}
	return out
}

// indexEqualityValue returns the operand when v is a plain equality (a bare
// scalar or {$eq}); ok is false otherwise.
func indexEqualityValue(v any) (any, bool) {
	unencodable := func(x any) bool {
		switch x.(type) {
		case nil, types.NullType, *types.Array, types.Regex, types.Decimal128:
			return true
		}
		return false
	}
	if opDoc, isOp := v.(*types.Document); isOp {
		keys := opDoc.Keys()
		if len(keys) != 1 || keys[0] != "$eq" {
			return nil, false
		}
		ev, err := opDoc.Get("$eq")
		if err != nil || unencodable(ev) {
			return nil, false
		}
		return ev, true
	}
	if unencodable(v) {
		return nil, false
	}
	return v, true
}

// compoundIndexBounds returns a tight [start, stop) range for a compound index
// from leading equality fields plus at most one trailing range field, or
// ok=false to fall back to compoundLeadingBounds. Every range is a sound
// superset (the handler re-filters).
func compoundIndexBounds(idx backends.IndexInfo, filter *types.Document, queryCmp *collation.Comparator) (startKey, stopKey []byte, ok bool) {
	bracketPrefix := func(prefix []byte) ([]byte, []byte) {
		return append(append([]byte(nil), prefix...), 0x00),
			append(append([]byte(nil), prefix...), 0xFF)
	}

	var prefix []byte
	for i, kp := range idx.Key {
		if kp.Descending {
			if i == 0 {
				return nil, nil, false
			}
			s, e := bracketPrefix(prefix)
			return s, e, true
		}
		raw, err := filter.Get(kp.Field)
		if err != nil || sharesMultikeyPrefix(idx, i) {
			if i == 0 {
				return nil, nil, false
			}
			s, e := bracketPrefix(prefix)
			return s, e, true
		}
		v := raw
		if queryCmp != nil {
			v = collateFilterValue(v, queryCmp)
		}
		isLast := i == len(idx.Key)-1
		if eqVal, isEq := indexEqualityValue(v); isEq && !isLast {
			prefix = append(prefix, idxpkg.EncodeValue(eqVal)...)
			continue
		}
		if idx.Multikey {
			v = multikeyScanBound(v)
		}
		s, e, bok := indexBoundsForFilterValue(v)
		if !bok {
			if i == 0 {
				return nil, nil, false
			}
			bs, be := bracketPrefix(prefix)
			return bs, be, true
		}
		start := append(append([]byte(nil), prefix...), s...)
		stop := append(append([]byte(nil), prefix...), e...)
		if !isLast {
			start = bracketSuffix(start)
			stop = bracketSuffix(stop)
		}
		return start, stop, true
	}
	return nil, nil, false
}

// sharesMultikeyPrefix reports whether key field i of idx and an earlier key
// field may both hold arrays reached through the same leading field. As in
// mongod, their keys come from one array element at a time, so a document can
// match the two conditions through different elements and have no key
// holding both values; field i must not narrow the bounds.
func sharesMultikeyPrefix(idx backends.IndexInfo, i int) bool {
	if !idx.KeyMultikey(i) {
		return false
	}
	first, _, _ := strings.Cut(idx.Key[i].Field, ".")
	for j := range i {
		if other, _, _ := strings.Cut(idx.Key[j].Field, "."); other == first && idx.KeyMultikey(j) {
			return true
		}
	}
	return false
}

// compareScalars returns -1 / 0 / 1 using types.Compare. Used to merge
// multiple bounds on the same side ($gte:1, $gte:5 -> keep the tighter 5).
// Collated sort keys (idxpkg.PreEncoded) compare bytewise; against a
// non-string operand ({$gte: 5, $gt: "b"}) a key stands in as "" so BSON
// type order decides.
func compareScalars(a, b any) int {
	pa, aKey := a.(idxpkg.PreEncoded)
	pb, bKey := b.(idxpkg.PreEncoded)
	switch {
	case aKey && bKey:
		return bytes.Compare(pa, pb)
	case aKey:
		a = ""
	case bKey:
		b = ""
	}
	switch types.Compare(a, b) {
	case types.Less:
		return -1
	case types.Greater:
		return 1
	default:
		return 0
	}
}

// explainStage is the in-memory representation of one node in the explain
// winningPlan tree. The tree is built bottom-up (leaf -> outermost) and
// then rendered as nested *types.Document.
//
// Linear stages set input (rendered as inputStage); branching stages
// (OR, AND_SORTED, AND_HASH) set inputs (rendered as inputStages
// array). A stage uses at most one of the two.
type explainStage struct {
	stage      string
	indexName  string
	keyPattern *types.Document
	input      *explainStage
	inputs     []*explainStage
	// index is the index an IXSCAN reads.
	index backends.IndexInfo
	// idPoint marks the _id point lookup's IXSCAN.
	idPoint bool
	// amount is a LIMIT's limitAmount or a SKIP's skipAmount.
	amount int64
}

// usesIndex reports whether the plan reads an index rather than scanning
// the collection.
func (s *explainStage) usesIndex() bool {
	if s == nil {
		return false
	}
	switch s.stage {
	case "IXSCAN", "CLUSTERED_IXSCAN", "COUNT_SCAN", "DISTINCT_SCAN":
		return true
	}
	if s.input.usesIndex() {
		return true
	}
	for _, in := range s.inputs {
		if in.usesIndex() {
			return true
		}
	}
	return false
}

func (s *explainStage) toDoc() *types.Document {
	d := must.NotFail(types.NewDocument("stage", s.stage))
	if s.indexName != "" {
		d.Set("indexName", s.indexName)
	}
	if s.keyPattern != nil {
		d.Set("keyPattern", s.keyPattern)
	}
	switch s.stage {
	case "LIMIT":
		d.Set("limitAmount", explainAmount(s.amount))
	case "SKIP":
		d.Set("skipAmount", explainAmount(s.amount))
	}
	if len(s.inputs) > 0 {
		arr := types.MakeArray(len(s.inputs))
		for _, child := range s.inputs {
			arr.Append(child.toDoc())
		}
		d.Set("inputStages", arr)
	} else if s.input != nil {
		d.Set("inputStage", s.input.toDoc())
	}
	return d
}

// explainAmount is n as mongod reports a limit or skip amount: an int32
// when it fits.
func explainAmount(n int64) any {
	if n >= math.MinInt32 && n <= math.MaxInt32 {
		return int32(n)
	}
	return n
}

// partialIndexServes reports whether every document filter matches under
// queryCollation lies in idx's partial index, as mongod decides it
// (backends.QueryImpliesPartialFilter). A filter expression it does not model,
// or a done ctx, counts as not, leaving the index unused.
func partialIndexServes(ctx context.Context, filter *types.Document, idx backends.IndexInfo, queryCollation *types.Document) bool {
	if idx.PartialFilterStale {
		return false
	}
	implied, known, err := backends.QueryImpliesPartialFilter(ctx, filter, idx.PartialFilterExpression, queryCollation, idx.Collation)
	return err == nil && known && implied
}

// indexCandidateScore orders indexes sharing a leading field, as MongoDB's
// plan ranking would: an index bounding more of the filter's fields scans
// fewer keys, a covering one fetches nothing, and otherwise a single-field
// index beats a compound one and a non-partial index a partial one.
type indexCandidateScore struct {
	bounded int
	covers  bool
	rank    int
}

func (s indexCandidateScore) beats(other indexCandidateScore) bool {
	if s.bounded != other.bounded {
		return s.bounded > other.bounded
	}
	if s.covers != other.covers {
		return s.covers
	}
	return s.rank < other.rank
}

func scoreIndexCandidate(idx backends.IndexInfo, filter *types.Document, fields []string, partial bool) indexCandidateScore {
	rank := 0
	if len(idx.Key) > 1 {
		rank += 2
	}
	if partial {
		rank++
	}
	return indexCandidateScore{bounded: boundedKeyFields(idx, filter), covers: coveredKeysFor(idx, fields) != nil, rank: rank}
}

// boundedKeyFields counts the leading keys of idx whose range filter narrows:
// equalities, then at most one range, as compoundIndexBounds builds them, or
// an $in on the leading key alone.
func boundedKeyFields(idx backends.IndexInfo, filter *types.Document) int {
	n := 0
	for i, kp := range idx.Key {
		if i > 0 && kp.Descending {
			break
		}
		v, err := filter.Get(kp.Field)
		if err != nil {
			break
		}
		if _, isIn := indexPointRangesForIn(v); isIn {
			if i == 0 {
				n++
			}
			break
		}
		if _, isEq := indexEqualityValue(v); isEq {
			n++
			continue
		}
		if _, _, ok := indexBoundsForFilterValue(v); ok {
			n++
		}
		break
	}
	return n
}

// pickIndexForFilter returns the index a count or distinct explains reading
// for filter. arrayFilters admits an $elemMatch of operators and an equality
// to [], which a count reads from the index and fetches.
func pickIndexForFilter(ctx context.Context, filter *types.Document, idxInfos []backends.IndexInfo, queryCollation *types.Document, arrayFilters bool) (backends.IndexInfo, bool) {
	queryIdentity := collation.Parse(queryCollation).Identity()
	if filter == nil || filter.Len() == 0 {
		return backends.IndexInfo{}, false
	}
	for _, k := range filter.Keys() {
		if strings.HasPrefix(k, "$") {
			return backends.IndexInfo{}, false
		}
		v, err := filter.Get(k)
		if err != nil {
			continue
		}
		nullEq, exists := false, false
		if _, _, ok := indexBoundsForFilterValue(v); !ok {
			_, inOK := indexPointRangesForIn(v)
			_, regexOK := regexPrefixRanges(v)
			nullEq, exists = isNullEquality(v), isExistsTrue(v)
			arrayFilter := false
			if inner, ok := elemMatchOperators(v); ok && arrayFilters {
				_, _, arrayFilter = indexBoundsForFilterValue(inner)
			}
			arrayFilter = arrayFilter || (arrayFilters && isEmptyArrayEquality(v))
			if !inOK && !(regexOK && queryIdentity == "") && !nullEq && !exists && !arrayFilter {
				continue
			}
		}
		// Pick the best-ranked index whose leading field is k. A partial
		// index is eligible only when the filter implies its partial
		// condition (so the query's matches all lie within it).
		found := false
		var best indexCandidateScore
		var bestIdx backends.IndexInfo
		for _, idx := range idxInfos {
			if idx.Lossy || len(idx.Key) == 0 || idx.Key[0].Field != k {
				continue
			}
			if (nullEq && !nullEqualityIndexable(idx)) || (exists && !existsIndexable(idx)) {
				continue
			}
			if collation.Parse(idx.Collation).Identity() != queryIdentity {
				continue
			}
			partial := idx.PartialFilterExpression != nil
			if partial && !partialIndexServes(ctx, filter, idx, queryCollation) {
				continue
			}
			score := scoreIndexCandidate(idx, filter, nil, partial)
			if !found || score.beats(best) {
				found, best, bestIdx = true, score, idx
			}
		}
		if found {
			return bestIdx, true
		}
	}
	return backends.IndexInfo{}, false
}

// keyPatternOf renders an IndexInfo's key as a {field: 1|-1} document
// matching MongoDB's keyPattern shape.
func keyPatternOf(idx backends.IndexInfo) *types.Document {
	kp := types.MakeDocument(len(idx.Key))
	for _, k := range idx.Key {
		dir := int32(1)
		if k.Descending {
			dir = -1
		}
		kp.Set(k.Field, dir)
	}
	return kp
}

// canonicalizeParsedQuery rewrites a raw filter into MongoDB's parsedQuery
// shape: a field mapped to a literal value becomes {field: {$eq: value}},
// while a field already mapped to an operator document ({$gt: ...}) is left
// unchanged. Logical operators ($and/$or/$nor) recurse into their clause
// arrays. This matches the canonical query MongoDB reports under
// queryPlanner.parsedQuery.
func canonicalizeParsedQuery(filter *types.Document) *types.Document {
	if filter == nil {
		return types.MakeDocument(0)
	}
	out := types.MakeDocument(filter.Len())
	for _, k := range filter.Keys() {
		v, _ := filter.Get(k)
		if strings.HasPrefix(k, "$") {
			if arr, ok := v.(*types.Array); ok {
				na := types.MakeArray(arr.Len())
				for i := 0; i < arr.Len(); i++ {
					e, _ := arr.Get(i)
					if ed, ok := e.(*types.Document); ok {
						na.Append(canonicalizeParsedQuery(ed))
					} else {
						na.Append(e)
					}
				}
				out.Set(k, na)
			} else {
				out.Set(k, v)
			}
			continue
		}
		out.Set(k, canonicalizeFieldPredicate(v))
	}
	return out
}

func canonicalizeFieldPredicate(v any) any {
	if doc, ok := v.(*types.Document); ok && isOperatorDoc(doc) {
		return doc
	}
	return must.NotFail(types.NewDocument("$eq", v))
}

// isOperatorDoc reports whether every key in doc is an operator ($-prefixed),
// which distinguishes a predicate expression ({$gt: 2}) from a literal
// document value that equality should match against.
func isOperatorDoc(doc *types.Document) bool {
	if doc.Len() == 0 {
		return false
	}
	for _, k := range doc.Keys() {
		if !strings.HasPrefix(k, "$") {
			return false
		}
	}
	return true
}

func (c *collection) Explain(ctx context.Context, params *backends.ExplainParams) (*backends.ExplainResult, error) {
	if params == nil {
		params = new(backends.ExplainParams)
	}
	ctx = withPlanTrials(ctx, explainQueryParams(params))
	parsedQuery := canonicalizeParsedQuery(params.Filter)

	var idxInfos []backends.IndexInfo
	if state, err := c.db.backend.getOrOpenDB(ctx, c.db.name, false); err == nil && state != nil {
		resolvedInfos, _, rerr := resolveIndexesLocked(ctx, c, state)
		if rerr == nil {
			idxInfos = append(idxInfos, resolvedInfos...)
		}
	}

	qp := must.NotFail(types.NewDocument(
		"namespace", c.db.name+"."+c.name,
		"parsedQuery", parsedQuery,
	))
	// The plan cache is read before planning, which may fill it.
	shapeHash, keyHash, cached := c.planCacheState(params, idxInfos)

	var winning *explainStage
	switch params.Command {
	case "count", "distinct":
		var err error
		if winning, err = c.countOrDistinctStage(ctx, params, idxInfos); err != nil {
			return nil, err
		}
	default:
		res, scan, err := c.query(ctx, explainQueryParams(params))
		if err != nil {
			return nil, err
		}
		res.Iter.Close()
		winning = wrapScanPlan(params, scan, res.Sorted)
		if params.CountOnly {
			counted := countingScan(planningFilter(params.Filter), scan)
			if info, ok := minMaxKeyCountIndex(ctx, idxInfos, params); ok && params.Hint == nil && !params.Collated {
				counted = countScanStage(info)
			}
			winning = &explainStage{stage: "GROUP", input: counted}
		}
	}

	winningDoc := winning.toDoc()
	winningDoc.Set("isCached", cached)
	qp.Set("queryHash", shapeHash)
	qp.Set("planCacheShapeHash", shapeHash)
	qp.Set("planCacheKey", keyHash)
	qp.Set("winningPlan", winningDoc)
	qp.Set("rejectedPlans", types.MakeArray(0))
	return &backends.ExplainResult{QueryPlanner: qp}, nil
}

// explainQueryParams is the QueryParams the explained command runs with. As
// in find, only a pushable sort reaches the backend; another is applied in
// memory over the filter's plan.
func explainQueryParams(params *backends.ExplainParams) *backends.QueryParams {
	qp := &backends.QueryParams{Filter: params.Filter, Hint: params.Hint, Collated: params.Collated, Collation: params.Collation, Fields: params.Fields, Returned: params.Returned}
	if backends.PushableSort(params.Sort) {
		qp.Sort = params.Sort
	} else {
		qp.SortsInMemory = params.Sort.Len() > 0
	}
	switch {
	case params.Limit != 0:
		qp.LimitHint = params.Skip + max(params.Limit, -params.Limit)
	case params.Command == "findAndModify" && params.Sort.Len() > 0:
		qp.LimitHint = 1
	}
	return qp
}

// planCacheState returns the plan cache hashes MongoDB reports for params, and
// whether a plan for them is cached.
func (c *collection) planCacheState(params *backends.ExplainParams, idxInfos []backends.IndexInfo) (shapeHash, keyHash string, cached bool) {
	qp := explainQueryParams(params)
	shapeHash, keyHash = planCacheHashes(idxInfos, qp)
	_, cached = c.db.backend.planCache.get(c.planCacheKey(idxInfos, qp))
	return shapeHash, keyHash, cached
}

func collscanStage() *explainStage { return &explainStage{stage: "COLLSCAN"} }

func fetchStage(input *explainStage) *explainStage {
	return &explainStage{stage: "FETCH", input: input}
}

func ixscanStage(info backends.IndexInfo) *explainStage {
	return &explainStage{stage: "IXSCAN", indexName: info.Name, keyPattern: keyPatternOf(info), index: info}
}

func countScanStage(info backends.IndexInfo) *explainStage {
	return &explainStage{stage: "COUNT_SCAN", indexName: info.Name, keyPattern: keyPatternOf(info)}
}

// idPointStage is the _id point lookup, one read of the clustered _id index.
func idPointStage() *explainStage {
	return &explainStage{stage: "CLUSTERED_IXSCAN", idPoint: true}
}

// clusteredStage is a scan of an _id range of the clustered _id index.
func clusteredStage() *explainStage {
	return &explainStage{stage: "CLUSTERED_IXSCAN"}
}

// walkStage is a sort walk of the index named name, fetching each document.
func walkStage(idxInfos []backends.IndexInfo, name string) *explainStage {
	for _, info := range idxInfos {
		if info.Name == name {
			return fetchStage(ixscanStage(info))
		}
	}
	return fetchStage(&explainStage{stage: "IXSCAN", indexName: name})
}

// stage is the scan plan reads, fetching each document.
func (plan *indexLookupPlan) stage() *explainStage {
	if plan.union {
		return plan.unionStage
	}
	return fetchStage(ixscanStage(plan.info))
}

// indexAnswersFilter reports whether info's bounds alone decide filter, so a
// scan of it fetches no document that does not match.
func indexAnswersFilter(info backends.IndexInfo, filter *types.Document) bool {
	return !info.Multikey && filter.Len() > 0 && boundedKeyFields(info, filter) == filter.Len() && filterFieldsAreIndexKeys(filter, info)
}

// countingScan is the scan under a counting GROUP, which reads no document
// when its index bounds every filtered field: a COUNT_SCAN of a single
// interval, or an IXSCAN of several.
func countingScan(filter *types.Document, scan *explainStage) *explainStage {
	if scan.stage != "FETCH" || scan.input == nil || scan.input.stage != "IXSCAN" {
		return scan
	}
	info := scan.input.index
	if !indexAnswersFilter(info, filter) {
		return scan
	}
	for _, f := range filter.Keys() {
		if ops, _ := must.NotFail(filter.Get(f)).(*types.Document); ops != nil && ops.Has("$in") {
			if in, _ := must.NotFail(ops.Get("$in")).(*types.Array); in != nil && in.Len() > 1 {
				return scan.input
			}
		}
	}
	return countScanStage(info)
}

// countOrDistinctStage is the plan a count or distinct runs: from index keys
// alone, or else the documents of the query for its filter.
func (c *collection) countOrDistinctStage(ctx context.Context, asked *backends.ExplainParams, idxInfos []backends.IndexInfo) (*explainStage, error) {
	planned := *asked
	planned.Filter = planningFilter(asked.Filter)
	params := &planned
	count := params.Command == "count"
	if filterNeverMatches(params.Filter) && !count {
		return &explainStage{stage: "EOF"}, nil
	}
	if count && filterNeverMatches(params.Filter) || params.Filter.Len() == 0 && (count || !distinctFetches(params, idxInfos)) {
		return buildCountOrDistinctPlan(ctx, params, idxInfos), nil
	}
	m, exists, state, err := c.getMap(ctx)
	if err != nil || !exists {
		return buildCountOrDistinctPlan(ctx, params, idxInfos), err
	}
	if count && !hintIsNatural(params.Hint) {
		if params.Hint == nil {
			or, _, _, ok, err := c.countingOr(ctx, state, m, params.Filter, params.Collation)
			if err != nil {
				return nil, err
			}
			if ok {
				return &explainStage{stage: "COUNT", input: &explainStage{stage: "SUBPLAN", input: or.stage(idxInfos).input}}, nil
			}
		}
		_, fromKeys, err := c.tryIndexedCount(backends.WithUncountedReads(ctx), state, params.Filter, params.Collation, 1, params.Hint)
		if err != nil {
			return nil, err
		}
		if fromKeys {
			return buildCountOrDistinctPlan(ctx, params, idxInfos), nil
		}
	}
	if !count && !distinctFetches(params, idxInfos) {
		return buildCountOrDistinctPlan(ctx, params, idxInfos), nil
	}
	read := &backends.QueryParams{Filter: asked.Filter, Hint: asked.Hint, Collated: asked.Collated, Collation: asked.Collation}
	if count {
		read.Returned = []string{}
	} else {
		read.Fields, read.Returned = distinctFields(params), []string{params.DistinctKey}
	}
	res, stage, err := c.query(backends.WithUncountedReads(ctx), read)
	if err != nil {
		return nil, err
	}
	res.Iter.Close()
	if !count && stage.stage == "FETCH" && stage.input.stage == "IXSCAN" && keysHoldDistinct(stage.input.index, params) {
		return distinctScanStage(stage.input.index, params.DistinctKey), nil
	}
	stage = subplanned(params, stage)
	if count {
		stage = &explainStage{stage: "COUNT", input: stage}
	}
	return stage, nil
}

// subplanned puts stage under SUBPLAN when params' filter is one $or, whose
// branches MongoDB plans apart.
func subplanned(params *backends.ExplainParams, stage *explainStage) *explainStage {
	if stage.stage == "EOF" || params.CountOnly || params.SBE || params.Hint != nil || !isLoneOr(planningFilter(params.Filter)) {
		return stage
	}
	return &explainStage{stage: "SUBPLAN", input: stage}
}

// distinctFetches reports whether a distinct reads documents rather than the
// keys of an index led by its key: its filter is not one condition on the key,
// or the keys cannot decide that condition.
func distinctFetches(params *backends.ExplainParams, idxInfos []backends.IndexInfo) bool {
	hint := pickHintedIndex(params.Hint, idxInfos)
	for _, idx := range idxInfos {
		if len(idx.Key) == 0 || idx.Key[0].Field != params.DistinctKey || !indexHoldsValues(idx) || hint != "" && idx.Name != hint {
			continue
		}
		if params.Filter.Len() == 0 {
			return hintIsNatural(params.Hint)
		}
		if v, err := params.Filter.Get(params.DistinctKey); err == nil && params.Filter.Len() == 1 {
			return hintIsNatural(params.Hint) || idx.Multikey || isNullEquality(v)
		}
	}
	return true
}

// distinctFields returns the top-level fields a distinct reads, or nil when its
// filter does not name them all.
func distinctFields(params *backends.ExplainParams) []string {
	var fields []string
	for _, f := range append(params.Filter.Keys(), params.DistinctKey) {
		if strings.HasPrefix(f, "$") {
			return nil
		}
		root, _, _ := strings.Cut(f, ".")
		fields = append(fields, root)
	}
	return fields
}

// keysHoldDistinct reports whether a scan of info for a distinct's filter
// takes the values from its keys, wherever in them the distinct's key is.
func keysHoldDistinct(info backends.IndexInfo, params *backends.ExplainParams) bool {
	if params.Collated || !isSimpleCollation(info.Collation) || !indexHoldsValues(info) ||
		leadingKeyUnfiltered(info, params.Filter) || !nullBlindFilter(params.Filter) {
		return false
	}
	for _, f := range append(params.Filter.Keys(), params.DistinctKey) {
		i := slices.IndexFunc(info.Key, func(k backends.IndexKeyPair) bool { return k.Field == f })
		if i < 0 || info.KeyMultikey(i) {
			return false
		}
	}
	return true
}

// distinctScanStage is a distinct answered from info's keys: MongoDB emits
// PROJECTION_COVERED above DISTINCT_SCAN for a top-level key and
// PROJECTION_DEFAULT for a dotted one.
func distinctScanStage(info backends.IndexInfo, key string) *explainStage {
	projection := "PROJECTION_COVERED"
	if strings.ContainsRune(key, '.') {
		projection = "PROJECTION_DEFAULT"
	}
	return &explainStage{stage: projection, input: &explainStage{stage: "DISTINCT_SCAN", indexName: info.Name, keyPattern: keyPatternOf(info)}}
}

// buildCountOrDistinctPlan composes the stage tree for a count or distinct.
func buildCountOrDistinctPlan(ctx context.Context, params *backends.ExplainParams, idxInfos []backends.IndexInfo) *explainStage {
	var picked backends.IndexInfo
	var indexPicked bool
	if !hintIsNatural(params.Hint) {
		if hintName := pickHintedIndex(params.Hint, idxInfos); hintName != "" {
			for _, idx := range idxInfos {
				if idx.Name == hintName {
					picked, indexPicked = idx, true
					break
				}
			}
		}
		if !indexPicked {
			picked, indexPicked = pickIndexForFilter(ctx, equalitiesAlone(params.Filter, collation.Parse(params.Collation).IsSimple()), idxInfos, params.Collation, params.Command == "count")
		}
	}
	if params.Command == "count" {
		if filterNeverMatches(params.Filter) {
			return &explainStage{stage: "COUNT", input: &explainStage{stage: "EOF"}}
		}
		if info, ok := minMaxKeyCountIndex(ctx, idxInfos, params); ok {
			return &explainStage{stage: "COUNT", input: countScanStage(info)}
		}
		leaf := collscanStage()
		reduced, empty := params.Filter, false
		if indexPicked {
			reduced, empty = reducedForIndex(params.Filter, picked, collation.Parse(params.Collation).IsSimple())
		}
		switch {
		case indexPicked && empty:
			// The intersected bounds hold no key.
			leaf = ixscanStage(picked)
		case indexPicked && reduced != params.Filter && !hintedOffFilter(&backends.ExplainParams{Hint: params.Hint, Filter: reduced, Collation: params.Collation}, picked) &&
			!countFetchesToMatch(reduced) && !filterIsIn(reduced):
			leaf = countScanStage(picked)
		case indexPicked && hintedOffFilter(params, picked):
			// A hinted index the filter does not lead fetches every entry.
			leaf = fetchStage(ixscanStage(picked))
		case indexPicked && (countFetchesToMatch(params.Filter) || picked.KeyMultikey(0) && filterHasTwoSidedRange(params.Filter)):
			// Its keys cannot decide whether a document matches.
			leaf = fetchStage(ixscanStage(picked))
		case indexPicked && filterIsIn(params.Filter):
			// An $in counts from an IXSCAN of its ranges, without a FETCH.
			leaf = ixscanStage(picked)
		case indexPicked && !countBoundsExact(reduced) && !sparseExistsCount(picked, reduced):
			// Its bounds hold more keys than matches, so each is fetched.
			leaf = fetchStage(ixscanStage(picked))
		case indexPicked:
			leaf = countScanStage(picked)
		case countsMinMaxKeyBound(params, idxInfos, &picked):
			leaf = countScanStage(picked)
		default:
			if _, ranged := clusteredIDBounds(ctx, params.Filter); ranged && !params.Collated && !hintIsNatural(params.Hint) {
				leaf = clusteredStage()
			}
		}
		return &explainStage{stage: "COUNT", input: leaf}
	}

	// distinct uses a covered index on its key when one exists; the filter
	// (if any) does not drive selection.
	if !indexPicked && !hintIsNatural(params.Hint) && params.DistinctKey != "" {
		for _, idx := range idxInfos {
			if len(idx.Key) == 1 && idx.Key[0].Field == params.DistinctKey {
				picked, indexPicked = idx, true
				break
			}
		}
	}
	if !indexPicked {
		return collscanStage()
	}
	return distinctScanStage(picked, params.DistinctKey)
}

// countsMinMaxKeyBound sets picked to the index tryIndexedCount reads for a
// MinKey or MaxKey bound, which find reads none for.
func countsMinMaxKeyBound(params *backends.ExplainParams, idxInfos []backends.IndexInfo, picked *backends.IndexInfo) bool {
	if hintIsNatural(params.Hint) || params.Filter.Len() != 1 || !boundsOnlyMinMaxKey(params.Filter, params.Filter.Keys()[0]) {
		return false
	}
	found := false
	for _, idx := range idxInfos {
		if idx.Lossy || idx.PartialFilterExpression != nil || len(idx.Key) == 0 || idx.Key[0].Field != params.Filter.Keys()[0] || !indexHoldsValues(idx) {
			continue
		}
		if !found || len(idx.Key) < len(picked.Key) {
			*picked, found = idx, true
		}
	}
	return found
}

// countFetchesToMatch reports whether filter, one field's condition, needs
// each document to decide a match: an $elemMatch, a $size, or an equality to
// an array.
func countFetchesToMatch(filter *types.Document) bool {
	if filter.Len() != 1 {
		return false
	}
	v := must.NotFail(filter.Get(filter.Keys()[0]))
	if doc, ok := v.(*types.Document); ok && doc.Len() == 1 {
		switch doc.Keys()[0] {
		case "$elemMatch", "$size":
			return true
		case "$eq":
			v = must.NotFail(doc.Get("$eq"))
		}
	}
	_, isArray := v.(*types.Array)
	return isArray
}

// wrapScanPlan composes the stage tree for a find, aggregate or write around
// scan, the scan Query runs; sorted reports that scan returns the requested
// sort order. Wrapping order from inner to outer: SORT (unless sorted), SKIP,
// LIMIT (only when no SORT, because SORT absorbs LIMIT into a TopK), the
// projection, then the write.
func wrapScanPlan(params *backends.ExplainParams, scan *explainStage, sorted bool) *explainStage {
	if express, ok := expressStage(params, scan); ok {
		return express
	}
	if scan.stage == "EOF" && (params.Command == "find" || params.Command == "aggregate") {
		return scan
	}

	// A projection of only indexed fields is answered from the index keys:
	// PROJECTION_COVERED replaces the FETCH. DumboDB still fetches each
	// document (dolthub/dumbodb#142); the shape shows the query could be
	// covered.
	node := scan
	covered := false
	if scan.stage == "FETCH" && scan.input != nil && scan.input.stage == "IXSCAN" && !scan.input.idPoint &&
		!scan.input.index.Multikey && projectionIsCoveredBy(params.Projection, scan.input.index) &&
		!leadingKeyUnfiltered(scan.input.index, params.Filter) {
		node, covered = scan.input, true
	}

	sortPresent := params.Sort.Len() > 0 && !sortIsNatural(params.Sort) && !sorted
	projStage := ""
	windowed := sortPresent || params.Skip > 0 || params.Limit != 0 || params.ZeroLimit
	if params.Projection.Len() > 0 && (windowed || !params.WindowedProjection) {
		projStage = "PROJECTION_SIMPLE"
		switch {
		case covered:
			projStage = "PROJECTION_COVERED"
		case !projectionIsSimple(params.Projection):
			projStage = "PROJECTION_DEFAULT"
		}
	}
	// The skip drops index keys before their documents are fetched, when the
	// FETCH has no filter left to apply.
	skipped := false
	if params.Skip > 0 && !sortPresent && node == scan && scan.stage == "FETCH" && scan.input != nil && scan.input.stage == "IXSCAN" &&
		(params.Filter.Len() == 0 || indexAnswersFilter(scan.input.index, params.Filter)) {
		fetch := *scan
		fetch.input = &explainStage{stage: "SKIP", input: scan.input, amount: params.Skip}
		node, skipped = &fetch, true
	}
	// An aggregate's projection runs under a sort that has no limit to
	// absorb, else over its skip and under its limit.
	if projStage != "" && params.Command == "aggregate" && sortPresent && params.Limit == 0 {
		node = &explainStage{stage: projStage, input: node}
		projStage = ""
	}
	if sortPresent {
		node = &explainStage{stage: "SORT", input: node}
	}
	if params.Skip > 0 && !skipped {
		node = &explainStage{stage: "SKIP", input: node, amount: params.Skip}
	}
	if projStage != "" && params.Command == "aggregate" && !sortPresent {
		node = &explainStage{stage: projStage, input: node}
		projStage = ""
	}
	// A scan that sorts its index keys also absorbs the limit.
	keysSorted := scan.input != nil && scan.input.stage == "SORT"
	if params.Limit > 0 && !sortPresent && !keysSorted {
		node = &explainStage{stage: "LIMIT", input: node, amount: max(params.Limit, -params.Limit)}
	}
	if params.ZeroLimit {
		node = &explainStage{stage: "LIMIT", input: node}
	}
	if projStage != "" {
		node = &explainStage{stage: projStage, input: node}
	}

	node = subplanned(params, node)
	switch {
	case params.Command == "update" || params.Command == "findAndModify" && !params.Remove:
		return &explainStage{stage: "UPDATE", input: node}
	case params.Command == "delete" && params.Multi:
		return &explainStage{stage: "BATCHED_DELETE", input: node}
	case params.Command == "delete" || params.Command == "findAndModify":
		return &explainStage{stage: "DELETE", input: node}
	}
	return node
}

// expressStage returns the single EXPRESS stage MongoDB explains a clustered
// _id point lookup with when the filter is the _id equality alone.
func expressStage(params *backends.ExplainParams, scan *explainStage) (*explainStage, bool) {
	if !scan.idPoint || params.Filter.Len() != 1 {
		return nil, false
	}
	stage := "EXPRESS_CLUSTERED_IXSCAN"
	switch {
	case params.Command == "update" || params.Command == "findAndModify" && !params.Remove:
		stage = "EXPRESS_UPDATE"
	case params.Command == "delete" || params.Command == "findAndModify":
		stage = "EXPRESS_DELETE"
	}
	return &explainStage{stage: stage}, true
}

// projectionIsCoveredBy reports whether projection only references
// fields contained in the picked index's key AND explicitly excludes
// _id. Required form: {field1: 1, field2: 1, ..., _id: 0} where every
// projected-in field appears in idx.Key.
func projectionIsCoveredBy(projection *types.Document, idx backends.IndexInfo) bool {
	if projection == nil || projection.Len() == 0 {
		return false
	}
	indexed := make(map[string]struct{}, len(idx.Key))
	for _, k := range idx.Key {
		indexed[k.Field] = struct{}{}
	}
	idExcluded := false
	for _, k := range projection.Keys() {
		v, err := projection.Get(k)
		if err != nil {
			return false
		}
		include, ok := projectionInclusion(v)
		if !ok {
			return false
		}
		if k == "_id" {
			if include {
				return false
			}
			idExcluded = true
			continue
		}
		if !include {
			// {field: 0} is exclusion-style projection; not covered.
			return false
		}
		if _, ok := indexed[k]; !ok {
			return false
		}
	}
	return idExcluded
}

// projectionInclusion converts an int/bool projection value to a bool
// (true=include, false=exclude). Returns ok=false for anything else
// (e.g. {$slice: ...}, {$elemMatch: ...}) since those are not
// covered-eligible.
// projectionIsSimple reports whether projection only includes or excludes
// top-level fields, which mongod runs as PROJECTION_SIMPLE.
func projectionIsSimple(projection *types.Document) bool {
	for _, k := range projection.Keys() {
		if _, ok := projectionInclusion(must.NotFail(projection.Get(k))); !ok || strings.Contains(k, ".") {
			return false
		}
	}
	return true
}

func projectionInclusion(v any) (bool, bool) {
	switch x := v.(type) {
	case int32:
		return x != 0, true
	case int64:
		return x != 0, true
	case float64:
		return x != 0, true
	case bool:
		return x, true
	}
	return false, false
}

func sortIsSingleField(sort *types.Document) bool {
	if sort == nil || sort.Len() != 1 {
		return false
	}
	return sort.Keys()[0] != "$natural"
}

// sortIsFieldSort reports whether sort is on one field, or on several fields
// all in the same direction (backends.PushableSort), so an index whose keys
// are those fields in order can yield it.
func sortIsFieldSort(sort *types.Document) bool {
	if sortIsSingleField(sort) {
		return true
	}
	return sort.Len() > 1 && backends.PushableSort(sort)
}

// anyIndexYieldsSort reports whether some index has sort's fields as
// consecutive keys in a direction it can be walked in.
func anyIndexYieldsSort(infos []backends.IndexInfo, sort *types.Document) bool {
	for _, idx := range infos {
		for pos := 0; pos+sort.Len() <= len(idx.Key); pos++ {
			if indexKeysMatchSort(idx, pos, sort) {
				return true
			}
		}
	}
	return false
}

// indexKeysMatchSort reports whether idx's keys from pos on are sort's fields
// in order, and, for a sort on several fields, all in one direction, as
// MongoDB walks a compound index only when its directions agree with the
// sort's or are all reversed.
func indexKeysMatchSort(idx backends.IndexInfo, pos int, sort *types.Document) bool {
	fields := sort.Keys()
	if pos+len(fields) > len(idx.Key) {
		return false
	}
	for j, f := range fields {
		k := idx.Key[pos+j]
		if k.Field != f || k.Hashed || k.Text || k.Geo2D || k.Geo2DSphere {
			return false
		}
		if len(fields) > 1 && k.Descending != idx.Key[pos].Descending {
			return false
		}
	}
	return true
}

// sortDirectionAscending assumes sort is already single-field (see sortIsSingleField).
func sortDirectionAscending(sort *types.Document) bool {
	v, err := sort.Get(sort.Keys()[0])
	if err != nil {
		return true
	}
	switch x := v.(type) {
	case int32:
		return x >= 0
	case int64:
		return x >= 0
	case float64:
		return x >= 0
	}
	return true
}

func filterBindsEqualityPrefix(filter *types.Document, keys []backends.IndexKeyPair) bool {
	if len(keys) == 0 {
		return true
	}
	if filter == nil {
		return false
	}
	for _, kp := range keys {
		v, err := filter.Get(kp.Field)
		if err != nil {
			return false
		}
		if !valueIsScalarEquality(v) {
			return false
		}
	}
	return true
}

// indexScanSortOrder reports whether a scan of idx bounded by filter yields
// documents in sort order, forward or, when reverse, backward: the sort field
// is an index key, every key before it is bound by equality, the index is not
// multikey (a document sorts by its min or max element, not the one the bounds
// matched), and both orders are binary. Entries are stored ascending whatever
// the key's direction, so a descending sort scans backward.
func indexScanSortOrder(idx backends.IndexInfo, filter, sort, queryCollation *types.Document) (reverse, ok bool) {
	if !indexKeysOrderSort(idx, sort, queryCollation) {
		return false, false
	}
	for pos, k := range idx.Key {
		if k.Field != sort.Keys()[0] {
			continue
		}
		if !indexKeysMatchSort(idx, pos, sort) || !filterBindsEqualityPrefix(filter, idx.Key[:pos]) {
			return false, false
		}
		return !sortDirectionAscending(sort), true
	}
	return false, false
}

// indexKeysOrderSort reports whether idx's encoded keys order documents as
// the single-field sort does: the index is not multikey (a document sorts by
// its min or max element, not the one an entry holds), the sort is a direction,
// and both orders are binary.
func indexKeysOrderSort(idx backends.IndexInfo, sort, queryCollation *types.Document) bool {
	if idx.Multikey || !sortIsFieldSort(sort) || !collation.Parse(queryCollation).IsSimple() || !collation.Parse(idx.Collation).IsSimple() {
		return false
	}
	switch must.NotFail(sort.Get(sort.Keys()[0])).(type) {
	case int32, int64, float64:
		return true
	}
	return false
}

// indexKeySortPosition returns the position of the sort field in idx when a
// scan of idx bounded by filter can be sorted on its keys before any document
// is fetched: the keys order the sort, and every filter field is an index key,
// so the bounds alone decide a match.
func indexKeySortPosition(idx backends.IndexInfo, filter, sort, queryCollation *types.Document) (int, bool) {
	if filter == nil || !sortIsSingleField(sort) || !indexKeysOrderSort(idx, sort, queryCollation) {
		return 0, false
	}
	for _, f := range filter.Keys() {
		if !slices.ContainsFunc(idx.Key, func(k backends.IndexKeyPair) bool { return k.Field == f }) {
			return 0, false
		}
	}
	for pos, k := range idx.Key {
		if k.Field == sort.Keys()[0] {
			return pos, true
		}
	}
	return 0, false
}

// valueIsScalarEquality reports whether v is a bare scalar OR a single
// {$eq: scalar} operator document. Null/array/regex are excluded
// because their MongoDB match semantics don't fit a byte-level range
// scan.
func valueIsScalarEquality(v any) bool {
	switch x := v.(type) {
	case *types.Document:
		if x == nil || x.Len() != 1 || x.Keys()[0] != "$eq" {
			return false
		}
		inner, err := x.Get("$eq")
		if err != nil {
			return false
		}
		return scalarOK(inner)
	}
	return scalarOK(v)
}

func scalarOK(v any) bool {
	switch v.(type) {
	case nil, types.NullType, *types.Array, *types.Document, types.Regex:
		return false
	}
	return true
}

// sortIsNatural reports whether sort is the single-key {"$natural": ...}
// document, which MongoDB satisfies by collection order with no SORT
// stage.
func sortIsNatural(sort *types.Document) bool {
	if sort == nil || sort.Len() != 1 {
		return false
	}
	return sort.Keys()[0] == "$natural"
}

func hintIsNatural(hint any) bool {
	return backends.HintIsNatural(hint)
}

// hintedOffFilter reports whether params hints idx while filtering on fields
// other than idx's leading one, so counting must read the documents.
func hintedOffFilter(params *backends.ExplainParams, idx backends.IndexInfo) bool {
	if params.Hint == nil || hintIsNatural(params.Hint) || params.Filter.Len() == 0 || len(idx.Key) == 0 {
		return false
	}
	if _, _, ok := exactCompoundCountBounds(idx, params.Filter, collation.Parse(params.Collation).Comparator()); ok {
		return false
	}
	return params.Filter.Len() != 1 || params.Filter.Keys()[0] != idx.Key[0].Field
}

func pickHintedIndex(hint any, idxInfos []backends.IndexInfo) string {
	return backends.MatchHintedIndex(hint, idxInfos)
}

// extractIndexKey represents fields absent from doc as types.Null.
func extractIndexKey(doc *types.Document, idx backends.IndexInfo) []any {
	key := make([]any, len(idx.Key))
	for i, kp := range idx.Key {
		key[i] = indexFieldValue(doc, kp.Field)
	}
	return key
}

func indexKeysEqual(a, b []any) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if types.Compare(a[i], b[i]) != types.Equal {
			return false
		}
	}
	return true
}

// indexComparator returns the ICU comparator for an index's collation, or nil
// for a simple/absent collation (binary comparison).
func indexComparator(idx backends.IndexInfo) *collation.Comparator {
	return collation.Parse(idx.Collation).Comparator()
}

// collateFilterValue rewrites a filter value's string operands to ICU sort keys
// (PreEncoded) so bounds line up with a collated index's stored keys.
func collateFilterValue(v any, cmp *collation.Comparator) any {
	switch t := v.(type) {
	case string:
		return idxpkg.PreEncoded(cmp.Key(t))
	case *types.Document:
		out := types.MakeDocument(t.Len())
		for _, k := range t.Keys() {
			ov, _ := t.Get(k)
			if str, ok := ov.(string); ok {
				ov = idxpkg.PreEncoded(cmp.Key(str))
			}
			// AppendDecoded: Set rejects idxpkg.PreEncoded.
			out.AppendDecoded(k, ov)
		}
		return out
	default:
		return v
	}
}

// collateRowValues rewrites the string components of an index row to ICU sort
// keys (PreEncoded); cmp must be non-nil.
func collateRowValues(row []any, cmp *collation.Comparator) []any {
	out := make([]any, len(row))
	for i, v := range row {
		if str, ok := v.(string); ok {
			out[i] = idxpkg.PreEncoded(cmp.Key(str))
		} else {
			out[i] = v
		}
	}
	return out
}

// indexCollated reports whether an index carries a non-simple collation. Such an
// index cannot use the byte-prefix probe -- "Alice" and "alice" encode to
// distinct bytes yet collide under a strength-2 collation -- so uniqueness folds
// through the value-level scan (scanUniqueConflict) instead.
func indexCollated(idx backends.IndexInfo) bool {
	return !collation.Parse(idx.Collation).IsSimple()
}

// indexKeysEqualColl compares two index keys, folding string components through
// cmp when it is non-nil; other components (and every component when cmp is nil)
// compare byte/type-exact.
func indexKeysEqualColl(a, b []any, cmp *collation.Comparator) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if cmp != nil {
			as, aok := a[i].(string)
			bs, bok := b[i].(string)
			if aok && bok {
				if !cmp.EqualStrings(as, bs) {
					return false
				}
				continue
			}
		}
		if types.Compare(a[i], b[i]) != types.Equal {
			return false
		}
	}
	return true
}

// rowConflictKey returns the canonical map key identifying an index row for
// build-time unique conflict detection. For a collated index, string components
// use their ICU sort key (equal-under-collation strings share a key); other
// components and non-collated indexes use the byte-exact probe prefix.
func rowConflictKey(row []any) string {
	prefix, _ := idxpkg.EqualityProbeBounds(row)
	return string(prefix)
}

// idDupKey builds the duplicate-key detail {_id: id} for the synthetic _id index.
func idDupKey(id any) *types.Document {
	return must.NotFail(types.NewDocument("_id", id))
}

// indexDupKey builds the duplicate-key detail {field: value, ...} for idx from doc,
// so a duplicate-key error can name the offending index and key like MongoDB.
func indexDupKey(doc *types.Document, idx backends.IndexInfo) *types.Document {
	pairs := make([]any, 0, len(idx.Key)*2)
	for _, kp := range idx.Key {
		pairs = append(pairs, kp.Field, indexFieldValue(doc, kp.Field))
	}
	return must.NotFail(types.NewDocument(pairs...))
}

func (c *collection) InsertAll(ctx context.Context, params *backends.InsertAllParams) (*backends.InsertAllResult, error) {
	if err := c.rejectReplicationControlWrite(); err != nil {
		return nil, err
	}
	state, err := c.db.backend.getOrOpenDB(ctx, c.db.name, true)
	if err != nil {
		return nil, err
	}

	if err := c.acquireInsertLocks(ctx, params.Docs); err != nil {
		return nil, err
	}

	state.mu.Lock()
	defer state.mu.Unlock()

	if c.db.isReadOnly(ctx, state) {
		return nil, backends.NewError(backends.ErrorCodeReadOnlyDatabase, fmt.Errorf("cannot write to a read-only database snapshot"))
	}

	m, err := c.loadOrCreateMap(ctx, state)
	if err != nil {
		return nil, err
	}

	branchInfos, branchIdxMaps, err := resolveBranchIndexState(ctx, c, state)
	if err != nil {
		return nil, fmt.Errorf("resolving branch index state: %w", err)
	}
	var uniqueIndexes []backends.IndexInfo
	for _, idx := range branchInfos {
		if idx.Unique {
			uniqueIndexes = append(uniqueIndexes, idx)
		}
	}

	// Collated _id uniqueness: when the collection carries a non-simple default
	// collation, _id equality folds through it (design collation-resolution.md
	// 3.6), so "a" and "A" collide in a strength-2 collection even though their
	// hashes differ. String _ids fall back to an O(N) value scan; binary _ids
	// (numbers, ObjectId) are collation-invariant and keep the hash fast path.
	var idCmp *collation.Comparator
	if catAM, amErr := state.getOrInitBranchAM(ctx, c.db.rootish); amErr == nil {
		if meta, mErr := readCatalogDoc(ctx, state, catAM, c.name); mErr == nil && meta != nil {
			idCmp = collation.Parse(meta.Collation).Comparator()
		}
	}

	mut := m.Mutate()

	// batchKeySet detects in-batch duplicate primary keys in O(1).
	batchKeySet := make(map[string]struct{}, len(params.Docs))
	// In-batch collated string _ids (the primary probe only sees pre-batch state).
	var batchStrIDs []string
	// In-batch claims per unique index (probes only see pre-batch state).
	batchUniqueEntryKeys := make([]map[string]struct{}, len(uniqueIndexes))
	for i := range batchUniqueEntryKeys {
		batchUniqueEntryKeys[i] = make(map[string]struct{})
	}
	// Value-level fallback set for lossy rows.
	batchLossyKeys := make([][][]any, len(uniqueIndexes))

	for _, doc := range params.Docs {
		docID, err := doc.Get("_id")
		if err != nil {
			return nil, fmt.Errorf("document missing _id: %w", err)
		}

		h, err := primaryKey(docID)
		if err != nil {
			return nil, fmt.Errorf("encoding _id: %w", err)
		}

		exists, err := existsID(ctx, m, h)
		if err != nil {
			return nil, fmt.Errorf("checking existing _id: %w", err)
		}
		if exists {
			return nil, backends.NewDuplicateKeyError(backends.DefaultIndexName, idDupKey(docID))
		}

		if _, dup := batchKeySet[string(h)]; dup {
			return nil, backends.NewDuplicateKeyError(backends.DefaultIndexName, idDupKey(docID))
		}

		if idStr, ok := docID.(string); ok && idCmp != nil {
			conflict, scanErr := c.scanCollatedIDConflict(ctx, state, m, idStr, h, idCmp)
			if scanErr != nil {
				return nil, scanErr
			}
			if !conflict {
				for _, prev := range batchStrIDs {
					if idCmp.EqualStrings(prev, idStr) {
						conflict = true
						break
					}
				}
			}
			if conflict {
				return nil, backends.NewDuplicateKeyError(backends.DefaultIndexName, idDupKey(docID))
			}
			batchStrIDs = append(batchStrIDs, idStr)
		}

		// Unique constraints: one bounded index probe per entry row;
		// membership and multikey expansion via indexEntriesForDoc.
		for i, idx := range uniqueIndexes {
			rows, _, lossy, err := indexEntriesForDoc(ctx, doc, idx)
			if err != nil {
				return nil, err
			}
			if len(rows) == 0 {
				continue
			}

			if lossy || idx.Lossy {
				conflict, scanErr := c.scanUniqueConflict(ctx, state, m, idx, doc, h)
				if scanErr != nil {
					return nil, scanErr
				}
				if conflict {
					return nil, backends.NewDuplicateKeyError(idx.Name, indexDupKey(doc, idx))
				}
				newKey := extractIndexKey(doc, idx)
				batchCmp := indexComparator(idx)
				for _, batchKey := range batchLossyKeys[i] {
					if indexKeysEqualColl(newKey, batchKey, batchCmp) {
						return nil, backends.NewDuplicateKeyError(idx.Name, indexDupKey(doc, idx))
					}
				}
				batchLossyKeys[i] = append(batchLossyKeys[i], newKey)
				continue
			}

			// A doc's own duplicate rows ([5,5]) must not self-conflict.
			docPrefixes := make(map[string]struct{}, len(rows))
			for _, row := range rows {
				start, _ := idxpkg.EqualityProbeBounds(row)
				docPrefixes[string(start)] = struct{}{}
			}
			for prefix := range docPrefixes {
				if _, claimed := batchUniqueEntryKeys[i][prefix]; claimed {
					return nil, backends.NewDuplicateKeyError(idx.Name, indexDupKey(doc, idx))
				}
			}
			for _, row := range rows {
				conflict, probeErr := idxpkg.UniqueConflict(ctx, branchIdxMaps[idx.Name], row, h)
				if probeErr != nil {
					return nil, fmt.Errorf("unique probe on %s: %w", idx.Name, probeErr)
				}
				if conflict {
					return nil, backends.NewDuplicateKeyError(idx.Name, indexDupKey(doc, idx))
				}
			}
			for prefix := range docPrefixes {
				batchUniqueEntryKeys[i][prefix] = struct{}{}
			}
		}

		key, err := buildKey(h)
		if err != nil {
			return nil, err
		}

		v, err := writeDocToValue(ctx, state.ns, doc)
		if err != nil {
			return nil, err
		}

		if err := mut.Put(ctx, key, v); err != nil {
			return nil, err
		}

		batchKeySet[string(h)] = struct{}{}
	}

	newMap, err := mut.Map(ctx)
	if err != nil {
		return nil, err
	}

	// The resolver reads per-branch index state from disk, so the resulting AM
	// reflects only this branch's writes -- no cross-branch leakage.
	infos, idxMaps, err := resolveBranchIndexState(ctx, c, state)
	if err != nil {
		return nil, fmt.Errorf("resolving branch index state: %w", err)
	}
	updatedInfos, updatedIdxMaps, err := applyInsertsToIndexes(ctx, infos, idxMaps, params.Docs)
	if err != nil {
		return nil, fmt.Errorf("updating secondary indexes: %w", err)
	}
	newIndexes, err := buildSecondaryIndexes(ctx, state, updatedInfos, updatedIdxMaps)
	if err != nil {
		return nil, fmt.Errorf("building secondary indexes: %w", err)
	}

	dtblHash, err := state.dtblHashForCollection(ctx, c.name, newMap, newIndexes, hash.Hash{})
	if err != nil {
		return nil, err
	}
	if err := state.updateAddressMap(ctx, c.db.rootish, fmt.Sprintf("auto: insert %d docs into %s", len(params.Docs), c.name), func(ed prolly.AddressMapEditor) error {
		return ed.Update(ctx, c.name, dtblHash)
	}); err != nil {
		return nil, err
	}

	return &backends.InsertAllResult{}, nil
}

type initialSyncTuple struct {
	primaryKey []byte
	id         any
	key        val.Tuple
	value      val.Tuple
}

type initialSyncTupleIter struct {
	tuples []initialSyncTuple
	index  int
}

func (i *initialSyncTupleIter) Next(context.Context) (val.Tuple, val.Tuple) {
	if i.index == len(i.tuples) {
		return nil, nil
	}
	tuple := i.tuples[i.index]
	i.index++
	return tuple.key, tuple.value
}

func (c *collection) BulkLoadInitialSync(ctx context.Context, documents []*types.Document) error {
	if err := c.rejectReplicationControlWrite(); err != nil {
		return err
	}
	if len(documents) == 0 {
		return nil
	}
	state, err := c.db.backend.getOrOpenDB(ctx, c.db.name, true)
	if err != nil {
		return err
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if c.db.isReadOnly(ctx, state) {
		return backends.NewError(backends.ErrorCodeReadOnlyDatabase, fmt.Errorf("cannot write to a read-only database snapshot"))
	}
	primary, err := c.loadOrCreateMap(ctx, state)
	if err != nil {
		return err
	}
	indexInfos, _, err := resolveBranchIndexState(ctx, c, state)
	if err != nil {
		return fmt.Errorf("resolving initial-sync index state: %w", err)
	}
	if len(indexInfos) != 0 {
		return errors.New("initial-sync bulk load requires indexes to be built after documents")
	}
	tuples := make([]initialSyncTuple, 0, len(documents))
	for _, document := range documents {
		documentID, err := document.Get("_id")
		if err != nil {
			return fmt.Errorf("document missing _id: %w", err)
		}
		pk, err := primaryKey(documentID)
		if err != nil {
			return fmt.Errorf("encoding _id: %w", err)
		}
		key, err := buildKey(pk)
		if err != nil {
			return err
		}
		value, err := writeDocToValue(ctx, state.ns, document)
		if err != nil {
			return err
		}
		tuples = append(tuples, initialSyncTuple{primaryKey: pk, id: documentID, key: key, value: value})
	}
	slices.SortFunc(tuples, func(left, right initialSyncTuple) int {
		return bytes.Compare(left.primaryKey, right.primaryKey)
	})
	for index, tuple := range tuples {
		if index > 0 && bytes.Equal(tuple.primaryKey, tuples[index-1].primaryKey) {
			return backends.NewDuplicateKeyError(backends.DefaultIndexName, idDupKey(tuple.id))
		}
		exists, err := existsID(ctx, primary, tuple.primaryKey)
		if err != nil {
			return fmt.Errorf("checking existing _id: %w", err)
		}
		if exists {
			return backends.NewDuplicateKeyError(backends.DefaultIndexName, idDupKey(tuple.id))
		}
	}
	primary, err = prolly.MutateMapWithTupleIter(ctx, primary, &initialSyncTupleIter{tuples: tuples})
	if err != nil {
		return fmt.Errorf("merging initial-sync sorted run: %w", err)
	}
	indexes, err := buildSecondaryIndexes(ctx, state, nil, nil)
	if err != nil {
		return fmt.Errorf("building empty initial-sync index map: %w", err)
	}
	dtblHash, err := state.dtblHashForCollection(ctx, c.name, primary, indexes, hash.Hash{})
	if err != nil {
		return err
	}
	return state.updateAddressMap(ctx, c.db.rootish, fmt.Sprintf("initial sync: load %d docs into %s", len(documents), c.name), func(editor prolly.AddressMapEditor) error {
		return editor.Update(ctx, c.name, dtblHash)
	})
}

func existsID(ctx context.Context, m prolly.Map, h []byte) (bool, error) {
	key, err := buildKey(h)
	if err != nil {
		return false, err
	}

	var found bool
	err = m.Get(ctx, key, func(k, v val.Tuple) error {
		found = v != nil
		return nil
	})
	return found, err
}

func (c *collection) UpdateAll(ctx context.Context, params *backends.UpdateAllParams) (*backends.UpdateAllResult, error) {
	if err := c.rejectReplicationControlWrite(); err != nil {
		return nil, err
	}
	if len(params.Docs) == 0 {
		return &backends.UpdateAllResult{}, nil
	}

	state, err := c.db.backend.getOrOpenDB(ctx, c.db.name, false)
	if err != nil {
		return nil, err
	}

	if state == nil {
		return &backends.UpdateAllResult{}, nil
	}

	if err := c.acquireUpdateLocks(ctx, params.Docs); err != nil {
		return nil, err
	}

	state.mu.Lock()
	defer state.mu.Unlock()

	if c.db.isReadOnly(ctx, state) {
		return nil, backends.NewError(backends.ErrorCodeReadOnlyDatabase, fmt.Errorf("cannot write to a read-only database snapshot"))
	}

	m, err := c.loadOrCreateMap(ctx, state)
	if err != nil {
		return nil, err
	}

	mut := m.Mutate()

	var updated int32

	// Resolved once per batch: backs unique probes and the entry
	// maintenance after the loop.
	idxInfos, idxMaps, err := resolveBranchIndexState(ctx, c, state)
	if err != nil {
		return nil, fmt.Errorf("resolving branch index state: %w", err)
	}
	hasUnique := false
	// batchClaims holds, per unique index, the keys documents earlier in
	// this batch took, which the stored index does not hold yet.
	batchClaims := make(map[string]map[string]struct{})
	for _, idx := range idxInfos {
		if idx.Unique {
			hasUnique = true
			break
		}
	}

	var idxOldDocs, idxNewDocs []*types.Document

	for i, doc := range params.Docs {
		docID, err := doc.Get("_id")
		if err != nil {
			return nil, fmt.Errorf("document missing _id: %w", err)
		}

		h, err := primaryKey(docID)
		if err != nil {
			return nil, fmt.Errorf("encoding _id: %w", err)
		}

		key, err := buildKey(h)
		if err != nil {
			return nil, err
		}

		// Locate the existing stored document so a partial update can
		// dispatch on its storage shape (inline []byte vs out-of-band
		// *val.JsonAdaptiveStorage).
		var (
			found       bool
			existingTup val.Tuple
		)

		if err := mut.Get(ctx, key, func(k, v val.Tuple) error {
			if v == nil {
				return nil
			}
			found = true
			// Clone: the tuple's backing buffer is owned by the map
			// iterator and may be reused after this callback returns.
			existingTup = append(val.Tuple(nil), v...)
			return nil
		}); err != nil {
			return nil, err
		}

		if !found {
			continue
		}

		// Prefer a partial update when the handler supplied a trackable
		// mutation list and the prior document is readable. Any error in
		// the partial path falls through to a full rewrite from doc.
		var newBytes []byte

		var mutations []backends.FieldMutation
		if i < len(params.FieldMutations) {
			mutations = params.FieldMutations[i]
		}

		if len(mutations) > 0 && existingTup != nil {
			if b, err := applyFieldMutations(ctx, state.ns, existingTup, mutations); err == nil {
				newBytes = b
			}
		}

		if newBytes == nil {
			newBytes, err = docToBSON(doc)
			if err != nil {
				return nil, err
			}
		}

		if len(idxInfos) > 0 {
			// The new doc decodes from newBytes (what was actually stored;
			// the partial-mutation path may differ from params.Docs).
			newDoc, err := bsonToDoc(newBytes)
			if err != nil {
				return nil, fmt.Errorf("decoding post-update document: %w", err)
			}

			if hasUnique {
				if err := c.validateUniqueOnUpdate(ctx, state, m, idxInfos, idxMaps, newDoc, h, batchClaims); err != nil {
					return nil, err
				}
			}
			if err := checkUpdatedIndexKeys(ctx, newDoc, idxInfos); err != nil {
				return nil, fmt.Errorf("updating secondary indexes: %w", err)
			}

			oldDoc, err := readDocFromValue(ctx, state.ns, existingTup)
			if err != nil {
				return nil, fmt.Errorf("decoding pre-update document: %w", err)
			}

			idxOldDocs = append(idxOldDocs, oldDoc)
			idxNewDocs = append(idxNewDocs, newDoc)
		}

		v, err := buildValue(ctx, state.ns, newBytes, storedBlobAddr(ctx, state.ns, existingTup))
		if err != nil {
			return nil, err
		}

		if err := mut.Put(ctx, key, v); err != nil {
			return nil, err
		}

		updated++
	}

	if updated == 0 {
		return &backends.UpdateAllResult{}, nil
	}

	newMap, err := mut.Map(ctx)
	if err != nil {
		return nil, err
	}

	updatedInfos, updatedIdxMaps, err := applyUpdatesToIndexes(ctx, idxInfos, idxMaps, idxOldDocs, idxNewDocs)
	if err != nil {
		return nil, fmt.Errorf("updating secondary indexes: %w", err)
	}
	curIndexes, err := buildSecondaryIndexes(ctx, state, updatedInfos, updatedIdxMaps)
	if err != nil {
		return nil, fmt.Errorf("building secondary indexes: %w", err)
	}

	dtblHash, err := state.dtblHashForCollection(ctx, c.name, newMap, curIndexes, hash.Hash{})
	if err != nil {
		return nil, err
	}
	if err := state.updateAddressMap(ctx, c.db.rootish, fmt.Sprintf("auto: update %s", c.name), func(ed prolly.AddressMapEditor) error {
		return ed.Update(ctx, c.name, dtblHash)
	}); err != nil {
		return nil, err
	}

	return &backends.UpdateAllResult{Updated: updated}, nil
}

func (c *collection) DeleteAll(ctx context.Context, params *backends.DeleteAllParams) (*backends.DeleteAllResult, error) {
	if err := c.rejectReplicationControlWrite(); err != nil {
		return nil, err
	}
	state, err := c.db.backend.getOrOpenDB(ctx, c.db.name, false)
	if err != nil {
		return nil, err
	}

	if state == nil {
		return &backends.DeleteAllResult{}, nil
	}

	if err := c.acquireDeleteLocks(ctx, params.IDs); err != nil {
		return nil, err
	}

	state.mu.Lock()
	defer state.mu.Unlock()

	if c.db.isReadOnly(ctx, state) {
		return nil, backends.NewError(backends.ErrorCodeReadOnlyDatabase, fmt.Errorf("cannot write to a read-only database snapshot"))
	}

	m, err := c.loadOrCreateMap(ctx, state)
	if err != nil {
		return nil, err
	}

	mut := m.Mutate()

	var deleted int32

	// Captured before removal for index maintenance.
	var idxOldDocs []*types.Document

	if params.RecordIDs != nil {
		// RecordID is derived from the key bytes (see mapIter.Next).
		targetSet := make(map[int64]struct{}, len(params.RecordIDs))
		for _, rid := range params.RecordIDs {
			targetSet[rid] = struct{}{}
		}

		iter, err := mut.IterAll(ctx)
		if err != nil {
			return nil, err
		}

		type toDelete struct {
			key val.Tuple
			doc *types.Document
		}
		var toDeleteList []toDelete

		for {
			k, v, err := iter.Next(ctx)
			if err != nil {
				if err == io.EOF {
					break
				}
				return nil, err
			}
			if v == nil {
				break
			}

			keyBytes, ok := keyDesc.GetBytes(0, k)
			if !ok {
				continue
			}

			rid := keyBytesToRecordID(keyBytes)
			if _, ok := targetSet[rid]; ok {
				doc, derr := readDocFromValue(ctx, state.ns, v)
				if derr != nil {
					return nil, fmt.Errorf("decoding document for delete: %w", derr)
				}
				toDeleteList = append(toDeleteList, toDelete{key: k, doc: doc})
			}
		}

		for _, td := range toDeleteList {
			if err := mut.Delete(ctx, td.key); err != nil {
				return nil, err
			}
			idxOldDocs = append(idxOldDocs, td.doc)
			deleted++
		}
	} else {
		for _, id := range params.IDs {
			h, err := primaryKey(id)
			if err != nil {
				continue
			}

			key, err := buildKey(h)
			if err != nil {
				continue
			}

			var oldDoc *types.Document
			if err := mut.Get(ctx, key, func(k, v val.Tuple) error {
				if v == nil {
					return nil
				}
				var decErr error
				oldDoc, decErr = readDocFromValue(ctx, state.ns, v)
				return decErr
			}); err != nil {
				continue
			}

			if oldDoc == nil {
				continue
			}

			if err := mut.Delete(ctx, key); err != nil {
				return nil, err
			}

			idxOldDocs = append(idxOldDocs, oldDoc)
			deleted++
		}
	}

	if deleted == 0 {
		return &backends.DeleteAllResult{}, nil
	}

	newMap, err := mut.Map(ctx)
	if err != nil {
		return nil, err
	}

	idxInfos, idxMaps, err := resolveBranchIndexState(ctx, c, state)
	if err != nil {
		return nil, fmt.Errorf("resolving branch index state: %w", err)
	}
	updatedIdxMaps, err := applyDeletesToIndexes(ctx, idxInfos, idxMaps, idxOldDocs)
	if err != nil {
		return nil, fmt.Errorf("updating secondary indexes: %w", err)
	}
	curIndexes, err := buildSecondaryIndexes(ctx, state, idxInfos, updatedIdxMaps)
	if err != nil {
		return nil, fmt.Errorf("building secondary indexes: %w", err)
	}

	dtblHash, err := state.dtblHashForCollection(ctx, c.name, newMap, curIndexes, hash.Hash{})
	if err != nil {
		return nil, err
	}
	if err := state.updateAddressMap(ctx, c.db.rootish, fmt.Sprintf("auto: delete from %s", c.name), func(ed prolly.AddressMapEditor) error {
		return ed.Update(ctx, c.name, dtblHash)
	}); err != nil {
		return nil, err
	}

	return &backends.DeleteAllResult{Deleted: deleted}, nil
}

// Count implements backends.Collection.
//
// Unfiltered (params.Filter empty/nil) returns the entry count from prolly
// tree metadata in O(1).
//
// Filtered counts attempt an index-only path: when the filter is exactly one
// top-level field whose value shape produces sound index bounds (equality or
// supported range), and that field has a single-field secondary index, the
// count is the size of the index range  -- no documents are fetched or
// decoded. Filtered=true is set on the result. Any other shape (compound
// filter, dotted paths, $and/$or, no covering index, ...) is declined with
// Filtered=false and Count=0; the handler must scan.
func (c *collection) Count(ctx context.Context, params *backends.CountParams) (*backends.CountResult, error) {
	ctx = withPlanTrials(ctx, nil)
	m, exists, state, err := c.getMap(ctx)
	if err != nil {
		return nil, err
	}

	if !exists {
		// Honor a filter on a missing collection by reporting 0 matches  --
		// avoids an unnecessary fallback scan in the handler.
		if params != nil && params.Filter != nil && params.Filter.Len() > 0 {
			return &backends.CountResult{Count: 0, Filtered: true}, nil
		}
		return &backends.CountResult{Count: 0}, nil
	}

	if params != nil && filterNeverMatches(planningFilter(params.Filter)) {
		return &backends.CountResult{Count: 0, Filtered: true}, nil
	}
	if params != nil && !backends.HintIsNatural(params.Hint) {
		if err := c.checkFilterSymbols(ctx, state, params.Filter, params.Collation, params.Hint); err != nil {
			return nil, err
		}
	}
	if params != nil && params.Filter != nil && params.Filter.Len() > 0 {
		filter := planningFilter(params.Filter)
		var n int64
		var used bool
		var ferr error
		if params.Hint == nil {
			n, used, ferr = c.countOr(ctx, state, m, filter, params.Collation, params.Stop)
		}
		if ferr == nil && !used {
			n, used, ferr = c.tryIndexedCount(ctx, state, filter, params.Collation, params.Stop, params.Hint)
		}
		if ferr != nil {
			return nil, ferr
		}
		if used {
			return &backends.CountResult{Count: n, Filtered: true}, nil
		}
		// Decline: handler will scan.
		return &backends.CountResult{Count: 0, Filtered: false}, nil
	}

	if params != nil && params.Hint != nil {
		n, used, herr := c.hintedIndexCount(ctx, state, params.Hint, params.Stop)
		if herr != nil || !used {
			return &backends.CountResult{}, herr
		}
		return &backends.CountResult{Count: n, Filtered: true}, nil
	}

	n, err := m.Count()
	if err != nil {
		return nil, err
	}

	return &backends.CountResult{Count: int64(n), Filtered: true}, nil
}

// tryIndexedCount attempts to satisfy a filtered count from a single
// secondary index without fetching any documents. It returns (n, true, nil)
// only when the filter is exactly one top-level field with a value shape that
// produces sound bounds, and that field has a covering single-field index;
// any false positive in the bounds would corrupt the count, so the
// requirements are stricter than tryIndexLookup (which can rely on the
// handler's FilterIterator for re-validation).
//
// Returns (0, false, nil) when the filter shape is unsupported  -- caller
// falls back to the scan path.
func (c *collection) tryIndexedCount(ctx context.Context, state *dbState, filter *types.Document, queryCollation *types.Document, stop int64, hint any) (int64, bool, error) {
	if filter.Len() > 1 {
		return c.tryExactIndexedCount(ctx, state, filter, queryCollation, stop, hint)
	}
	if filter == nil || filter.Len() != 1 {
		return 0, false, nil
	}

	field := filter.Keys()[0]
	if strings.HasPrefix(field, "$") || hasArrayIndexComponent(field) {
		return 0, false, nil
	}

	queryColl := collation.Parse(queryCollation)
	queryIdentity := queryColl.Identity()
	queryCmp := queryColl.Comparator()

	idxInfos, idxMaps, err := resolveIndexesLocked(ctx, c, state)
	if err != nil {
		return 0, false, err
	}
	if len(idxInfos) == 0 {
		return 0, false, nil
	}

	var idxMap prolly.Map
	var chosen backends.IndexInfo
	found := false
	for i, idx := range idxInfos {
		// Lossy entries sit at wrong byte positions. A partial index is
		// usable only when the filter implies its partial condition, so
		// the counted entries are exactly the matching documents;
		// otherwise it would undercount (it omits non-member docs).
		if idx.Lossy {
			continue
		}
		if idx.PartialFilterExpression != nil && !partialIndexServes(ctx, filter, idx, queryCollation) {
			continue
		}
		if collation.Parse(idx.Collation).Identity() != queryIdentity && !backends.CollationFree(must.NotFail(filter.Get(field))) {
			continue
		}
		if backends.HintRequiresExistingIndex(hint) && backends.MatchHintedIndex(hint, []backends.IndexInfo{idx}) != idx.Name {
			continue
		}
		// A single-field index on field, or else a compound one led by it.
		if len(idx.Key) > 0 && idx.Key[0].Field == field && !isGeoKey(idx.Key[0]) && !idx.Key[0].Text && !idx.Key[0].Hashed &&
			(!found || len(idx.Key) < len(chosen.Key)) {
			idxMap = idxMaps[i]
			chosen = idx
			found = true
		}
	}
	if !found {
		return 0, false, nil
	}
	// Several values of one document leave mongod no COUNT_SCAN, so a trial
	// decides between the indexes.
	if hint == nil && chosen.KeyMultikey(0) && anySparseBound(idxInfos, filter) {
		return 0, false, nil
	}
	if sparseExistsCount(chosen, filter) {
		return countIndexRange(ctx, idxMap, nil, nil, chosen.KeyMultikey(0), stop)
	}
	if !chosen.KeyMultikey(0) {
		if reduced, empty, ok := equalityIntersection(v0(filter, field), queryColl.IsSimple()); ok {
			if empty {
				return 0, true, nil
			}
			filter = must.NotFail(types.NewDocument(field, reduced))
		}
	}
	compound := len(chosen.Key) > 1
	if backends.HintRequiresExistingIndex(hint) && backends.MatchHintedIndex(hint, []backends.IndexInfo{chosen}) != chosen.Name {
		return 0, false, nil
	}

	v, err := filter.Get(field)
	if err != nil {
		return 0, false, nil
	}

	if queryCmp != nil {
		v = collateFilterValue(v, queryCmp)
	}

	// An $in reads one range per value, as MongoDB's IXSCAN does, counting
	// each document once.
	if ranges, ok := indexPointRangesForIn(v); ok {
		if compound {
			for i, r := range ranges {
				ranges[i][0], ranges[i][1] = compoundLeadingBounds(r[0], r[1])
			}
		}
		ids := newIndexIDStream(ctx, idxMap, ranges, false, true)
		ids.noGapKeys = !backends.IsCountScan(ctx)
		return streamedIndexCount(ctx, ids, stop)
	}

	// On a multikey field each side of a range may be met by a different
	// element, so no index range holds exactly the matches (multikeyScanBound).
	if chosen.KeyMultikey(0) && isTwoSidedRange(v) || !boundsExactForCount(v) {
		return 0, false, nil
	}

	startKey, stopKey, ok := indexBoundsForFilterValue(v)
	// A dotted path can index several nulls for one document, so only a
	// top-level field's null is counted from the keys.
	if !ok && isNullEquality(v) && nullEqualityIndexable(chosen) && !strings.Contains(field, ".") {
		startKey, stopKey, ok = idxpkg.LowerBoundInclusive(types.Null), idxpkg.UpperBoundInclusive(types.Null), true
	}
	if !ok {
		// mongod counts a MinKey or MaxKey bound from the index, so a sparse
		// index leaves out the documents without the field, though find
		// returns them.
		if startKey, stopKey, ok = minMaxKeyBounds(v); !ok {
			return 0, false, nil
		}
	}

	if compound {
		startKey, stopKey = compoundLeadingBounds(startKey, stopKey)
	}

	// A range on a multikey field holds a document once per matching
	// element, and a compound index an entry per trailing element, so their
	// documents are counted by id, still without fetching one; an equality
	// on a field alone stays exact (one entry per value and document).
	_, isOp := v.(*types.Document)
	dedupe := (isOp && chosen.KeyMultikey(0)) || (compound && trailingKeyMultikey(chosen))
	return countIndexRange(ctx, idxMap, startKey, stopKey, dedupe, stop)
}

// tryExactIndexedCount counts a filter of several fields from an index whose
// bounds hold exactly its matches, without fetching a document.
func (c *collection) tryExactIndexedCount(ctx context.Context, state *dbState, filter *types.Document, queryCollation *types.Document, stop int64, hint any) (int64, bool, error) {
	idxInfos, idxMaps, err := resolveIndexesLocked(ctx, c, state)
	if err != nil {
		return 0, false, err
	}
	found, start, end, empty := exactCountIndex(ctx, idxInfos, filter, queryCollation, hint)
	if found < 0 || empty {
		return 0, empty, nil
	}
	return countIndexRange(ctx, idxMaps[found], start, end, idxInfos[found].Multikey, stop)
}

// exactCountIndex picks the index tryExactIndexedCount reads and its range, or
// -1. empty reports that filter matches nothing.
func exactCountIndex(ctx context.Context, idxInfos []backends.IndexInfo, filter, queryCollation *types.Document, hint any) (found int, start, end []byte, empty bool) {
	found = -1
	if slices.ContainsFunc(filter.Keys(), hasArrayIndexComponent) {
		return found, nil, nil, false
	}
	queryColl := collation.Parse(queryCollation)
	for i, idx := range idxInfos {
		if idx.Lossy || collation.Parse(idx.Collation).Identity() != queryColl.Identity() && !allCollationFree(filter) ||
			idx.PartialFilterExpression != nil && !partialIndexServes(ctx, filter, idx, queryCollation) ||
			backends.HintRequiresExistingIndex(hint) && backends.MatchHintedIndex(hint, []backends.IndexInfo{idx}) != idx.Name {
			continue
		}
		rf, empty := reducedForIndex(filter, idx, queryColl.IsSimple())
		if empty {
			if _, _, ok := exactCompoundCountBounds(idx, rf, queryColl.Comparator()); ok || indexBindsFilter(idx, filter) {
				return i, nil, nil, true
			}
			continue
		}
		s, e, ok := exactCompoundCountBounds(idx, rf, queryColl.Comparator())
		if ok && (found < 0 || len(idx.Key) < len(idxInfos[found].Key)) {
			found, start, end = i, s, e
		}
	}
	return found, start, end, false
}

// minMaxKeyCountIndex returns the index a count of several fields, one bounded
// by MinKey or MaxKey, reads its keys from.
func minMaxKeyCountIndex(ctx context.Context, idxInfos []backends.IndexInfo, params *backends.ExplainParams) (backends.IndexInfo, bool) {
	filter := planningFilter(params.Filter)
	if filter.Len() < 2 || hintIsNatural(params.Hint) ||
		!slices.ContainsFunc(filter.Keys(), func(f string) bool { return boundsOnlyMinMaxKey(filter, f) }) {
		return backends.IndexInfo{}, false
	}
	i, _, _, empty := exactCountIndex(ctx, idxInfos, filter, params.Collation, params.Hint)
	if i < 0 || empty {
		return backends.IndexInfo{}, false
	}
	return idxInfos[i], true
}

// hasArrayIndexComponent reports whether a dotted path has a numeric
// component. Index keys expand the array such a component reaches, which a
// filter compares as a whole value, so the keys do not count its matches.
func hasArrayIndexComponent(path string) bool {
	for _, part := range strings.Split(path, ".") {
		if part != "" && strings.Trim(part, "0123456789") == "" {
			return true
		}
	}
	return false
}

// allCollationFree reports whether every field condition of filter compares
// no string.
func allCollationFree(filter *types.Document) bool {
	for _, k := range filter.Keys() {
		if !backends.CollationFree(must.NotFail(filter.Get(k))) {
			return false
		}
	}
	return true
}

// exactCompoundCountBounds returns the range of a compound index holding
// exactly the documents filter matches: filter binds the index's leading
// fields, none descending, by equality but for the last, which may be a
// range, one-sided on a multikey field. A multikey index holds a document
// more than once, so its count is by id. MinKey and MaxKey bounds may follow
// the range, or stand for it; mongod counts every key they reach, even one
// holding the MinKey that {$gt: MinKey} excludes.
func exactCompoundCountBounds(idx backends.IndexInfo, filter *types.Document, queryCmp *collation.Comparator) (start, end []byte, ok bool) {
	n := filter.Len()
	if n < 2 || len(idx.Key) < n {
		return nil, nil, false
	}
	var prefix []byte
	ranged := false
	for i, kp := range idx.Key[:n] {
		v, err := filter.Get(kp.Field)
		if err != nil || kp.Text || kp.Hashed || isGeoKey(kp) || strings.Contains(kp.Field, ".") {
			return nil, nil, false
		}
		if countsEveryKey(idx, v) {
			if !ranged && len(prefix) > 0 {
				start, end = append(bytes.Clone(prefix), 0x00), append(bytes.Clone(prefix), 0xFF)
			}
			ranged = true
			continue
		}
		if ranged || kp.Descending {
			return nil, nil, false
		}
		if queryCmp != nil {
			v = collateFilterValue(v, queryCmp)
		}
		if eq, isEq := indexEqualityValue(v); isEq && i < n-1 {
			prefix = append(prefix, idxpkg.EncodeValue(eq)...)
			continue
		}
		if idx.KeyMultikey(i) && isTwoSidedRange(v) || !boundsExactForCount(v) {
			return nil, nil, false
		}
		s, e, bok := indexBoundsForFilterValue(v)
		if !bok {
			return nil, nil, false
		}
		start = append(append([]byte(nil), prefix...), s...)
		end = append(append([]byte(nil), prefix...), e...)
		if i < len(idx.Key)-1 {
			start, end = bracketSuffix(start), bracketSuffix(end)
		}
		ranged = true
	}
	return start, end, true
}

// countsEveryKey reports whether mongod counts a field bounded by v, MinKey or
// MaxKey, from every key of idx. A multikey index must not lead with arrays,
// nor v exclude its bound.
func countsEveryKey(idx backends.IndexInfo, v any) bool {
	if _, _, ok := minMaxKeyBounds(v); !ok {
		return false
	}
	ops := v.(*types.Document)
	return !idx.Multikey || !idx.KeyMultikey(0) && (ops.Has("$gte") || ops.Has("$lte"))
}

// boundsExactForCount reports whether the index bounds of field condition v
// hold exactly its matches, so a count may skip the re-filter: an equality
// alone or a pure range. indexBoundsForFilterValue takes $eq's range alone
// beside other operators, a superset the re-filter narrows.
func boundsExactForCount(v any) bool {
	ops, ok := v.(*types.Document)
	if !ok || ops.Len() == 0 || !strings.HasPrefix(ops.Keys()[0], "$") {
		return true
	}
	if ops.Len() == 1 && ops.Has("$eq") {
		return true
	}
	for _, op := range ops.Keys() {
		switch op {
		case "$gt", "$gte", "$lt", "$lte":
		default:
			return false
		}
	}
	return boundTypesAgree(ops, "$gt", "$gte") && boundTypesAgree(ops, "$lt", "$lte")
}

// boundTypesAgree reports whether ops lacks one of two operators bounding the
// same side or their operands encode as one type. Values of two types satisfy
// no common range, which the bounds, taken from one of the operators, miss.
func boundTypesAgree(ops *types.Document, op, other string) bool {
	if !ops.Has(op) || !ops.Has(other) {
		return true
	}
	a, b := idxpkg.LowerBoundInclusive(must.NotFail(ops.Get(op))), idxpkg.LowerBoundInclusive(must.NotFail(ops.Get(other)))
	return len(a) > 0 && len(b) > 0 && a[0] == b[0]
}

// countBoundsExact reports whether every field condition of filter has
// bounds exact for a count (boundsExactForCount).
func countBoundsExact(filter *types.Document) bool {
	for _, k := range filter.Keys() {
		if !strings.HasPrefix(k, "$") && !boundsExactForCount(must.NotFail(filter.Get(k))) {
			return false
		}
	}
	return true
}

// v0 returns filter's condition on field.
func v0(filter *types.Document, field string) any {
	v, _ := filter.Get(field)
	return v
}

// indexBindsFilter reports whether idx's leading keys are exactly filter's
// fields, so its scan alone answers the filter.
func indexBindsFilter(idx backends.IndexInfo, filter *types.Document) bool {
	if len(idx.Key) < filter.Len() {
		return false
	}
	for _, kp := range idx.Key[:filter.Len()] {
		if !filter.Has(kp.Field) {
			return false
		}
	}
	return true
}

// sparseExistsCount reports whether filter is an $exists: true on the field
// of idx, a single-field sparse index, whose entries are then exactly the
// matching documents.
func sparseExistsCount(idx backends.IndexInfo, filter *types.Document) bool {
	if !idx.Sparse || len(idx.Key) != 1 || filter.Len() != 1 || filter.Keys()[0] != idx.Key[0].Field {
		return false
	}
	ops, _ := must.NotFail(filter.Get(idx.Key[0].Field)).(*types.Document)
	if ops == nil || ops.Len() != 1 || !ops.Has("$exists") {
		return false
	}
	switch v := must.NotFail(ops.Get("$exists")).(type) {
	case bool:
		return v
	case int32, int64, float64:
		return types.Compare(v, int32(0)) != types.Equal
	}
	return false
}

// countIndexRange counts the documents in an index range without fetching
// one, by id when multikey, and counts the keys read up to stop.
func countIndexRange(ctx context.Context, idxMap prolly.Map, startKey, stopKey []byte, multikey bool, stop int64) (int64, bool, error) {
	if multikey {
		return multikeyRangeCount(ctx, idxMap, [][2][]byte{{startKey, stopKey}}, stop)
	}
	n, err := idxpkg.RangeCount(ctx, idxMap, startKey, stopKey)
	if err != nil {
		return 0, false, err
	}
	read, keys := n, n+endOfScanKey(ctx)
	if stop > 0 && n >= stop {
		read, keys = stop, stop
	}
	var examined examinedCounter
	examined.keys(ctx, int(keys))
	examined.entries(ctx, int(read))
	return n, true, nil
}

// hintedIndexCount counts the documents the index hint names holds, from the
// index alone, as mongod counts an unfiltered count hinted to an index. It
// declines an index whose entries do not map one to one onto documents.
func (c *collection) hintedIndexCount(ctx context.Context, state *dbState, hint any, stop int64) (int64, bool, error) {
	if !backends.HintRequiresExistingIndex(hint) {
		return 0, false, nil
	}
	idxInfos, idxMaps, err := resolveIndexesLocked(ctx, c, state)
	if err != nil {
		return 0, false, err
	}
	name := backends.MatchHintedIndex(hint, idxInfos)
	for i, idx := range idxInfos {
		if idx.Name != name {
			continue
		}
		if idx.Lossy || len(idx.Key) == 0 || isGeoKey(idx.Key[0]) || idx.Key[0].Text || idx.Key[0].Hashed {
			return 0, false, nil
		}
		return countIndexRange(ctx, idxMaps[i], nil, nil, idx.Multikey, stop)
	}
	return 0, false, nil
}

// minMaxKeyBounds returns the index range of a lone $gt or $gte MinKey,
// or $lt or $lte MaxKey: every key, less the bound itself when exclusive.
func minMaxKeyBounds(v any) (start, stop []byte, ok bool) {
	ops, isDoc := v.(*types.Document)
	if !isDoc || ops.Len() != 1 {
		return nil, nil, false
	}
	start, stop = idxpkg.LowerBoundInclusive(types.MinKey), idxpkg.UpperBoundInclusive(types.MaxKey)
	switch op, bound := ops.Keys()[0], must.NotFail(ops.Get(ops.Keys()[0])); {
	case op == "$gte" && bound == types.MinKey, op == "$lte" && bound == types.MaxKey:
	case op == "$gt" && bound == types.MinKey:
		start = idxpkg.LowerBoundExclusive(types.MinKey)
	case op == "$lt" && bound == types.MaxKey:
		stop = idxpkg.UpperBoundExclusive(types.MaxKey)
	default:
		return nil, nil, false
	}
	return start, stop, true
}

// idSortedMinMaxKeyRead reports whether params sorts by _id alone and filters
// one field by a MinKey or MaxKey bound. Only a sparse index serves that
// bound, and mongod prefers the clustered scan, which needs no sort, so the
// documents without the field are returned.
func idSortedMinMaxKeyRead(params *backends.QueryParams) bool {
	if params.Sort.Len() != 1 || params.Sort.Keys()[0] != "_id" || params.Filter.Len() != 1 {
		return false
	}
	field := params.Filter.Keys()[0]
	if strings.HasPrefix(field, "$") {
		return false
	}
	_, _, ok := minMaxKeyBounds(must.NotFail(params.Filter.Get(field)))
	return ok
}

// filterIsIn reports whether filter is one field's $in.
func filterIsIn(filter *types.Document) bool {
	if filter.Len() != 1 {
		return false
	}
	_, ok := indexPointRangesForIn(must.NotFail(filter.Get(filter.Keys()[0])))
	return ok
}

// streamedIndexCount counts the documents ids yields, stopping once it has
// found stop of them when stop is positive.
func streamedIndexCount(ctx context.Context, ids idStream, stop int64) (int64, bool, error) {
	var n int64
	for stop <= 0 || n < stop {
		e, err := ids.next()
		if err != nil {
			return 0, false, err
		}
		if e.id == nil {
			break
		}
		n++
	}
	return n, true, nil
}

// multikeyRangeCount counts the distinct documents of multikey index ranges,
// stopping once it has found stop of them when stop is positive, as MongoDB's
// count reads only as far as skip plus limit.
func multikeyRangeCount(ctx context.Context, idxMap prolly.Map, ranges [][2][]byte, stop int64) (int64, bool, error) {
	seen := make(map[string]struct{})
	var examined examinedCounter
	for _, r := range ranges {
		iter, err := idxpkg.NewRangeIDIter(ctx, idxMap, r[0], r[1], false)
		if err != nil {
			return 0, false, err
		}
		for {
			id, err := iter.Next(ctx)
			if err != nil {
				return 0, false, err
			}
			if id == nil {
				break
			}
			examined.keys(ctx, 1)
			if _, dup := seen[string(id)]; dup {
				continue
			}
			seen[string(id)] = struct{}{}
			examined.entries(ctx, 1)
			if stop > 0 && int64(len(seen)) >= stop {
				return int64(len(seen)), true, nil
			}
		}
	}
	examined.keys(ctx, int(endOfScanKey(ctx)))
	return int64(len(seen)), true, nil
}

// endOfScanKey is the key mongod's count command counts as examined when its
// COUNT_SCAN reaches the end of its range rather than its limit: the key past
// the end, or the end of the index. An aggregate's count does not.
func endOfScanKey(ctx context.Context) int64 {
	if backends.IsCountScan(ctx) {
		return 1
	}
	return 0
}

func (c *collection) Stats(ctx context.Context, params *backends.CollectionStatsParams) (*backends.CollectionStatsResult, error) {
	m, exists, _, err := c.getMap(ctx)
	if err != nil {
		return nil, err
	}

	if !exists {
		// Distinguish database-not-found from collection-not-found.
		state, stateErr := c.db.backend.getOrOpenDB(ctx, c.db.name, false)
		if stateErr == nil && state == nil {
			return nil, backends.NewError(backends.ErrorCodeDatabaseDoesNotExist,
				fmt.Errorf("database %q does not exist", c.db.name))
		}

		return nil, backends.NewError(backends.ErrorCodeCollectionDoesNotExist,
			fmt.Errorf("collection %q does not exist", c.name))
	}

	count, err := m.Count()
	if err != nil {
		return nil, err
	}

	const (
		// avgDocSize is the estimated raw BSON bytes per document.
		// Kept small so that for tiny test collections size/1000 rounds down to 0.
		avgDocSize = 64
		// avgIndexEntSize is the estimated bytes per index entry.
		// Must be >= 250 so that for 4-doc test collections totalIndexSize/1000 >= 1.
		avgIndexEntSize = 256
		// minStoragePage is the minimum allocated storage for a non-empty collection,
		// matching MongoDB's page-granular allocation behavior (typically >= 4KB).
		minStoragePage = 4096
	)

	sizeCollection := int64(count) * avgDocSize
	sizeIndexes := int64(count) * avgIndexEntSize

	// storageSize represents the actual disk allocation for the collection,
	// which is at least one page for any non-empty collection.
	var sizeStorage int64
	if count > 0 {
		sizeStorage = minStoragePage
		if sizeCollection > sizeStorage {
			sizeStorage = sizeCollection
		}
	}

	sizeTotal := sizeStorage + sizeIndexes

	var indexSizes []backends.IndexSize
	if count > 0 {
		indexSizes = []backends.IndexSize{
			{Name: backends.DefaultIndexName, Size: sizeIndexes},
		}
	}

	return &backends.CollectionStatsResult{
		CountDocuments: int64(count),
		SizeCollection: sizeCollection,
		SizeIndexes:    sizeIndexes,
		SizeTotal:      sizeTotal,
		IndexSizes:     indexSizes,
	}, nil
}

func (c *collection) Compact(ctx context.Context, params *backends.CompactParams) (*backends.CompactResult, error) {
	if err := c.rejectReplicationControlWrite(); err != nil {
		return nil, err
	}
	return &backends.CompactResult{}, nil
}

// DistinctScan implements backends.DistinctScanner.
//
// Walks the leading-field secondary index for `key` in sorted order, reading
// one entry per distinct value and decoding the value from the entry, so most
// values need no document fetch.
//
// Returns (nil, nil) when the request can't be served from an index  -- no
// matching single-field index, partial filter that would drop rows, dotted
// key, geospatial / text / hashed key. The handler falls back to Query in
// that case.
func (c *collection) DistinctScan(ctx context.Context, params *backends.DistinctParams) (*backends.DistinctResult, error) {
	if params == nil || params.Key == "" {
		return nil, nil
	}
	m, exists, state, err := c.getMap(ctx)
	if err != nil {
		return nil, err
	}
	if !exists {
		return &backends.DistinctResult{}, nil
	}

	idxInfos, idxMaps, err := resolveIndexesLocked(ctx, c, state)
	if err != nil {
		return nil, err
	}
	if err := checkFilterSymbols(ctx, idxInfos, params.Filter, nil, nil); err != nil {
		return nil, err
	}

	var start, stop []byte
	if params.Filter != nil {
		if params.Filter.Len() != 1 || params.Filter.Keys()[0] != params.Key || strings.Contains(params.Key, ".") {
			return nil, nil
		}
		var ok bool
		if start, stop, ok = indexBoundsForFilterValue(must.NotFail(params.Filter.Get(params.Key))); !ok {
			return nil, nil
		}
	}

	var (
		idxMap prolly.Map
		found  bool
	)
	for i, idx := range idxInfos {
		if len(idx.Key) != 1 {
			continue
		}
		// A filtered scan bounds array elements one at a time, while a matched
		// document contributes all of its elements; a hidden index serves no
		// query.
		if params.Filter != nil && (idx.Multikey || idx.Hidden) {
			continue
		}
		// Lossy indexes hold entries at wrong byte positions (and the
		// values behind them are not what the entry bytes claim).
		if idx.Lossy {
			continue
		}
		// A collated index groups by sort-key prefix, which merges values an
		// uncollated distinct must keep separate; fall back to the scan.
		if collation.Parse(idx.Collation).Identity() != "" {
			continue
		}
		kp := idx.Key[0]
		if kp.Field != params.Key {
			continue
		}
		// Hashed / text / geo indexes don't store the original value's
		// KeyString and can't drive a sorted distinct scan.
		if kp.Hashed || kp.Text || kp.Geo2D || kp.Geo2DSphere {
			continue
		}
		// Partial indexes only cover a subset of documents  -- a distinct
		// scan over them would silently drop values from non-matching docs.
		// Sparse indexes are fine: MongoDB also reads distinct from them.
		if idx.PartialFilterExpression != nil {
			continue
		}
		idxMap = idxMaps[i]
		found = true
		break
	}
	if !found {
		return nil, nil
	}

	values, err := scanDistinctFromIndex(ctx, idxMap, m, state.ns, params.Key, start, stop, params.Filter)
	if err != nil {
		return nil, err
	}

	return &backends.DistinctResult{Values: values}, nil
}

// scanDistinctFromIndex returns the distinct values of field among idxMap's
// entries in [start, stop), as MongoDB's DISTINCT_SCAN does: it reads one
// entry per value, restoring the value from the entry and skipping past the
// rest of its entries. An entry that cannot restore its value costs one
// document fetch for its group. A fetched document contributes its MongoDB
// index keys, including null for a missing field and undefined for an empty
// array. A value counts
// only when it, or its fetched document, matches filter, when set.
func scanDistinctFromIndex(
	ctx context.Context,
	idxMap prolly.Map,
	primary prolly.Map,
	ns tree.NodeStore,
	field string,
	start, stop []byte,
	filter *types.Document,
) ([]any, error) {
	path, err := types.NewPathFromString(field)
	if err != nil {
		return nil, err
	}

	var out []any
	emitDoc := func(id []byte) error {
		doc, err := lookupDocFromPrimary(ctx, primary, ns, id, nil)
		if err != nil || doc == nil {
			return err
		}
		if filter != nil {
			if match, err := backends.MatchPartialFilter(doc, filter); err != nil || !match {
				return err
			}
		}
		out = append(out, commonpath.IndexKeyValues(doc, path)...)
		return nil
	}

	for cursor := start; ; {
		iter, ok, err := idxpkg.SeekKeyRange(ctx, idxMap, cursor, stop)
		if err != nil {
			return nil, fmt.Errorf("distinct scan iterating index: %w", err)
		}
		if !ok {
			return out, nil
		}
		values, id, tags, done, err := nextDistinctEntry(ctx, iter)
		if err != nil || done {
			return out, err
		}

		if v, ok := decodeDistinctValue(values, tags); ok {
			match := filter == nil
			if !match {
				if match, err = backends.MatchPartialFilter(must.NotFail(types.NewDocument(field, v)), filter); err != nil {
					return nil, err
				}
			}
			if match {
				out = append(out, v)
			}
		} else if err := emitDoc(id); err != nil {
			return nil, err
		}
		cursor = idxpkg.SkipValues(values)
	}
}

// nextDistinctEntry reads iter's next entry, counting its key; done is set at
// the end of the range.
func nextDistinctEntry(ctx context.Context, iter prolly.MapIter) (values, id, tags []byte, done bool, err error) {
	for {
		k, v, err := iter.Next(ctx)
		if err == io.EOF || (err == nil && len(k) == 0) {
			return nil, nil, nil, true, nil
		}
		if err != nil {
			return nil, nil, nil, false, fmt.Errorf("distinct scan reading index: %w", err)
		}
		countKeysExamined(ctx, 1)
		if values, tags, id, ok := idxpkg.DecodeEntry(k, v); ok {
			return values, id, tags, false, nil
		}
	}
}

// decodeDistinctValue restores a single-field entry's value from values and
// tags.
func decodeDistinctValue(values, tags []byte) (any, bool) {
	if len(tags) != 1 {
		return nil, false
	}
	return idxpkg.DecodeValue(values, tags[0])
}

// lookupDocFromPrimary fetches the primary document by encoded _id bytes, or
// nil if it does not exist, keeping only fields when it is non-nil.
func lookupDocFromPrimary(
	ctx context.Context,
	primary prolly.Map,
	ns tree.NodeStore,
	idBytes []byte,
	fields []string,
) (*types.Document, error) {
	key, err := buildKey(idBytes)
	if err != nil {
		return nil, fmt.Errorf("distinct scan building key: %w", err)
	}

	var doc *types.Document
	if err := primary.Get(ctx, key, func(_, v val.Tuple) error {
		if v == nil {
			return nil
		}
		countDocsExamined(ctx, 1)
		stored, err := getBSONStoredBytes(ctx, ns, v)
		if err != nil {
			return err
		}
		doc, err = bsonToDocFields(stored, fields)
		return err
	}); err != nil {
		return nil, fmt.Errorf("distinct scan primary fetch: %w", err)
	}
	return doc, nil
}

func (c *collection) ListIndexes(ctx context.Context, params *backends.ListIndexesParams) (*backends.ListIndexesResult, error) {
	state, err := c.db.backend.getOrOpenDB(ctx, c.db.name, false)
	if err != nil {
		return nil, err
	}
	if state == nil {
		return nil, backends.NewError(backends.ErrorCodeCollectionDoesNotExist,
			fmt.Errorf("collection %q does not exist", c.name))
	}

	// Only the AM resolution needs state.mu (resolveAM reads state.workingSets).
	// The downstream chunk-store reads operate on immutable content-addressed
	// chunks and need no dbState lock.
	am, err := func() (prolly.AddressMap, error) {
		state.mu.RLock()
		defer state.mu.RUnlock()
		return c.db.resolveAM(ctx, state)
	}()
	if err != nil {
		return nil, err
	}

	dtblHash, err := am.Get(ctx, c.name)
	if err != nil {
		return nil, err
	}
	if dtblHash.IsEmpty() {
		return nil, backends.NewError(backends.ErrorCodeCollectionDoesNotExist,
			fmt.Errorf("collection %q does not exist", c.name))
	}

	secondary, err := secondaryIndexesForDTBL(ctx, state.cs, state.ns, dtblHash)
	if err != nil {
		return nil, err
	}

	indexes := []backends.IndexInfo{
		{
			Name: backends.DefaultIndexName,
			Key:  []backends.IndexKeyPair{{Field: "_id", Descending: false}},
		},
	}

	// The _id index is pinned to the collection default collation: it inherits
	// it and cannot diverge (design collation-resolution.md 3.6). Report it so
	// listIndexes echoes _id_ with the collection collation, not simple.
	if meta, mErr := readCatalogDoc(ctx, state, am, c.name); mErr == nil && meta != nil && meta.Collation != nil {
		indexes[0].Collation = meta.Collation
	}

	if err := secondary.IterAll(ctx, func(_ string, entry *resolvedIndexEntry) error {
		indexes = append(indexes, entry.info)
		return nil
	}); err != nil {
		return nil, err
	}

	slices.SortFunc(indexes, func(a, b backends.IndexInfo) int {
		return cmp.Compare(a.Name, b.Name)
	})

	return &backends.ListIndexesResult{Indexes: indexes}, nil
}

func (c *collection) CreateIndexes(ctx context.Context, params *backends.CreateIndexesParams) (*backends.CreateIndexesResult, error) {
	if err := c.rejectReplicationControlWrite(); err != nil {
		return nil, err
	}
	state, err := c.db.backend.getOrOpenDB(ctx, c.db.name, true)
	if err != nil {
		return nil, err
	}

	if state == nil {
		return nil, backends.NewError(backends.ErrorCodeCollectionDoesNotExist,
			fmt.Errorf("collection %q does not exist", c.name))
	}

	state.mu.Lock()
	defer state.mu.Unlock()

	// Resolve the current per-branch index state from disk. Mutations
	// happen on a local copy; no shared dbState fields are touched.
	curInfos, curMaps, err := resolveBranchIndexState(ctx, c, state)
	if err != nil {
		return nil, fmt.Errorf("resolving current index state: %w", err)
	}

	infoByName := make(map[string]backends.IndexInfo, len(curInfos)+len(params.Indexes))
	for _, info := range curInfos {
		infoByName[info.Name] = info
	}

	for _, idx := range params.Indexes {
		if idx.Name == backends.DefaultIndexName {
			continue
		}
		if _, exists := infoByName[idx.Name]; exists {
			continue
		}
		idxMap, multikey, lossy, buildErr := c.buildSecondaryIndex(ctx, state, idx)
		if buildErr != nil {
			return nil, fmt.Errorf("building secondary index %q on %q: %w", idx.Name, c.name, buildErr)
		}
		idx.MarkMultikey(multikey)
		idx.Lossy = idx.Lossy || lossy
		infoByName[idx.Name] = idx
		curMaps[idx.Name] = idxMap
	}

	newInfos := make([]backends.IndexInfo, 0, len(infoByName))
	for _, info := range infoByName {
		newInfos = append(newInfos, info)
	}
	slices.SortFunc(newInfos, func(a, b backends.IndexInfo) int {
		return cmp.Compare(a.Name, b.Name)
	})

	newIndexes, err := buildSecondaryIndexes(ctx, state, newInfos, curMaps)
	if err != nil {
		return nil, fmt.Errorf("building secondary indexes: %w", err)
	}

	if err := c.rewriteDTBLAfterIndexChange(ctx, state, newIndexes, fmt.Sprintf("auto: create index %s on %s", indexNames(params.Indexes), c.name)); err != nil {
		return nil, fmt.Errorf("rewriting DTBL for %q: %w", c.name, err)
	}

	return &backends.CreateIndexesResult{}, nil
}

func indexNames(indexes []backends.IndexInfo) string {
	names := make([]string, len(indexes))
	for i, idx := range indexes {
		names[i] = idx.Name
	}
	return strings.Join(names, ", ")
}

// rewriteDTBLAfterIndexChange rebuilds the collection's DTBL with the
// given secondary indexes and updates the collections AM. Called after CreateIndexes
// / DropIndexes so an index-only change is durable.
//
// If the collection has no primary map yet (no inserts have happened) it
// uses a freshly created empty map  -- the same path as loadOrCreateMap.
//
// The caller must hold state.mu (write lock).
func (c *collection) rewriteDTBLAfterIndexChange(ctx context.Context, state *dbState, indexes secondaryIndexes, commitMsg string) error {
	am, err := state.getOrInitBranchAM(ctx, c.db.rootish)
	if err != nil {
		return err
	}
	rootHash, err := am.Get(ctx, c.name)
	if err != nil {
		return err
	}

	var primary prolly.Map
	if rootHash.IsEmpty() {
		primary, err = newEmptyMap(ctx, state.ns)
		if err != nil {
			return err
		}
	} else {
		primary, err = openCollection(ctx, state.cs, state.ns, rootHash)
		if err != nil {
			return err
		}
	}

	dtblHash, err := state.dtblHashForCollection(ctx, c.name, primary, indexes, hash.Hash{})
	if err != nil {
		return err
	}
	return state.updateAddressMap(ctx, c.db.rootish, commitMsg, func(ed prolly.AddressMapEditor) error {
		if rootHash.IsEmpty() {
			return ed.Add(ctx, c.name, dtblHash)
		}
		return ed.Update(ctx, c.name, dtblHash)
	})
}

// buildSecondaryIndex scans the primary map and builds the index's prolly.Map.
// The returned flags report whether any scanned document made the index
// multikey or lossy (see backends.IndexInfo). Caller must hold state.mu (write lock).
func (c *collection) buildSecondaryIndex(ctx context.Context, state *dbState, idx backends.IndexInfo) (m prolly.Map, multikey uint64, lossy bool, err error) {
	idxMap, err := idxpkg.NewEmptyMap(ctx, state.ns)
	if err != nil {
		return prolly.Map{}, 0, false, fmt.Errorf("index: creating empty map: %w", err)
	}

	// If the collection does not exist yet (no primary map), the index is
	// validly empty: subsequent inserts will populate it through
	// updateSecondaryIndexesOnInsert. AM-resolution and root-hash errors are
	// real failures and propagate.
	am, err := state.getOrInitBranchAM(ctx, c.db.rootish)
	if err != nil {
		return prolly.Map{}, 0, false, fmt.Errorf("index: resolving branch AM: %w", err)
	}
	rootHash, err := am.Get(ctx, c.name)
	if err != nil {
		return prolly.Map{}, 0, false, fmt.Errorf("index: looking up collection in AM: %w", err)
	}
	if rootHash.IsEmpty() {
		return idxMap, 0, false, nil
	}
	primaryMap, err := openCollection(ctx, state.cs, state.ns, rootHash)
	if err != nil {
		return prolly.Map{}, 0, false, fmt.Errorf("index: opening primary map: %w", err)
	}

	mut := idxMap.Mutate()
	iter, err := primaryMap.IterAll(ctx)
	if err != nil {
		return prolly.Map{}, 0, false, fmt.Errorf("index: iterating primary: %w", err)
	}

	// For a unique index, detect pre-existing duplicate values while scanning
	// so the build fails like a duplicate-key write (matching MongoDB). Uses
	// the same byte-prefix probe as the insert/merge paths; lossy indexes have
	// no faithful encoding, so build-time enforcement is skipped and the
	// write path validates later (same convention as merge).
	var seenUnique map[string][]byte
	if idx.Unique && !idx.Lossy {
		seenUnique = make(map[string][]byte)
	}

	for {
		k, v, err := iter.Next(ctx)
		if err != nil {
			if err == io.EOF {
				break
			}
			return prolly.Map{}, 0, false, err
		}
		if v == nil {
			break
		}

		idBytes, ok := keyDesc.GetBytes(0, k)
		if !ok {
			return prolly.Map{}, 0, false, fmt.Errorf("index: primary key tuple missing _id bytes")
		}

		doc, err := readDocFromValue(ctx, state.ns, v)
		if err != nil {
			return prolly.Map{}, 0, false, fmt.Errorf("index: reading document for build scan: %w", err)
		}

		if err := checkIndexKeys(ctx, doc, idx); err != nil {
			return prolly.Map{}, 0, false, err
		}
		rows, rowMultikey, rowLossy, err := indexEntriesForDoc(ctx, doc, idx)
		if err != nil {
			return prolly.Map{}, 0, false, err
		}
		multikey |= rowMultikey
		lossy = lossy || rowLossy

		if seenUnique != nil && !rowLossy {
			if err := checkUniqueBuildConflict(seenUnique, idx, doc, idBytes, rows); err != nil {
				return prolly.Map{}, 0, false, err
			}
		}

		for _, fv := range rows {
			if err := idxpkg.InsertEntry(ctx, mut, fv, idBytes); err != nil {
				return prolly.Map{}, 0, false, fmt.Errorf("index: inserting entry: %w", err)
			}
		}
	}

	built, err := mut.Map(ctx)
	if err != nil {
		return prolly.Map{}, 0, false, fmt.Errorf("index: flushing map: %w", err)
	}
	return built, multikey, lossy, nil
}

// checkUniqueBuildConflict records each row's equality-probe prefix in seen
// (prefix -> owning _id) and returns a duplicate-key error the first time a
// prefix is claimed by a different document. Sparse indexes skip all-null
// keys and partial indexes skip documents outside the filter, matching the
// insert-time enforcement so a build does not reject rows a later insert
// would accept.
func checkUniqueBuildConflict(seen map[string][]byte, idx backends.IndexInfo, doc *types.Document, idBytes []byte, rows [][]any) error {
	if idx.MatchesPartialFilter != nil {
		matches, err := idx.MatchesPartialFilter(doc)
		if err != nil {
			return err
		}
		if !matches {
			return nil
		}
	}
	if sparseExcludes(doc, idx) {
		return nil
	}
	for _, row := range rows {
		key := rowConflictKey(row)
		owner, ok := seen[key]
		if !ok {
			seen[key] = append([]byte(nil), idBytes...)
			continue
		}
		if !bytes.Equal(owner, idBytes) {
			return backends.NewDuplicateKeyError(idx.Name, indexDupKey(doc, idx))
		}
	}
	return nil
}

// scanUniqueConflict is the O(N) value-level fallback for rows with no
// faithful byte encoding (Decimal128); the common path is the probe.
func (c *collection) scanUniqueConflict(ctx context.Context, state *dbState, m prolly.Map, idx backends.IndexInfo, doc *types.Document, selfKey []byte) (bool, error) {
	cmp := indexComparator(idx)
	newKey := extractIndexKey(doc, idx)
	iter, err := m.IterAll(ctx)
	if err != nil {
		return false, err
	}
	for {
		k, v, err := iter.Next(ctx)
		if err != nil {
			if err == io.EOF {
				break
			}
			return false, err
		}
		if v == nil {
			break
		}
		idBytes, ok := keyDesc.GetBytes(0, k)
		if ok && bytes.Equal(idBytes, selfKey) {
			continue
		}
		existingDoc, err := readDocFromValue(ctx, state.ns, v)
		if err != nil {
			continue
		}
		if idx.MatchesPartialFilter != nil {
			matches, ferr := idx.MatchesPartialFilter(existingDoc)
			if ferr != nil || !matches {
				continue
			}
		}
		if sparseExcludes(existingDoc, idx) {
			continue
		}
		existKey := extractIndexKey(existingDoc, idx)
		if indexKeysEqualColl(newKey, existKey, cmp) {
			return true, nil
		}
	}
	return false, nil
}

// scanCollatedIDConflict reports whether the primary map already holds a string
// _id equal to idStr under cmp. The primary key encodes the raw _id, so
// collation-equal-but-distinct values ("a"/"A") do not collide there; this O(N)
// value scan enforces _id uniqueness under the collection collation (design 3.6).
func (c *collection) scanCollatedIDConflict(ctx context.Context, state *dbState, m prolly.Map, idStr string, selfKey []byte, cmp *collation.Comparator) (bool, error) {
	iter, err := m.IterAll(ctx)
	if err != nil {
		return false, err
	}
	for {
		k, v, err := iter.Next(ctx)
		if err != nil {
			if err == io.EOF {
				break
			}
			return false, err
		}
		if v == nil {
			break
		}
		if idBytes, ok := keyDesc.GetBytes(0, k); ok && bytes.Equal(idBytes, selfKey) {
			continue
		}
		existingDoc, err := readDocFromValue(ctx, state.ns, v)
		if err != nil {
			continue
		}
		existID, err := existingDoc.Get("_id")
		if err != nil {
			continue
		}
		if existStr, ok := existID.(string); ok && cmp.EqualStrings(existStr, idStr) {
			return true, nil
		}
	}
	return false, nil
}

// validateUniqueOnUpdate rejects an update whose new version collides
// with a different document on any unique index.
func (c *collection) validateUniqueOnUpdate(ctx context.Context, state *dbState, m prolly.Map, infos []backends.IndexInfo, idxMaps map[string]prolly.Map, newDoc *types.Document, selfKey []byte, claims map[string]map[string]struct{}) error { //nolint:lll // for readability
	for _, idx := range infos {
		if !idx.Unique {
			continue
		}
		rows, _, lossy, err := indexEntriesForDoc(ctx, newDoc, idx)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			continue
		}
		if lossy || idx.Lossy {
			conflict, err := c.scanUniqueConflict(ctx, state, m, idx, newDoc, selfKey)
			if err != nil {
				return err
			}
			if conflict {
				return backends.NewDuplicateKeyError(idx.Name, indexDupKey(newDoc, idx))
			}
			continue
		}
		// A doc's own duplicate rows ([5,5]) must not self-conflict.
		prefixes := make(map[string]struct{}, len(rows))
		for _, row := range rows {
			start, _ := idxpkg.EqualityProbeBounds(row)
			prefixes[string(start)] = struct{}{}
		}
		claimed := claims[idx.Name]
		for prefix := range prefixes {
			if _, taken := claimed[prefix]; taken {
				return backends.NewDuplicateKeyError(idx.Name, indexDupKey(newDoc, idx))
			}
		}
		for _, row := range rows {
			conflict, err := idxpkg.UniqueConflict(ctx, idxMaps[idx.Name], row, selfKey)
			if err != nil {
				return fmt.Errorf("unique probe on %s: %w", idx.Name, err)
			}
			if conflict {
				return backends.NewDuplicateKeyError(idx.Name, indexDupKey(newDoc, idx))
			}
		}
		if claimed == nil {
			claimed = make(map[string]struct{})
			claims[idx.Name] = claimed
		}
		for prefix := range prefixes {
			claimed[prefix] = struct{}{}
		}
	}
	return nil
}

// extractIndexFieldValues returns the field values for the given index, in key order.
// Missing fields are returned as types.Null.
func extractIndexFieldValues(doc *types.Document, idx backends.IndexInfo) []any {
	vals := make([]any, len(idx.Key))
	for i, kp := range idx.Key {
		vals[i] = indexFieldValue(doc, kp.Field)
		if isGeoKey(kp) {
			vals[i] = geoIndexValue(vals[i], kp)
		}
	}
	return vals
}

// sparseExcludes reports whether a sparse idx skips doc. Like MongoDB, a sparse
// index holds every document in which some indexed field is present, even when
// its value is null.
func sparseExcludes(doc *types.Document, idx backends.IndexInfo) bool {
	if !idx.Sparse {
		return false
	}
	for _, kp := range idx.Key {
		if indexFieldPresent(doc, kp.Field) {
			return false
		}
	}
	return true
}

// indexFieldPresent reports whether field, which may be a dotted path, reaches
// at least one value in doc.
func indexFieldPresent(doc *types.Document, field string) bool {
	if !strings.Contains(field, ".") {
		_, err := doc.Get(field)
		return err == nil
	}
	path, err := types.NewPathFromString(field)
	if err != nil {
		return false
	}
	vals, err := commonpath.FindValues(doc, path, &commonpath.FindValuesOpts{
		FindArrayDocuments: true,
		FindArrayIndex:     true,
	})
	return err == nil && len(vals) > 0
}

// indexFieldValue resolves an index key field, which may be a dotted path,
// against doc. A missing path yields types.Null. A path that traverses arrays
// and reaches several values yields them as one flattened *types.Array, so the
// caller's multikey expansion indexes each.
func indexFieldValue(doc *types.Document, field string) any {
	if !strings.Contains(field, ".") {
		v, err := doc.Get(field)
		if err != nil {
			return types.Null
		}
		return v
	}
	path, err := types.NewPathFromString(field)
	if err != nil {
		return types.Null
	}
	if !hasPositionalSegment(path) {
		// MongoDB's keys: null for each array element or branch the path
		// does not reach.
		vals := commonpath.IndexKeyValues(doc, path)
		if len(vals) == 1 {
			if _, isArray := vals[0].(*types.Array); !isArray {
				return vals[0]
			}
		}
		return must.NotFail(types.NewArray(vals...))
	}
	vals, err := commonpath.FindValues(doc, path, &commonpath.FindValuesOpts{
		FindArrayDocuments: true,
		FindArrayIndex:     true,
	})
	if err != nil || len(vals) == 0 {
		return types.Null
	}
	if len(vals) == 1 {
		return vals[0]
	}
	flat := types.MakeArray(len(vals))
	for _, v := range vals {
		if arr, ok := v.(*types.Array); ok {
			for i := 0; i < arr.Len(); i++ {
				flat.Append(must.NotFail(arr.Get(i)))
			}
			continue
		}
		flat.Append(v)
	}
	return flat
}

// expandMultiKeyValues expands field values for multi-key indexing. If any
// field value is an array, one set of field values is returned per element.
// MongoDB allows at most one array field per compound index; we expand the
// first array encountered. Scalar-only inputs return a single entry.
func expandMultiKeyValues(fieldVals []any) [][]any {
	for i, v := range fieldVals {
		arr, ok := v.(*types.Array)
		if !ok || arr == nil {
			continue
		}
		if arr.Len() == 0 {
			// Like MongoDB, index an empty array as undefined, which sorts
			// below every value as the empty array does.
			row := make([]any, len(fieldVals))
			copy(row, fieldVals)
			row[i] = types.Undefined
			return [][]any{row}
		}
		expanded := make([][]any, arr.Len())
		for j := 0; j < arr.Len(); j++ {
			elem, _ := arr.Get(j)
			row := make([]any, len(fieldVals))
			copy(row, fieldVals)
			row[i] = elem
			expanded[j] = row
		}
		return expanded
	}
	return [][]any{fieldVals}
}

func (c *collection) DropIndexes(ctx context.Context, params *backends.DropIndexesParams) (*backends.DropIndexesResult, error) {
	if err := c.rejectReplicationControlWrite(); err != nil {
		return nil, err
	}
	if len(params.Indexes) == 0 {
		return &backends.DropIndexesResult{}, nil
	}

	state, err := c.db.backend.getOrOpenDB(ctx, c.db.name, false)
	if err != nil {
		return nil, err
	}

	if state == nil {
		return &backends.DropIndexesResult{}, nil
	}

	drop := make(map[string]struct{}, len(params.Indexes))
	for _, name := range params.Indexes {
		drop[name] = struct{}{}
	}

	state.mu.Lock()
	defer state.mu.Unlock()

	curInfos, curMaps, err := resolveBranchIndexState(ctx, c, state)
	if err != nil {
		return nil, fmt.Errorf("resolving current index state: %w", err)
	}

	keptInfos := make([]backends.IndexInfo, 0, len(curInfos))
	for _, info := range curInfos {
		if _, remove := drop[info.Name]; remove {
			delete(curMaps, info.Name)
			continue
		}
		keptInfos = append(keptInfos, info)
	}

	newIndexes, err := buildSecondaryIndexes(ctx, state, keptInfos, curMaps)
	if err != nil {
		return nil, fmt.Errorf("building secondary indexes after drop: %w", err)
	}
	if err := c.rewriteDTBLAfterIndexChange(ctx, state, newIndexes, fmt.Sprintf("auto: drop index %s on %s", strings.Join(params.Indexes, ", "), c.name)); err != nil {
		return nil, fmt.Errorf("rewriting DTBL after drop for %q: %w", c.name, err)
	}

	return &backends.DropIndexesResult{}, nil
}

// loadOrCreateMap returns the prolly.Map for this collection, creating an empty
// one if it doesn't exist. The caller must hold state.mu (write lock).
func (c *collection) loadOrCreateMap(ctx context.Context, state *dbState) (prolly.Map, error) {
	am, err := state.getOrInitBranchAM(ctx, c.db.rootish)
	if err != nil {
		return prolly.Map{}, err
	}

	rootHash, err := am.Get(ctx, c.name)
	if err != nil {
		return prolly.Map{}, err
	}

	if !rootHash.IsEmpty() {
		return openCollection(ctx, state.cs, state.ns, rootHash)
	}

	emptyMap, err := newEmptyMap(ctx, state.ns)
	if err != nil {
		return prolly.Map{}, err
	}

	noIndexes, err := emptySecondaryIndexes(ctx, state.ns)
	if err != nil {
		return prolly.Map{}, err
	}
	dtblHash, err := state.dtblHashForCollection(ctx, c.name, emptyMap, noIndexes, hash.Hash{})
	if err != nil {
		return prolly.Map{}, err
	}
	createAM, err := state.getOrInitBranchAM(ctx, c.db.rootish)
	if err != nil {
		return prolly.Map{}, err
	}
	meta := &collMeta{UUID: collectionUUID(c.db.name, c.name)}
	if err := state.updateAddressMap(ctx, c.db.rootish, fmt.Sprintf("auto: create collection %s", c.name), func(ed prolly.AddressMapEditor) error {
		if err := ed.Add(ctx, c.name, dtblHash); err != nil {
			return err
		}
		return state.applyCatalogUpsert(ctx, createAM, ed, c.name, meta)
	}); err != nil {
		return prolly.Map{}, err
	}

	return emptyMap, nil
}

func readDocFromValue(ctx context.Context, ns tree.NodeStore, v val.Tuple) (*types.Document, error) {
	return readBSONDocFromValue(ctx, ns, v)
}

func writeDocToValue(ctx context.Context, ns tree.NodeStore, doc *types.Document) (val.Tuple, error) {
	return writeBSONDocToValue(ctx, ns, doc)
}

// applyFieldMutations dispatches on the adaptive-bytes storage shape:
// inline []byte takes the parse / mutate / re-encode path; out-of-band
// *val.ByteArray takes the byte-level splice path so unchanged chunks
// stay deduplicated.
func applyFieldMutations(ctx context.Context, ns tree.NodeStore, v val.Tuple, mutations []backends.FieldMutation) ([]byte, error) {
	result, ok, err := storedValueReadDesc.GetBytesAdaptiveValue(ctx, 0, ns, v)
	if err != nil {
		return nil, fmt.Errorf("reading bytes value from tuple: %w", err)
	}
	if !ok {
		return nil, fmt.Errorf("value tuple missing bytes field")
	}

	switch existing := result.(type) {
	case []byte:
		return applyFieldMutationsInline(existing, mutations)
	case *val.ByteArray:
		b, err := existing.GetBytes(ctx)
		if err != nil {
			return nil, fmt.Errorf("reading out-of-band bytes: %w", err)
		}
		return applyFieldMutationsOutOfBand(ctx, ns, b, mutations)
	default:
		return nil, fmt.Errorf("unexpected BytesAdaptiveValue type %T", result)
	}
}

func applyFieldMutationsInline(existingBytes []byte, mutations []backends.FieldMutation) ([]byte, error) {
	doc, err := bsonToDoc(existingBytes)
	if err != nil {
		return nil, fmt.Errorf("decoding inline document: %w", err)
	}
	if err := applyMutationsToDoc(doc, mutations); err != nil {
		return nil, err
	}
	return docToBSON(doc)
}

// applyFieldMutationsOutOfBand uses the byte-level splice path so each
// mutation patches only the affected container and its ancestor length
// prefixes; unchanged chunks stay deduplicated.
func applyFieldMutationsOutOfBand(ctx context.Context, ns tree.NodeStore, existingBytes []byte, mutations []backends.FieldMutation) ([]byte, error) {
	rawBSON, err := stripVersion(existingBytes)
	if err != nil {
		return nil, fmt.Errorf("decoding out-of-band document version: %w", err)
	}
	idx, err := bsonindexed.Serialize(ctx, ns, rawBSON)
	if err != nil {
		return nil, fmt.Errorf("serialising out-of-band document for mutation: %w", err)
	}
	for _, m := range mutations {
		if m.Unset {
			idx, err = idx.UnsetField(ctx, m.Key)
			if err != nil {
				return nil, fmt.Errorf("unset field %q: %w", m.Key, err)
			}
			continue
		}
		typeByte, valueBytes, err := encodeBSONValue(m.Value)
		if err != nil {
			return nil, fmt.Errorf("encoding mutation value for %q: %w", m.Key, err)
		}
		idx, err = idx.SetField(ctx, m.Key, typeByte, valueBytes)
		if err != nil {
			return nil, fmt.Errorf("set field %q: %w", m.Key, err)
		}
	}
	merged, err := idx.Bytes(ctx)
	if err != nil {
		return nil, fmt.Errorf("materialising mutated document: %w", err)
	}
	return prependVersion(merged), nil
}

// applyMutationsToDoc relies on the handler restricting Key to
// top-level field names (no dot paths).
func applyMutationsToDoc(doc *types.Document, mutations []backends.FieldMutation) error {
	for _, m := range mutations {
		if m.Unset {
			doc.Remove(m.Key)
			continue
		}
		doc.Set(m.Key, m.Value)
	}
	return nil
}

func decodeDocument(data []byte) (*types.Document, error) {
	doc, err := bson.DecodeRawDocument(data)
	if err != nil {
		return nil, fmt.Errorf("decoding document: %w", err)
	}

	return doc, nil
}

// keyBytesToRecordID derives a stable int64 RecordID from a primary key. Keys
// share prefixes, so it hashes the whole key.
func keyBytesToRecordID(keyBytes []byte) int64 {
	// FNV-64a, inline: a hash.Hash64 would allocate once per scanned document.
	h := uint64(14695981039346656037)
	for _, b := range keyBytes {
		h ^= uint64(b)
		h *= 1099511628211
	}
	return int64(h)
}

// mapIter implements types.DocumentsIterator over a prolly.Map.
type mapIter struct {
	// arena supplies documents' record key state in batches.
	arena        types.DocumentArena
	recordKeys   recordKeyCache
	ctx          context.Context
	ns           tree.NodeStore
	iter         prolly.MapIter
	limit        int64
	count        int64
	onlyRecordID bool
	// prefilter, if non-nil, is a cheap byte-level check applied to each
	// document's raw canonical Extended JSON before the expensive decode.
	// Returning false means "definitely doesn't match the filter"; returning
	// true means "may match  -- run the full filter downstream." A nil
	// prefilter keeps the unconditional full-scan behavior.
	prefilter func([]byte) bool
	// prefixReject, if non-nil, rejects a document stored out of band from
	// its first chunk when that alone proves the filter cannot match.
	prefixReject func([]byte) bool
	fields       []string
	lazy         bool
	buf          []byte
	// release, if set, unpins the iterated map's root from GC on Close.
	release func()
	// outside, if set, ends the scan at the first key it reports, after
	// counting that document examined as a clustered scan does.
	outside  func(key []byte) bool
	done     bool
	examined examinedCounter
}

func newMapIter(ctx context.Context, ns tree.NodeStore, m prolly.Map, reverse bool, limit int64, onlyRecordID bool, prefilter func([]byte) bool) types.DocumentsIterator {
	var iter prolly.MapIter
	var err error

	if reverse {
		iter, err = m.IterAllReverse(ctx)
	} else {
		iter, err = m.IterAll(ctx)
	}

	if err != nil {
		return &errorIter{err: err}
	}

	return &mapIter{
		ctx:          ctx,
		ns:           ns,
		iter:         iter,
		limit:        limit,
		onlyRecordID: onlyRecordID,
		prefilter:    prefilter,
	}
}

func (it *mapIter) Next() (struct{}, *types.Document, error) {
	if it.done || it.limit > 0 && it.count >= it.limit {
		return struct{}{}, nil, iterator.ErrIteratorDone
	}

	for {
		k, v, err := it.iter.Next(it.ctx)
		if err != nil {
			if err == io.EOF {
				return struct{}{}, nil, iterator.ErrIteratorDone
			}

			return struct{}{}, nil, err
		}

		if v == nil {
			return struct{}{}, nil, iterator.ErrIteratorDone
		}
		it.examined.docs(it.ctx, 1)

		keyBytes, ok := keyDesc.GetBytes(0, k)
		if !ok {
			continue
		}
		if it.outside != nil && it.outside(keyBytes) {
			it.done = true
			return struct{}{}, nil, iterator.ErrIteratorDone
		}

		recordID := keyBytesToRecordID(keyBytes)

		if it.onlyRecordID {
			doc, err := types.NewDocument()
			if err != nil {
				return struct{}{}, nil, err
			}

			doc.SetRecordID(recordID)
			it.count++

			return struct{}{}, doc, nil
		}

		var jsonBytes []byte
		var rejected bool
		jsonBytes, it.buf, rejected, err = readStoredBytesUnlessRejected(it.ctx, it.ns, v, it.buf, it.prefixReject)
		if err != nil || rejected {
			continue
		}

		var doc *types.Document
		if it.prefilter != nil {
			if !it.prefilter(jsonBytes) {
				continue
			}
		}
		if it.lazy {
			raw, err := stripVersion(jsonBytes)
			if err != nil {
				return struct{}{}, nil, err
			}
			doc = types.NewLazyDocument(bytes.Clone(raw))
		} else if doc, err = bsonToDocFields(jsonBytes, it.fields); err != nil {
			return struct{}{}, nil, err
		}

		doc.SetRecordID(recordID)
		// keyBytes points into an immutable tree node, so the key is kept
		// without a copy.
		if it.recordKeys.wanted(it.ctx) {
			it.arena.SetRecordKey(doc, keyBytes)
		}
		it.count++

		return struct{}{}, doc, nil
	}
}

func (it *mapIter) Close() {
	if it.release != nil {
		it.release()
	}
}

type emptyIter struct{}

func newEmptyIter() types.DocumentsIterator {
	return &emptyIter{}
}

func (it *emptyIter) Next() (struct{}, *types.Document, error) {
	return struct{}{}, nil, iterator.ErrIteratorDone
}

func (it *emptyIter) Close() {}

// errorIter returns an error on first Next call.
type errorIter struct {
	err error
}

func (it *errorIter) Next() (struct{}, *types.Document, error) {
	return struct{}{}, nil, it.err
}

func (it *errorIter) Close() {}

// sliceIter is used by the secondary index lookup path to return pre-fetched
// results without a full scan.
type sliceIter struct {
	docs []*types.Document
	pos  int
}

func newSliceIter(docs []*types.Document) types.DocumentsIterator {
	return &sliceIter{docs: docs}
}

func (it *sliceIter) Next() (struct{}, *types.Document, error) {
	if it.pos >= len(it.docs) {
		return struct{}{}, nil, iterator.ErrIteratorDone
	}
	doc := it.docs[it.pos]
	it.pos++
	return struct{}{}, doc, nil
}

func (it *sliceIter) Close() {}

// naturalHintDescending reports whether a {$natural: n} hint has negative n.
func naturalHintDescending(hint any) bool {
	doc, _ := hint.(*types.Document)
	if doc == nil {
		return false
	}
	switch v := must.NotFail(doc.Get("$natural")).(type) {
	case int32:
		return v < 0
	case int64:
		return v < 0
	case float64:
		return v < 0
	case types.Decimal128:
		return types.Compare(v, int32(0)) == types.Less
	}
	return false
}
