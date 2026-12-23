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
	"sync/atomic"

	"github.com/dolthub/dumbodb/internal/backends"
)

// queryExecutorCounters totals the index keys and documents read to answer
// queries, reported by serverStatus as metrics.queryExecutor.scanned and
// scannedObjects.
var queryExecutorCounters struct {
	keys atomic.Int64
	docs atomic.Int64
}

func init() {
	backends.RegisterServerExaminedCounter(func(keys, docs int) {
		queryExecutorCounters.keys.Add(int64(keys))
		queryExecutorCounters.docs.Add(int64(docs))
	})
}

// countKeysExamined counts n index keys read, server-wide and for ctx's
// operation.
func countKeysExamined(ctx context.Context, n int) {
	if backends.IsUncountedReads(ctx) {
		return
	}
	queryExecutorCounters.keys.Add(int64(n))
	backends.AddKeysExamined(ctx, n)
}

// countDocsExamined counts n documents read, server-wide and for ctx's
// operation.
func countDocsExamined(ctx context.Context, n int) {
	if backends.IsUncountedReads(ctx) {
		return
	}
	queryExecutorCounters.docs.Add(int64(n))
	backends.AddDocsExamined(ctx, n)
}

// examinedCounter is countKeysExamined and countDocsExamined for an iterator
// that counts every item: it resolves the operation's counts from the context
// on first use. Its zero value is ready to use.
type examinedCounter struct {
	op        *backends.ExaminedCounts
	resolved  bool
	uncounted bool
}

func (c *examinedCounter) resolve(ctx context.Context) *backends.ExaminedCounts {
	if !c.resolved {
		c.op, c.uncounted, c.resolved = backends.ExaminedCountsFrom(ctx), backends.IsUncountedReads(ctx), true
	}
	return c.op
}

func (c *examinedCounter) keys(ctx context.Context, n int) {
	if op := c.resolve(ctx); !c.uncounted {
		queryExecutorCounters.keys.Add(int64(n))
		op.AddKeys(n)
	}
}

func (c *examinedCounter) docs(ctx context.Context, n int) {
	if op := c.resolve(ctx); !c.uncounted {
		queryExecutorCounters.docs.Add(int64(n))
		op.AddDocs(n)
	}
}

// entries counts n index entries the scan returned.
func (c *examinedCounter) entries(ctx context.Context, n int) {
	if op := c.resolve(ctx); !c.uncounted {
		op.AddEntries(n)
	}
}

// branchKeys counts keys read and entries returned by the branch'th scan under
// an OR or SORT_MERGE stage.
func (c *examinedCounter) branchKeys(ctx context.Context, branch int, keys, returned int64) {
	if op := c.resolve(ctx); !c.uncounted {
		op.AddBranchKeys(branch, keys, returned)
	}
}

// branchDocs counts documents the branch'th scan under an OR fetched and those
// matching its filter.
func (c *examinedCounter) branchDocs(ctx context.Context, branch int, docs, matched int64) {
	if op := c.resolve(ctx); !c.uncounted {
		op.AddBranchDocs(branch, docs, matched)
	}
}

// recordKeyCache resolves backends.WantsRecordKeys once for a read.
type recordKeyCache struct {
	state int8 // 0 unresolved, 1 no, 2 yes
}

func (c *recordKeyCache) wanted(ctx context.Context) bool {
	if c.state == 0 {
		c.state = 1
		if backends.WantsRecordKeys(ctx) {
			c.state = 2
		}
	}
	return c.state == 2
}
