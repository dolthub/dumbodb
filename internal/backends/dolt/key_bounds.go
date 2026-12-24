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
	"math"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/dolthub/dolt/go/store/prolly"

	"github.com/dolthub/dumbodb/internal/backends"
	idxpkg "github.com/dolthub/dumbodb/internal/index"
	"github.com/dolthub/dumbodb/internal/types"
	"github.com/dolthub/dumbodb/internal/util/must"
)

// keyInterval is a range [lo, hi) of one key field's encoded values, each
// followed by the entry discriminator. An empty side is open.
type keyInterval struct {
	lo, hi []byte
}

func pointInterval(v any) keyInterval {
	return keyInterval{lo: idxpkg.LowerBoundInclusive(v), hi: idxpkg.UpperBoundInclusive(v)}
}

func (iv keyInterval) isPoint() bool {
	n := len(iv.lo)
	return n > 0 && n == len(iv.hi) && iv.lo[n-1] == entryDiscriminator && bytes.Equal(iv.lo[:n-1], iv.hi[:n-1])
}

const entryDiscriminator = 0x04

// fieldBounds are the sorted, disjoint intervals of one key field.
type fieldBounds []keyInterval

var allValues = fieldBounds{{}}

// boundsOf returns the bounds iv makes, which are none when it is empty.
func boundsOf(iv keyInterval) fieldBounds {
	if len(iv.hi) > 0 && bytes.Compare(iv.lo, iv.hi) >= 0 {
		return nil
	}
	return fieldBounds{iv}
}

func (b fieldBounds) all() bool {
	return len(b) == 1 && len(b[0].lo) == 0 && len(b[0].hi) == 0
}

// excludeNone reports whether b holds every value, if by MinKey and MaxKey.
func (b fieldBounds) excludeNone() bool {
	return len(b) == 1 &&
		(len(b[0].lo) == 0 || bytes.Equal(b[0].lo, idxpkg.LowerBoundInclusive(types.MinKey))) &&
		(len(b[0].hi) == 0 || bytes.Equal(b[0].hi, idxpkg.UpperBoundInclusive(types.MaxKey)))
}

func (b fieldBounds) isPoint() bool {
	return len(b) == 1 && b[0].isPoint()
}

// complement returns the values outside b.
func (b fieldBounds) complement() fieldBounds {
	var out fieldBounds
	var lo []byte
	for _, iv := range b {
		if len(iv.lo) > 0 {
			out = append(out, keyInterval{lo: lo, hi: iv.lo})
		}
		if len(iv.hi) == 0 {
			return out
		}
		lo = iv.hi
	}
	return append(out, keyInterval{lo: lo})
}

func (b fieldBounds) intersect(other fieldBounds) fieldBounds {
	var out fieldBounds
	for len(b) > 0 && len(other) > 0 {
		iv := b[0]
		if bytes.Compare(other[0].lo, iv.lo) > 0 {
			iv.lo = other[0].lo
		}
		if hi := other[0].hi; len(iv.hi) == 0 || len(hi) > 0 && bytes.Compare(hi, iv.hi) < 0 {
			iv.hi = hi
			other = other[1:]
		} else {
			b = b[1:]
		}
		if len(iv.hi) == 0 || bytes.Compare(iv.lo, iv.hi) < 0 {
			out = append(out, iv)
		}
	}
	return out
}

func unionBounds(ivs fieldBounds) fieldBounds {
	slices.SortFunc(ivs, func(a, b keyInterval) int { return bytes.Compare(a.lo, b.lo) })
	var out fieldBounds
	for _, iv := range ivs {
		if n := len(out); n > 0 && (len(out[n-1].hi) == 0 || bytes.Compare(iv.lo, out[n-1].hi) <= 0) {
			if last := &out[n-1]; len(last.hi) > 0 && (len(iv.hi) == 0 || bytes.Compare(iv.hi, last.hi) > 0) {
				last.hi = iv.hi
			}
			continue
		}
		out = append(out, iv)
	}
	return out
}

// find returns the interval holding value, an encoded value, or the index of
// the first one above it.
func (b fieldBounds) find(value []byte) (at int, in bool) {
	probe := append(bytes.Clone(value), entryDiscriminator)
	at = sort.Search(len(b), func(i int) bool { return len(b[i].hi) == 0 || bytes.Compare(probe, b[i].hi) < 0 })
	return at, at < len(b) && bytes.Compare(probe, b[at].lo) >= 0
}

