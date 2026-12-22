import { Fragment } from 'react';
import { Pill, PillContent } from '@inngest/components/Pill';
import type { PathCreator } from '@inngest/components/SharedContext/usePathCreator';
import { LinkCell, TextCell } from '@inngest/components/Table';
import { describe, expect, it } from 'vitest';

import { InsightsColumnHint, InsightsColumnType } from '@/store/generated';
import { CopyableCell, renderCell } from './InsightsQueryTab';

const pathCreator: PathCreator = {
  app: ({ externalAppID }) => `/apps/${externalAppID}`,
  eventPopout: ({ eventID }) => `/event?eventID=${eventID}`,
  function: ({ functionSlug }) => `/functions/${functionSlug}`,
  runPopout: ({ runID }) => `/run?runID=${runID}`,
  sessions: ({ sessionKey }) =>
    sessionKey ? `/sessions/${encodeURIComponent(sessionKey)}` : '/sessions',
  session: ({ sessionKey, sessionId }) =>
    `/sessions/${encodeURIComponent(sessionKey)}/${encodeURIComponent(
      sessionId,
    )}`,
};

describe('renderCell', () => {
  it('renders a monospaced run link for a RUN_ID hint, wrapped in a copy affordance', () => {
    const element = renderCell(
      'run-123',
      InsightsColumnType.String,
      InsightsColumnHint.RunId,
      pathCreator,
    );

    expect(element.type).toBe(CopyableCell);
    expect(element.props.value).toBe('run-123');
    const link = element.props.children;
    expect(link.type).toBe(LinkCell);
    expect(link.props.href).toBe('/run?runID=run-123');
    expect(link.props.className).toBe('font-mono');
    expect(link.props.children).toBe('run-123');
  });

  it('renders a monospaced event link for an EVENT_ID hint, wrapped in a copy affordance', () => {
    const element = renderCell(
      'event-456',
      InsightsColumnType.String,
      InsightsColumnHint.EventId,
      pathCreator,
    );

    expect(element.type).toBe(CopyableCell);
    expect(element.props.value).toBe('event-456');
    const link = element.props.children;
    expect(link.type).toBe(LinkCell);
    expect(link.props.href).toBe('/event?eventID=event-456');
    expect(link.props.className).toBe('font-mono');
    expect(link.props.children).toBe('event-456');
  });

  it('falls back to type-based rendering when there is no hint, wrapped in a copy affordance', () => {
    const element = renderCell(
      'plain value',
      InsightsColumnType.String,
      null,
      pathCreator,
    );

    expect(element.type).toBe(CopyableCell);
    expect(element.props.value).toBe('plain value');
    const cell = element.props.children;
    expect(cell.type).toBe(TextCell);
    expect(cell.props.children).toBe('plain value');
  });

  it('renders a clickable app badge for an APP_ID hint, wrapped in a copy affordance', () => {
    const element = renderCell(
      'my-app',
      InsightsColumnType.String,
      InsightsColumnHint.AppId,
      pathCreator,
    );

    expect(element.type).toBe(CopyableCell);
    expect(element.props.value).toBe('my-app');
    const pill = element.props.children;
    expect(pill.type).toBe(Pill);
    expect(pill.props.href).toBe('/apps/my-app');
    const content = pill.props.children;
    expect(content.type).toBe(PillContent);
    expect(content.props.type).toBe('APP');
    expect(content.props.children).toBe('my-app');
  });

  it('renders a clickable function badge for a FUNCTION_ID hint, wrapped in a copy affordance', () => {
    const element = renderCell(
      'my-fn',
      InsightsColumnType.String,
      InsightsColumnHint.FunctionId,
      pathCreator,
    );

    expect(element.type).toBe(CopyableCell);
    expect(element.props.value).toBe('my-fn');
    const pill = element.props.children;
    expect(pill.type).toBe(Pill);
    expect(pill.props.href).toBe('/functions/my-fn');
    const content = pill.props.children;
    expect(content.type).toBe(PillContent);
    expect(content.props.type).toBe('FUNCTION');
    expect(content.props.children).toBe('my-fn');
  });

  it('renders an unparseable Datetime value as plain text instead of throwing', () => {
    const element = renderCell(
      'not a date',
      InsightsColumnType.Datetime,
      null,
      pathCreator,
    );

    expect(element.type).toBe(CopyableCell);
    expect(element.props.value).toBe('not a date');
    expect(element.props.children.type).toBe(TextCell);
    expect(element.props.children.props.children).toBe('not a date');
  });

  it('renders NULL for nullish values regardless of hint, wrapped in a copy affordance', () => {
    const element = renderCell(
      null,
      InsightsColumnType.String,
      InsightsColumnHint.RunId,
      pathCreator,
    );

    expect(element.type).toBe(CopyableCell);
    expect(element.props.value).toBe('null');
    const cell = element.props.children;
    expect(cell.type).toBe(TextCell);
    expect(cell.props.children).toBe('ᴺᵁᴸᴸ');
  });

  it('renders one comma-separated link with no ellipsis for a hinted array with exactly 1 item', () => {
    const ids = ['event-1'];
    const element = renderCell(
      ids,
      InsightsColumnType.Json,
      InsightsColumnHint.EventId,
      pathCreator,
    );

    expect(element.type).toBe(CopyableCell);
    expect(element.props.value).toBe('event-1');
    const cell = element.props.children;
    expect(cell.type).toBe(TextCell);
    expect(cell.props.className).toBe('font-mono');
    const [fragments, hasMore] = cell.props.children;
    expect(fragments).toHaveLength(1);
    fragments.forEach((fragment: any, i: number) => {
      expect(fragment.type).toBe(Fragment);
      const [comma, link] = fragment.props.children;
      expect(comma).toBe(i > 0 && ', ');
      expect(link.type).toBe(LinkCell);
      expect(link.props.href).toBe(`/event?eventID=${ids[i]}`);
      expect(link.props.children).toBe(ids[i]);
    });
    expect(hasMore).toBe(false);
  });

  it('renders a string value in a Json-typed column as plain text, not JSON-encoded', () => {
    const element = renderCell(
      'u1',
      InsightsColumnType.Json,
      null,
      pathCreator,
    );

    expect(element.type).toBe(CopyableCell);
    expect(element.props.value).toBe('u1');
    const cell = element.props.children;
    expect(cell.type).toBe(TextCell);
    expect(cell.props.children).toBe('u1');
  });

  it.each([
    [{ a: 1 }, '{"a":1}'],
    [[1, 'x'], '[1,"x"]'],
    [5, '5'],
    [true, 'true'],
  ])('renders %j in a Json-typed column as JSON', (value, want) => {
    const element = renderCell(
      value,
      InsightsColumnType.Json,
      null,
      pathCreator,
    );

    expect(element.type).toBe(CopyableCell);
    expect(element.props.value).toBe(want);
    expect(element.props.children.props.children).toBe(want);
  });

  it('renders a JSON-stringified object for an Unknown-typed column carrying an object value, wrapped in a copy affordance', () => {
    const value = { conversationId: '336khdd91hd', totalTurns: 5 };
    const element = renderCell(
      value,
      InsightsColumnType.Unknown,
      null,
      pathCreator,
    );

    expect(element.type).toBe(CopyableCell);
    expect(element.props.value).toBe(JSON.stringify(value));
    const cell = element.props.children;
    expect(cell.type).toBe(TextCell);
    expect(cell.props.children).toBe(JSON.stringify(value));
  });

  it('renders a JSON-stringified array for an Unknown-typed column carrying an array value, wrapped in a copy affordance', () => {
    const value = [1, 2, 3];
    const element = renderCell(
      value,
      InsightsColumnType.Unknown,
      null,
      pathCreator,
    );

    expect(element.type).toBe(CopyableCell);
    expect(element.props.value).toBe(JSON.stringify(value));
    const cell = element.props.children;
    expect(cell.type).toBe(TextCell);
    expect(cell.props.children).toBe(JSON.stringify(value));
  });

  it('renders only the first link plus a comma-separated ellipsis for a hinted array with more than 1 item', () => {
    const ids = ['run-1', 'run-2', 'run-3', 'run-4', 'run-5', 'run-6', 'run-7'];
    const element = renderCell(
      ids,
      InsightsColumnType.Json,
      InsightsColumnHint.RunId,
      pathCreator,
    );

    expect(element.type).toBe(CopyableCell);
    expect(element.props.value).toBe(ids.join(', '));
    const cell = element.props.children;
    const [fragments, hasMore] = cell.props.children;
    expect(fragments).toHaveLength(1);
    const [, link] = fragments[0].props.children;
    expect(link.type).toBe(LinkCell);
    expect(link.props.children).toBe('run-1');
    expect(hasMore).toBe(', …');
  });

  it('renders correlated sessions.key and sessions.id arrays as clickable session links', () => {
    const keyEl = renderCell(
      ['conversation_id', 'user_id'],
      InsightsColumnType.Json,
      null,
      pathCreator,
      { role: 'key' },
    );
    expect(keyEl.type).toBe(CopyableCell);
    expect(keyEl.props.value).toBe('conversation_id, user_id');
    const [keyFragments, keyMore] = keyEl.props.children.props.children;
    expect(keyFragments).toHaveLength(1);
    const [, keyLink] = keyFragments[0].props.children;
    expect(keyLink.type).toBe(LinkCell);
    expect(keyLink.props.href).toBe('/sessions/conversation_id');
    expect(keyLink.props.children).toBe('conversation_id');
    expect(keyMore).toBe(', …');

    const idEl = renderCell(
      ['u3yldiqre3q', 'user_4m925g6n'],
      InsightsColumnType.Json,
      null,
      pathCreator,
      { role: 'id', keys: ['conversation_id', 'user_id'] },
    );
    expect(idEl.type).toBe(CopyableCell);
    expect(idEl.props.value).toBe('u3yldiqre3q, user_4m925g6n');
    const [idFragments, idMore] = idEl.props.children.props.children;
    expect(idFragments).toHaveLength(1);
    const [, idLink] = idFragments[0].props.children;
    expect(idLink.type).toBe(LinkCell);
    expect(idLink.props.href).toBe('/sessions/conversation_id/u3yldiqre3q');
    expect(idLink.props.children).toBe('u3yldiqre3q');
    expect(idMore).toBe(', …');
  });

  it('renders scalar ARRAY JOIN session.key and session.id as clickable links', () => {
    const keyEl = renderCell(
      'conversation_id',
      InsightsColumnType.String,
      InsightsColumnHint.Session,
      pathCreator,
      { role: 'key' },
    );
    expect(keyEl.props.children.type).toBe(LinkCell);
    expect(keyEl.props.children.props.href).toBe('/sessions/conversation_id');

    const idEl = renderCell(
      'u3yldiqre3q',
      InsightsColumnType.String,
      InsightsColumnHint.Session,
      pathCreator,
      { role: 'id', keys: 'conversation_id' },
    );
    expect(idEl.props.children.type).toBe(LinkCell);
    expect(idEl.props.children.props.href).toBe(
      '/sessions/conversation_id/u3yldiqre3q',
    );
  });

  it('falls back to JSON text when sessions.id has no companion sessions.key', () => {
    const el = renderCell(
      ['u3yldiqre3q'],
      InsightsColumnType.Json,
      null,
      pathCreator,
      { role: 'id' },
    );
    expect(el.props.children.type).toBe(TextCell);
    expect(el.props.children.props.children).toBe('["u3yldiqre3q"]');
  });

  it('resolves function UUIDs via functionSlugByID and avoids broken UUID links when unknown', () => {
    const fnUUID = '550e8400-e29b-41d4-a716-446655440000';
    const slugMap = new Map([[fnUUID, 'demo-app-fn']]);

    const resolved = renderCell(
      fnUUID,
      InsightsColumnType.String,
      InsightsColumnHint.FunctionId,
      pathCreator,
      undefined,
      slugMap,
    );
    expect(resolved.props.children.type).toBe(Pill);
    expect(resolved.props.children.props.href).toBe('/functions/demo-app-fn');

    const unresolved = renderCell(
      fnUUID,
      InsightsColumnType.String,
      InsightsColumnHint.FunctionId,
      pathCreator,
    );
    expect(unresolved.props.children.type).toBe(TextCell);
    expect(unresolved.props.children.props.children).toBe(fnUUID);
  });
});
