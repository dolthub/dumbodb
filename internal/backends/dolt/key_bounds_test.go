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
	"fmt"
	"math"
	"math/rand"
	"slices"
	"testing"
	"time"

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
		bounds := must.NotFail(chooseKeyBounds(context.Background(), info, filter))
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
		false, testDoc(), testDoc("x", "a"), testDoc("x", int32(1), "y", 2.5), testDoc("y", int32(1), "x", int32(1)), testDoc("x", testDoc("y", int32(1))),
		testArray(int32(8), int32(1)), testArray(int32(3)), testArray(testDoc("x", int32(1)), int32(3)), types.Regex{Pattern: "a"}, types.Undefined,
		types.Decimal128{H: 0x303e000000000000, L: 25}, types.Decimal128{H: 0x303e000000000000, L: 1}, 0.1, types.Decimal128{H: 0x303e000000000000, L: 3}, 0.3,
		types.Decimal128{H: 0x3040000000000000, L: 1<<53 + 1}, int64(1<<53 + 1), float64(1 << 53), types.Decimal128{H: 0x7800000000000000}, math.Inf(1), math.NaN(), types.Decimal128{H: 0x7c00000000000000}, types.ObjectID{1}, types.Timestamp(5), types.Binary{B: []byte("a")}, time.UnixMilli(5),
	}
	var conditions []any
	for _, v := range values[1:] {
		if _, isRegex := v.(types.Regex); isRegex {
			conditions = append(conditions, v, testDoc("$ne", v), testDoc("$not", v), testDoc("$in", testArray(v, int32(1))), testDoc("$nin", testArray(v, int32(1))),
				testDoc("$regex", v, "$ne", "a"), testDoc("$all", testArray(v, "b")))
			continue
		}
		conditions = append(conditions, testDoc("$all", testArray(v)), testDoc("$all", testArray(int32(1), v)), testDoc("$not", testDoc("$eq", v)),
			testDoc("$not", testDoc("$in", testArray(v, types.Null))), testDoc("$not", testDoc("$gte", v)), testDoc("$not", testDoc("$lt", v)),
			testDoc("$exists", true, "$ne", v), testDoc("$exists", true, "$in", testArray(v)), testDoc("$type", "number", "$lte", v),
			testDoc("$nin", testArray(int32(1), v), "$not", testDoc("$gt", v)), testDoc("$elemMatch", testDoc("$ne", v, "$lt", int32(9))))
		conditions = append(conditions, testDoc("$eq", v), testDoc("$ne", v), testDoc("$gt", v), testDoc("$gte", v), testDoc("$lt", v), testDoc("$lte", v),
			testDoc("$in", testArray(v, "a")), testDoc("$nin", testArray(v, int32(3))), testDoc("$not", testDoc("$gt", v)), testDoc("$not", testDoc("$lte", v)),
			testDoc("$gte", int32(1), "$ne", v), testDoc("$lt", int32(3), "$gte", v), testDoc("$elemMatch", testDoc("$gte", v)))
	}
	for _, typ := range []string{"null", "string", "number", "int", "object", "array", "bool", "date", "objectId", "timestamp", "binData", "regex", "minKey", "maxKey", "undefined"} {
		conditions = append(conditions, testDoc("$type", typ), testDoc("$type", testArray(typ, "string")), testDoc("$not", testDoc("$type", typ)))
	}
	conditions = append(conditions, testDoc("$exists", true), testDoc("$exists", false), testDoc("$mod", testArray(int32(2), int32(1))), testDoc("$size", int32(2)))

	for _, v := range values {
		if !bytes.Equal(idxpkg.EncodeID(v), idxpkg.EncodeValue(v)) {
			// Documents are stored with their fields in canonical order.
			continue
		}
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
			bounds := must.NotFail(chooseKeyBounds(context.Background(), info, filter))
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

func TestIntersectBounds(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	random := func() fieldBounds {
		var b fieldBounds
		for range r.Intn(6) {
			lo := int32(r.Intn(30))
			b = append(b, keyInterval{lo: idxpkg.LowerBoundInclusive(lo), hi: idxpkg.UpperBoundInclusive(lo + int32(r.Intn(6)))})
		}
		if b = unionBounds(b); r.Intn(2) == 0 {
			b = b.complement()
		}
		return b
	}
	for range 2000 {
		a, b := random(), random()
		both := a.intersect(b)
		for v := int32(-1); v < 37; v++ {
			key := idxpkg.EncodeValue(v)
			_, inA := a.find(key)
			_, inB := b.find(key)
			if _, in := both.find(key); in != (inA && inB) {
				t.Fatalf("%v: %v in %v and %v in %v, but %v in their intersection", v, inA, a, inB, b, in)
			}
		}
	}
}

// TestLongListBounds checks the bounds of long lists take no time in step with
// the square of their length, and stop with the context.
func TestLongListBounds(t *testing.T) {
	even, all := types.MakeArray(0), types.MakeArray(0)
	for i := range int32(100_000) {
		all.Append(i)
		if i%2 == 0 {
			even.Append(i)
		}
	}
	elements := testArray(testDoc("$elemMatch", testDoc("$nin", even)))
	for i := range int32(2_000) {
		elements.Append(testDoc("$elemMatch", testDoc("$gt", i)))
	}
	nested := testDoc("$nin", even)
	for range 80 {
		nested = testDoc("$elemMatch", nested)
	}
	info := backends.IndexInfo{Key: []backends.IndexKeyPair{{Field: "a"}}}
	for name, tc := range map[string]struct {
		condition any
		intervals int
	}{
		"Nin":   {testDoc("$nin", even), even.Len() + 1},
		"Not":   {testDoc("$not", testDoc("$in", even)), even.Len() + 1},
		"InNin": {testDoc("$in", all, "$nin", even), all.Len() - even.Len()},
		"All":   {testDoc("$all", elements), even.Len() + 1 - 2_000/2},
		"Deep":  {nested, even.Len() + 1},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			bounds, err := chooseKeyBounds(ctx, info, testDoc("a", tc.condition))
			if err != nil {
				t.Fatal(err)
			}
			if len(bounds[0]) != tc.intervals {
				t.Errorf("%d intervals, want %d", len(bounds[0]), tc.intervals)
			}
			cancel()
			if _, err := chooseKeyBounds(ctx, info, testDoc("a", tc.condition)); err == nil {
				t.Error("an ended context did not stop the bounds")
			}
		})
	}
}

