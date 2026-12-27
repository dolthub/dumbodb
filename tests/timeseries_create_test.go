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

package tests

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

func TestTimeSeriesCreate_RejectsUnknownTimeSeriesFields(t *testing.T) {
	t.Parallel()

	env := startDumboDB(t)
	ctx := context.Background()
	coll := env.Collection(t)

	err := coll.Database().RunCommand(ctx, bson.D{
		{Key: "create", Value: coll.Name()},
		{Key: "timeseries", Value: bson.D{
			{Key: "timeField", Value: "t"},
			{Key: "bogus", Value: 1},
		}},
	}).Err()

	require.Error(t, err)
	cmdErr, ok := err.(mongo.CommandError)
	require.True(t, ok, "expected mongo.CommandError, got %T: %v", err, err)
	assert.EqualValues(t, 40415, cmdErr.Code, "expected IDLUnknownField (40415), got %d: %s", cmdErr.Code, cmdErr.Message)
	assert.Contains(t, cmdErr.Message, "BSON field 'create.timeseries.bogus' is an unknown field.")
}

func TestTimeSeriesCreate_RejectsInvalidMetaField(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		meta string
	}{
		{name: "same as timeField", meta: "t"},
		{name: "_id", meta: "_id"},
		{name: "dotted path", meta: "m.n"},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			env := startDumboDB(t)
			ctx := context.Background()
			coll := env.Collection(t)

			err := coll.Database().RunCommand(ctx, bson.D{
				{Key: "create", Value: coll.Name()},
				{Key: "timeseries", Value: bson.D{
					{Key: "timeField", Value: "t"},
					{Key: "metaField", Value: tc.meta},
				}},
			}).Err()

			require.Error(t, err)
			cmdErr, ok := err.(mongo.CommandError)
			require.True(t, ok, "expected mongo.CommandError, got %T: %v", err, err)
			assert.EqualValues(t, 72, cmdErr.Code, "expected InvalidOptions (72), got %d: %s", cmdErr.Code, cmdErr.Message)
		})
	}
}
