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
	"strings"

	"github.com/dolthub/dumbodb/internal/types"
	"github.com/dolthub/dumbodb/internal/util/must"
)

// planningFilter returns filter as the planner reads it, rewritten the way
// mongod does before planning: without $comment, each $and's conditions beside
// the others, an $or of one branch replaced by that branch, and an $or of
// equalities on one field by an $in. Conditions one document cannot hold
// together, such as two $or, stay under a single $and. It matches what filter
// matches, and is filter itself when there is nothing to rewrite.
func planningFilter(filter *types.Document) *types.Document {
	if filter == nil || !hasLogicalKey(filter) {
		return filter
	}
	var c conjuncts
	c.addAll(filter)
	return c.document()
}

func hasLogicalKey(filter *types.Document) bool {
	for _, k := range filter.Keys() {
		switch k {
		case "$and", "$or", "$comment":
			return true
		}
	}
	return false
}

// conjuncts collects conditions that must all hold.
type conjuncts struct {
	keys   []string
	values []any
	pos    map[string]int
	// rest holds the conditions whose key is taken by one they do not merge
	// with.
	rest []*types.Document
}

func (c *conjuncts) addAll(filter *types.Document) {
	values := filter.Values()
	for i, k := range filter.Keys() {
		c.add(k, values[i])
	}
}

func (c *conjuncts) add(key string, value any) {
	switch key {
	case "$comment":
		return
	case "$and":
		if branches, ok := filterBranches(value); ok {
			for _, branch := range branches {
				c.addAll(branch)
			}
			return
		}
	case "$or":
		if branches, ok := flattenOrBranches(value); ok {
			for i, branch := range branches {
				branches[i] = planningFilter(branch)
			}
			switch in, isIn := equalitiesAsIn(branches); {
			case len(branches) == 1:
				c.addAll(branches[0])
				return
			case isIn:
				c.addAll(in)
				return
			}
			arr := types.MakeArray(len(branches))
			for _, branch := range branches {
				arr.Append(branch)
			}
			value = arr
		}
	}
	at, taken := c.pos[key]
	if !taken {
		if c.pos == nil {
			c.pos = make(map[string]int)
		}
		c.pos[key] = len(c.keys)
		c.keys, c.values = append(c.keys, key), append(c.values, value)
		return
	}
	if merged, ok := mergeConditions(key, c.values[at], value); ok {
		c.values[at] = merged
		return
	}
	c.rest = append(c.rest, must.NotFail(types.NewDocument(key, value)))
}

func (c *conjuncts) document() *types.Document {
	out := types.MakeDocument(len(c.keys) + 1)
	for i, k := range c.keys {
		if k != "$and" {
			out.AppendDecoded(k, c.values[i])
		} else {
			c.rest = append(c.rest, must.NotFail(types.NewDocument(k, c.values[i])))
		}
	}
	if len(c.rest) > 0 {
		arr := types.MakeArray(len(c.rest))
		for _, d := range c.rest {
			arr.Append(d)
		}
		out.AppendDecoded("$and", arr)
	}
	return out
}

// mergeConditions joins two conditions on one field into a document of the
// operators of both. ok is false when they share an operator or either is not
// made of operators that stand alone.
func mergeConditions(field string, a, b any) (merged *types.Document, ok bool) {
	if strings.HasPrefix(field, "$") {
		return nil, false
	}
	first, ok := comparisonOperators(a)
	if !ok {
		return nil, false
	}
	second, ok := comparisonOperators(b)
	if !ok {
		return nil, false
	}
	merged = types.MakeDocument(first.Len() + second.Len())
	for _, ops := range []*types.Document{first, second} {
		for _, op := range ops.Keys() {
			if merged.Has(op) {
				return nil, false
			}
			merged.Set(op, must.NotFail(ops.Get(op)))
		}
	}
	return merged, true
}

// comparisonOperators returns a field condition as a document of comparison
// operators, a literal value as its $eq.
func comparisonOperators(v any) (*types.Document, bool) {
	switch v := v.(type) {
	case types.Regex:
		return nil, false
	case *types.Document:
		if !isOperatorDoc(v) {
			// {} is a literal; a document mixing operators and fields is not
			// one mongod accepts, or a DBRef.
			if v.Len() > 0 && strings.HasPrefix(v.Keys()[0], "$") {
				return nil, false
			}
			break
		}
		for _, op := range v.Keys() {
			switch op {
			case "$eq", "$ne", "$gt", "$gte", "$lt", "$lte", "$in", "$nin", "$exists":
			default:
				return nil, false
			}
		}
		return v, true
	}
	return must.NotFail(types.NewDocument("$eq", v)), true
}