// keyBounds bounds every field of a compound index. A scan by them skips the
// keys between, as mongod's IXSCAN does, where a range of whole keys can bound
// no field after the first that is not one value.
type keyBounds []fieldBounds

// chooseKeyBounds returns the bounds filter gives each field of idx, or nil
// when they are not known to hold every match.
func chooseKeyBounds(ctx context.Context, idx backends.IndexInfo, filter *types.Document) (keyBounds, error) {
	if indexCollated(idx) {
		return nil, nil
	}
	bounds := make(keyBounds, len(idx.Key))
	for i, k := range idx.Key {
		bounds[i] = allValues
		v, err := filter.Get(k.Field)
		if err != nil || isGeoKey(k) || k.Hashed || k.Text || i > 0 && sharesMultikeyPrefix(idx, i) {
			continue
		}
		bounds[i] = newKeyField(ctx, idx, i).condition(v)
	}
	return bounds, ctx.Err()
}

// skips reports whether a scan by b skips keys that one range, or ranges of
// the leading field alone, would read.
func (b keyBounds) skips() bool {
	for i := 1; i < len(b); i++ {
		if b[i].excludeNone() {
			continue
		}
		if !b[i-1].isPoint() || len(b[i]) != 1 {
			return true
		}
	}
	return false
}

// leadingRanges returns the ranges of keys the first field's bounds hold.
func (b keyBounds) leadingRanges() [][2][]byte {
	ranges := make([][2][]byte, len(b[0]))
	for i, iv := range b[0] {
		ranges[i] = [2][]byte{iv.lo, iv.hi}
		if len(b) > 1 {
			ranges[i] = [2][]byte{bracketSuffix(iv.lo), bracketSuffix(iv.hi)}
		}
	}
	return ranges
}

// outside returns the first field of values its bounds exclude, or -1.
func (b keyBounds) outside(values [][]byte) (field, next int) {
	for i, v := range values {
		if at, in := b[i].find(v); !in {
			return i, at
		}
	}
	return -1, 0
}

// keyField is a field of an index and how the index holds it.
type keyField struct {
	name             string
	multikey, sparse bool
	// anyMultikey is set when some field of the index is multikey.
	anyMultikey bool
	work        *boundsWork
}

// boundsWork counts the values and intervals handled for a field's bounds,
// nested lists included, to stop soon after ctx ends.
type boundsWork struct {
	ctx       context.Context
	unchecked int
	ended     bool
}

func newKeyField(ctx context.Context, idx backends.IndexInfo, i int) keyField {
	return keyField{name: idx.Key[i].Field, multikey: idx.KeyMultikey(i), sparse: idx.Sparse, anyMultikey: idx.Multikey, work: &boundsWork{ctx: ctx}}
}

// stopped reports whether the context ended before handling n more values or
// intervals. It checks once every 1,024 of them.
func (f keyField) stopped(n int) bool {
	w := f.work
	if w.unchecked += n; w.unchecked >= 1024 {
		w.unchecked = 0
		w.ended = w.ctx.Err() != nil
	}
	return w.ended
}

// intersectAll intersects bounds in pairs, so that a long one is not copied
// for each of the others. It overwrites bounds.
func (f keyField) intersectAll(bounds []fieldBounds) fieldBounds {
	if len(bounds) == 0 {
		return allValues
	}
	for len(bounds) > 1 {
		for i := 0; i < len(bounds); i += 2 {
			b := bounds[i]
			if i+1 < len(bounds) {
				if f.stopped(len(b) + len(bounds[i+1])) {
					return allValues
				}
				b = b.intersect(bounds[i+1])
			}
			bounds[i/2] = b
		}
		bounds = bounds[:(len(bounds)+1)/2]
	}
	return bounds[0]
}

// condition returns bounds holding every value a document matching f: v has in
// the index, from the operators mongod uses the index for. On a multikey field
// they are those of one operator, as different elements can meet each.
func (f keyField) condition(v any) fieldBounds {
	var bounds []fieldBounds
	first := math.MaxInt
	for _, c := range conditionOperators(v) {
		if !f.usable(c.op, c.v) {
			continue
		}
		if !f.multikey {
			b, _ := f.operator(c.op, c.v)
			bounds = append(bounds, b)
		} else if rank := operatorRank(c.op, c.v); rank < first {
			first = rank
			b, _ := f.operator(c.op, c.v)
			bounds = []fieldBounds{b}
		}
	}
	return f.intersectAll(bounds)
}

