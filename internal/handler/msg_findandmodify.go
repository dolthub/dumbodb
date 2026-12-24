// Copyright 2021 FerretDB Inc.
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

package handler

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/FerretDB/wire"

	"github.com/dolthub/dumbodb/internal/backends"
	"github.com/dolthub/dumbodb/internal/collation"
	"github.com/dolthub/dumbodb/internal/handler/common"
	"github.com/dolthub/dumbodb/internal/handler/common/aggregations/operators"
	stageProjection "github.com/dolthub/dumbodb/internal/handler/common/aggregations/stages/projection"
	"github.com/dolthub/dumbodb/internal/handler/handlererrors"
	"github.com/dolthub/dumbodb/internal/types"
	"github.com/dolthub/dumbodb/internal/util/iterator"
	"github.com/dolthub/dumbodb/internal/util/lazyerrors"
	"github.com/dolthub/dumbodb/internal/util/must"
)

// findAndModifyResult represents information about modification made.
type findAndModifyResult struct {
	updateExisting any
	upserted       any
	value          any
	modified       int32
}

// MsgFindAndModify implements `findAndModify` command.
//
// The passed context is canceled when the client connection is closed.
func (h *Handler) MsgFindAndModify(connCtx context.Context, msg *wire.OpMsg) (*wire.OpMsg, error) {
	document, err := opMsgDocument(msg)
	if err != nil {
		return nil, lazyerrors.Error(err)
	}

	if err := rejectRetryableWriteOnStandalone(document, h.ReplSetName); err != nil {
		return nil, err
	}

	params, err := common.GetFindAndModifyParams(document, h.L)
	if err != nil {
		return nil, err
	}

	if err = enforceWritableRootish(params.DB); err != nil {
		return nil, err
	}

	if err = common.CheckArrayFilterTypes(document.Command(), params.ArrayFilters); err != nil {
		return nil, err
	}
	if params.Update != nil {
		if err = common.ValidateUpdateOperators(document.Command(), params.Update); err != nil {
			return nil, err
		}
	}
	if params.Remove && params.ArrayFilters != nil {
		return nil, handlererrors.NewCommandErrorMsgWithArgument(
			handlererrors.ErrFailedToParse, "Cannot specify arrayFilters and remove=true", document.Command(),
		)
	}
	if params.Pipeline != nil && params.ArrayFilters != nil {
		return nil, handlererrors.NewCommandErrorMsgWithArgument(
			handlererrors.ErrFailedToParse, "Cannot specify arrayFilters and a pipeline update", document.Command(),
		)
	}
	if params.HasUpdateOperators || params.Pipeline != nil {
		if err = common.ValidateArrayFilters(document.Command(), params.Update, params.Pipeline != nil, params.ArrayFilters); err != nil {
			return nil, err
		}
	}
	if params.Upsert {
		if err = common.ValidateUpsertFilter(document.Command(), params.Query); err != nil {
			return nil, err
		}
	}

	var resDoc *types.Document

	// Like mongod, reject a bad projection before writing, even when no
	// document will need it.
	var projection *types.Document
	var inclusion bool
	if params.Fields != nil {
		if projection, inclusion, err = stageProjection.ValidateFindProjection(params.Fields); err != nil {
			return nil, err
		}
	}

	res, err := h.findAndModifyDocument(connCtx, params)
	if err != nil {
		if params.MaxTimeMS != 0 && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
			return nil, handleMaxTimeMSError(err, params.MaxTimeMS, "findAndModify")
		}
		return nil, handleUpdateError(params.DB, params.Collection, "findAndModify", err)
	}

	if projection != nil {
		if doc, ok := res.value.(*types.Document); ok {
			projected, projErr := common.ProjectDocument(doc, projection, params.Query, inclusion)
			if projErr != nil {
				return nil, projErr
			}
			nullRecordIDFields(projection, projected)

			res.value = projected
		}
	}

	lastError := must.NotFail(types.NewDocument(
		"n", res.modified,
	))

	if res.updateExisting != nil {
		lastError.Set("updatedExisting", res.updateExisting)
	}

	if res.upserted != nil {
		lastError.Set("upserted", res.upserted)
	}

	resDoc = must.NotFail(types.NewDocument(
		"lastErrorObject", lastError,
		"value", res.value,
	))

	resDoc.Set("ok", float64(1))

	return documentOpMsg(
		resDoc,
	)
}

