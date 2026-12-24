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

package types

import (
	"math"
	"math/rand"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/bson/primitive"

	"github.com/dolthub/dumbodb/internal/util/must"
)

// TestEqualityKeyAgreesWithCompare checks two values share a key exactly when
// Compare finds them equal.
func TestEqualityKeyAgreesWithCompare(t *testing.T) {
	decimal := func(s string) Decimal128 {
		h, l := must.NotFail(primitive.ParseDecimal128(s)).GetBytes()
		return Decimal128{H: h, L: l}
	}
	scalars := []any{
		int32(0), int64(0), 0.0, math.Copysign(0, -1), decimal("0"), decimal("-0E+10"), decimal("0.000"),
		int32(1), int64(1), 1.0, decimal("1"), decimal("1.00"), decimal("10E-1"), int32(-1), decimal("-1"),
		0.5, decimal("0.5"), decimal("0.50"), 0.1, decimal("0.1"), decimal("0.1000000000000000055511151231257827"),
		int64(1) << 53, float64(1 << 53), int64(1)<<53 + 1, decimal("9007199254740993"),
		int64(math.MaxInt64), float64(math.MaxInt64), decimal("9223372036854775807"), decimal("9223372036854775808"),
		int64(math.MinInt64), float64(math.MinInt64), decimal("-9223372036854775808"),
		1e300, decimal("1E+300"), 5e-324, decimal("1E-6176"), decimal("1E+6144"), decimal("2E+6144"),
		math.Inf(1), decimal("Infinity"), math.Inf(-1), decimal("-Infinity"), math.NaN(), decimal("NaN"),
		"", "a", "A", Symbol("a"), JavaScript("a"), "a\x00b", "1",
		Null, Undefined, MinKey, MaxKey, true, false,
		ObjectID{1}, ObjectID{2}, Timestamp(1), Timestamp(2), time.UnixMilli(1), time.UnixMilli(1).UTC(), time.UnixMilli(2),
		Binary{B: []byte("a")}, Binary{Subtype: 5, B: []byte("a")}, Binary{B: []byte{}},
		Regex{Pattern: "a"}, Regex{Pattern: "a", Options: "i"},
	}
	r := rand.New(rand.NewSource(1))
	values := append([]any{MakeDocument(0), MakeArray(0)}, scalars...)
	for range 400 {
		pick := func() any { return values[r.Intn(len(values))] }
		doc, arr := MakeDocument(2), MakeArray(2)
		for i := range r.Intn(3) {
			doc.Set([]string{"x", "y"}[(i+r.Intn(2))%2], pick())
			arr.Append(pick())
		}
		values = append(values, doc, arr)
	}
	keys := make([]string, len(values))
	for i, v := range values {
		keys[i] = string(AppendEqualityKey(nil, v, nil))
	}
	for i, a := range values {
		for j, b := range values {
			if want := CompareForAggregation(a, b) == Equal; (keys[i] == keys[j]) != want {
				t.Fatalf("%s and %s: same key %t, want %t", FormatAnyValue(a), FormatAnyValue(b), !want, want)
			}
		}
	}
}