type fieldOperator struct {
	op string
	v  any
}

// conditionOperators splits a field's condition into its operators, a $regex
// with its $options into the Regex they make.
func conditionOperators(v any) []fieldOperator {
	ops, isDoc := v.(*types.Document)
	if !isDoc || !isOperatorDoc(ops) {
		return []fieldOperator{{"$eq", v}}
	}
	out := make([]fieldOperator, 0, ops.Len())
	for _, op := range ops.Keys() {
		v := must.NotFail(ops.Get(op))
		switch op {
		case "$options":
			continue
		case "$regex":
			re, ok := v.(types.Regex)
			if !ok {
				re.Pattern, _ = v.(string)
			}
			if options, _ := ops.Get("$options"); options != nil {
				str, _ := options.(string)
				re.Options += str
			}
			op, v = "$eq", re
		}
		out = append(out, fieldOperator{op, v})
	}
	return out
}

// usable reports whether mongod uses an index on f for {op: v}.
func (f keyField) usable(op string, v any) bool {
	switch op {
	case "$gt", "$lt", "$mod", "$type", "$all":
		return true
	case "$eq", "$gte", "$lte":
		return !f.sparse || !isNull(v)
	case "$in":
		values, ok := v.(*types.Array)
		return ok && (!f.sparse || !slices.ContainsFunc(arrayValues(values), isNull))
	case "$exists":
		return !f.sparse || existsTruthy(v)
	case "$elemMatch":
		inner, ok := v.(*types.Document)
		if !ok || !isOperatorDoc(inner) {
			return false
		}
		f.multikey = false
		return f.usableFor(inner)
	case "$ne":
		return f.excludes(must.NotFail(types.NewArray(v)))
	case "$nin":
		values, ok := v.(*types.Array)
		return ok && f.excludes(values)
	case "$not":
		op, v, ok := soleOperator(v)
		if !ok {
			return false
		}
		if values, ok := equalityValues(op, v); ok {
			return f.excludes(values)
		}
		switch op {
		case "$gt", "$gte", "$lt", "$lte":
			_, isArray := v.(*types.Array)
			return !isArray && !f.sparse && !(f.multikey && isMinMaxKey(v) && (op == "$gt" || op == "$lt"))
		case "$exists":
			return !f.sparse && existsTruthy(v)
		}
	}
	return false
}

func (f keyField) usableFor(v any) bool {
	return slices.ContainsFunc(conditionOperators(v), func(c fieldOperator) bool { return f.usable(c.op, c.v) })
}

// excludes is usable for a condition that a value equals none of values.
func (f keyField) excludes(values *types.Array) bool {
	if f.sparse && !(values.Len() == 1 && isNull(must.NotFail(values.Get(0)))) {
		return false
	}
	for i := range values.Len() {
		if f.stopped(1) {
			return false
		}
		switch must.NotFail(values.Get(i)).(type) {
		case *types.Array, types.Regex:
			return false
		case nil, types.NullType:
			if f.multikey {
				return false
			}
		}
	}
	return values.Len() > 0
}

func arrayValues(a *types.Array) []any {
	values := make([]any, a.Len())
	for i := range values {
		values[i] = must.NotFail(a.Get(i))
	}
	return values
}

// operatorRank orders the operators of a multikey field, the one mongod bounds
// it by first.
func operatorRank(op string, v any) int {
	switch op {
	case "$elemMatch":
		return 0
	case "$eq", "$all":
		if _, isRegex := v.(types.Regex); isRegex {
			return 6
		}
		return 1
	case "$lte":
		return 2
	case "$lt":
		return 3
	case "$gt":
		return 4
	case "$gte":
		return 5
	case "$mod":
		return 7
	case "$exists":
		if !existsTruthy(v) {
			return 18
		}
		return 8
	case "$in", "$nin":
		rank := 9
		if values, ok := v.(*types.Array); ok && values.Len() == 1 {
			rank = 1
		}
		if op == "$nin" {
			rank += 10
		}
		return rank
	case "$ne":
		return 11
	case "$not":
		if op, v, ok := soleOperator(v); ok {
			return 10 + operatorRank(op, v)
		}
	}
	return 20
}

