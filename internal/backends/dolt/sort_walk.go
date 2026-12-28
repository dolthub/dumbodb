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
	"errors"
	"io"
	"slices"

	"github.com/dolthub/dolt/go/store/prolly"
	"github.com/dolthub/dolt/go/store/prolly/tree"

	"github.com/dolthub/dumbodb/internal/backends"
	"github.com/dolthub/dumbodb/internal/collation"
	"github.com/dolthub/dumbodb/internal/handler/commonpath"
	idxpkg "github.com/dolthub/dumbodb/internal/index"
	"github.com/dolthub/dumbodb/internal/types"
	"github.com/dolthub/dumbodb/internal/util/iterator"
	"github.com/dolthub/dumbodb/internal/util/must"
)

// sortWalkIndex returns the position in infos of an index whose in-order walk
// yields sort's order: its leading keys are the sort fields (indexKeysMatchSort),
// and it is complete (not sparse, partial, or hidden), exact (not lossy,
// hashed, text, or geo), and collated like the query. A collated index must not
// be multikey: its in-order walk yields a document at its collation-least
// element, which the in-memory sort does not pick; nor may a multikey index
// serve a sort on several fields.
func sortWalkIndex(infos []backends.IndexInfo, sortDoc *types.Document, queryCollation *types.Document) (int, bool) {
	if !sortIsFieldSort(sortDoc) {
		return 0, false
	}
	queryColl := collation.Parse(queryCollation)
	queryIdentity := queryColl.Identity()
	switch must.NotFail(sortDoc.Get(sortDoc.Keys()[0])).(type) {
	case int32, int64, float64:
	default:
		return 0, false
	}
	field := sortDoc.Keys()[0]
	for i, idx := range infos {
		if len(idx.Key) == 0 || idx.Key[0].Field != field {
			continue
		}
		if !indexKeysMatchSort(idx, 0, sortDoc) {
			continue
		}
		// A multikey walk orders a document by the element an entry holds,
		// which serves one sort field only.
		if sortDoc.Len() > 1 && idx.Multikey {
			continue
		}
		if idx.Lossy || idx.Sparse || idx.Hidden || idx.PartialFilterExpression != nil {
			continue
		}
		if collation.Parse(idx.Collation).Identity() != queryIdentity {
			continue
		}
		if !queryColl.IsSimple() && idx.Multikey {
			continue
		}
		return i, true
	}
	return 0, false
}

// trySortWalk serves a single-field sort by walking the index led by the sort
// field in sort order, fetching documents lazily so a downstream limit stops
// the walk. It declines (false) when no index qualifies or when the query is
// hinted onto another index.
func (c *collection) trySortWalk(ctx context.Context, state *dbState, primary prolly.Map, params *backends.QueryParams) (*sortWalkIter, bool, error) {
	if (params.Collated && params.Collation == nil) || params.OnlyRecordIDs {
		return nil, false, nil
	}
	infos, maps, err := resolveIndexesLocked(ctx, c, state)
	if err != nil {
		return nil, false, err
	}
	i, ok := sortWalkIndex(infos, params.Sort, params.Collation)
	if !ok {
		return nil, false, nil
	}
	if params.Hint != nil && backends.MatchHintedIndex(params.Hint, infos) != infos[i].Name {
		return nil, false, nil
	}
	idx, idxMap := infos[i], maps[i]

	ascending := sortDirectionAscending(params.Sort)
	if _, err := types.NewPathFromString(idx.Key[0].Field); err != nil {
		return nil, false, nil
	}
	var mapIter prolly.MapIter
	if ascending {
		mapIter, err = idxMap.IterAll(ctx)
	} else {
		mapIter, err = idxMap.IterAllReverse(ctx)
	}
	if err != nil {
		return nil, false, err
	}

	it := &sortWalkIter{
		index:   idx.Name,
		ctx:     ctx,
		ns:      state.ns,
		primary: primary,
		entries: mapIter,
		fields:  params.Fields,
	}
	if idx.Multikey {
		it.seen = make(map[string]struct{})
	}
	if state.backend != nil && state.backend.backgroundRP != nil {
		releasePrimary := state.backend.backgroundRP.pinRoot(state.name, primary.HashOf())
		releaseIndex := state.backend.backgroundRP.pinRoot(state.name, idxMap.HashOf())
		it.release = func() {
			releasePrimary()
			releaseIndex()
		}
	}
	return it, true, nil
}

// trialMaxResults is the result count at which MongoDB's multi-planner ends
// its trial period.
const trialMaxResults = 101

