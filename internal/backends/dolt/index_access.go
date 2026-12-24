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
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/dolthub/dolt/go/store/prolly"
	"github.com/dolthub/dolt/go/store/prolly/tree"

	"github.com/dolthub/dumbodb/internal/backends"
	"github.com/dolthub/dumbodb/internal/collation"
	idxpkg "github.com/dolthub/dumbodb/internal/index"
	"github.com/dolthub/dumbodb/internal/types"
	"github.com/dolthub/dumbodb/internal/util/iterator"
	"github.com/dolthub/dumbodb/internal/util/must"
)

// indexAccess is how secondary indexes serve a filter: the ranges of one, or
// the union of the scans an $or's branches take.
type indexAccess struct {
	choice indexRangeChoice
	union  *orScans
}

func (a indexAccess) scans() []indexRangeChoice {
	if a.union != nil {
		return a.union.scans
	}
	return []indexRangeChoice{a.choice}
}

// chooseAccess picks how the indexes serve filter, a planningFilter, without
// scanning: the index of a field or the union of an $or, whichever holds
// fewer entries. A hinted index is the only candidate, read whole when neither
// a field nor an $or bounds it.
func chooseAccess(ctx context.Context, state *dbState, primary prolly.Map, idxInfos []backends.IndexInfo, idxMaps []prolly.Map, filter *types.Document, hint any, queryCollation *types.Document, fields []string) (indexAccess, bool, error) { //nolint:lll // for readability
	var candidates []indexAccess
	choice, chosen := chooseIndexRange(ctx, idxInfos, filter, hint, queryCollation, fields)
	hintedWhole := chosen && hint != nil && choice.whole()
	if chosen && !hintedWhole {
		if hint != nil {
			return indexAccess{choice: choice}, true, nil
		}
		candidates = append(candidates, indexAccess{choice: choice})
	}
	for _, clause := range orClauses(filter) {
		or, ok, err := chooseOrScans(ctx, state, primary, idxInfos, idxMaps, clause, hint, queryCollation)
		if err != nil {
			return indexAccess{}, false, err
		}
		if ok {
			candidates = append(candidates, indexAccess{union: &or})
		}
	}
	switch {
	case len(candidates) == 0:
		return indexAccess{choice: choice}, hintedWhole, nil
	case len(candidates) == 1:
		return candidates[0], true, nil
	}
	var best indexAccess
	var fewest uint64
	for i, candidate := range candidates {
		entries, err := indexRangeEntries(ctx, idxMaps, candidate.scans()...)
		if err != nil {
			return indexAccess{}, false, err
		}
		if i == 0 || entries < fewest {
			best, fewest = candidate, entries
		}
	}
	return best, true, nil
}

// clusteredScanReadsLeast reports whether scanning bounds of the primary map
// reads no more documents than access reads index entries.
func clusteredScanReadsLeast(ctx context.Context, primary prolly.Map, bounds clusteredBounds, idxMaps []prolly.Map, access indexAccess) (bool, error) {
	docs, err := idxpkg.RangeCardinality(ctx, primary, bounds.start, bounds.stop)
	if err != nil {
		return false, err
	}
	entries, err := indexRangeEntries(ctx, idxMaps, access.scans()...)
	return docs <= entries, err
}

// planTrialWorks and planTrialFraction bound a plan trial, as mongod's
// internalQueryPlanEvaluationWorks and its fraction of the collection do.
const (
	planTrialWorks    = 10000
	planTrialFraction = 0.3
)

// planTrials holds the plans the trials of one command chose for its $or
// branches, so that no branch is tried again.
type planTrials struct {
	branches map[*types.Document]*trialPlan
	// sort, sortsInMemory and returned are the command's, which mongod plans
	// each branch with, though not with its limit, nor knowing that it only
	// counts.
	sort          *types.Document
	sortsInMemory bool
	returned      []string
}

type planTrialsKey struct{}