func rangeBounds(ranges [][2][]byte) fieldBounds {
	var b fieldBounds
	for _, r := range ranges {
		b = append(b, keyInterval{lo: r[0], hi: r[1]})
	}
	return unionBounds(b)
}

// operator returns bounds holding every value that {op: v} matches.
// exact is set when they hold no other, so its negation matches only values
// outside them.
func (f keyField) operator(op string, v any) (b fieldBounds, exact bool) {
	switch op {
	case "$eq":
		switch v := v.(type) {
		case nil, types.NullType:
			if !f.holdsNull() {
				return allValues, false
			}
			return unionBounds(fieldBounds{pointInterval(types.Undefined), pointInterval(types.Null)}), false
		case types.Regex:
			if ranges, ok := regexPrefixRanges(v); ok {
				return rangeBounds(ranges), false
			}
			return append(typeInterval("", ""), typeInterval(types.Regex{}, types.Regex{})...), false
		case *types.Document:
			// Keys hold a document's fields in canonical order.
			return fieldBounds{pointInterval(v)}, bytes.Equal(idxpkg.EncodeID(v), idxpkg.EncodeValue(v))
		case *types.Array:
			if isEmptyArrayEquality(v) {
				return rangeBounds(emptyArrayRanges()), false
			}
			// Its first element's key, or its own as an element of an array.
			first, _ := f.operator("$eq", must.NotFail(v.Get(0)))
			return unionBounds(append(slices.Clone(first), pointInterval(v))), false
		}
		return fieldBounds{pointInterval(v)}, true

	case "$gt", "$gte", "$lt", "$lte":
		inclusive := strings.HasSuffix(op, "e")
		if isNull(v) {
			if inclusive {
				return f.operator("$eq", v)
			}
			return nil, true
		}
		if isNaN(v) {
			return allValues, false
		}
		if _, ok := v.(types.Decimal128); ok {
			numbers := numericBounds()[0]
			numbers.lo = idxpkg.LowerBoundExclusive(math.NaN())
			return halfBounds(op, v, numbers), true
		}
		if isMinMaxKey(v) {
			return halfBounds(op, v, keyInterval{}), !f.multikey
		}
		switch v := v.(type) {
		case *types.Array:
			switch {
			case op == "$lt" || op == "$lte":
				return halfBounds("$lte", v, keyInterval{}), false
			case v.Len() == 0:
				return allValues, false
			}
			// An array sorts by its first element, whose key it holds.
			return halfBounds("$gte", must.NotFail(v.Get(0)), keyInterval{}), false
		case *types.Document:
			documents := typeInterval(v, v)
			if !keysOrderLike(v) {
				return documents, false
			}
			return halfBounds(op, v, documents[0]), true
		}
		lo, hi, ok := indexBoundsForFilterValue(must.NotFail(types.NewDocument(op, v)))
		if !ok {
			return allValues, false
		}
		return boundsOf(keyInterval{lo: lo, hi: hi}), true

	case "$in":
		values, ok := v.(*types.Array)
		if !ok {
			return allValues, false
		}
		exact = true
		for i := range values.Len() {
			if f.stopped(1) {
				return allValues, false
			}
			vb, vexact := f.operator("$eq", must.NotFail(values.Get(i)))
			b, exact = append(b, vb...), exact && vexact
		}
		return unionBounds(b), exact

	case "$all":
		values, ok := v.(*types.Array)
		if !ok {
			return allValues, false
		}
		b = allValues
		var each []fieldBounds
		var least []byte
		for i := range values.Len() {
			if f.stopped(1) {
				return allValues, false
			}
			value := must.NotFail(values.Get(i))
			if !f.multikey {
				each = append(each, f.condition(value))
			} else if encoded := idxpkg.EncodeValue(value); least == nil || bytes.Compare(encoded, least) < 0 {
				least, b = encoded, f.condition(value)
			}
		}
		if !f.multikey {
			b = f.intersectAll(each)
		}
		return b, false

	case "$elemMatch":
		inner, ok := v.(*types.Document)
		if !ok || !isOperatorDoc(inner) {
			return allValues, false
		}
		f.multikey = false
		return f.condition(inner), false

	case "$ne":
		return f.excluding(must.NotFail(types.NewArray(v))), false

	case "$nin":
		if values, ok := v.(*types.Array); ok {
			return f.excluding(values), false
		}

	case "$not":
		op, v, ok := soleOperator(v)
		if !ok {
			return allValues, false
		}
		if values, ok := equalityValues(op, v); ok {
			return f.excluding(values), false
		}
		if op == "$exists" && existsTruthy(v) {
			return f.operator("$eq", types.Null)
		}
		if b, ok := f.operator(op, v); ok {
			return b.complement(), false
		}

	case "$exists":
		if !existsTruthy(v) {
			return f.operator("$eq", types.Null)
		}

	case "$mod":
		return numericBounds(), false

	case "$type":
		return f.typeBounds(v), false
	}
	return allValues, false
}

