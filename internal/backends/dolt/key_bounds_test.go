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
	"math/rand"
	"slices"
	"testing"

	"github.com/dolthub/dolt/go/store/prolly"
	"github.com/dolthub/dolt/go/store/prolly/tree"

	"github.com/dolthub/dumbodb/internal/backends"
	idxpkg "github.com/dolthub/dumbodb/internal/index"
	"github.com/dolthub/dumbodb/internal/types"
	"github.com/dolthub/dumbodb/internal/util/must"
)

// newKeyMap returns an index map holding rows, the values of each entry,
// whose primary id is its position.
func newKeyMap(t *testing.T, rows [][]any) prolly.Map {
	t.Helper()
	ctx := context.Background()
	m, err := idxpkg.NewEmptyMap(ctx, tree.NewTestNodeStore())
	if err != nil {
		t.Fatal(err)
	}
	mut := m.Mutate()
	for i, row := range rows {
		if err := idxpkg.InsertEntry(ctx, mut, row, []byte(fmt.Sprintf("%04d", i))); err != nil {
			t.Fatal(err)
		}
	}
	if m, err = mut.Map(ctx); err != nil {
		t.Fatal(err)
	}
	return m
}

func readKeyScan(t *testing.T, s *keyScan) (ids []string, keys int) {
	t.Helper()
	for {
		e, err := s.next(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		keys += e.gapKeys
		if e.id == nil {
			return ids, keys
		}
		keys++
		ids = append(ids, string(e.id))
	}
}

// TestKeyScan checks every scan by field bounds reads exactly the entries they
// hold, in the order of the index's directions, whichever way it is read.
func TestKeyScan(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	values := []any{types.Null, types.Undefined, types.MinKey, types.MaxKey, "a", "b", 1.5, int32(1), int32(2), int32(3), int32(4)}
	rows := make([][]any, 400)
	for i := range rows {
		for range 3 {
			rows[i] = append(rows[i], values[r.Intn(len(values))])
		}
	}
	m := newKeyMap(t, rows)
	conditions := []any{
		nil, int32(2), testDoc("$gt", int32(1)), testDoc("$lt", int32(3)), testDoc("$gte", int32(2), "$lt", int32(4)), testDoc("$ne", int32(2)),
		testDoc("$in", testArray(int32(1), int32(3), "a")), testDoc("$nin", testArray(int32(1), "b")), testDoc("$exists", false),
		testDoc("$not", testDoc("$gte", int32(2))), testDoc("$gte", types.MinKey), testDoc("$gt", types.MinKey), int32(77),
	}
	for n := range 300 {
		filter := types.MakeDocument(3)
		info := backends.IndexInfo{}
		for _, f := range []string{"a", "b", "c"} {
			if c := conditions[r.Intn(len(conditions))]; c != nil {
				filter.Set(f, c)
			}
			info.Key = append(info.Key, backends.IndexKeyPair{Field: f, Descending: r.Intn(2) == 0})
		}
		bounds := chooseKeyBounds(info, filter)
		var want []string
		order := map[string]int{}
		for i, row := range rows {
			encoded := [][]byte{idxpkg.EncodeValue(row[0]), idxpkg.EncodeValue(row[1]), idxpkg.EncodeValue(row[2])}
			if field, _ := bounds.outside(encoded); field < 0 {
				id := fmt.Sprintf("%04d", i)
				order[id] = i
				want = append(want, id)
			}
		}
		for _, backward := range []bool{false, true} {
			sorted := slices.Clone(want)
			slices.SortFunc(sorted, func(x, y string) int {
				for f, k := range info.Key {
					a, b := idxpkg.EncodeValue(rows[order[x]][f]), idxpkg.EncodeValue(rows[order[y]][f])
					if c := slices.Compare(a, b); c != 0 {
						if k.Descending != backward {
							c = -c
						}
						return c
					}
				}
				if backward {
					x, y = y, x
				}
				return order[x] - order[y]
			})
			if got, _ := readKeyScan(t, newOrderedKeyScan(info, m, bounds, backward)); !slices.Equal(got, sorted) {
				t.Fatalf("%d: %v on %v, backward %v: read %d entries, want %d, or out of order", n, filter, info.Key, backward, len(got), len(sorted))
			}
		}
		got, _ := readKeyScan(t, &keyScan{idxMap: m, bounds: bounds})
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Fatalf("%d: %v: read %d entries, want %d", n, filter, len(got), len(want))
		}
	}
}

// TestKeyBoundsHoldMatches checks the bounds of a condition hold the keys of
// every document it matches.
func TestKeyBoundsHoldMatches(t *testing.T) {
	matchers := must.NotFail(backends.GetPlanMatchers())
	values := []any{
		nil, types.Null, "", "a", "b", int32(1), int64(2), 2.5, int32(3), 1e300, true, testDoc("x", int32(1)), testDoc("x", int32(2)),
		testArray(), testArray(int32(1), int32(3)), testArray("a", types.Null), testArray(testArray("a")), types.MinKey, types.MaxKey,
	}
	var conditions []any
	for _, v := range values[1:] {
		conditions = append(conditions, testDoc("$eq", v), testDoc("$ne", v), testDoc("$gt", v), testDoc("$gte", v), testDoc("$lt", v), testDoc("$lte", v),
			testDoc("$in", testArray(v, "a")), testDoc("$nin", testArray(v, int32(3))), testDoc("$not", testDoc("$gt", v)), testDoc("$not", testDoc("$lte", v)),
			testDoc("$gte", int32(1), "$ne", v), testDoc("$lt", int32(3), "$gte", v), testDoc("$elemMatch", testDoc("$gte", v)))
	}
	for _, typ := range []string{"null", "string", "number", "int", "object", "array"} {
		conditions = append(conditions, testDoc("$type", typ))
	}
	conditions = append(conditions, testDoc("$exists", true), testDoc("$exists", false), testDoc("$mod", testArray(int32(2), int32(1))), testDoc("$size", int32(2)))

	for _, v := range values {
		doc := types.MakeDocument(2)
		doc.Set("a", int32(1))
		if v != nil {
			doc.Set("b", v)
		}
		_, isArray := v.(*types.Array)
		info := backends.IndexInfo{Key: []backends.IndexKeyPair{{Field: "a"}, {Field: "b"}}}
		if isArray {
			info.Multikey, info.MultikeyFields = true, 1<<1
		}
		for _, c := range conditions {
			filter := testDoc("b", c)
			if ok, err := matchers.CollectionScan(filter)(doc); err != nil || !ok {
				continue
			}
			held := false
			bounds := chooseKeyBounds(info, filter)
			for _, row := range expandMultiKeyValues(extractIndexFieldValues(doc, info)) {
				field, _ := bounds.outside([][]byte{idxpkg.EncodeValue(row[0]), idxpkg.EncodeValue(row[1])})
				held = held || field < 0
			}
			if !held {
				t.Errorf("%s matches %s, but its bounds hold none of its keys", types.FormatAnyValue(c), types.FormatAnyValue(doc))
			}
		}
	}
}