// withPlanTrials returns ctx carrying the planTrials of the command it runs,
// which reads by params, nil for one that does not sort.
func withPlanTrials(ctx context.Context, params *backends.QueryParams) context.Context {
	if ctx.Value(planTrialsKey{}) != nil {
		return ctx
	}
	trials := &planTrials{branches: map[*types.Document]*trialPlan{}}
	if params != nil {
		trials.sort, trials.sortsInMemory = params.Sort, params.SortsInMemory
		if len(params.Returned) > 0 {
			trials.returned = params.Returned
		}
	}
	return context.WithValue(ctx, planTrialsKey{}, trials)
}

func planTrialsFrom(ctx context.Context) *planTrials {
	if t, ok := ctx.Value(planTrialsKey{}).(*planTrials); ok {
		return t
	}
	return &planTrials{branches: map[*types.Document]*trialPlan{}}
}

// trialPlan is a candidate of tryPlans: an index access, the clustered scan
// when clustered is set, or an unbounded scan of an index in sort order when
// walk names it.
type trialPlan struct {
	access    indexAccess
	clustered bool
	walk      string
	// sorts marks a plan that must read everything before it returns a
	// document, to sort.
	sorts bool
	// covered marks a plan that fetches no document.
	covered bool

	iter    types.DocumentsIterator
	matches backends.DocumentMatcher
	// streams are the index scans iter reads; each key is a unit of work.
	streams []*indexIDStream
	// works counts what the plan did, matched the documents it holds sorted,
	// and advanced those it returned.
	works, matched, advanced int
	exhausted, ended         bool
	// before is what advanced was before the last step.
	before int
}

// at takes back the last step of a plan that it carried past round works.
func (p *trialPlan) at(round int) {
	if p.works > round {
		p.works, p.advanced, p.ended = round, p.before, false
	}
}

// step does at least one unit of work: a key read, or a sorted document
// returned.
func (p *trialPlan) step(target int) error {
	p.before = p.advanced
	if p.exhausted {
		p.works++
		if p.advanced < min(p.matched, target) {
			p.advanced++
		} else {
			p.ended = true
		}
		return nil
	}
	_, doc, err := p.iter.Next()
	switch {
	case len(p.streams) > 0:
		p.works = 0
		for _, s := range p.streams {
			p.works += s.read
		}
	case err == nil:
		p.works++
	}
	if errors.Is(err, iterator.ErrIteratorDone) {
		p.works++
		p.exhausted, p.ended = true, !p.sorts
		return nil
	}
	if err != nil {
		return err
	}
	if ok, err := p.matches(doc); err != nil || !ok {
		return err
	}
	if p.sorts {
		p.matched++
	} else {
		p.advanced++
	}
	return nil
}

// score ranks p as mongod does: a plan that ended beats any that did not, then
// what each returned per unit of work decides, but for small bonuses to a plan
// that fetches no document and to one that need not sort.
func (p *trialPlan) score() float64 {
	works := float64(max(p.works, 1))
	score := float64(p.advanced) / works
	bonus := min(1/(10*works), 1e-4)
	if p.clustered || p.covered {
		score += bonus
	}
	if !p.sorts {
		score += bonus
	}
	if p.ended {
		score++
	}
	return score
}

// better reports whether p beats q, which was found first.
func (p *trialPlan) better(q *trialPlan) bool {
	return p.score() > q.score()
}

// trialCovers reports whether mongod answers params from info's keys alone.
func trialCovers(ctx context.Context, info backends.IndexInfo, params *backends.QueryParams) bool {
	returned := params.Returned
	if returned == nil || leadingKeyUnfiltered(info, params.Filter) {
		return false
	}
	keyOf := func(field string) int {
		return slices.IndexFunc(info.Key, func(k backends.IndexKeyPair) bool {
			return k.Field == field && !isGeoKey(k) && !k.Hashed && !k.Text
		})
	}
	for _, field := range returned {
		if i := keyOf(field); i < 0 || info.KeyMultikey(i) {
			return false
		}
	}
	for _, field := range params.Filter.Keys() {
		i := keyOf(field)
		if i < 0 || i > 0 && sharesMultikeyPrefix(info, i) {
			return false
		}
		ok, nulls := newKeyField(ctx, info, i).keysDecide(must.NotFail(params.Filter.Get(field)))
		if !ok || nulls && len(returned) > 0 {
			return false
		}
	}
	return true
}

