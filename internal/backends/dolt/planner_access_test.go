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
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/dolthub/dumbodb/internal/backends"
	"github.com/dolthub/dumbodb/internal/types"
	"github.com/dolthub/dumbodb/internal/util/must"
)

func testDoc(pairs ...any) *types.Document { return must.NotFail(types.NewDocument(pairs...)) }

func testArray(values ...any) *types.Array { return must.NotFail(types.NewArray(values...)) }

// readQuery runs params on c, reading at most limit documents when positive,
// and returns its plan, the matching _ids and what it examined.
func readQuery(t *testing.T, c *collection, params *backends.QueryParams, limit int) (plan []string, ids []int32, keys, docs int64) {
	t.Helper()
	ctx, examined := backends.WithExaminedCounts(context.Background())
	res, stage, err := c.query(ctx, params)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Iter.Close()
	for limit <= 0 || len(ids) < limit {
		_, d, err := res.Iter.Next()
		if err != nil {
			break
		}
		if ok, err := backends.MatchPartialFilter(d, params.Filter); err != nil {
			t.Fatal(err)
		} else if ok {
			ids = append(ids, must.NotFail(d.Get("_id")).(int32))
		}
	}
	return planChain(stage), ids, examined.Keys(), examined.Docs()
}

func TestPlannerAccess(t *testing.T) {
	c := newOrScanCollection(t) // _id = k = q = 1..300
	narrow := testArray(testDoc("k", int32(1)), testDoc("q", int32(2)))
	wide := testArray(testDoc("k", testDoc("$gt", int32(200))), testDoc("q", int32(2)))
	few := testDoc("$gte", int32(250), "$lt", int32(253))
	fewIn := testDoc("$in", testArray(int32(250), int32(251)))
	most := testDoc("$gte", int32(1))
	union := []string{"FETCH", "OR", "IXSCAN(a_q)", "IXSCAN(k)"}
	clustered := []string{"CLUSTERED_IXSCAN"}
	for _, tc := range []struct {
		name   string
		params backends.QueryParams
		plan   []string
		ids    []int32
		docs   int64
	}{
		{"_id range beside $or", backends.QueryParams{Filter: testDoc("_id", few, "$or", wide)}, clustered, []int32{250, 251, 252}, 4},
		{"_id $in beside $or", backends.QueryParams{Filter: testDoc("$or", wide, "_id", fewIn)}, clustered, []int32{250, 251}, 3},
		{"wide _id range beside $or", backends.QueryParams{Filter: testDoc("_id", most, "$or", narrow)}, union, []int32{2, 1}, 2},
		{"_id range beside an indexed field", backends.QueryParams{Filter: testDoc("_id", few, "k", testDoc("$gt", int32(200)))}, clustered, []int32{250, 251, 252}, 4},
		{"_id $in beside an indexed field", backends.QueryParams{Filter: testDoc("k", testDoc("$gt", int32(200)), "_id", fewIn)}, clustered, []int32{250, 251}, 3},
		{"wide _id range beside an indexed field", backends.QueryParams{Filter: testDoc("_id", most, "k", int32(7))}, []string{"FETCH", "IXSCAN(k)"}, []int32{7}, 1},
		{"_id range beside $or, sorted", backends.QueryParams{Filter: testDoc("_id", few, "$or", wide), Sort: testDoc("k", int32(1))}, clustered, []int32{250, 251, 252}, 4},
		{"_id range hinted", backends.QueryParams{Filter: testDoc("_id", most, "k", int32(7)), Hint: testDoc("_id", int32(1))}, clustered, []int32{7}, 300},

		{"$or beside $comment", backends.QueryParams{Filter: testDoc("$comment", "x", "$or", narrow)}, union, []int32{2, 1}, 2},
		{"field beside $comment", backends.QueryParams{Filter: testDoc("$comment", "x", "k", int32(7))}, []string{"FETCH", "IXSCAN(k)"}, []int32{7}, 1},
		{"$or under $and", backends.QueryParams{Filter: testDoc("$and", testArray(testDoc("$or", narrow), testDoc("z", testDoc("$exists", false))))}, union, []int32{2, 1}, 2},
		{"two $or under $and", backends.QueryParams{Filter: testDoc("$and", testArray(testDoc("$or", wide), testDoc("$or", narrow)))}, union, []int32{2}, 2},
		{"_id bounds split by $and", backends.QueryParams{Filter: testDoc("$and", testArray(testDoc("_id", testDoc("$gte", int32(10))), testDoc("_id", testDoc("$lt", int32(12)))))}, clustered, []int32{10, 11}, 3},
		{"indexed bounds split by $and", backends.QueryParams{Filter: testDoc("$and", testArray(testDoc("k", testDoc("$gte", int32(10))), testDoc("k", testDoc("$lt", int32(12)))))}, []string{"FETCH", "IXSCAN(k)"}, []int32{10, 11}, 2},

		{"hint beside $or", backends.QueryParams{Filter: testDoc("k", int32(1), "$or", wide), Hint: "a_q"}, []string{"FETCH", "IXSCAN(a_q)"}, nil, 301},
		{"hint on a lone $or", backends.QueryParams{Filter: testDoc("$or", narrow), Hint: "k"}, []string{"FETCH", "IXSCAN(k)"}, []int32{1, 2}, 301},
		{"hint every branch can use", backends.QueryParams{Filter: testDoc("$or", testArray(testDoc("k", testDoc("$lt", int32(3))), testDoc("k", int32(5)))), Hint: "k"}, []string{"FETCH", "IXSCAN(k)"}, []int32{1, 2, 5}, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, ids, _, docs := readQuery(t, c, &tc.params, 0)
			if !slices.Equal(plan, tc.plan) {
				t.Errorf("plan %s, want %s", strings.Join(plan, " > "), strings.Join(tc.plan, " > "))
			}
			if !slices.Equal(ids, tc.ids) {
				t.Errorf("ids %v, want %v", ids, tc.ids)
			}
			if docs != tc.docs {
				t.Errorf("examined %d docs, want %d", docs, tc.docs)
			}
		})
	}
}

