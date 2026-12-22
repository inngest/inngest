import {
  Fragment,
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  type KeyboardEvent,
} from 'react';
import { Alert } from '@inngest/components/Alert';
import { Button } from '@inngest/components/Button';
import { Pill, PillContent } from '@inngest/components/Pill';
import { Resizable } from '@inngest/components/Resizable/Resizable';
import {
  SQLEditor,
  type SQLEditorInstance,
  type SQLEditorMarkerData,
} from '@inngest/components/SQLEditor/SQLEditor';
import type { SQLCompletionConfig } from '@inngest/components/SQLEditor/types';
import {
  usePathCreator,
  type PathCreator,
} from '@inngest/components/SharedContext/usePathCreator';
import { LinkCell, Table, TextCell, TimeCell } from '@inngest/components/Table';
import {
  RiCodeBlock,
  RiFileCopyLine,
  RiPlayLine,
  RiStopLine,
} from '@remixicon/react';
import { isValidDate } from '@inngest/components/utils/date';
import type { Monaco } from '@monaco-editor/react';
import type { ColumnDef } from '@tanstack/react-table';
import { toast } from 'sonner';
import { clickhouse, duckdb } from 'sql-formatter';

import {
  InsightsColumnHint,
  InsightsColumnType,
  InsightsDiagnosticSeverity,
  useGetFunctionsQuery,
  useLazyExecuteInsightsQueryQuery,
  type ExecuteInsightsQueryQuery,
} from '@/store/generated';
import type { CellDetailData } from './CellDetail';
import { NoResultsState, QueryEmptyState } from './EmptyStates';
import { badgeHintHref, idHintHref } from './hintLinks';
import {
  getInsightsSchema,
  useInsightsBackend,
  type InsightsBackend,
} from './insightsSchema';
import {
  findCorrelatedSessionContext,
  rootHint,
  type CorrelatedSessionContext,
} from './pathHints';
import { Section } from './Section';

// COUNT/SUM/AVG/MIN/MAX etc. are real entries in FUNCTIONS now (sourced
// from the same allowedFunctions registry) -- keeping them here too would
// suggest each one twice.
const KEYWORDS = [
  'SELECT',
  'FROM',
  'WHERE',
  'JOIN',
  'LEFT',
  'RIGHT',
  'INNER',
  'ON',
  'GROUP',
  'BY',
  'ORDER',
  'LIMIT',
  'OFFSET',
  'AS',
  'AND',
  'OR',
  'NOT',
  'IN',
  'IS',
  'NULL',
  'DISTINCT',
  'WITH',
  'UNION',
  'ALL',
  'HAVING',
  'CASE',
  'WHEN',
  'THEN',
  'ELSE',
  'END',
  'ASC',
  'DESC',
];

// Sourced from the generated schema (make insights-schema) rather than
// hardcoded, so autocomplete can't drift from the active backend's real
// table/column registry.
function buildCompletionConfig(backend: InsightsBackend): SQLCompletionConfig {
  const { tables, functions } = getInsightsSchema(backend);
  const byName = new Map<string, { description: string; type: string }>();
  for (const table of tables) {
    for (const column of table.columns) {
      if (!byName.has(column.name)) {
        byName.set(column.name, {
          description: column.description,
          type: column.type,
        });
      }
    }
  }
  return {
    tables: tables.map((table) => table.name),
    columns: Array.from(byName, ([name, { description, type }]) => ({
      name,
      description,
      type,
    })),
    keywords: KEYWORDS,
    functions: functions.map((fn) => ({
      name: fn.name,
      signature: `${fn.name}($1)`,
      description: fn.description,
      detail: fn.signature,
    })),
  };
}

const COMPLETION_CONFIG_BY_BACKEND: Record<
  InsightsBackend,
  SQLCompletionConfig
> = {
  clickhouse: buildCompletionConfig('clickhouse'),
  duckdb: buildCompletionConfig('duckdb'),
};

// Mirrors the dashboard Insights table's per-type column sizing
// (InsightsDataTable/states/ResultsState/useColumns.tsx).
const COLUMN_SIZE_BY_TYPE: Partial<Record<InsightsColumnType, number>> = {
  [InsightsColumnType.Datetime]: 200,
  [InsightsColumnType.Number]: 150,
  [InsightsColumnType.String]: 320,
};
const DEFAULT_COLUMN_SIZE = 340;