// sparseBoundTrial picks the plan for params as mongod's trial does when a
// sparse index can serve a MinKey or MaxKey bound. That index leaves out the
// documents without its field, which match the bound, so which plan runs
// decides the documents returned and sizes alone may not choose it. ok is false
// when no sparse index competes. Plans competing for a filter with a $expr that can
// fail are tried too, but only to raise the errors their documents give.
func sparseBoundTrial(ctx context.Context, state *dbState, primary prolly.Map, idxInfos []backends.IndexInfo, idxMaps []prolly.Map, params *backends.QueryParams) (*trialPlan, bool, error) { //nolint:lll // for readability
	sparse := anySparseBound(idxInfos, params.Filter)
	if params.Hint != nil || params.Collated || !sparse && !exprCanFail(params.Filter) {
		return nil, false, nil
	}
	best, err := tryIndexPlans(ctx, state, primary, idxInfos, idxMaps, params, sparse)
	return best, sparse && best != nil, err
}

// tryIndexPlans returns the plan mongod's trial picks for params, or nil when
// there is none. bySparse adds the plans that can compete with a sparse index;
// without it only those a $expr can fail in are tried.
func tryIndexPlans(ctx context.Context, state *dbState, primary prolly.Map, idxInfos []backends.IndexInfo, idxMaps []prolly.Map, params *backends.QueryParams, bySparse bool) (*trialPlan, error) { //nolint:lll // for readability
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	matchers, err := backends.GetPlanMatchers()
	if err != nil {
		return nil, err
	}
	ctx = backends.WithUncountedReads(ctx)
	var plans []*trialPlan
	defer func() {
		for _, p := range plans {
			p.iter.Close()
		}
	}()
	sorted := params.Sort.Len() == 0 && !params.SortsInMemory
	add := func(p *trialPlan, ids idStream, streams ...*indexIDStream) {
		p.streams = streams
		if p.matches == nil {
			p.matches = matchers.IndexScan(params.Filter)
		}
		p.iter = newIndexRangeIter(ctx, state, primary, ids, nil, idxMaps...)
		plans = append(plans, p)
	}
	addIndex := func(i int, choice indexRangeChoice, bounds keyBounds, matches backends.DocumentMatcher) {
		info := idxInfos[i]
		reverse, yieldsSort := indexScanSortOrder(info, params.Filter, params.Sort, params.Collation)
		if bounds.skips() {
			choice.bounds = bounds
		}
		ids := trialStream(ctx, info, idxMaps[i], choice, bounds, yieldsSort && reverse != info.Key[0].Descending)
		add(&trialPlan{access: indexAccess{choice: choice}, matches: matches, sorts: !sorted && !yieldsSort, covered: trialCovers(ctx, info, params)}, ids, ids)
	}
	for i, info := range idxInfos {
		choice, ok := chooseIndexRange(ctx, onlyIndex(idxInfos, i), params.Filter, nil, params.Collation, params.Fields)
		bounds, err := chooseKeyBounds(ctx, info, params.Filter)
		if err != nil {
			return nil, err
		}
		if bySparse {
			if alternatives := leadingAlternatives(ctx, info, bounds, params.Filter); len(alternatives) > 0 {
				for _, bounds := range alternatives {
					addIndex(i, indexRangeChoice{mapIdx: i, bounds: bounds}, bounds, nil)
				}
				continue
			}
			if !ok && servesByBounds(ctx, info, bounds, params.Filter) {
				choice, ok = indexRangeChoice{mapIdx: i, bounds: bounds}, true
			}
		}
		var matches backends.DocumentMatcher
		if !ok && !bySparse && holdsEveryDocument(info) {
			choice.mapIdx = i
			matches, ok = matchers.WholeIndexScan(params.Filter, info.Key[0].Field)
		}
		if ok {
			addIndex(i, choice, bounds, matches)
		}
	}
	for _, clause := range orClauses(params.Filter) {
		or, ok, err := chooseOrScans(ctx, state, primary, idxInfos, idxMaps, clause, nil, params.Collation)
		if err != nil {
			return nil, err
		}
		if ok {
			// Each document read is a step, so the trial's own matcher, not
			// the union, drops those a branch rejects.
			scans := slices.Clone(or.scans)
			for i := range scans {
				scans[i].residual = nil
			}
			ids := newUnionIDStream(ctx, state.ns, primary, idxInfos, idxMaps, scans)
			for _, s := range ids.streams {
				s.noGapKeys = false
			}
			add(&trialPlan{access: indexAccess{union: &or}, sorts: !sorted}, ids, ids.streams...)
		}
	}
	if sortIsFieldSort(params.Sort) {
		if i, ok := sortWalkIndex(idxInfos, params.Sort, params.Collation); ok && !chosenBy(plans, i) {
			ids := newIndexIDStream(ctx, idxMaps[i], indexRangeChoice{}.ranges(), !sortDirectionAscending(params.Sort), idxInfos[i].Multikey)
			add(&trialPlan{walk: idxInfos[i].Name, matches: matchers.CollectionScan(params.Filter)}, ids, ids)
		}
	}
	idSort, descending := sortIsID(params.Sort)
	// A scan of the whole collection competes when it yields the sort.
	if bounds, ok := clusteredIDBounds(ctx, params.Filter); ok || idSort {
		iter, err := clusteredScan(ctx, state, primary, bounds, idSort && descending, new(backends.QueryParams))
		if err != nil {
			return nil, err
		}
		plans = append(plans, &trialPlan{clustered: true, matches: matchers.CollectionScan(params.Filter), sorts: !sorted && !idSort, iter: iter})
	}
	if len(plans) == 0 {
		return nil, nil
	}
	if len(plans) > 1 {
		docs, err := primary.Count()
		if err != nil {
			return nil, err
		}
		limit := max(planTrialWorks, int(planTrialFraction*float64(docs)))
		if err := tryPlans(ctx, plans, trialTarget(params), limit); err != nil {
			return nil, err
		}
	}
	best := plans[0]
	for _, p := range plans[1:] {
		if p.better(best) {
			best = p
		}
	}
	return best, nil
}