// excluding returns bounds holding every value that equals none of values.
func (f keyField) excluding(values *types.Array) fieldBounds {
	var excluded fieldBounds
	for i := range values.Len() {
		if f.stopped(1) {
			return allValues
		}
		value := must.NotFail(values.Get(i))
		switch value.(type) {
		case *types.Array, types.Regex:
			return allValues
		}
		if isNullEquality(value) && !f.multikey && !strings.Contains(f.name, ".") {
			// null does not equal a stored undefined.
			excluded = append(excluded, pointInterval(types.Null))
		} else if eq, ok := f.operator("$eq", value); ok {
			excluded = append(excluded, eq...)
		}
	}
	return unionBounds(excluded).complement()
}

func soleOperator(v any) (op string, operand any, ok bool) {
	ops, isDoc := v.(*types.Document)
	if !isDoc || !isOperatorDoc(ops) || ops.Len() != 1 {
		return "", nil, false
	}
	op = ops.Keys()[0]
	return op, must.NotFail(ops.Get(op)), true
}

// equalityValues returns the values {op: v} matches by equality alone.
func equalityValues(op string, v any) (*types.Array, bool) {
	if isNull(v) && (op == "$gte" || op == "$lte") {
		op = "$eq"
	}
	switch op {
	case "$eq":
		return must.NotFail(types.NewArray(v)), true
	case "$in":
		values, ok := v.(*types.Array)
		return values, ok
	}
	return nil, false
}

// keysDecide reports whether mongod can tell from the index's keys which
// documents match f: v, without fetching them. nulls is set when it can only
// if the caller reads no field, as a key does not tell null from missing.
func (f keyField) keysDecide(v any) (ok, nulls bool) {
	ops, isDoc := v.(*types.Document)
	if !isDoc || !isOperatorDoc(ops) {
		return f.keysDecideOperator("$eq", v)
	}
	if ops.Has("$regex") {
		_, prefixed := regexPrefixRanges(ops)
		pattern, _ := must.NotFail(ops.Get("$regex")).(string)
		return !f.anyMultikey || prefixed && isLiteralPrefix(pattern), false
	}
	if f.multikey && ops.Len() > 1 {
		return false, false
	}
	for _, op := range ops.Keys() {
		opOK, opNulls := f.keysDecideOperator(op, must.NotFail(ops.Get(op)))
		if !opOK {
			return false, false
		}
		nulls = nulls || opNulls
	}
	return true, nulls
}

func (f keyField) keysDecideOperator(op string, v any) (ok, nulls bool) {
	switch op {
	case "$eq", "$gt", "$gte", "$lt", "$lte":
		switch v := v.(type) {
		case *types.Array:
			return false, false
		case nil, types.NullType:
			if strings.HasSuffix(op, "t") {
				return true, false
			}
			return !f.sparse, true
		case types.Regex:
			_, prefixed := regexPrefixRanges(v)
			return op == "$eq" && (!f.anyMultikey || prefixed && isLiteralPrefix(v.Pattern)), false
		}
		if isMinMaxKey(v) && strings.HasSuffix(op, "t") {
			return !f.anyMultikey, false
		}
		return true, false

	case "$in":
		values, isArray := v.(*types.Array)
		if !isArray {
			return false, false
		}
		for i := range values.Len() {
			if f.stopped(1) {
				return false, false
			}
			valueOK, valueNulls := f.keysDecideOperator("$eq", must.NotFail(values.Get(i)))
			if !valueOK {
				return false, false
			}
			nulls = nulls || valueNulls
		}
		return true, nulls

	case "$ne":
		return f.keysExclude(must.NotFail(types.NewArray(v))), false

	case "$nin":
		values, isArray := v.(*types.Array)
		return isArray && f.keysExclude(values), false

	case "$not":
		op, v, single := soleOperator(v)
		if !single {
			return false, false
		}
		if values, equality := equalityValues(op, v); equality {
			return f.keysExclude(values), false
		}
		switch op {
		case "$gt", "$gte", "$lt", "$lte":
			_, isArray := v.(*types.Array)
			return !isArray && !f.multikey && !f.sparse, false
		}

	case "$mod":
		return !f.anyMultikey, false

	case "$type":
		switch v {
		case "number", "object", "objectId", "bool", "date", int32(3), int32(7), int32(8), int32(9):
			return true, false
		case "null", "array", "undefined", int32(10), int32(4), int32(6):
			return false, false
		}
		_, isList := v.(*types.Array)
		return !isList && !f.anyMultikey, false
	}
	return false, false
}