type ResultRow = { id: string; values: unknown[] };

// A hinted ID column (event_ids, parent_run_ids) can carry a whole
// string/JSON array rather than a single ID -- the hint describes each
// element (see pkg/clickhouse/insights/tables.go's event_ids comment). Cap how
// many of those we link so one wide array can't blow out a row's height.
const MAX_HINTED_LIST_ITEMS = 1;

// App/function ID columns actually carry the app's name / function's slug
// (see pkg/clickhouse/insights/tables.go), so they render as a clickable badge
// linking to that app/function's page, matching the badges used elsewhere
// (e.g. the Functions table's App column).
function renderBadgeCell(
  value: string,
  hint: InsightsColumnHint.AppId | InsightsColumnHint.FunctionId,
  pathCreator: PathCreator,
  functionSlugByID?: ReadonlyMap<string, string>,
) {
  const href = badgeHintHref(hint, pathCreator, value, functionSlugByID);
  if (!href) {
    return <TextCell className="font-mono">{value}</TextCell>;
  }
  return (
    <Pill href={href} appearance="outlined">
      <PillContent
        type={hint === InsightsColumnHint.AppId ? 'APP' : 'FUNCTION'}
      >
        {value}
      </PillContent>
    </Pill>
  );
}

// Comma-separated on one line; only the first MAX_HINTED_LIST_ITEMS render,
// with a trailing ellipsis standing in for the rest.
function renderHintedIdList(
  values: unknown[],
  hint: InsightsColumnHint.RunId | InsightsColumnHint.EventId,
  pathCreator: PathCreator,
) {
  const visible = values.slice(0, MAX_HINTED_LIST_ITEMS);
  return (
    <CopyableCell value={values.map(String).join(', ')}>
      <TextCell className="font-mono">
        {visible.map((value, i) => (
          <Fragment key={i}>
            {i > 0 && ', '}
            <LinkCell href={idHintHref(hint, pathCreator, String(value))}>
              {String(value)}
            </LinkCell>
          </Fragment>
        ))}
        {values.length > MAX_HINTED_LIST_ITEMS && ', …'}
      </TextCell>
    </CopyableCell>
  );
}

// Hover-revealed copy icon docked to the cell's right edge -- mirrors
// CellDetail.tsx's CopyableRow. Datetime cells go through here too (TimeCell
// is rendered with copyable={false}) so every column has exactly one copy
// mechanism.
//
// The content wrapper is flex-1 + min-w-0 so it fills the rest of the row
// (pushing the icon to the far edge of the <td>, which is often wider than
// the content itself -- this table's columns are dynamically sized to fill
// the available width via enableColumnDynamicSizing) while still shrinking
// to truncate when content IS wider than the column.
export function CopyableCell({
  value,
  children,
}: React.PropsWithChildren<{ value: string }>) {
  const copyToClipboard = () => {
    navigator.clipboard.writeText(value);
    toast.success('Copied to clipboard');
  };

  return (
    <div className="group flex w-full items-center gap-1">
      <div className="min-w-0 flex-1 overflow-hidden">{children}</div>
      <button
        onClick={(e) => {
          e.stopPropagation();
          copyToClipboard();
        }}
        className="text-subtle hover:text-basis shrink-0 opacity-0 transition-opacity group-hover:opacity-100"
      >
        <RiFileCopyLine className="h-4 w-4" />
      </button>
    </div>
  );
}

