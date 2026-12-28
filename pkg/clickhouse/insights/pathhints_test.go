package insights

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPathHintPropagation(t *testing.T) {
	t.Run("dotted Nested column sessions.id and table-qualified r.sessions.id", func(t *testing.T) {
		tr, err := Transpile("SELECT sessions.id, r.sessions.id, sessions.id[1] FROM runs AS r", testAccountID, testEnvID)
		require.NoError(t, err)
		require.Len(t, tr.ColumnPathHints, 3)
		require.Equal(t, []PathHint{hint(HintSession, wc)}, tr.ColumnPathHints[0])
		require.Equal(t, []PathHint{hint(HintSession, wc)}, tr.ColumnPathHints[1])
		require.Equal(t, rootHint(HintSession), tr.ColumnPathHints[2])
	})

	t.Run("map and array indexing into attributes, event_ids, defer_parent_run_ids, inputs", func(t *testing.T) {
		tr, err := Transpile(`
			SELECT
				attributes['_inngest.run.id'],
				attributes['_inngest.defer.parent_run_ids'],
				event_ids[1],
				defer_parent_run_ids[1],
				inputs[1]
			FROM runs
		`, testAccountID, testEnvID)
		require.NoError(t, err)
		require.Len(t, tr.ColumnPathHints, 5)
		require.Equal(t, rootHint(HintRunID), tr.ColumnPathHints[0])
		require.Equal(t, []PathHint{hint(HintRunID, wc)}, tr.ColumnPathHints[1])
		require.Equal(t, rootHint(HintEventID), tr.ColumnPathHints[2])
		require.Equal(t, rootHint(HintRunID), tr.ColumnPathHints[3])
		// inputs[1] strips leading wc so nested event hints remain addressable.
		require.Equal(t, HintEventID, lookupPathIn(tr.ColumnPathHints[4], []PathSegment{seg("id")}))
		require.Equal(t, HintRunID, lookupPathIn(tr.ColumnPathHints[4], []PathSegment{seg("data"), seg("_inngest"), seg("parent_run_id")}))
	})

	t.Run("ClickHouse JSONExtract and JSON_VALUE path projection", func(t *testing.T) {
		tr, err := Transpile(`
			SELECT
				JSONExtractString(data, '_inngest', 'parent_run_id'),
				JSONExtractString(data, '_inngest', 'fn_slug'),
				JSON_VALUE(data, '$._inngest.parent_app_name')
			FROM events
		`, testAccountID, testEnvID)
		require.NoError(t, err)
		require.Len(t, tr.ColumnPathHints, 3)
		require.Equal(t, rootHint(HintRunID), tr.ColumnPathHints[0])
		require.Equal(t, rootHint(HintFunctionID), tr.ColumnPathHints[1])
		require.Equal(t, rootHint(HintAppID), tr.ColumnPathHints[2])

		tr2, err := Transpile(`
			SELECT
				JSONExtractString(inputs[1], 'id'),
				JSONExtractString(inputs[1], 'data', '_inngest', 'parent_run_id'),
				JSONExtract(attributes['_inngest.event.ids'], 'Array(String)')
			FROM runs
		`, testAccountID, testEnvID)
		require.NoError(t, err)
		require.Len(t, tr2.ColumnPathHints, 3)
		require.Equal(t, rootHint(HintEventID), tr2.ColumnPathHints[0])
		require.Equal(t, rootHint(HintRunID), tr2.ColumnPathHints[1])
		require.Equal(t, []PathHint{hint(HintEventID, wc)}, tr2.ColumnPathHints[2])
	})

	t.Run("ARRAY JOIN unwraps element hints for aliased and unaliased columns", func(t *testing.T) {
		tr, err := Transpile(`
			SELECT
				id,
				eid,
				sid,
				JSONExtractString(inp, 'data', '_inngest', 'parent_run_id') AS parent_run
			FROM runs
			ARRAY JOIN event_ids AS eid, sessions.id AS sid, inputs AS inp
		`, testAccountID, testEnvID)
		require.NoError(t, err)
		require.Len(t, tr.ColumnPathHints, 4)
		require.Equal(t, rootHint(HintRunID), tr.ColumnPathHints[0])
		require.Equal(t, rootHint(HintEventID), tr.ColumnPathHints[1])
		require.Equal(t, rootHint(HintSession), tr.ColumnPathHints[2])
		require.Equal(t, rootHint(HintRunID), tr.ColumnPathHints[3])
	})

	t.Run("aggregates, combinators, casts, and array functions", func(t *testing.T) {
		tr, err := Transpile(`
			SELECT
				groupArray(id),
				groupUniqArrayIf(app_id, status = 'Failed'),
				arrayJoin(event_ids),
				arrayDistinct(event_ids),
				any(function_slug),
				argMax(id, queued_at),
				toString(app_id),
				CAST(app_id AS String),
				app_id::String,
				coalesce(defer_parent_fn_slug, function_slug),
				if(status = 'Failed', id, NULL)
			FROM runs
		`, testAccountID, testEnvID)
		require.NoError(t, err)
		require.Len(t, tr.ColumnPathHints, 11)
		require.Equal(t, []PathHint{hint(HintRunID, wc)}, tr.ColumnPathHints[0])
		require.Equal(t, []PathHint{hint(HintAppID, wc)}, tr.ColumnPathHints[1])
		require.Equal(t, rootHint(HintEventID), tr.ColumnPathHints[2])
		require.Equal(t, []PathHint{hint(HintEventID, wc)}, tr.ColumnPathHints[3])
		require.Equal(t, rootHint(HintFunctionID), tr.ColumnPathHints[4])
		require.Equal(t, rootHint(HintRunID), tr.ColumnPathHints[5])
		require.Equal(t, rootHint(HintAppID), tr.ColumnPathHints[6])
		require.Equal(t, rootHint(HintAppID), tr.ColumnPathHints[7])
		require.Equal(t, rootHint(HintAppID), tr.ColumnPathHints[8])
		require.Equal(t, rootHint(HintFunctionID), tr.ColumnPathHints[9])
		require.Equal(t, rootHint(HintRunID), tr.ColumnPathHints[10])
	})

	t.Run("CTEs and FROM subqueries propagate column path hints", func(t *testing.T) {
		tr, err := Transpile(`
			WITH failed (run_ref, app_ref, evts) AS (
				SELECT id, app_id, event_ids FROM runs WHERE status = 'Failed'
			)
			SELECT run_ref, groupArray(app_ref), arrayJoin(evts) FROM failed
		`, testAccountID, testEnvID)
		require.NoError(t, err)
		require.Len(t, tr.ColumnPathHints, 3)
		require.Equal(t, rootHint(HintRunID), tr.ColumnPathHints[0])
		require.Equal(t, []PathHint{hint(HintAppID, wc)}, tr.ColumnPathHints[1])
		require.Equal(t, rootHint(HintEventID), tr.ColumnPathHints[2])

		trSub, err := Transpile(`
			SELECT sub.rid, sub.eid
			FROM (SELECT id AS rid, event_ids[1] AS eid FROM runs) AS sub
		`, testAccountID, testEnvID)
		require.NoError(t, err)
		require.Len(t, trSub.ColumnPathHints, 2)
		require.Equal(t, rootHint(HintRunID), trSub.ColumnPathHints[0])
		require.Equal(t, rootHint(HintEventID), trSub.ColumnPathHints[1])
	})

	t.Run("star EXCEPT and REPLACE keep positional hint alignment", func(t *testing.T) {
		tr, err := Transpile(`
			SELECT * EXCEPT (output, error) REPLACE (toString(app_id) AS app_id)
			FROM runs
		`, testAccountID, testEnvID)
		require.NoError(t, err)
		// runs has 22 columns; dropping output & error leaves 20.
		require.Len(t, tr.ColumnPathHints, 20)
		require.Equal(t, rootHint(HintRunID), tr.ColumnPathHints[0])      // id
		require.Equal(t, rootHint(HintAppID), tr.ColumnPathHints[1])      // app_id (replaced)
		require.Equal(t, rootHint(HintFunctionID), tr.ColumnPathHints[2]) // function_id
		require.Equal(t, []PathHint{hint(HintSession, wc)}, tr.ColumnPathHints[19]) // sessions.id
	})

	t.Run("UNION reconciles matching hints and clears mismatches", func(t *testing.T) {
		tr, err := Transpile(`
			SELECT id, app_id, status FROM runs
			UNION ALL
			SELECT run_id, app_id, name FROM steps
		`, testAccountID, testEnvID)
		require.NoError(t, err)
		require.Len(t, tr.ColumnPathHints, 3)
		require.Equal(t, rootHint(HintRunID), tr.ColumnPathHints[0])
		require.Equal(t, rootHint(HintAppID), tr.ColumnPathHints[1])
		require.Nil(t, tr.ColumnPathHints[2])

		trMismatch, err := Transpile(`
			SELECT id FROM runs
			UNION ALL
			SELECT id FROM events
		`, testAccountID, testEnvID)
		require.NoError(t, err)
		require.Len(t, trMismatch.ColumnPathHints, 1)
		require.Nil(t, trMismatch.ColumnPathHints[0], "HintRunID vs HintEventID mismatch must clear to HintNone")
	})

	t.Run("declared JSON column types preserved on projection and CTE", func(t *testing.T) {
		tr, err := Transpile(`SELECT id, output, error, status FROM runs`, testAccountID, testEnvID)
		require.NoError(t, err)
		require.Equal(t, []ColumnType{ColumnTypeString, ColumnTypeJSON, ColumnTypeJSON, ColumnTypeString}, tr.ColumnTypes)

		trEvt, err := Transpile(`SELECT data, name FROM events`, testAccountID, testEnvID)
		require.NoError(t, err)
		require.Equal(t, []ColumnType{ColumnTypeJSON, ColumnTypeString}, trEvt.ColumnTypes)

		trCTE, err := Transpile(`WITH e AS (SELECT data FROM events) SELECT data FROM e`, testAccountID, testEnvID)
		require.NoError(t, err)
		require.Equal(t, []ColumnType{ColumnTypeJSON}, trCTE.ColumnTypes)
	})

	t.Run("sessions, sessions.key, ARRAY JOIN sessions AS session, and _inngest.event.sessions hints", func(t *testing.T) {
		tr, err := Transpile(`
			SELECT sessions, sessions.key, sessions.id, attributes['_inngest.event.sessions']
			FROM runs
		`, testAccountID, testEnvID)
		require.NoError(t, err)
		require.Len(t, tr.ColumnPathHints, 4)
		require.Equal(t, []PathHint{hint(HintSession, wc)}, tr.ColumnPathHints[0])
		require.Equal(t, []PathHint{hint(HintSession, wc)}, tr.ColumnPathHints[1])
		require.Equal(t, []PathHint{hint(HintSession, wc)}, tr.ColumnPathHints[2])
		require.Equal(t, []PathHint{hint(HintSession, wc)}, tr.ColumnPathHints[3])

		trAJ, err := Transpile(`
			SELECT session, session.key, session.id
			FROM runs
			ARRAY JOIN sessions AS session
		`, testAccountID, testEnvID)
		require.NoError(t, err)
		require.Len(t, trAJ.ColumnPathHints, 3)
		require.Equal(t, rootHint(HintSession), trAJ.ColumnPathHints[0])
		require.Equal(t, rootHint(HintSession), trAJ.ColumnPathHints[1])
		require.Equal(t, rootHint(HintSession), trAJ.ColumnPathHints[2])
	})

	t.Run("case-distinct and duplicate aliases keep independent positional metadata", func(t *testing.T) {
		tr, err := Transpile(`SELECT data AS payload, name AS Payload FROM events`, testAccountID, testEnvID)
		require.NoError(t, err)
		require.Equal(t, []ColumnType{ColumnTypeJSON, ColumnTypeString}, tr.ColumnTypes)
		require.Equal(t, []jsonDecodeKind{jsonDecodeValue, jsonDecodeNone}, tr.columnDecoders)
		require.Equal(t, eventDataHints, tr.ColumnPathHints[0])
		require.Empty(t, tr.ColumnPathHints[1])

		// CTE exposing both `payload` and `Payload` preserves case-distinct lookup.
		trCTE, err := Transpile(`WITH e AS (SELECT data AS payload, name AS Payload FROM events) SELECT payload, Payload FROM e`, testAccountID, testEnvID)
		require.NoError(t, err)
		require.Equal(t, []ColumnType{ColumnTypeJSON, ColumnTypeString}, trCTE.ColumnTypes)
		require.Equal(t, []jsonDecodeKind{jsonDecodeValue, jsonDecodeNone}, trCTE.columnDecoders)
		require.Equal(t, eventDataHints, trCTE.ColumnPathHints[0])
		require.Empty(t, trCTE.ColumnPathHints[1])

		// Exact duplicate aliases still retain per-position metadata.
		trDup, err := Transpile(`SELECT data AS x, name AS x FROM events`, testAccountID, testEnvID)
		require.NoError(t, err)
		require.Equal(t, []ColumnType{ColumnTypeJSON, ColumnTypeString}, trDup.ColumnTypes)
		require.Equal(t, []jsonDecodeKind{jsonDecodeValue, jsonDecodeNone}, trDup.columnDecoders)
	})

	t.Run("COLUMNS(...) expands against table columns so subsequent decoders align", func(t *testing.T) {
		tr, err := Transpile(`SELECT COLUMNS('^(app_id|function_id)$'), output FROM runs`, testAccountID, testEnvID)
		require.NoError(t, err)
		require.Len(t, tr.ColumnTypes, 3)
		require.Equal(t, []ColumnType{ColumnTypeString, ColumnTypeString, ColumnTypeJSON}, tr.ColumnTypes)
		require.Equal(t, []jsonDecodeKind{jsonDecodeNone, jsonDecodeNone, jsonDecodeValue}, tr.columnDecoders)
		require.Equal(t, rootHint(HintAppID), tr.ColumnPathHints[0])
		require.Equal(t, rootHint(HintFunctionID), tr.ColumnPathHints[1])

		trList, err := Transpile(`SELECT COLUMNS(app_id, function_id), output FROM runs`, testAccountID, testEnvID)
		require.NoError(t, err)
		require.Equal(t, []jsonDecodeKind{jsonDecodeNone, jsonDecodeNone, jsonDecodeValue}, trList.columnDecoders)

		// Dynamic-width untuple() is disallowed so it cannot shift positional metadata.
		_, err = Transpile(`SELECT untuple((1, 2)), output FROM runs`, testAccountID, testEnvID)
		require.Error(t, err)
	})

	t.Run("SELECT * with ARRAY JOIN inputs disables wildcard fast path and decodes unnested JSON string", func(t *testing.T) {
		tr, err := Transpile(`SELECT * FROM runs ARRAY JOIN inputs`, testAccountID, testEnvID)
		require.NoError(t, err)
		require.Empty(t, tr.wildcardTable)
		runsTbl := logicalTables[TableRuns]
		inputsIdx := slices.Index(runsTbl.columnOrder, "inputs")
		require.GreaterOrEqual(t, inputsIdx, 0)
		require.Equal(t, ColumnTypeJSON, tr.ColumnTypes[inputsIdx])
		require.Equal(t, jsonDecodeValue, tr.columnDecoders[inputsIdx])
		require.Equal(t, projectPathHints(runInputsHints, []PathSegment{wc}), tr.ColumnPathHints[inputsIdx])
	})
}

