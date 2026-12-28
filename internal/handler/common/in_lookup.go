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
	"github.com/dolthub/dumbodb/internal/types"
	"github.com/dolthub/dumbodb/internal/util/must"
)

// inLookupMinValues is the $in length from which hashing its values beats
// comparing each.
const inLookupMinValues = 16

// inLookup finds which value of an $in or $nin a field matches without
// comparing it with each.
type inLookup struct {
	// first maps an equality key to the first value with it.
	first map[string]int
	// inOrder are the values not found by key: regular expressions, and
	// documents an $in may not hold.
	inOrder []int
	buf     []byte
}

func (fc *FilterContext) appendKey(dst []byte, v any) []byte {
	if fc.cmp == nil {
		return types.AppendEqualityKey(dst, v, nil)
	}
	return types.AppendEqualityKey(dst, v, fc.cmp.Key)
}

// inLookupFor returns the lookup for values, or nil while comparing each is
// cheaper: for a short list, or one met for the first time.
func (fc *FilterContext) inLookupFor(values *types.Array) *inLookup {
	if values.Len() < inLookupMinValues {
		return nil
	}
	l, met := fc.inLookups[values]
	if l != nil {
		return l
	}
	if fc.inLookups == nil {
		fc.inLookups = map[*types.Array]*inLookup{}
	}
	if !met {
		fc.inLookups[values] = nil
		return nil
	}
	l = &inLookup{first: make(map[string]int, values.Len())}
	for i := range values.Len() {
		v := must.NotFail(values.Get(i))
		doc, isDoc := v.(*types.Document)
		if _, isRegex := v.(types.Regex); isRegex || isDoc && checkNoOperatorUnderIn(doc, "") != nil {
			l.inOrder = append(l.inOrder, i)
			continue
		}
		l.buf = fc.appendKey(l.buf[:0], v)
		if _, dup := l.first[string(l.buf)]; !dup {
			l.first[string(l.buf)] = i
		}
	}
	fc.inLookups[values] = l
	return l
}

// matchesIn reports whether fieldValue matches a value of an $in or $nin,
// which operator names. It raises the error of a value only when none before
// it matches.
func (fc *FilterContext) matchesIn(fieldValue any, values *types.Array, operator string) (bool, error) {
	l := fc.inLookupFor(values)
	if l == nil {
		for i := range values.Len() {
			if ok, err := fc.matchesInValue(fieldValue, must.NotFail(values.Get(i)), operator); ok || err != nil {
				return ok, err
			}
		}
		return false, nil
	}
	first := values.Len()
	find := func(v any) {
		l.buf = fc.appendKey(l.buf[:0], v)
		if i, ok := l.first[string(l.buf)]; ok {
			first = min(first, i)
		}
	}
	find(fieldValue)
	if arr, ok := fieldValue.(*types.Array); ok {
		for i := range arr.Len() {
			find(must.NotFail(arr.Get(i)))
		}
	}
	for _, i := range l.inOrder {
		if i > first {
			break
		}
		if ok, err := fc.matchesInValue(fieldValue, must.NotFail(values.Get(i)), operator); ok || err != nil {
			return ok, err
		}
	}
	return first < values.Len(), nil
}

func (fc *FilterContext) matchesInValue(fieldValue, value any, operator string) (bool, error) {
	switch value := value.(type) {
	case *types.Document:
		if err := fc.checkInElement(value, operator); err != nil {
			return false, err
		}
	case types.Regex:
		return filterFieldRegex(fieldValue, value)
	}
	return equalsOrHasElement(fieldValue, value, fc.cmp), nil
}