function renderCorrelatedSessionList(
  values: unknown[],
  correlatedSession: CorrelatedSessionContext,
  pathCreator: PathCreator,
) {
  const keys =
    correlatedSession.role === 'id' && Array.isArray(correlatedSession.keys)
      ? correlatedSession.keys
      : undefined;

  // Build href per visible item; if nothing can link (e.g. sessions.id without
  // a sibling sessions.key column or empty array), fall back to JSON rendering.
  if (values.length === 0) return null;
  const resolveHref = (val: unknown, idx: number): string | undefined => {
    if (typeof val !== 'string' || val === '') return undefined;
    if (correlatedSession.role === 'key') {
      return pathCreator.sessions?.({ sessionKey: val });
    }
    const key = keys?.[idx];
    if (typeof key !== 'string' || key === '') return undefined;
    return pathCreator.session?.({ sessionKey: key, sessionId: val });
  };

  const visible = values.slice(0, MAX_HINTED_LIST_ITEMS);
  const hrefs = visible.map((v, i) => resolveHref(v, i));
  if (!hrefs.some(Boolean)) return null;

  const isID = correlatedSession.role === 'id';
  return (
    <CopyableCell value={values.map(String).join(', ')}>
      <TextCell className={isID ? 'font-mono' : undefined}>
        {visible.map((value, i) => {
          const href = hrefs[i];
          return (
            <Fragment key={i}>
              {i > 0 && ', '}
              {href ? (
                <LinkCell href={href}>{String(value)}</LinkCell>
              ) : (
                String(value)
              )}
            </Fragment>
          );
        })}
        {values.length > MAX_HINTED_LIST_ITEMS && ', …'}
      </TextCell>
    </CopyableCell>
  );
}

// Mirrors the dashboard Insights table's cell rendering (same file) --
// TextCell/TimeCell for consistent look, extended with a JSON case since
// this backend (unlike Cloud's, at the time that hook was written) already
// reports JSON columns. Run/event ID columns render as links, and app/
// function ID columns render as clickable badges (per the backend's
// column-hint inference), ahead of the type-based cases.
export function renderCell(
  value: unknown,
  type: InsightsColumnType,
  hint: InsightsColumnHint | null | undefined,
  pathCreator: PathCreator,
  correlatedSession?: CorrelatedSessionContext,
  functionSlugByID?: ReadonlyMap<string, string>,
) {
  if (value === null || value === undefined) {
    return (
      <CopyableCell value="null">
        <TextCell>ᴺᵁᴸᴸ</TextCell>
      </CopyableCell>
    );
  }
  if (correlatedSession) {
    if (Array.isArray(value)) {
      const rendered = renderCorrelatedSessionList(
        value,
        correlatedSession,
        pathCreator,
      );
      if (rendered) return rendered;
    } else if (typeof value === 'string' && value !== '') {
      let href: string | undefined;
      if (correlatedSession.role === 'key') {
        href = pathCreator.sessions?.({ sessionKey: value });
      } else if (
        typeof correlatedSession.keys === 'string' &&
        correlatedSession.keys !== ''
      ) {
        href = pathCreator.session?.({
          sessionKey: correlatedSession.keys,
          sessionId: value,
        });
      }
      if (href) {
        return (
          <CopyableCell value={value}>
            <LinkCell
              className={
                correlatedSession.role === 'id' ? 'font-mono' : undefined
              }
              href={href}
            >
              {value}
            </LinkCell>
          </CopyableCell>
        );
      }
    }
  }
  if (
    hint === InsightsColumnHint.RunId ||
    hint === InsightsColumnHint.EventId
  ) {
    if (Array.isArray(value)) {
      return renderHintedIdList(value, hint, pathCreator);
    }
    return (
      <CopyableCell value={String(value)}>
        <LinkCell
          className="font-mono"
          href={idHintHref(hint, pathCreator, String(value))}
        >
          {String(value)}
        </LinkCell>
      </CopyableCell>
    );
  }
  if (
    hint === InsightsColumnHint.AppId ||
    hint === InsightsColumnHint.FunctionId
  ) {
    return (
      <CopyableCell value={String(value)}>
        {renderBadgeCell(String(value), hint, pathCreator, functionSlugByID)}
      </CopyableCell>
    );
  }
  switch (type) {
    case InsightsColumnType.Datetime: {
      const date = new Date(String(value));
      // toISOString() throws on an Invalid Date, which would take down the
      // whole results table, so show an unparseable value as plain text.
      if (!isValidDate(date)) {
        return (
          <CopyableCell value={String(value)}>
            <TextCell>{String(value)}</TextCell>
          </CopyableCell>
        );
      }
      return (
        <CopyableCell value={date.toISOString()}>
          <TimeCell date={date} copyable={false} />
        </CopyableCell>
      );
    }
    case InsightsColumnType.Json:
      // A JSON string scalar (e.g. a projected `data.user.id`) shows as its
      // text, not JSON-encoded w/ quotes, same as a String column would.
      if (typeof value === 'string') {
        return (
          <CopyableCell value={value}>
            <TextCell>{value}</TextCell>
          </CopyableCell>
        );
      }
      return (
        <CopyableCell value={JSON.stringify(value)}>
          <TextCell>{JSON.stringify(value)}</TextCell>
        </CopyableCell>
      );
    default:
      // A column typed String/Number/Boolean/Unknown can still carry a
      // real object or array value -- e.g. a VARIANT column the backend
      // reports as Unknown when it can't statically infer a tighter type.
      // String(value) on those produces "[object Object]"/
      // "value1,value2,..." rather than useful text, so render them like a
      // Json column instead of falling through to the plain-text case.
      if (typeof value === 'object') {
        return (
          <CopyableCell value={JSON.stringify(value)}>
            <TextCell>{JSON.stringify(value)}</TextCell>
          </CopyableCell>
        );
      }
      return (
        <CopyableCell value={String(value)}>
          <TextCell>{String(value)}</TextCell>
        </CopyableCell>
      );
  }
}