// trialOutcome is what a sort-walk trial decided.
type trialOutcome int

const (
	// trialNotRun: no competing walk, or the filter plan fits the target.
	trialNotRun trialOutcome = iota
	trialFilterWon
	trialWalkWon
)

// trySortWalkTrial races the sort walk against plan, a filter served by a
// different index, the way MongoDB's multi-planner trial does: plan finishes
// after scanning its keys and then emitting its sorted documents up to the
// trial target, while the walk examines one document per step, filtering as
// it goes. The walk wins when it reaches the target, or its end, first; the
// documents it examined are replayed ahead of the rest of the walk, returned
// with trialWalkWon.
func (c *collection) trySortWalkTrial(ctx context.Context, state *dbState, primary prolly.Map, params *backends.QueryParams, plan *indexLookupPlan) (*replayIter, trialOutcome, error) {
	if params.Hint != nil {
		return nil, trialNotRun, nil
	}
	target := trialTarget(params)
	// A filter plan holding no more documents than the target already costs
	// at most its keys plus an in-memory sort of target documents, so the
	// trial cannot pay for itself.
	if len(plan.ids) <= target {
		return nil, trialNotRun, nil
	}
	walk, ok, err := c.trySortWalk(ctx, state, primary, params)
	if err != nil || !ok {
		return nil, trialNotRun, err
	}
	if walk.index == plan.index {
		walk.Close()
		return nil, trialNotRun, nil
	}

	iter, run, err := runWalkWithin(walk, params, filterPlanWorks(plan, params)-1)
	if iter != nil {
		iter.index = walk.index
	}
	switch {
	case err != nil:
		return nil, trialNotRun, err
	case run == walkReachedTarget:
		return iter, trialWalkWon, nil
	case run == walkOverBudget:
		return nil, trialFilterWon, nil
	}
	return nil, trialNotRun, nil
}

// filterPlanWorks is the trial steps plan takes: its keys, then its sorted
// documents up to the trial target.
func filterPlanWorks(plan *indexLookupPlan, params *backends.QueryParams) int {
	return plan.keys + 1 + min(len(plan.ids), trialTarget(params))
}

// walkRun is how a budgeted walk ended.
type walkRun int

const (
	walkReachedTarget walkRun = iota // the target matched, or the walk ended
	walkOverBudget
	walkFilterFailed // the filter could not be evaluated on a document
)

// runWalkWithin examines walk's documents, filtering as it goes, until the
// trial target matches or the walk ends, and returns them replayed ahead of
// the rest of the walk. After maxSteps documents, or a filter error, it
// closes walk instead.
func runWalkWithin(walk types.DocumentsIterator, params *backends.QueryParams, maxSteps int) (*replayIter, walkRun, error) {
	target := trialTarget(params)
	matchers, err := backends.GetPlanMatchers()
	if err != nil {
		walk.Close()
		return nil, walkFilterFailed, err
	}
	matches := matchers.IndexScan(params.Filter)
	var examined []*types.Document
	matched := 0
	for len(examined) < maxSteps {
		_, doc, err := walk.Next()
		if errors.Is(err, iterator.ErrIteratorDone) {
			return &replayIter{docs: examined, rest: walk}, walkReachedTarget, nil
		}
		if err != nil {
			walk.Close()
			return nil, walkFilterFailed, err
		}
		examined = append(examined, doc)
		match, err := matches(doc)
		if err != nil {
			walk.Close()
			return nil, walkFilterFailed, nil
		}
		if match {
			if matched++; matched == target {
				return &replayIter{docs: examined, rest: walk}, walkReachedTarget, nil
			}
		}
	}
	walk.Close()
	return nil, walkOverBudget, nil
}

// replayIter yields docs, then the rest of the iterator they were read from.
type replayIter struct {
	docs []*types.Document
	rest types.DocumentsIterator
	// index is the index the replayed walk reads, if it is one.
	index string
}

func (it *replayIter) Next() (struct{}, *types.Document, error) {
	if len(it.docs) > 0 {
		doc := it.docs[0]
		it.docs = it.docs[1:]
		return struct{}{}, doc, nil
	}
	return it.rest.Next()
}

func (it *replayIter) Close() {
	it.rest.Close()
}

type sortWalkEntry struct {
	prefix []byte
	id     []byte
}