// findAndModifyDocument finds and modifies a single document.
// Upon finding a document, if `remove` flag is set that document is removed,
// otherwise it updates the document applying operators if any.
// When no document is found, a document is inserted if `upsert` flag is set.
func (h *Handler) findAndModifyDocument(ctx context.Context, params *common.FindAndModifyParams) (*findAndModifyResult, error) {
	db, err := h.b.Database(params.DB)
	if err != nil {
		if backends.ErrorCodeIs(err, backends.ErrorCodeDatabaseNameIsInvalid) {
			msg := fmt.Sprintf("Invalid namespace specified '%s.%s'", params.DB, params.Collection)
			return nil, handlererrors.NewCommandErrorMsgWithArgument(handlererrors.ErrInvalidNamespace, msg, "findAndModify")
		}

		return nil, lazyerrors.Error(err)
	}

	c, err := db.Collection(params.Collection)
	if err != nil {
		if backends.ErrorCodeIs(err, backends.ErrorCodeCollectionNameIsInvalid) {
			msg := fmt.Sprintf("Invalid collection name: %s", params.Collection)
			return nil, handlererrors.NewCommandErrorMsgWithArgument(handlererrors.ErrInvalidNamespace, msg, "findAndModify")
		}

		return nil, lazyerrors.Error(err)
	}

	cancel := func() {}
	if params.MaxTimeMS != 0 {
		ctx, cancel = context.WithTimeout(ctx, time.Duration(params.MaxTimeMS)*time.Millisecond)
	}

	// closer accumulates all things that should be closed / canceled.
	closer := iterator.NewMultiCloser(iterator.CloserFunc(cancel))
	defer closer.Close()

	params.Collation = h.effectiveCollation(ctx, db, params.Collection, params.Collation)

	cmp := collation.Parse(params.Collation).Comparator()
	operators.BindCollation(params.Query, cmp)
	operators.BindCollation(params.Pipeline, cmp)

	params.Hint = clusteredHint(params.Hint, recordedClusteredName(ctx, db, params.Collection))
	if err = checkHintType(params.Hint); err != nil {
		return nil, err
	}
	if err = validateHint(ctx, db, params.Collection, c, params.Hint, "findAndModify", params.Sort, params.Upsert); err != nil {
		return nil, err
	}

	var qp backends.QueryParams
	qp.Collated = cmp != nil
	qp.Hint = params.Hint
	if !h.DisablePushdown {
		qp.Filter = params.Query
	}
	if sortsByField := params.Sort.Len() > 0 && params.Sort.Keys()[0] != "$natural"; sortsByField && !h.DisablePushdown {
		qp.LimitHint = 1
		if backends.PushableSort(params.Sort) {
			qp.Sort = params.Sort
		} else {
			qp.SortsInMemory = true
		}
	}

	queryRes, err := c.Query(ctx, &qp)
	if err != nil {
		return nil, lazyerrors.Error(err)
	}

	closer.Add(queryRes.Iter)

	iter := common.FilterIteratorPlan(iterator.WithContext(ctx, queryRes.Iter), closer, params.Query, cmp, queryPlanMode(ctx, c, params.Query, params.Hint, queryRes))

	switch {
	case queryRes.Sorted && qp.Sort != nil:
	case params.Sort.Len() > 0:
		iter, err = common.SortIteratorWithCollation(iter, closer, params.Sort, cmp)
	default:
		// The first match is in the hinted index's order.
		iter, err = hintedFirstMatches(ctx, c, params.Hint, params.Query, params.Collation, iter, closer, cmp)
	}
	if err != nil {
		var pathErr *types.PathError
		if errors.As(err, &pathErr) && pathErr.Code() == types.ErrPathElementEmpty {
			return nil, handlererrors.NewCommandErrorMsgWithArgument(
				handlererrors.ErrPathContainsEmptyElement,
				"FieldPath field names may not be empty strings.",
				"findAndModify",
			)
		}

		return nil, handleMaxTimeMSError(err, params.MaxTimeMS, "findAndModify")
	}

	// findAndModify modifies a single document
	iter = common.LimitIterator(iter, closer, 1)

	result := &findAndModifyResult{
		value: types.Null,
	}

	if params.Remove {
		var doc *types.Document

		_, doc, err = iter.Next()
		if err != nil && !errors.Is(err, iterator.ErrIteratorDone) {
			return nil, lazyerrors.Error(err)
		}

		if doc != nil {
			if _, err = c.DeleteAll(ctx, &backends.DeleteAllParams{IDs: []any{must.NotFail(doc.Get("_id"))}}); err != nil {
				return nil, lazyerrors.Error(err)
			}
			result.modified = 1
			result.value = doc
		}

		return result, nil
	}

	var validator *types.Document
	var valLevel, valAction string
	if !params.BypassDocumentValidation {
		validator, valLevel, valAction = collectionValidator(ctx, db, params.Collection)
	}
	update := &common.Update{
		Filter:             params.Query,
		Update:             params.Update,
		Upsert:             params.Upsert,
		HasUpdateOperators: params.HasUpdateOperators,
		IsPipeline:         params.Pipeline != nil,
		Pipeline:           params.Pipeline,
		PipelineStages:     params.PipelineStages,
		ArrayFilters:       params.ArrayFilters,
		Collation:          params.Collation,
		Validator:          validator,
		ValidationLevel:    valLevel,
		ValidationAction:   valAction,
	}

	updateRes, err := common.UpdateDocument(ctx, c, "findAndModify", iter, update)
	if err != nil {
		return nil, lazyerrors.Error(err)
	}

	if updateRes.WarnAllowed > 0 {
		h.L.Warn("documents allowed despite failing validation (validationAction:warn)",
			"collection", params.Collection, "count", updateRes.WarnAllowed)
	}

	result.updateExisting = false

	if updateRes.Upserted.Doc != nil {
		doc := updateRes.Upserted.Doc
		result.modified = 1
		result.upserted = must.NotFail(doc.Get("_id"))

		if params.ReturnNewDocument {
			result.value = doc
		}
	} else if updateRes.Matched.Count > 0 {
		result.modified = 1
		result.updateExisting = true

		result.value = updateRes.Matched.Doc
		if params.ReturnNewDocument && updateRes.Modified.Doc != nil {
			result.value = updateRes.Modified.Doc
		}
	}

	return result, nil
}