// trialStream is choice.stream in the order mongod reads the index, by which a
// trial meets its first matches: its keys' own directions, or the opposite
// ones when backward. bounds are those of every field of info, nil when
// unknown.
func trialStream(ctx context.Context, info backends.IndexInfo, idxMap prolly.Map, choice indexRangeChoice, bounds keyBounds, backward bool) *indexIDStream { //nolint:lll // for readability
	s := choice.stream(ctx, info, idxMap)
	s.noGapKeys = false
	ascending := !backward && !slices.ContainsFunc(info.Key, func(k backends.IndexKeyPair) bool { return k.Descending })
	// Bounds wider than choice's ranges would read more than its scan.
	if ascending || bounds == nil || bounds[0].all() && !choice.whole() {
		return s
	}
	s.keys = newOrderedKeyScan(info, idxMap, bounds, backward)
	return s
}

// chosenBy reports whether one of plans reads the index at i alone.
func chosenBy(plans []*trialPlan, i int) bool {
	return slices.ContainsFunc(plans, func(p *trialPlan) bool {
		return p.access.union == nil && p.access.choice.mapIdx == i && !p.sorts
	})
}

// tryPlans gives plans equal work until one ends or returns target documents,
// or each has done limit works.
func tryPlans(ctx context.Context, plans []*trialPlan, target, limit int) error {
	for round := 1; round <= limit; round++ {
		done := false
		for _, p := range plans {
			// A step past repeated keys works ahead of the round.
			for p.works < round && !p.ended && p.advanced < target {
				if err := ctx.Err(); err != nil {
					return err
				}
				if err := p.step(target); err != nil {
					return err
				}
			}
			done = done || p.works <= round && (p.ended || p.advanced >= target)
		}
		if done || round == limit {
			for _, p := range plans {
				p.at(round)
			}
			return nil
		}
	}
	return nil
}