func TestTranspileBudgets(t *testing.T) {
	t.Run("rejects query exceeding maxQueryBytes", func(t *testing.T) {
		huge := "SELECT '" + strings.Repeat("a", maxQueryBytes+1) + "' FROM runs"
		_, err := Transpile(huge, testAccountID, testEnvID)
		var ve *ValidationError
		require.ErrorAs(t, err, &ve)
		require.Equal(t, "query-too-large", ve.Code)
	})

	t.Run("rejects query exceeding maxQueryTokens", func(t *testing.T) {
		// > 4096 tokens while staying well below 64 KiB.
		exprs := strings.Repeat("1+", maxQueryTokens/2+10) + "1"
		_, err := Transpile("SELECT "+exprs+" FROM runs", testAccountID, testEnvID)
		var ve *ValidationError
		require.ErrorAs(t, err, &ve)
		require.Equal(t, "query-too-complex", ve.Code)
	})

	t.Run("rejects query exceeding maxNestingDepth", func(t *testing.T) {
		nested := strings.Repeat("(", maxNestingDepth+2) + "1" + strings.Repeat(")", maxNestingDepth+2)
		_, err := Transpile("SELECT "+nested+" FROM runs", testAccountID, testEnvID)
		var ve *ValidationError
		require.ErrorAs(t, err, &ve)
		require.Equal(t, "query-too-complex", ve.Code)
	})
}