// sortWalkIter yields documents in index order. Subdocument keys share one
// marker in the index, so a marker group is read whole and ordered by value.
// For a multikey index a document is yielded at its first entry, which in an
// ascending walk is its minimum key and in a descending walk its maximum, the
// value MongoDB sorts it by. Empty arrays have their own marker below every
// value; nested arrays share one marker group, ordered by value like
// subdocuments.
type sortWalkIter struct {
	recordKeys recordKeyCache
	index      string
	ctx        context.Context
	ns         tree.NodeStore
	primary    prolly.Map
	entries    prolly.MapIter
	fields     []string
	seen       map[string]struct{}
	release    func()
	examined   examinedCounter
}

func (it *sortWalkIter) nextEntry() (*sortWalkEntry, error) {
	keyDesc := idxpkg.KeyDescriptor()
	for {
		k, _, err := it.entries.Next(it.ctx)
		if err == io.EOF || (err == nil && k == nil) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		it.examined.keys(it.ctx, 1)
		composite, ok := keyDesc.GetBytes(0, k)
		if !ok {
			continue
		}
		prefix, id, ok := idxpkg.SplitEntry(composite)
		if !ok {
			continue
		}
		return &sortWalkEntry{prefix: prefix, id: bytes.Clone(id)}, nil
	}
}

// fetch returns the entry's document, or nil when it was already yielded or no
// longer exists.
func (it *sortWalkIter) fetch(e *sortWalkEntry) (*types.Document, error) {
	if it.seen != nil {
		if _, dup := it.seen[string(e.id)]; dup {
			return nil, nil
		}
		it.seen[string(e.id)] = struct{}{}
	}
	// The scan returns each document once, as a multikey IXSCAN does.
	it.examined.entries(it.ctx, 1)
	doc, err := lookupDocFromPrimary(it.ctx, it.primary, it.ns, e.id, it.fields)
	if err != nil || doc == nil {
		return nil, err
	}
	doc.SetRecordID(keyBytesToRecordID(e.id))
	if it.recordKeys.wanted(it.ctx) {
		doc.SetRecordKey(bytes.Clone(e.id))
	}
	return doc, nil
}

func (it *sortWalkIter) Next() (struct{}, *types.Document, error) {
	doc, err := it.nextWalked()
	if err != nil {
		return struct{}{}, nil, err
	}
	if doc == nil {
		return struct{}{}, nil, iterator.ErrIteratorDone
	}
	return struct{}{}, doc, nil
}

// nextWalked returns the next document in index order, or nil at the end.
func (it *sortWalkIter) nextWalked() (*types.Document, error) {
	for {
		e, err := it.nextEntry()
		if err != nil || e == nil {
			return nil, err
		}
		doc, err := it.fetch(e)
		if err != nil || doc != nil {
			return doc, err
		}
	}
}

func (it *sortWalkIter) Close() {
	if it.release != nil {
		it.release()
	}
}

// tryStreamSortedRange serves a limited single-field sort from the range of
// the index chosen for the filter when that range is already in sort order,
// reading index entries and documents only as the limit consumes them.
func tryStreamSortedRange(ctx context.Context, state *dbState, primary prolly.Map, idxInfos []backends.IndexInfo, idxMaps []prolly.Map, params *backends.QueryParams) (types.DocumentsIterator, backends.IndexInfo, bool, error) {
	if params.LimitHint <= 0 || params.Filter == nil || params.Filter.Has("$or") {
		return nil, backends.IndexInfo{}, false, nil
	}
	choice, ok := chooseIndexRange(ctx, idxInfos, params.Filter, params.Hint, params.Collation, params.Fields)
	if !ok || choice.pointRanges != nil {
		return nil, backends.IndexInfo{}, false, nil
	}
	info, idxMap := idxInfos[choice.mapIdx], idxMaps[choice.mapIdx]
	reverse, ok := indexScanSortOrder(info, params.Filter, params.Sort, params.Collation)
	if !ok {
		return nil, backends.IndexInfo{}, false, nil
	}
	ids := newIndexIDStream(ctx, idxMap, choice.ranges(), reverse, info.Multikey)
	worth, err := indexStreamWorthReading(ctx, primary, idxMaps, choice, info, params, ids)
	if err != nil || !worth {
		return nil, backends.IndexInfo{}, false, err
	}
	it := newPlanSortedIter(ctx, state, primary, nil, params.Sort, false, params.Fields).(*planSortedIter)
	it.stream = ids
	it.covered = coveredRead(info, params)
	if releasePrimary, releaseIndex := it.release, pinRoots(state, idxMap); releasePrimary != nil {
		it.release = func() {
			releasePrimary()
			releaseIndex()
		}
	}
	return it, info, true, nil
}

