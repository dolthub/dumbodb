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
	"slices"
	"strings"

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
	for _, x := range b {
		for _, y := range other {
			iv := x
			if bytes.Compare(y.lo, iv.lo) > 0 {
				iv.lo = y.lo
			}
			if len(iv.hi) == 0 || len(y.hi) > 0 && bytes.Compare(y.hi, iv.hi) < 0 {
				iv.hi = y.hi
			}
			if len(iv.hi) == 0 || bytes.Compare(iv.lo, iv.hi) < 0 {
				out = append(out, iv)
			}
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
	for i, iv := range b {
		if bytes.Compare(probe, iv.lo) < 0 {
			return i, false
		}
		if len(iv.hi) == 0 || bytes.Compare(probe, iv.hi) < 0 {
			return i, true
		}
	}
	return len(b), false
}

// keyBounds bounds every field of a compound index. A scan by them skips the
// keys between, as mongod's IXSCAN does, where a range of whole keys can bound
// no field after the first that is not one value.
type keyBounds []fieldBounds

// chooseKeyBounds returns the bounds filter gives each field of idx, or nil
// when they are not known to hold every match.
func chooseKeyBounds(idx backends.IndexInfo, filter *types.Document) keyBounds {
	if indexCollated(idx) {
		return nil
	}
	bounds := make(keyBounds, len(idx.Key))
	for i, k := range idx.Key {
		bounds[i] = allValues
		v, err := filter.Get(k.Field)
		if err != nil || isGeoKey(k) || k.Hashed || k.Text || i > 0 && sharesMultikeyPrefix(idx, i) {
			continue
		}
		bounds[i] = keyField{name: k.Field, multikey: idx.KeyMultikey(i), sparse: idx.Sparse}.condition(v)
	}
	return bounds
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
}

// condition returns bounds holding every value a document matching f: v has in
// the index. On a multikey field they are those of one operator, as different
// elements can meet each.
func (f keyField) condition(v any) fieldBounds {
	if inner, ok := elemMatchOperators(v); ok {
		v, f.multikey = inner, false
	}
	ops, isDoc := v.(*types.Document)
	if !isDoc || !isOperatorDoc(ops) {
		b, _ := f.operator("$eq", v)
		return b
	}
	if ops.Has("$regex") {
		if ranges, ok := regexPrefixRanges(ops); ok {
			return rangeBounds(ranges)
		}
		return allValues
	}
	if f.multikey {
		for _, op := range multikeyOperators {
			if v, err := ops.Get(op); err == nil {
				b, _ := f.operator(op, v)
				return b
			}
		}
		return allValues
	}
	bounds := allValues
	for _, op := range ops.Keys() {
		b, _ := f.operator(op, must.NotFail(ops.Get(op)))
		bounds = bounds.intersect(b)
	}
	return bounds
}

// multikeyOperators are the operators mongod bounds a multikey field by, the
// one it prefers first.
var multikeyOperators = []string{"$lte", "$lt", "$eq", "$gt", "$gte", "$mod", "$exists", "$in", "$not", "$ne", "$nin", "$type"}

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
			return allValues, false
		case *types.Array:
			if isEmptyArrayEquality(v) {
				return rangeBounds(emptyArrayRanges()), false
			}
			// Its first element's key, or its own as an element of an array.
			first, _ := f.operator("$eq", must.NotFail(v.Get(0)))
			return unionBounds(append(slices.Clone(first), pointInterval(v))), false
		case *types.Document:
			return fieldBounds{pointInterval(v)}, false
		}
		return fieldBounds{pointInterval(v)}, true

	case "$gt", "$gte", "$lt", "$lte":
		if isNull(v) && strings.HasSuffix(op, "e") {
			return f.operator("$eq", v)
		}
		if isNaN(v) {
			return allValues, false
		}
		if d, ok := v.(types.Decimal128); ok {
			return decimalBounds(op, d), false
		}
		if isMinMaxKey(v) {
			if lo, hi, ok := minMaxKeyBounds(must.NotFail(types.NewDocument(op, v))); ok {
				return fieldBounds{{lo: lo, hi: hi}}, false
			}
			return allValues, false
		}
		if doc, ok := v.(*types.Document); ok {
			// Every document, as a superset of those doc's order selects.
			class := idxpkg.EncodeValue(doc)[0]
			return fieldBounds{{lo: []byte{class}, hi: []byte{class + 1}}}, false
		}
		lo, hi, ok := indexBoundsForFilterValue(must.NotFail(types.NewDocument(op, v)))
		if !ok {
			return allValues, false
		}
		return fieldBounds{{lo: lo, hi: hi}}, true

	case "$in":
		values, ok := v.(*types.Array)
		if !ok {
			return allValues, false
		}
		exact = true
		for i := range values.Len() {
			vb, vexact := f.operator("$eq", must.NotFail(values.Get(i)))
			b, exact = append(b, vb...), exact && vexact
		}
		return unionBounds(b), exact

	case "$ne", "$nin":
		values := must.NotFail(types.NewArray(v))
		if op == "$nin" {
			var ok bool
			if values, ok = v.(*types.Array); !ok {
				return allValues, false
			}
		}
		b = allValues
		for i := range values.Len() {
			value := must.NotFail(values.Get(i))
			switch value.(type) {
			case *types.Array, types.Regex:
				return allValues, false
			}
			if isNullEquality(value) && !f.multikey && !strings.Contains(f.name, ".") {
				// null does not equal a stored undefined.
				b = b.intersect(fieldBounds{pointInterval(types.Null)}.complement())
				continue
			}
			if eq, ok := f.operator("$eq", value); ok {
				b = b.intersect(eq.complement())
			}
		}
		return b, false

	case "$not":
		ops, ok := v.(*types.Document)
		if !ok || !isOperatorDoc(ops) || ops.Len() != 1 {
			return allValues, false
		}
		if b, ok := f.operator(ops.Keys()[0], must.NotFail(ops.Get(ops.Keys()[0]))); ok {
			return b.complement(), false
		}

	case "$exists":
		if !existsTruthy(v) {
			return f.operator("$eq", types.Null)
		}

	case "$mod":
		return numericBounds(), false

	case "$type":
		if isNumericType(v) {
			return numericBounds(), false
		}
		if (v == "null" || v == int32(10)) && f.holdsNull() {
			return fieldBounds{pointInterval(types.Null)}, false
		}
		if v == "string" || v == int32(2) {
			lo, hi, _ := idxpkg.BracketRange("")
			return fieldBounds{{lo: lo, hi: hi}}, false
		}
	}
	return allValues, false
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

// decimalBounds returns the numbers {op: d} matches, with d itself.
func decimalBounds(op string, d types.Decimal128) fieldBounds {
	b := numericBounds()
	if op == "$gt" || op == "$gte" {
		b[0].lo = idxpkg.LowerBoundInclusive(d)
	} else {
		b[0].hi = idxpkg.UpperBoundInclusive(d)
	}
	return b
}

func isNumericType(v any) bool {
	switch v {
	case "number", "int", "long", "double", "decimal", int32(1), int32(16), int32(18), int32(19):
		return true
	}
	return false
}

func isNaN(v any) bool {
	f, ok := v.(float64)
	return ok && math.IsNaN(f)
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