// anySparseBound reports whether a sparse index leads with a field that
// filter, a planningFilter, bounds only by MinKey or MaxKey.
func anySparseBound(idxInfos []backends.IndexInfo, filter *types.Document) bool {
	for _, info := range idxInfos {
		if info.Sparse && !info.Lossy && len(info.Key) > 0 && boundsOnlyMinMaxKey(filter, info.Key[0].Field) {
			return true
		}
	}
	return false
}

// servesByBounds reports whether info holds every match of filter and mongod
// uses it for the condition on its leading field; bounds are those filter gives
// info's fields.
func servesByBounds(ctx context.Context, info backends.IndexInfo, bounds keyBounds, filter *types.Document) bool {
	if bounds == nil || !filter.Has(info.Key[0].Field) {
		return false
	}
	v := v0(filter, info.Key[0].Field)
	if info.Sparse {
		// The documents a sparse index leaves out match no condition that
		// excludes null, nor $exists: true.
		_, null := bounds[0].find(idxpkg.EncodeValue(types.Null))
		info.Sparse = null && !slices.ContainsFunc(conditionOperators(v), func(c fieldOperator) bool { return c.op == "$exists" && existsTruthy(c.v) })
	}
	return holdsEveryDocument(info) && newKeyField(ctx, info, 0).usableFor(v)
}

// leadingAlternatives returns the bounds of each plan mongod has for info when
// its leading field is multikey under several operators: one operator bounds
// the field, and any may.
func leadingAlternatives(ctx context.Context, info backends.IndexInfo, bounds keyBounds, filter *types.Document) []keyBounds {
	if bounds == nil || !info.KeyMultikey(0) || !filter.Has(info.Key[0].Field) {
		return nil
	}
	f := newKeyField(ctx, info, 0)
	var out []keyBounds
	for _, c := range conditionOperators(v0(filter, info.Key[0].Field)) {
		if !f.usable(c.op, c.v) {
			continue
		}
		b, _ := f.operator(c.op, c.v)
		alternative := slices.Clone(bounds)
		alternative[0] = allValues.intersect(b)
		if servesByBounds(ctx, info, alternative, filter) {
			out = append(out, alternative)
		}
	}
	if len(out) < 2 {
		return nil
	}
	return out
}

// holdsEveryDocument reports whether a scan of all of info reads every
// document, by the value of its leading field.
func holdsEveryDocument(info backends.IndexInfo) bool {
	return !info.Sparse && !info.Lossy && info.PartialFilterExpression == nil && len(info.Key) > 0 && indexHoldsValues(info)
}

func boundsOnlyMinMaxKey(filter *types.Document, field string) bool {
	v, err := filter.Get(field)
	if err != nil {
		return false
	}
	_, _, ok := minMaxKeyBounds(v)
	return ok
}

// indexHoldsValues reports whether info's leading key is the field's own
// value, not a geo cell, hash or text term.
func indexHoldsValues(info backends.IndexInfo) bool {
	k := info.Key[0]
	return !isGeoKey(k) && !k.Hashed && !k.Text
}

// onlyIndex returns idxInfos with every index but the one at i unusable,
// keeping their positions.
func onlyIndex(idxInfos []backends.IndexInfo, i int) []backends.IndexInfo {
	out := make([]backends.IndexInfo, len(idxInfos))
	for j := range out {
		out[j].Lossy = true
	}
	if i >= 0 {
		out[i] = idxInfos[i]
	}
	return out
}

// orScans are the index scans serving an $or's branches.
type orScans struct {
	scans []indexRangeChoice
}