// TestLimitStopsUnion checks a reader that stops early leaves the rest of an
// $or's keys and documents unread, whatever else the filter holds.
func TestLimitStopsUnion(t *testing.T) {
	c := newOrScanCollection(t)
	or := testArray(testDoc("k", testDoc("$lte", int32(140))), testDoc("q", testDoc("$gt", int32(290))))
	for _, tc := range []struct {
		name   string
		params backends.QueryParams
	}{
		{"alone", backends.QueryParams{Filter: testDoc("$or", or)}},
		{"beside a field", backends.QueryParams{Filter: testDoc("$or", or, "z", testDoc("$exists", false))}},
		{"the field's index chosen", backends.QueryParams{Filter: testDoc("$or", or, "k", testDoc("$lte", int32(130)))}},
		{"collated", backends.QueryParams{Filter: testDoc("$or", or), Collated: true, Collation: testDoc("locale", "en")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, ids, keys, docs := readQuery(t, c, &tc.params, 1)
			// Sizing the ranges may read ahead, but counts no key it does not
			// use.
			if len(ids) != 1 || docs != 1 || keys != 1 {
				t.Errorf("read %v from %d keys and %d docs, want one of each", ids, keys, docs)
			}
		})
	}
}

// newSparseBoundCollection holds docs under a sparse index and, when plain names
// one, a plain index on s.
func newSparseBoundCollection(t *testing.T, sparse, plain string, docs ...*types.Document) *collection {
	t.Helper()
	key := []backends.IndexKeyPair{{Field: "s"}}
	b, c := newDottedPathTestBackend(t, backends.IndexInfo{Name: sparse, Key: key, Sparse: true})
	ctx := context.Background()
	if _, err := c.DeleteAll(ctx, &backends.DeleteAllParams{IDs: allIDs(t, c)}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.InsertAll(ctx, &backends.InsertAllParams{Docs: docs}); err != nil {
		t.Fatal(err)
	}
	if plain != "" {
		if _, err := c.CreateIndexes(ctx, &backends.CreateIndexesParams{Indexes: []backends.IndexInfo{{Name: plain, Key: key}}}); err != nil {
			t.Fatal(err)
		}
	}
	return &collection{db: &database{backend: b, name: "idxdb", rootish: defaultBranch}, name: "tests"}
}

func allIDs(t *testing.T, c backends.Collection) []any {
	t.Helper()
	res, err := c.Query(context.Background(), &backends.QueryParams{})
	if err != nil {
		t.Fatal(err)
	}
	defer res.Iter.Close()
	var ids []any
	for {
		_, d, err := res.Iter.Next()
		if err != nil {
			return ids
		}
		ids = append(ids, must.NotFail(d.Get("_id")))
	}
}

func halfSparseDocs(n int32) []*types.Document {
	var docs []*types.Document
	for i := range n {
		d := testDoc("_id", i)
		if i%2 == 0 {
			d.Set("s", i)
		}
		docs = append(docs, d)
	}
	return docs
}

// TestSparseMinKeyBesideID: a sparse index holds none of the documents without
// its field, so an _id bound that reads less must win over it.
func TestSparseMinKeyBesideID(t *testing.T) {
	c := newSparseBoundCollection(t, "s_1", "", halfSparseDocs(5)...)
	minKey := testDoc("$gte", types.MinKey)
	or := testArray(testDoc("s", minKey), testDoc("s", int32(4)))
	odd := testDoc("$in", testArray(int32(1), int32(3)))
	for _, tc := range []struct {
		name   string
		filter *types.Document
		ids    []int32
	}{
		{"$in beside $or", testDoc("_id", odd, "$or", or), []int32{1, 3}},
		{"$in beside the field", testDoc("_id", odd, "s", minKey), []int32{1, 3}},
		{"narrow range beside the field", testDoc("_id", testDoc("$lte", int32(1)), "s", minKey), []int32{0, 1}},
		{"whole range beside the field", testDoc("_id", testDoc("$gte", int32(0)), "s", minKey), []int32{0, 2, 4}},
		{"the field alone", testDoc("s", minKey), []int32{0, 2, 4}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if plan, ids, _, _ := readQuery(t, c, &backends.QueryParams{Filter: tc.filter}, 0); !slices.Equal(ids, tc.ids) {
				t.Errorf("ids %v from %v, want %v", ids, plan, tc.ids)
			}
		})
	}
}