// handleUpdateError coverts backend/validation error returned from update operation
// into CommandError or WriteError based on the command.
func handleUpdateError(db, coll, command string, err error) error {
	var be *backends.Error
	var ve *types.ValidationError

	if errors.As(err, &be) && be.Code() == backends.ErrorCodeInsertDuplicateID {
		err = common.NewUpdateError(
			handlererrors.ErrDuplicateKeyInsert,
			fmt.Sprintf(`E11000 duplicate key error collection: %s.%s`, db, coll),
			command,
		)
	} else if errors.As(err, &ve) {
		err = validationErrToUpdateErr(command, ve)
	}

	return err
}

// validationErrToUpdateErr converts validation error into CommandError or WriteError based on the command.
func validationErrToUpdateErr(command string, ve *types.ValidationError) error {
	var code handlererrors.ErrorCode

	switch ve.Code() {
	case types.ErrValidation, types.ErrIDNotFound:
		code = handlererrors.ErrBadValue
	case types.ErrWrongIDType:
		code = handlererrors.ErrInvalidID
	case types.ErrDollarPrefixedID:
		code = handlererrors.ErrDollarPrefixedFieldName
	default:
		panic(fmt.Sprintf("unknown error code: %v", ve.Code()))
	}

	return common.NewUpdateError(code, ve.Error(), command)
}

// nullRecordIDFields sets each top-level field projection gives as
// {$meta: "recordId"} to null in doc: findAndModify has no RecordId to report,
// and mongod returns null for it.
func nullRecordIDFields(projection, doc *types.Document) {
	for _, k := range projection.Keys() {
		meta, ok := must.NotFail(projection.Get(k)).(*types.Document)
		if !ok || meta.Len() != 1 || !meta.Has("$meta") || must.NotFail(meta.Get("$meta")) != "recordId" {
			continue
		}
		if !doc.Has(k) && !strings.Contains(k, ".") {
			doc.Set(k, types.Null)
		}
	}
}