func (or orScans) stage(idxInfos []backends.IndexInfo) *explainStage {
	var inputs []*explainStage
	for _, scan := range or.scans {
		in := ixscanStage(idxInfos[scan.mapIdx])
		if scan.residual != nil {
			in = fetchStage(in)
		}
		inputs = append(inputs, in)
	}
	if len(inputs) == 1 {
		return fetchStage(inputs[0])
	}
	return fetchStage(&explainStage{stage: "OR", inputs: inputs})
}

// chooseOrScans plans each $or branch on its own index, or on the hinted one.
// ok is false when some branch has no index to bound it.
func chooseOrScans(ctx context.Context, state *dbState, primary prolly.Map, idxInfos []backends.IndexInfo, idxMaps []prolly.Map, clause, hint any, queryCollation *types.Document) (or orScans, ok bool, err error) { //nolint:lll // for readability
	flat, choices, ok, err := chooseOrBranches(ctx, state, primary, idxInfos, idxMaps, clause, hint, queryCollation)
	if !ok || err != nil {
		return orScans{}, false, err
	}
	return orScans{scans: orBranchScans(ctx, idxInfos, flat, choices, isSimpleCollation(queryCollation))}, true, nil
}

func chooseOrBranches(ctx context.Context, state *dbState, primary prolly.Map, idxInfos []backends.IndexInfo, idxMaps []prolly.Map, clause, hint any, queryCollation *types.Document) ([]*types.Document, []indexRangeChoice, bool, error) { //nolint:lll // for readability
	flat, ok := flattenOrBranches(clause)
	if !ok {
		return nil, nil, false, nil
	}
	trials := planTrialsFrom(ctx)
	mayTry := hint == nil && isSimpleCollation(queryCollation)
	besideSparse := mayTry && slices.ContainsFunc(flat, func(b *types.Document) bool { return anySparseBound(idxInfos, b) })
	choices := make([]indexRangeChoice, len(flat))
	for i, branch := range flat {
		if i%256 == 255 && ctx.Err() != nil {
			return nil, nil, false, ctx.Err()
		}
		try := mayTry && anySparseBound(idxInfos, branch)
		if !try {
			choices[i], ok = chooseIndexRange(ctx, idxInfos, branch, hint, queryCollation, nil)
			// Beside a sparse scan the other branches decide whether the $or
			// reads the indexes, and so which documents it returns.
			try = !ok && besideSparse
		}
		if try {
			won, tried := trials.branches[branch]
			if !tried {
				var err error
				won, err = tryIndexPlans(ctx, state, primary, idxInfos, idxMaps, &backends.QueryParams{
					Filter: branch, Collation: queryCollation, Sort: trials.sort, SortsInMemory: trials.sortsInMemory, Returned: trials.returned,
				}, true)
				if err != nil {
					return nil, nil, false, err
				}
				trials.branches[branch] = won
			}
			if won == nil || won.clustered || won.walk != "" || won.access.union != nil {
				return nil, nil, false, nil
			}
			choices[i] = won.access.choice
			continue
		}
		if !ok || hint != nil && choices[i].whole() {
			return nil, nil, false, nil
		}
	}
	return flat, choices, true, nil
}

// unionIDStream yields the distinct primary ids of an $or's scans, one scan
// after another, reading each only as its ids are taken.
type unionIDStream struct {
	ctx      context.Context
	ns       tree.NodeStore
	primary  prolly.Map
	scans    []indexRangeChoice
	streams  []*indexIDStream
	at       int
	seen     map[string]struct{}
	examined examinedCounter
	// matches is the current scan's residual filter.
	matches func(*types.Document) (bool, error)
}

func newUnionIDStream(ctx context.Context, ns tree.NodeStore, primary prolly.Map, idxInfos []backends.IndexInfo, idxMaps []prolly.Map, scans []indexRangeChoice) *unionIDStream { //nolint:lll // for readability
	u := &unionIDStream{ctx: ctx, ns: ns, primary: primary, scans: scans, seen: make(map[string]struct{})}
	for i, scan := range scans {
		s := scan.stream(ctx, idxInfos[scan.mapIdx], idxMaps[scan.mapIdx])
		s.underOr, s.branch = true, i
		u.streams = append(u.streams, s)
	}
	return u
}