// keysExclude is keysDecide for a condition that a value equals none of values.
func (f keyField) keysExclude(values *types.Array) bool {
	if f.multikey {
		return false
	}
	if f.sparse {
		return values.Len() == 1 && isNull(must.NotFail(values.Get(0)))
	}
	for i := range values.Len() {
		if f.stopped(1) {
			return false
		}
		switch must.NotFail(values.Get(i)).(type) {
		case *types.Array, types.Regex:
			return false
		}
	}
	return true
}

// isLiteralPrefix reports whether pattern only asks for a literal prefix.
func isLiteralPrefix(pattern string) bool {
	literal, anchored := strings.CutPrefix(pattern, "^")
	return anchored && regexp.QuoteMeta(literal) == literal
}

// holdsNull reports whether the index holds null, or undefined, for every
// document in which f is null or missing.
func (f keyField) holdsNull() bool {
	if f.sparse {
		return false
	}
	if !strings.Contains(f.name, ".") {
		return true
	}
	path, err := types.NewPathFromString(f.name)
	return err == nil && !hasPositionalSegment(path)
}

func numericBounds() fieldBounds {
	_, hi, _ := idxpkg.BracketRange(int32(0))
	return fieldBounds{{lo: idxpkg.LowerBoundInclusive(math.NaN()), hi: hi}}
}

// halfBounds returns the values {op: v} matches between those of within.
func halfBounds(op string, v any, within keyInterval) fieldBounds {
	switch op {
	case "$gt":
		within.lo = idxpkg.LowerBoundExclusive(v)
	case "$gte":
		within.lo = idxpkg.LowerBoundInclusive(v)
	case "$lt":
		within.hi = idxpkg.UpperBoundExclusive(v)
	case "$lte":
		within.hi = idxpkg.UpperBoundInclusive(v)
	}
	return boundsOf(within)
}

// typeInterval returns every value from the type of first to that of last.
func typeInterval(first, last any) fieldBounds {
	return fieldBounds{{lo: idxpkg.EncodeValue(first)[:1], hi: []byte{idxpkg.EncodeValue(last)[0] + 1}}}
}

// keysOrderLike reports whether documents' keys sort against that of doc as
// the documents do: only when its fields are in canonical order, and here, to
// keep to what is simple to tell, hold no decimal, array or document.
func keysOrderLike(doc *types.Document) bool {
	for _, v := range doc.Values() {
		switch v.(type) {
		case types.Decimal128, *types.Array, *types.Document:
			return false
		}
	}
	return slices.IsSorted(doc.Keys())
}

// typeBounds returns bounds holding every value of the $type v, a name, a
// number or a list of them.
func (f keyField) typeBounds(v any) fieldBounds {
	switch v := v.(type) {
	case *types.Array:
		var b fieldBounds
		for _, t := range arrayValues(v) {
			if f.stopped(1) {
				return allValues
			}
			b = append(b, f.typeBounds(t)...)
		}
		return unionBounds(b)
	case int64:
		return f.typeBounds(int32(v))
	case float64:
		return f.typeBounds(int32(v))
	}
	switch v {
	case "number", "int", "long", "double", "decimal", int32(1), int32(16), int32(18), int32(19):
		return numericBounds()
	case "string", "symbol", int32(2), int32(14):
		return typeInterval("", "")
	case "object", int32(3):
		return typeInterval(types.MakeDocument(0), types.MakeDocument(0))
	case "binData", int32(5):
		return typeInterval(types.Binary{}, types.Binary{})
	case "objectId", int32(7):
		return typeInterval(types.ObjectID{}, types.ObjectID{})
	case "bool", int32(8):
		return typeInterval(false, true)
	case "date", int32(9):
		return typeInterval(time.Time{}, time.Time{})
	case "timestamp", int32(17):
		return typeInterval(types.Timestamp(0), types.Timestamp(0))
	case "regex", int32(11):
		return typeInterval(types.Regex{}, types.Regex{})
	case "null", int32(10):
		if f.holdsNull() {
			return fieldBounds{pointInterval(types.Null)}
		}
	case "minKey", int32(-1):
		return fieldBounds{pointInterval(types.MinKey)}
	case "maxKey", int32(127):
		return fieldBounds{pointInterval(types.MaxKey)}
	}
	return allValues
}