// TestKeyFieldRules checks which conditions an index is used for, and which
// its keys decide, against what mongod 8.0 explains.
func TestKeyFieldRules(t *testing.T) {
	const (
		plain = iota
		otherMultikey
		multikey
		sparse
	)
	fields := []keyField{
		plain:         {name: "e", work: &boundsWork{ctx: context.Background()}},
		otherMultikey: {name: "e", anyMultikey: true, work: &boundsWork{ctx: context.Background()}},
		multikey:      {name: "e", multikey: true, anyMultikey: true, work: &boundsWork{ctx: context.Background()}},
		sparse:        {name: "e", sparse: true, work: &boundsWork{ctx: context.Background()}},
	}
	x := testDoc("x", int32(1))
	for name, tc := range map[string]struct {
		condition any
		// usable and decided name the fields above for which each holds.
		usable, decided []int
	}{
		"Eq":         {int32(3), []int{0, 1, 2, 3}, []int{0, 1, 2, 3}},
		"Null":       {types.Null, []int{0, 1, 2}, []int{0, 1, 2}},
		"Array":      {testArray(int32(1)), []int{0, 1, 2, 3}, nil},
		"Regex":      {testDoc("$regex", "a"), []int{0, 1, 2, 3}, []int{0, 3}},
		"Prefix":     {testDoc("$regex", "^a"), []int{0, 1, 2, 3}, []int{0, 1, 2, 3}},
		"TwoSided":   {testDoc("$gte", int32(0), "$lt", int32(4)), []int{0, 1, 2, 3}, []int{0, 1, 3}},
		"GtMinKey":   {testDoc("$gt", types.MinKey), []int{0, 1, 2, 3}, []int{0, 3}},
		"InNull":     {testDoc("$in", testArray(int32(1), types.Null)), []int{0, 1, 2}, []int{0, 1, 2}},
		"Ne":         {testDoc("$ne", int32(3)), []int{0, 1, 2}, []int{0, 1}},
		"NeNull":     {testDoc("$ne", types.Null), []int{0, 1, 3}, []int{0, 1, 3}},
		"NeDocument": {testDoc("$ne", x), []int{0, 1, 2}, []int{0, 1}},
		"NinNull":    {testDoc("$nin", testArray(int32(2), types.Null)), []int{0, 1}, []int{0, 1}},
		"NinArray":   {testDoc("$nin", testArray(int32(2), testArray(int32(1)))), nil, nil},
		"NotGt":      {testDoc("$not", testDoc("$gt", x)), []int{0, 1, 2}, []int{0, 1}},
		"NotMod":     {testDoc("$not", testDoc("$mod", testArray(int32(3), int32(1)))), nil, nil},
		"Exists":     {testDoc("$exists", true), []int{0, 1, 2, 3}, nil},
		"NotExists":  {testDoc("$exists", false), []int{0, 1, 2}, nil},
		"Mod":        {testDoc("$mod", testArray(int32(3), int32(1))), []int{0, 1, 2, 3}, []int{0, 3}},
		"TypeNumber": {testDoc("$type", "number"), []int{0, 1, 2, 3}, []int{0, 1, 2, 3}},
		"TypeInt":    {testDoc("$type", "int"), []int{0, 1, 2, 3}, []int{0, 3}},
		"Size":       {testDoc("$size", int32(1)), nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			for i, f := range fields {
				if got, want := f.usableFor(tc.condition), slices.Contains(tc.usable, i); got != want {
					t.Errorf("field %d: usable %v, want %v", i, got, want)
				}
				if got, _ := f.keysDecide(tc.condition); got != slices.Contains(tc.decided, i) {
					t.Errorf("field %d: keys decide %v", i, got)
				}
			}
		})
	}
}