// TestSparseAndPlainMinKey checks a MinKey or MaxKey bound two indexes can
// serve reads the sparse one, which ends first, unless a limit is met before.
func TestSparseAndPlainMinKey(t *testing.T) {
	for _, names := range [][2]string{{"a_sparse", "b_plain"}, {"b_sparse", "a_plain"}} {
		c := newSparseBoundCollection(t, names[0], names[1], halfSparseDocs(10)...)
		sparse := []int32{0, 2, 4, 6, 8}
		first := []int32{0, 2}
		if names[1] < names[0] {
			first = []int32{1, 3}
		}
		for i, tc := range []struct {
			params backends.QueryParams
			ids    []int32
		}{
			{backends.QueryParams{Filter: testDoc("s", testDoc("$gte", types.MinKey))}, sparse},
			{backends.QueryParams{Filter: testDoc("s", testDoc("$lte", types.MaxKey))}, sparse},
			{backends.QueryParams{Filter: testDoc("s", testDoc("$gte", types.MinKey)), Sort: testDoc("s", int32(1))}, sparse},
			{backends.QueryParams{Filter: testDoc("s", testDoc("$gte", types.MinKey)), LimitHint: 2}, first},
		} {
			t.Run(fmt.Sprintf("%s/%d", names[0], i), func(t *testing.T) {
				plan, ids, keys, _ := readQuery(t, c, &tc.params, int(tc.params.LimitHint))
				if !slices.Equal(ids, tc.ids) || keys != int64(len(tc.ids)) {
					t.Errorf("ids %v from %v examining %d keys, want %v", ids, plan, keys, tc.ids)
				}
			})
		}
	}
}