func (u *unionIDStream) holdsAtMost(n int) (bool, error) {
	for _, s := range u.streams {
		within, err := s.holdsAtMost(n)
		if err != nil || !within {
			return false, err
		}
		n -= len(s.buffered)
	}
	return true, nil
}

func (u *unionIDStream) next() (indexEntry, error) {
	for u.at < len(u.streams) {
		// A caller checks its context only between the entries returned.
		if err := u.ctx.Err(); err != nil {
			return indexEntry{}, err
		}
		e, err := u.streams[u.at].next()
		if err != nil {
			return indexEntry{}, err
		}
		if e.id == nil {
			u.at++
			u.matches = nil
			continue
		}
		if residual := u.scans[u.at].residual; residual != nil {
			ok, err := u.matchesResidual(e.id, residual)
			if err != nil {
				return indexEntry{}, err
			}
			if !ok {
				continue
			}
		}
		if _, dup := u.seen[string(e.id)]; dup {
			continue
		}
		u.seen[string(e.id)] = struct{}{}
		u.examined.entries(u.ctx, 1)
		return e, nil
	}
	return indexEntry{}, nil
}

func (u *unionIDStream) matchesResidual(id []byte, residual *types.Document) (bool, error) {
	if u.matches == nil {
		matchers, err := backends.GetPlanMatchers()
		if err != nil {
			return false, err
		}
		u.matches = matchers.IndexScan(residual)
	}
	doc, err := readPrimaryDoc(u.ctx, u.ns, u.primary, id, nil)
	if err != nil || doc == nil {
		return false, err
	}
	u.examined.docs(u.ctx, 1)
	// The command raises a filter's error when it reads the document.
	ok, ferr := u.matches(doc)
	ok = ok || ferr != nil
	var matched int64
	if ok {
		matched = 1
	}
	u.examined.branchDocs(u.ctx, u.at, 1, matched)
	return ok, nil
}

// streamAccess reads access lazily, so a downstream limit stops the reads.
// Unless always is set it declines ranges not worth reading
// (indexStreamWorthReading).
func streamAccess(ctx context.Context, state *dbState, primary prolly.Map, idxInfos []backends.IndexInfo, idxMaps []prolly.Map, params *backends.QueryParams, access indexAccess, always bool) (types.DocumentsIterator, *explainStage, bool, error) { //nolint:lll // for readability
	if access.union == nil {
		choice := access.choice
		info, idxMap := idxInfos[choice.mapIdx], idxMaps[choice.mapIdx]
		ids := choice.stream(ctx, info, idxMap)
		if !always {
			worth, err := indexStreamWorthReading(ctx, primary, idxMaps, choice, info, params, ids)
			if err != nil || !worth {
				return nil, nil, false, err
			}
		}
		iter := newIndexRangeIter(ctx, state, primary, ids, params.Fields, idxMap)
		iter.covered = coveredRead(info, params)
		return iter, fetchStage(ixscanStage(info)), true, nil
	}
	scans := access.union.scans
	ids := newUnionIDStream(ctx, state.ns, primary, idxInfos, idxMaps, scans)
	if !always && !anySparseIndex(idxInfos, scans) {
		within, err := indexRangesWithinHalf(primary, ids.holdsAtMost, func() (uint64, error) {
			return indexRangeEntries(ctx, idxMaps, scans...)
		})
		if err != nil || !within {
			return nil, nil, false, err
		}
	}
	pinned := make([]prolly.Map, len(scans))
	for i, scan := range scans {
		pinned[i] = idxMaps[scan.mapIdx]
	}
	return newIndexRangeIter(ctx, state, primary, ids, params.Fields, pinned...), access.union.stage(idxInfos), true, nil
}