// graphql-request's ClientError.message is "<gql error message>: {JSON dump
// of the full request/response}" -- strip the dump so the banner only shows
// the human-readable part.
function getErrorMessage(error: unknown): string {
  if (error && typeof error === 'object' && 'message' in error) {
    const message = String((error as { message: unknown }).message);
    return message.split(': {"response"')[0] ?? message;
  }
  return 'Something went wrong running this query.';
}

type InsightsDiagnostic =
  ExecuteInsightsQueryQuery['insights']['diagnostics'][number];

const MARKER_SEVERITY: Record<
  InsightsDiagnosticSeverity,
  (monaco: Monaco) => number
> = {
  [InsightsDiagnosticSeverity.Error]: (monaco) => monaco.MarkerSeverity.Error,
  [InsightsDiagnosticSeverity.Warning]: (monaco) =>
    monaco.MarkerSeverity.Warning,
  [InsightsDiagnosticSeverity.Info]: (monaco) => monaco.MarkerSeverity.Info,
};

// Converts one diagnostic into a Monaco marker (squiggle). Widens a
// zero-width range (start === end, e.g. a rejected-query diagnostic built
// from a single-position *ValidationError -- see the resolver's
// Diagnostic() doc comment) by one column so it's actually visible.
function toMarker(
  monaco: Monaco,
  diagnostic: InsightsDiagnostic,
): SQLEditorMarkerData {
  const { start, end } = diagnostic;
  const endColumn =
    start.line === end.line && start.column === end.column
      ? end.column + 1
      : end.column;
  return {
    severity: MARKER_SEVERITY[diagnostic.severity](monaco),
    startLineNumber: start.line,
    startColumn: start.column,
    endLineNumber: end.line,
    endColumn,
    message: diagnostic.message,
    code: diagnostic.code,
  };
}

// Cancelling the in-flight request via .abort() resolves the query state
// with a synthesized {name: 'AbortError'} error (Redux Toolkit's generic
// createAsyncThunk cancellation behavior) -- not a real failure, so it
// shouldn't render as one.
function isAbortError(error: unknown): boolean {
  return Boolean(
    error &&
      typeof error === 'object' &&
      (error as { name?: unknown }).name === 'AbortError',
  );
}