// equalitiesAsIn returns {field: {$in: values}} for branches that are each a
// literal equality on one same field.
func equalitiesAsIn(branches []*types.Document) (*types.Document, bool) {
	values := types.MakeArray(len(branches))
	for _, branch := range branches {
		if branch.Len() != 1 || branch.Keys()[0] != branches[0].Keys()[0] {
			return nil, false
		}
		v := must.NotFail(branch.Get(branch.Keys()[0]))
		if _, isDoc := v.(*types.Document); isDoc {
			return nil, false
		}
		if _, isEq := indexEqualityValue(v); !isEq {
			return nil, false
		}
		values.Append(v)
	}
	return must.NotFail(types.NewDocument(branches[0].Keys()[0], must.NotFail(types.NewDocument("$in", values)))), true
}

// filterBranches returns the documents of a logical operator's array.
func filterBranches(branches any) ([]*types.Document, bool) {
	arr, ok := branches.(*types.Array)
	if !ok || arr.Len() == 0 {
		return nil, false
	}
	docs := make([]*types.Document, arr.Len())
	for i := range docs {
		if docs[i], ok = must.NotFail(arr.Get(i)).(*types.Document); !ok {
			return nil, false
		}
	}
	return docs, true
}

// flattenOrBranches returns the documents of an $or array, with the branches
// of any branch that is itself a lone $or in its place.
func flattenOrBranches(branches any) ([]*types.Document, bool) {
	docs, ok := filterBranches(branches)
	if !ok {
		return nil, false
	}
	var flat []*types.Document
	for _, branch := range docs {
		if isLoneOr(branch) {
			nested, ok := flattenOrBranches(must.NotFail(branch.Get("$or")))
			if !ok {
				return nil, false
			}
			flat = append(flat, nested...)
			continue
		}
		flat = append(flat, branch)
	}
	return flat, true
}

// isLoneOr reports whether filter is a single $or, which mongod plans branch
// by branch, under SUBPLAN.
func isLoneOr(filter *types.Document) bool {
	return filter.Len() == 1 && filter.Keys()[0] == "$or"
}

// orClauses returns the branches of each $or that a planningFilter requires.
func orClauses(filter *types.Document) []any {
	var clauses []any
	if or, err := filter.Get("$or"); err == nil {
		clauses = append(clauses, or)
	}
	if and, err := filter.Get("$and"); err == nil {
		rest, _ := filterBranches(and)
		for _, d := range rest {
			if isLoneOr(d) {
				clauses = append(clauses, must.NotFail(d.Get("$or")))
			}
		}
	}
	return clauses
}

// exprCanFail reports whether filter has a $expr condition, at the top level
// or in a logical operator's clauses, that can raise an error for a document.
func exprCanFail(filter *types.Document) bool {
	if e, err := filter.Get("$expr"); err == nil && !neverFails(e) {
		return true
	}
	for _, op := range []string{"$and", "$or", "$nor"} {
		clauses, _ := v0(filter, op).(*types.Array)
		for i := range clauses.Len() {
			if clause, ok := must.NotFail(clauses.Get(i)).(*types.Document); ok && exprCanFail(clause) {
				return true
			}
		}
	}
	return false
}

// neverFails reports whether the aggregation expression e is made only of
// fields, constants, and operators that take values of every type.
func neverFails(e any) bool {
	switch e := e.(type) {
	case *types.Array:
		for i := range e.Len() {
			if !neverFails(must.NotFail(e.Get(i))) {
				return false
			}
		}
	case *types.Document:
		for _, k := range e.Keys() {
			switch k {
			case "$eq", "$ne", "$gt", "$gte", "$lt", "$lte", "$cmp", "$and", "$or", "$not", "$ifNull":
				if !neverFails(must.NotFail(e.Get(k))) {
					return false
				}
			case "$literal":
			default:
				return false
			}
		}
	}
	return true
}