func isNaN(v any) bool {
	switch v := v.(type) {
	case float64:
		return math.IsNaN(v)
	case types.Decimal128:
		return v.H>>58&0x1F == 0x1F
	}
	return false
}

// keyScan reads the entries of an index that its bounds hold, seeking past
// the keys between. It counts each key it lands on outside them, as mongod
// does.
//
// Entries are stored ascending whatever a key's direction. An ordered scan
// reads them as mongod's index holds them, which decides what a plan returns
// first; it seeks to every distinct key.
type keyScan struct {
	idxMap prolly.Map
	bounds keyBounds
	// desc, set for an ordered scan, names the fields read descending.
	desc []bool
	// backward reads the entries of equal keys last first.
	backward bool

	started, done bool
	current       *idxpkg.RangeIDIter
	// at is the key current reads in an ordered scan.
	at [][]byte
}

// newOrderedKeyScan returns a scan of idx in its keys' own order, or in the
// opposite one when backward.
func newOrderedKeyScan(idx backends.IndexInfo, idxMap prolly.Map, bounds keyBounds, backward bool) *keyScan {
	desc := make([]bool, len(idx.Key))
	for i, k := range idx.Key {
		desc[i] = k.Descending != backward
	}
	return &keyScan{idxMap: idxMap, bounds: bounds, desc: desc, backward: backward}
}

// next returns the next entry within the bounds, with a nil id after the last.
func (s *keyScan) next(ctx context.Context) (indexEntry, error) {
	outside := 0
	for {
		if outside%256 == 255 && ctx.Err() != nil {
			return indexEntry{}, ctx.Err()
		}
		if s.current == nil && !s.done {
			if err := s.advance(ctx); err != nil {
				return indexEntry{}, err
			}
		}
		if s.done {
			return indexEntry{gapKeys: outside}, nil
		}
		values, tags, id, err := s.current.NextEntry(ctx)
		if err != nil {
			return indexEntry{}, err
		}
		if id == nil {
			s.current = nil
			s.done = s.desc == nil
			continue
		}
		split, ok := idxpkg.SplitKeyValues(values, len(s.bounds))
		if !ok {
			// Nothing is known to be outside the bounds; the filter decides.
			return indexEntry{values: values, tags: tags, id: id, gapKeys: outside}, nil
		}
		field, next := s.bounds.outside(split)
		if field < 0 {
			return indexEntry{values: values, tags: tags, id: id, gapKeys: outside}, nil
		}
		outside++
		if err := s.skip(ctx, split, field, next); err != nil {
			return indexEntry{}, err
		}
	}
}

// advance opens the first key, or in an ordered scan the one after at.
func (s *keyScan) advance(ctx context.Context) error {
	if slices.ContainsFunc(s.bounds, func(b fieldBounds) bool { return len(b) == 0 }) {
		s.done = true
		return nil
	}
	if s.desc == nil {
		return s.seek(ctx, s.startsFrom(nil, 0, 0))
	}
	var at [][]byte
	var err error
	if !s.started {
		s.started = true
		at, err = s.place(ctx, nil, 0, s.firstInterval(0))
	} else {
		at, err = s.climb(ctx, s.at, len(s.at)-1)
	}
	if err != nil {
		return err
	}
	return s.open(ctx, at)
}

// skip moves past a key whose field is outside its bounds; next is the first
// interval above its value.
func (s *keyScan) skip(ctx context.Context, values [][]byte, field, next int) error {
	prefix := values[:field]
	if s.desc == nil {
		switch {
		case next < len(s.bounds[field]):
			return s.seek(ctx, s.startsFrom(prefix, field, next))
		case field == 0:
			s.current, s.done = nil, true
			return nil
		}
		return s.seek(ctx, append(bytes.Join(prefix, nil), 0xFF))
	}
	if s.desc[field] {
		next--
	}
	var at [][]byte
	var err error
	if next >= 0 && next < len(s.bounds[field]) {
		at, err = s.place(ctx, prefix, field, next)
	}
	if err == nil && at == nil {
		at, err = s.climb(ctx, values, field-1)
	}
	if err != nil {
		return err
	}
	return s.open(ctx, at)
}