func filterFieldsAreIndexKeys(filter *types.Document, idx backends.IndexInfo) bool {
	for _, f := range filter.Keys() {
		if !slices.ContainsFunc(idx.Key, func(k backends.IndexKeyPair) bool { return k.Field == f }) {
			return false
		}
	}
	return true
}

// sortedIter fetches the plan's documents lazily in index order, or reversed,
// for a scan indexScanSortOrder found to yield sort order, so a downstream
// limit stops the fetches.
func (plan *indexLookupPlan) sortedIter(ctx context.Context, state *dbState, primary prolly.Map, sortDoc *types.Document, reverse bool, fields []string) types.DocumentsIterator {
	return newPlanSortedIter(ctx, state, primary, plan.ids, sortDoc, reverse, fields)
}

// keySortedIter yields the plan's documents in sortDoc's order by sorting its
// entries on their encoded value at index position pos, so a document is
// fetched only when read. An entry whose values do not split is ordered by its
// fetched document's value, encoded the same way.
func (plan *indexLookupPlan) keySortedIter(ctx context.Context, state *dbState, primary prolly.Map, sortDoc *types.Document, pos int, fields []string) (types.DocumentsIterator, error) {
	path := must.NotFail(types.NewPathFromString(sortDoc.Keys()[0]))
	sortKeys := make([][]byte, len(plan.ids))
	for i, values := range plan.values {
		if split, ok := idxpkg.SplitKeyValues(values, len(plan.info.Key)); ok {
			sortKeys[i] = split[pos]
			continue
		}
		doc, err := lookupDocFromPrimary(ctx, primary, state.ns, plan.ids[i], fields)
		if err != nil {
			return nil, err
		}
		if doc != nil {
			sortKeys[i] = idxpkg.EncodeValue(commonpath.SortKeyValue(doc, path))
		}
	}
	order := make([]int, len(plan.ids))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int { return bytes.Compare(sortKeys[a], sortKeys[b]) })
	ids := make([][]byte, len(order))
	for i, o := range order {
		ids[i] = plan.ids[o]
	}
	return newPlanSortedIter(ctx, state, primary, ids, sortDoc, !sortDirectionAscending(sortDoc), fields), nil
}

// newPlanSortedIter yields the documents of ids, which are in ascending sort
// order, in sortDoc's order: backward when reverse.
func newPlanSortedIter(ctx context.Context, state *dbState, primary prolly.Map, ids [][]byte, sortDoc *types.Document, reverse bool, fields []string) types.DocumentsIterator {
	if reverse {
		ids = slices.Clone(ids)
		slices.Reverse(ids)
	}
	it := &planSortedIter{
		ctx:     ctx,
		ns:      state.ns,
		primary: primary,
		ids:     ids,
		fields:  fields,
	}
	if state.backend != nil && state.backend.backgroundRP != nil {
		it.release = state.backend.backgroundRP.pinRoot(state.name, primary.HashOf())
	}
	return it
}

// idStream yields index entries, with a nil id after the last.
type idStream interface {
	next() (indexEntry, error)
}

// planSortedIter yields documents in id order. Subdocument sort values share
// one index key, so a run of them is read whole and ordered by value.
type planSortedIter struct {
	recordKeys recordKeyCache
	ctx        context.Context
	ns         tree.NodeStore
	primary    prolly.Map
	ids        [][]byte
	stream     idStream
	// covered, when set, builds the stream's documents from their entries.
	covered *coveredKeys
	fields  []string
	release func()
}

func (it *planSortedIter) nextFetched() (*types.Document, error) {
	for {
		e, err := it.nextEntry()
		if err != nil || e.id == nil {
			return nil, err
		}
		doc, err := entryDocument(it.ctx, it.primary, it.ns, e, it.fields, it.covered, it.recordKeys.wanted(it.ctx))
		if err != nil {
			return nil, err
		}
		if doc != nil {
			return doc, nil
		}
	}
}

func (it *planSortedIter) nextEntry() (indexEntry, error) {
	if it.stream != nil {
		return it.stream.next()
	}
	if len(it.ids) == 0 {
		return indexEntry{}, nil
	}
	id := it.ids[0]
	it.ids = it.ids[1:]
	return indexEntry{id: id}, nil
}

func (it *planSortedIter) Next() (struct{}, *types.Document, error) {
	doc, err := it.nextFetched()
	if err != nil {
		return struct{}{}, nil, err
	}
	if doc == nil {
		return struct{}{}, nil, iterator.ErrIteratorDone
	}
	return struct{}{}, doc, nil
}

func (it *planSortedIter) Close() {
	if it.release != nil {
		it.release()
	}
}