// countOr counts an $or that is the whole filter from its branches' index
// keys, fetching only for a branch whose keys do not decide its matches. It
// stops at stop when positive, and declines when a branch has no index.
func (c *collection) countOr(ctx context.Context, state *dbState, primary prolly.Map, filter *types.Document, queryCollation *types.Document, stop int64) (int64, bool, error) { //nolint:lll // for readability
	or, idxInfos, idxMaps, ok, err := c.countingOr(ctx, state, primary, filter, queryCollation)
	if err != nil || !ok {
		return 0, false, err
	}
	return streamedIndexCount(ctx, newUnionIDStream(ctx, state.ns, primary, idxInfos, idxMaps, or.scans), stop)
}

// countingOr returns the scans countOr reads.
func (c *collection) countingOr(ctx context.Context, state *dbState, primary prolly.Map, filter *types.Document, queryCollation *types.Document) (orScans, []backends.IndexInfo, []prolly.Map, bool, error) { //nolint:lll // for readability
	if !isLoneOr(filter) || !isSimpleCollation(queryCollation) {
		return orScans{}, nil, nil, false, nil
	}
	idxInfos, idxMaps, err := resolveIndexesLocked(ctx, c, state)
	if err != nil {
		return orScans{}, nil, nil, false, err
	}
	flat, choices, ok, err := chooseOrBranches(ctx, state, primary, idxInfos, idxMaps, must.NotFail(filter.Get("$or")), nil, queryCollation)
	if err != nil || !ok {
		return orScans{}, nil, nil, false, err
	}
	or := orScans{scans: orBranchScans(ctx, idxInfos, flat, choices, true)}
	fetches := false
	for _, scan := range or.scans {
		// A merged scan holds branches of one predicate; the others keep
		// their filter whenever their keys do not bound it.
		if scan.residual == nil && !keysDecideScan(idxInfos, scan.mapIdx, flat, choices) {
			return orScans{}, nil, nil, false, nil
		}
		fetches = fetches || scan.residual != nil
	}
	if fetches && !anySparseIndex(idxInfos, or.scans) {
		ids := newUnionIDStream(ctx, state.ns, primary, idxInfos, idxMaps, or.scans)
		if ok, err = indexRangesWithinHalf(primary, ids.holdsAtMost, func() (uint64, error) {
			return indexRangeEntries(ctx, idxMaps, or.scans...)
		}); err != nil || !ok {
			return orScans{}, nil, nil, false, err
		}
	}
	return or, idxInfos, idxMaps, true, nil
}

// keysDecideScan reports whether the keys the branches choosing index mapIdx
// read are exactly their matches.
func keysDecideScan(idxInfos []backends.IndexInfo, mapIdx int, flat []*types.Document, choices []indexRangeChoice) bool {
	info := idxInfos[mapIdx]
	for i, branch := range flat {
		if choices[i].mapIdx == mapIdx && !keysDecideBranch(info, branch) {
			return false
		}
	}
	return true
}

func keysDecideBranch(info backends.IndexInfo, branch *types.Document) bool {
	if branch.Len() > 1 {
		_, _, ok := exactCompoundCountBounds(info, branch, nil)
		// A branch its index does not bound is matched on its documents.
		return ok || boundedKeyFields(info, branch) < branch.Len()
	}
	field := branch.Keys()[0]
	if hasArrayIndexComponent(field) {
		return false
	}
	v := must.NotFail(branch.Get(field))
	if _, isIn := indexPointRangesForIn(v); isIn || sparseExistsCount(info, branch) {
		return true
	}
	if isNullEquality(v) {
		return !strings.Contains(field, ".")
	}
	if _, _, ok := minMaxKeyBounds(v); ok {
		return true
	}
	_, _, ok := indexBoundsForFilterValue(v)
	return ok && boundsExactForCount(v) && !(info.KeyMultikey(0) && isTwoSidedRange(v))
}

func isSimpleCollation(doc *types.Document) bool {
	return collation.Parse(doc).IsSimple()
}

// hintIsID reports whether hint names the _id index, the clustered primary
// map, which no secondary index then replaces.
func hintIsID(hint any) bool {
	switch h := hint.(type) {
	case string:
		return h == backends.DefaultIndexName
	case *types.Document:
		return h.Len() == 1 && h.Keys()[0] == "_id"
	}
	return false
}