// TestCountOr checks a lone $or is counted from index keys, and only a branch
// they do not decide is fetched.
func TestCountOr(t *testing.T) {
	c := newOrScanCollection(t)
	for _, tc := range []struct {
		name       string
		filter     *types.Document
		stop       int64
		n          int64
		keys, docs int64
		counted    bool
	}{
		{"two indexes", testDoc("$or", testArray(testDoc("k", int32(1)), testDoc("q", int32(2)))), 0, 2, 2, 0, true},
		{"overlapping branches", testDoc("$or", testArray(testDoc("k", testDoc("$lt", int32(5))), testDoc("q", int32(2)))), 0, 4, 5, 0, true},
		{"beside $comment", testDoc("$comment", "x", "$or", testArray(testDoc("k", int32(1)), testDoc("q", int32(2)))), 0, 2, 2, 0, true},
		{"a branch to fetch", testDoc("$or", testArray(testDoc("k", int32(1), "z", int32(1)), testDoc("q", int32(2)))), 0, 1, 2, 1, true},
		{"stopped", testDoc("$or", testArray(testDoc("k", testDoc("$lt", int32(100))), testDoc("q", int32(2)))), 3, 3, 4, 0, true},
		{"bounds of two types", testDoc("$or", testArray(testDoc("k", testDoc("$gt", int32(8), "$gte", "B")), testDoc("q", int32(2)))), 0, 0, 0, 0, false},
		{"bounds of two types alone", testDoc("k", testDoc("$gt", int32(8), "$gte", "B")), 0, 0, 0, 0, false},
		{"two lower bounds", testDoc("k", testDoc("$gt", int32(298), "$gte", 299.0)), 0, 2, 2, 0, true},
		{"beside a field", testDoc("z", int32(1), "$or", testArray(testDoc("k", int32(1)), testDoc("q", int32(2)))), 0, 0, 0, 0, false},
		{"a branch without an index", testDoc("$or", testArray(testDoc("k", int32(1)), testDoc("z", int32(2)))), 0, 0, 0, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, examined := backends.WithExaminedCounts(context.Background())
			res, err := c.Count(ctx, &backends.CountParams{Filter: tc.filter, Stop: tc.stop})
			if err != nil {
				t.Fatal(err)
			}
			if res.Filtered != tc.counted || res.Count != tc.n {
				t.Errorf("counted %d (%v), want %d (%v)", res.Count, res.Filtered, tc.n, tc.counted)
			}
			if examined.Keys() != tc.keys || examined.Docs() != tc.docs {
				t.Errorf("examined %d keys and %d docs, want %d and %d", examined.Keys(), examined.Docs(), tc.keys, tc.docs)
			}
		})
	}
}