export function InsightsQueryTab({
  initialSql,
  onSqlChange,
  selectedCell,
  onSelectedCellChange,
}: {
  initialSql: string;
  onSqlChange: (sql: string) => void;
  // Selection lives in the parent (InsightsPage) rather than local state,
  // so CellDetail can render as a sibling of the schema sidebar -- both at
  // the outermost layout level -- instead of nested inside this component.
  selectedCell: CellDetailData | null;
  onSelectedCellChange: (cell: CellDetailData | null) => void;
}) {
  const [sql, setSql] = useState(initialSql);
  const backend = useInsightsBackend();
  const completionConfig = COMPLETION_CONFIG_BY_BACKEND[backend];
  const dialect = backend === 'duckdb' ? duckdb : clickhouse;
  const { pathCreator } = usePathCreator();
  const { data: functionsData } = useGetFunctionsQuery();
  const functionSlugByID = useMemo(() => {
    const map = new Map<string, string>();
    for (const fn of functionsData?.functions ?? []) {
      if (fn.id && fn.slug) {
        map.set(fn.id.toLowerCase(), fn.slug);
      }
    }
    return map;
  }, [functionsData?.functions]);
  const [runQuery, { data, error, isFetching }] =
    useLazyExecuteInsightsQueryQuery();
  const tableContainerRef = useRef<HTMLDivElement>(null);
  const activeQueryRef = useRef<ReturnType<typeof runQuery> | null>(null);
  const editorRef = useRef<SQLEditorInstance | null>(null);
  const monacoRef = useRef<Monaco | null>(null);

  const handleRunClick = () => {
    if (isFetching) {
      activeQueryRef.current?.abort();
      return;
    }
    activeQueryRef.current = runQuery({ sql });
  };

  const handleFormatClick = () => {
    editorRef.current?.getAction('editor.action.formatDocument')?.run();
  };

  const result = data?.insights;

  const columns: ColumnDef<ResultRow, unknown>[] = useMemo(
    () =>
      (result?.columns ?? []).map((column, i, allColumns) => ({
        id: column.name,
        header: column.name,
        accessorFn: (row: ResultRow) => row.values[i],
        cell: (info) =>
          renderCell(
            info.getValue(),
            column.type,
            rootHint(column.pathHints),
            pathCreator,
            findCorrelatedSessionContext(
              allColumns,
              i,
              info.row.original.values,
            ),
            functionSlugByID,
          ),
        minSize: COLUMN_SIZE_BY_TYPE[column.type] ?? DEFAULT_COLUMN_SIZE,
      })),
    [result?.columns, pathCreator, functionSlugByID],
  );

  const rows: ResultRow[] = useMemo(
    () => (result?.rows ?? []).map((values, i) => ({ id: String(i), values })),
    [result?.rows],
  );

  const handleCellClick = useCallback(
    (rowIndex: number, columnId: string, value: unknown) => {
      const colIndex =
        result?.columns.findIndex((c) => c.name === columnId) ?? -1;
      const col = colIndex === -1 ? undefined : result?.columns[colIndex];
      if (!col || !result) return;
      onSelectedCellChange({
        rowIndex,
        columnId,
        columnType: col.type,
        columnPathHints: col.pathHints,
        correlatedSession: findCorrelatedSessionContext(
          result.columns,
          colIndex,
          rows[rowIndex]?.values ?? [],
        ),
        value,
      });
    },
    [result, rows, onSelectedCellChange],
  );

  // Keyboard navigation: arrow keys move between cells, Escape deselects --
  // mirrors the dashboard Insights table's ResultsTable.tsx.
  const handleKeyDown = useCallback(
    (e: KeyboardEvent) => {
      if (!selectedCell || !result) return;

      const colNames = result.columns.map((c) => c.name);
      const colIndex = colNames.indexOf(selectedCell.columnId);
      if (colIndex === -1) return;

      let nextRow = selectedCell.rowIndex;
      let nextColIndex = colIndex;

      switch (e.key) {
        case 'ArrowUp':
          nextRow = Math.max(0, nextRow - 1);
          break;
        case 'ArrowDown':
          nextRow = Math.min(rows.length - 1, nextRow + 1);
          break;
        case 'ArrowLeft':
          nextColIndex = Math.max(0, nextColIndex - 1);
          break;
        case 'ArrowRight':
          nextColIndex = Math.min(colNames.length - 1, nextColIndex + 1);
          break;
        case 'Escape':
          onSelectedCellChange(null);
          return;
        default:
          return;
      }

      e.preventDefault();

      const nextColumnId = colNames[nextColIndex];
      const nextCol = result.columns[nextColIndex];
      if (!nextColumnId || !nextCol) return;

      const value = rows[nextRow]?.values[nextColIndex] ?? null;
      onSelectedCellChange({
        rowIndex: nextRow,
        columnId: nextColumnId,
        columnType: nextCol.type,
        columnPathHints: nextCol.pathHints,
        correlatedSession: findCorrelatedSessionContext(
          result.columns,
          nextColIndex,
          rows[nextRow]?.values ?? [],
        ),
        value,
      });
    },
    [selectedCell, result, rows, onSelectedCellChange],
  );

  useEffect(() => {
    if (!selectedCell) return;
    tableContainerRef.current
      ?.querySelector('td[data-selected="true"]')
      ?.scrollIntoView({ block: 'nearest', inline: 'nearest' });
  }, [selectedCell]);

  const diagnostics = result?.diagnostics ?? [];
  const fatalDiagnostic = diagnostics.find(
    (d) => d.severity === InsightsDiagnosticSeverity.Error,
  );
  const noteDiagnostics = diagnostics.filter(
    (d) => d.severity !== InsightsDiagnosticSeverity.Error,
  );

  // Renders each diagnostic as a Monaco squiggle at its exact position,
  // in addition to the plain-text list below -- mirrors the dashboard
  // Insights editor's own diagnostics-as-markers treatment.
  useEffect(() => {
    const editor = editorRef.current;
    const monaco = monacoRef.current;
    const model = editor?.getModel();
    if (!monaco || !model) return;

    monaco.editor.setModelMarkers(
      model,
      'insights-diagnostics',
      diagnostics.map((d) => toMarker(monaco, d)),
    );
  }, [diagnostics]);

  const resultsTable = (
    <div
      ref={tableContainerRef}
      tabIndex={0}
      onKeyDown={handleKeyDown}
      className="h-full overflow-auto outline-none"
    >
      <Table
        data={rows}
        columns={columns}
        isLoading={isFetching}
        enableColumnDynamicSizing
        selectedCell={
          selectedCell
            ? {
                rowIndex: selectedCell.rowIndex,
                columnId: selectedCell.columnId,
              }
            : null
        }
        onCellClick={handleCellClick}
        cellClassName="[&:not(:first-child)]:border-l [&:not(:first-child)]:border-light box-border align-top px-4 py-2.5 overflow-hidden text-ellipsis whitespace-nowrap"
        blankState={data ? <NoResultsState /> : <QueryEmptyState />}
      />
    </div>
  );

  const tabContent = (
    <Resizable
      orientation="vertical"
      defaultSplitPercentage={37.5}
      minSplitPercentage={20}
      maxSplitPercentage={80}
      splitKey="insights-tab-panel-split-vertical"
      first={
        <Section
          className="h-full"
          title="Query"
          actions={
            <>
              <Button
                appearance="outlined"
                kind="secondary"
                icon={<RiCodeBlock />}
                tooltip="Format query"
                onClick={handleFormatClick}
                disabled={!sql.trim()}
              />
              <Button
                label={isFetching ? 'Cancel' : 'Run query'}
                icon={isFetching ? <RiStopLine /> : <RiPlayLine />}
                iconSide="left"
                onClick={handleRunClick}
                disabled={!isFetching && !sql.trim()}
              />
            </>
          }
        >
          <SQLEditor
            completionConfig={completionConfig}
            content={sql}
            dialect={dialect}
            onChange={(value) => {
              setSql(value);
              onSqlChange(value);
            }}
            onMount={(editor, monaco) => {
              editorRef.current = editor;
              monacoRef.current = monaco;
            }}
          />
        </Section>
      }
      second={
        <Section
          className="border-subtle h-full border-t"
          title={<span className="uppercase">Results</span>}
          actions={
            <>
              {isFetching && (
                <span className="text-muted text-xs">Running query...</span>
              )}
              {result?.info.limited && (
                <span className="text-muted text-xs">
                  Results limited to {rows.length.toLocaleString()} rows
                </span>
              )}
            </>
          }
        >
          {error && !isAbortError(error) ? (
            <div className="p-3">
              <Alert severity="error">{getErrorMessage(error)}</Alert>
            </div>
          ) : fatalDiagnostic ? (
            <div className="p-3">
              <Alert severity="error">{fatalDiagnostic.message}</Alert>
            </div>
          ) : (
            <div className="flex h-full min-h-0 flex-col">
              {noteDiagnostics.length > 0 && (
                <ul className="border-subtle flex flex-col gap-1 border-b px-4 py-2">
                  {noteDiagnostics.map((d, i) => (
                    <li key={i} className="text-muted text-xs">
                      {d.message}
                    </li>
                  ))}
                </ul>
              )}
              <div className="min-h-0 flex-1">{resultsTable}</div>
            </div>
          )}
        </Section>
      }
    />
  );

  return <div className="flex h-full min-h-0 flex-col">{tabContent}</div>;
}