func (s *keyScan) seek(ctx context.Context, key []byte) error {
	var err error
	s.current, err = idxpkg.NewRangeIDIter(ctx, s.idxMap, key, nil, false)
	return err
}

// startsFrom returns the least key following prefix whose field is in its
// interval or above, and each later field in its first while those before it
// can be the value their interval starts at.
func (s *keyScan) startsFrom(prefix [][]byte, field, interval int) []byte {
	key := bytes.Join(prefix, nil)
	for i := field; i < len(s.bounds); i++ {
		lo := s.bounds[i][0].lo
		if i == field {
			lo = s.bounds[i][interval].lo
		}
		if len(lo) == 0 || lo[len(lo)-1] != entryDiscriminator || i == len(s.bounds)-1 {
			return append(key, bracketSuffix(lo)...)
		}
		key = append(key, lo[:len(lo)-1]...)
	}
	return key
}

func (s *keyScan) firstInterval(field int) int {
	if s.desc[field] {
		return len(s.bounds[field]) - 1
	}
	return 0
}

// open reads the entries of the key values, ending the scan when it is nil.
func (s *keyScan) open(ctx context.Context, values [][]byte) error {
	s.at = values
	if values == nil {
		s.current, s.done = nil, true
		return nil
	}
	start := append(bytes.Join(values, nil), entryDiscriminator)
	stop := idxpkg.SkipValues(start[:len(start)-1])
	var err error
	s.current, err = idxpkg.NewRangeIDIter(ctx, s.idxMap, start, stop, s.backward)
	return err
}

// climb returns the first key after every one that begins with values up to
// field, or nil.
func (s *keyScan) climb(ctx context.Context, values [][]byte, field int) ([][]byte, error) {
	for ; field >= 0; field-- {
		past := append(bytes.Clone(values[field]), 0xFF)
		if s.desc[field] {
			past[len(past)-1] = 0x00
		}
		if at, err := s.from(ctx, values[:field], field, past); at != nil || err != nil {
			return at, err
		}
	}
	return nil, nil
}

// place returns the first key following prefix whose field is in its interval
// or after, or nil.
func (s *keyScan) place(ctx context.Context, prefix [][]byte, field, interval int) ([][]byte, error) {
	iv := s.bounds[field][interval]
	start := iv.lo
	if s.desc[field] {
		start = iv.hi
	}
	at, err := s.from(ctx, prefix, field, bracketSuffix(start))
	if at == nil || err != nil || field == len(s.bounds)-1 {
		return at, err
	}
	// mongod seeks to the starts of the later fields too, which only a key
	// holding this one's start has yet to reach.
	inclusive := byte(entryDiscriminator)
	if s.desc[field] {
		inclusive++
	}
	if n := len(start); n == 0 || start[n-1] != inclusive || !bytes.Equal(at[field], start[:n-1]) {
		return at, nil
	}
	within := at[:field+1]
	if at, err = s.place(ctx, within, field+1, s.firstInterval(field+1)); at != nil || err != nil {
		return at, err
	}
	return s.climb(ctx, within, field)
}

// from returns the first key following prefix whose field is at bound or
// after, or nil. An empty bound is open.
func (s *keyScan) from(ctx context.Context, prefix [][]byte, field int, bound []byte) ([][]byte, error) {
	desc := s.desc[field]
	if len(bound) == 0 {
		bound = []byte{0x00}
		if desc {
			bound[0] = 0xFF
		}
	}
	joined := bytes.Join(prefix, nil)
	key, ok, err := idxpkg.AdjacentKey(ctx, s.idxMap, append(bytes.Clone(joined), bound...), desc)
	if err != nil || !ok || !bytes.HasPrefix(key, joined) {
		return nil, err
	}
	encoded, _, ok := idxpkg.SplitEntry(key)
	if !ok {
		return nil, nil
	}
	values, ok := idxpkg.SplitKeyValues(encoded, len(s.bounds))
	if !ok {
		return nil, nil
	}
	for i := field + 1; i < len(values); i++ {
		if s.desc[i] != desc {
			return s.from(ctx, values[:i], i, nil)
		}
	}
	return values, nil
}
