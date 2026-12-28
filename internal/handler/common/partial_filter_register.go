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
	"errors"

	"github.com/dolthub/dumbodb/internal/backends"
	"github.com/dolthub/dumbodb/internal/collation"
	"github.com/dolthub/dumbodb/internal/handler/handlererrors"
	"github.com/dolthub/dumbodb/internal/types"
)

// PlanTrialErrorPrefix begins the message of an error a trial of plans raises.
const PlanTrialErrorPrefix = "error while multiplanner was selecting best plan :: caused by :: "

// init wires FilterDocumentColl as the global partial-index filter matcher (so
// the backend can rebuild IndexInfo.MatchesPartialFilter closures after loading
// indexes from disk) and FilterDocument as the global document-validator
// matcher (so the backend can enforce validators during a merge), without
// importing handler/common.
func init() {
	backends.RegisterPartialFilterMatcher(FilterDocumentColl)
	backends.RegisterFilterCanonicalizer(canonicalFilterCopy)
	backends.RegisterPartialFilterCompiler(compilePartialFilter)
	backends.RegisterValidatorMatcher(FilterDocument)
	backends.RegisterPlanMatchers(planMatchers{})
}

// planMatchers implements backends.PlanMatchers.
type planMatchers struct{}

func (planMatchers) CollectionScan(filter *types.Document) backends.DocumentMatcher {
	return newPlanMatcher(filter, PlanCollectionScan)
}

func (planMatchers) IndexScan(filter *types.Document) backends.DocumentMatcher {
	return newPlanMatcher(filter, PlanIndexScan)
}

func (planMatchers) WholeIndexScan(filter *types.Document, field string) (backends.DocumentMatcher, bool) {
	if !ConstrainsField(filter, field) {
		return nil, false
	}
	return newPlanMatcher(filter, PlanIndexScanOn(field)), true
}

func newPlanMatcher(filter *types.Document, plan PlanMode) backends.DocumentMatcher {
	fc := NewFilterContext(nil, plan)
	return func(doc *types.Document) (bool, error) {
		ok, err := fc.Match(doc, filter)
		var cmdErr *handlererrors.CommandError
		if errors.As(err, &cmdErr) {
			err = cmdErr.WithMessage(PlanTrialErrorPrefix + cmdErr.Err().Error())
		}
		return ok, err
	}
}

func canonicalFilterCopy(filter *types.Document) *types.Document {
	canonical := filter.DeepCopy()
	CanonicalizeFilter(canonical)
	return canonical
}

// compilePartialFilter returns the membership predicate of partial filter
// pfe. A document being written may not have its keys sorted yet, so when pfe
// compares embedded documents the document is matched in sorted-key form,
// as it is stored: all but an _id, which keeps its field order.
func compilePartialFilter(pfe *types.Document, cmp *collation.Comparator) func(doc *types.Document) (bool, error) {
	canonical := canonicalFilterCopy(pfe)
	sortDoc := backends.FilterComparesDocuments(canonical)
	return func(doc *types.Document) (bool, error) {
		if sortDoc {
			doc = sortedKeysExceptID(doc)
		}
		return FilterDocumentColl(doc, canonical, cmp)
	}
}

func sortedKeysExceptID(doc *types.Document) *types.Document {
	sorted := sortedKeys(doc).(*types.Document)
	if id, err := doc.Get("_id"); err == nil {
		sorted.Set("_id", id)
	}
	return sorted
}
