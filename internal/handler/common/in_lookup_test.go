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

package common

import (
	"math/rand"
	"testing"

	"github.com/dolthub/dumbodb/internal/collation"
	"github.com/dolthub/dumbodb/internal/types"
	"github.com/dolthub/dumbodb/internal/util/must"
)

// TestInLookupAgreesWithComparingEach checks a long $in, looked up from its
// second document on, decides as comparing each of its values does.
func TestInLookupAgreesWithComparingEach(t *testing.T) {
	doc := func(pairs ...any) *types.Document { return must.NotFail(types.NewDocument(pairs...)) }
	arr := func(values ...any) *types.Array { return must.NotFail(types.NewArray(values...)) }
	pool := []any{
		int32(1), int64(2), 3.0, 2.5, "a", "A", "b", "\u00e9", types.Symbol("a"), types.Null, types.Undefined, true,
		doc("x", int32(1)), doc("x", "A"), doc("x", "a"), doc(), arr(), arr(int32(1)), arr("a", int32(2)), arr("A", 2.0), arr(arr("a")),
		types.Regex{Pattern: "^a", Options: "i"}, types.MinKey,
	}
	english := must.NotFail(types.NewDocument("locale", "en", "strength", int32(2)))
	for name, cmp := range map[string]*collation.Comparator{"simple": nil, "collated": collation.Parse(english).Comparator()} {
		t.Run(name, func(t *testing.T) {
			r := rand.New(rand.NewSource(1))
			for range 300 {
				values := types.MakeArray(inLookupMinValues)
				for range inLookupMinValues {
					v := pool[r.Intn(len(pool)/3)+r.Intn(3)*(len(pool)/3)]
					if r.Intn(2) == 0 {
						v = int32(100 + r.Intn(50))
					}
					values.Append(v)
				}
				fc := NewFilterContext(cmp, PlanCollectionScan)
				fc.inLookupFor(values)
				for _, field := range pool {
					if _, isRegex := field.(types.Regex); isRegex {
						continue
					}
					want := false
					for i := range values.Len() {
						ok, err := fc.matchesInValue(field, must.NotFail(values.Get(i)), "$in")
						if err != nil {
							t.Fatal(err)
						}
						want = want || ok
					}
					got, err := fc.matchesIn(field, values, "$in")
					if err != nil {
						t.Fatal(err)
					}
					if got != want {
						t.Fatalf("%s in %s: %t, want %t", types.FormatAnyValue(field), types.FormatAnyValue(values), got, want)
					}
				}
				if fc.inLookups[values] == nil {
					t.Fatal("no lookup was built")
				}
			}
		})
	}
}

// TestInLookupRaisesErrorsInOrder checks a value an $in may not hold fails a
// document only when none before it matches.
func TestInLookupRaisesErrorsInOrder(t *testing.T) {
	values := types.MakeArray(40)
	for i := range int32(40) {
		if i == 20 {
			values.Append(must.NotFail(types.NewDocument("$gt", int32(1))))
			continue
		}
		values.Append(i)
	}
	fc := NewFilterContext(nil, PlanCollectionScan)
	for range 2 {
		if ok, err := fc.matchesIn(int32(5), values, "$in"); !ok || err != nil {
			t.Errorf("a match before the bad value: %t, %v", ok, err)
		}
		for _, field := range []int32{30, 99} {
			if _, err := fc.matchesIn(field, values, "$in"); err == nil {
				t.Errorf("%d: no error", field)
			}
		}
	}
}

func BenchmarkFilterLongIn(b *testing.B) {
	values := types.MakeArray(10000)
	for i := range int32(10000) {
		values.Append(i * 2)
	}
	filter := must.NotFail(types.NewDocument("v", must.NotFail(types.NewDocument("$in", values))))
	doc := must.NotFail(types.NewDocument("v", int32(19999)))
	fc := NewFilterContext(nil, PlanCollectionScan)
	b.ReportAllocs()
	for b.Loop() {
		if ok, err := fc.Match(doc, filter); ok || err != nil {
			b.Fatal(ok, err)
		}
	}
}