// TestExplainCountDistinctPlans checks both report the plan they run.
func TestExplainCountDistinctPlans(t *testing.T) {
	c := newOrScanCollection(t)
	or := testArray(testDoc("k", int32(1)), testDoc("q", int32(2)))
	few := testDoc("$gte", int32(10), "$lt", int32(12))
	for _, tc := range []struct {
		name            string
		filter          *types.Document
		count, distinct string
	}{
		{"lone $or", testDoc("$or", or), "COUNT > SUBPLAN > OR", "SUBPLAN > FETCH > OR"},
		{"$or beside a field", testDoc("$or", or, "z", int32(1)), "COUNT > FETCH > OR", "FETCH > OR"},
		{"$or without an index", testDoc("$or", testArray(testDoc("k", int32(1)), testDoc("z", int32(1)))), "COUNT > SUBPLAN > COLLSCAN", "SUBPLAN > COLLSCAN"},
		{"_id range beside a field", testDoc("_id", few, "k", testDoc("$gt", int32(5))), "COUNT > CLUSTERED_IXSCAN", "CLUSTERED_IXSCAN"},
		{"key in $and", testDoc("$and", testArray(testDoc("k", int32(1)))), "COUNT > COUNT_SCAN", "PROJECTION_COVERED > DISTINCT_SCAN"},
		{"another indexed field", testDoc("q", int32(1)), "COUNT > COUNT_SCAN", "FETCH > IXSCAN"},
		{"nothing", testDoc("k", testDoc("$in", testArray())), "COUNT > EOF", "EOF"},
	} {
		for command, want := range map[string]string{"count": tc.count, "distinct": tc.distinct} {
			t.Run(command+"/"+tc.name, func(t *testing.T) {
				res, err := c.Explain(context.Background(), &backends.ExplainParams{Command: command, Filter: tc.filter, DistinctKey: "k"})
				if err != nil {
					t.Fatal(err)
				}
				var got []string
				for wp, _ := must.NotFail(res.QueryPlanner.Get("winningPlan")).(*types.Document); wp != nil; {
					got = append(got, must.NotFail(wp.Get("stage")).(string))
					next, _ := wp.Get("inputStage")
					wp, _ = next.(*types.Document)
				}
				if strings.Join(got, " > ") != want {
					t.Errorf("plan %s, want %s", strings.Join(got, " > "), want)
				}
			})
		}
	}
}

func TestPlanningFilter(t *testing.T) {
	a, b := testDoc("a", int32(1)), testDoc("b", int32(2))
	gt, lt := testDoc("$gt", int32(1)), testDoc("$lt", int32(9))
	for _, tc := range []struct {
		name         string
		filter, want *types.Document
	}{
		{"comment", testDoc("$comment", "x", "a", int32(1)), a},
		{"nested and", testDoc("$and", testArray(a, testDoc("$and", testArray(b)))), testDoc("a", int32(1), "b", int32(2))},
		{"one branch", testDoc("$or", testArray(a)), a},
		{"nested or", testDoc("$or", testArray(a, testDoc("$or", testArray(b, testDoc("c", int32(3)))))), testDoc("$or", testArray(a, b, testDoc("c", int32(3))))},
		{"equalities on one field", testDoc("$or", testArray(a, testDoc("a", int32(5)))), testDoc("a", testDoc("$in", testArray(int32(1), int32(5))))},
		{"merged bounds", testDoc("a", gt, "$and", testArray(testDoc("a", lt))), testDoc("a", testDoc("$gt", int32(1), "$lt", int32(9)))},
		{"bounds that clash", testDoc("a", gt, "$and", testArray(testDoc("a", gt))), testDoc("a", gt, "$and", testArray(testDoc("a", gt)))},
		{"regexes do not merge", testDoc("a", types.Regex{Pattern: "x"}, "$and", testArray(testDoc("a", gt))),
			testDoc("a", types.Regex{Pattern: "x"}, "$and", testArray(testDoc("a", gt)))},
		{"elemMatch does not merge", testDoc("a", testDoc("$elemMatch", gt), "$and", testArray(testDoc("a", lt))),
			testDoc("a", testDoc("$elemMatch", gt), "$and", testArray(testDoc("a", lt)))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := tc.filter.DeepCopy()
			if got := planningFilter(tc.filter); types.Compare(got, tc.want) != types.Equal {
				t.Errorf("got %s, want %s", types.FormatAnyValue(got), types.FormatAnyValue(tc.want))
			}
			if types.Compare(tc.filter, before) != types.Equal {
				t.Errorf("filter changed to %s", types.FormatAnyValue(tc.filter))
			}
		})
	}
}
