import type { PathCreator } from '@inngest/components/SharedContext/usePathCreator';
import { describe, expect, it } from 'vitest';

import { InsightsColumnHint } from '@/store/generated';
import {
  buildJsonCellRender,
  buildScalarPathHintLink,
  findCorrelatedSessionContext,
} from './pathHints';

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

const arraySessionHint = [
  { path: [{ key: null, wildcard: true }], hint: InsightsColumnHint.Session },
];
const rootSessionHint = [{ path: [], hint: InsightsColumnHint.Session }];

describe('correlated sessions deep linking', () => {
  it('links parallel sessions.key and sessions.id arrays index-for-index in JSON cell detail', () => {
    const columns = [
      { name: 'sessions.key', pathHints: arraySessionHint },
      { name: 'sessions.id', pathHints: arraySessionHint },
    ];
    const row = [
      ['conversation_id', 'user_id'],
      ['u3yldiqre3q', 'user_4m925g6n'],
    ];

    const keyCtx = findCorrelatedSessionContext(columns, 0, row);
    const idCtx = findCorrelatedSessionContext(columns, 1, row);

    const keyRender = buildJsonCellRender(
      arraySessionHint,
      row[0],
      pathCreator,
      keyCtx,
    );
    expect(keyRender.monacoLinks?.map((l) => l.href)).toEqual([
      '/sessions/conversation_id',
      '/sessions/user_id',
    ]);

    const idRender = buildJsonCellRender(
      arraySessionHint,
      row[1],
      pathCreator,
      idCtx,
    );
    expect(idRender.monacoLinks?.map((l) => l.href)).toEqual([
      '/sessions/conversation_id/u3yldiqre3q',
      '/sessions/user_id/user_4m925g6n',
    ]);
    for (const [idx, expected] of [
      '"u3yldiqre3q"',
      '"user_4m925g6n"',
    ].entries()) {
      const link = idRender.monacoLinks![idx];
      expect(idRender.content.slice(link.startOffset, link.endOffset)).toBe(
        expected,
      );
    }
  });

  it('links scalar ARRAY JOIN session.key and session.id columns', () => {
    const columns = [
      { name: 'session.key', pathHints: rootSessionHint },
      { name: 'session.id', pathHints: rootSessionHint },
    ];
    const row = ['conversation_id', 'u3yldiqre3q'];

    const keyCtx = findCorrelatedSessionContext(columns, 0, row);
    const idCtx = findCorrelatedSessionContext(columns, 1, row);

    expect(
      buildScalarPathHintLink(
        rootSessionHint,
        'conversation_id',
        pathCreator,
        keyCtx,
      ),
    ).toEqual([
      { startOffset: 0, endOffset: 15, href: '/sessions/conversation_id' },
    ]);

    expect(
      buildScalarPathHintLink(
        rootSessionHint,
        'u3yldiqre3q',
        pathCreator,
        idCtx,
      ),
    ).toEqual([
      {
        startOffset: 0,
        endOffset: 11,
        href: '/sessions/conversation_id/u3yldiqre3q',
      },
    ]);
  });

  it('omits links for sessions.id when sibling sessions.key is absent and ignores non-session .key/.id columns', () => {
    const idOnlyCols = [{ name: 'sessions.id', pathHints: arraySessionHint }];
    const idOnlyRow = [['u3yldiqre3q']];
    const idOnlyCtx = findCorrelatedSessionContext(idOnlyCols, 0, idOnlyRow);
    expect(
      buildJsonCellRender(
        arraySessionHint,
        idOnlyRow[0],
        pathCreator,
        idOnlyCtx,
      ).monacoLinks,
    ).toBeUndefined();

    const nonSessionCols = [
      { name: 'foo.key', pathHints: [] },
      { name: 'foo.id', pathHints: [] },
    ];
    expect(
      findCorrelatedSessionContext(nonSessionCols, 0, ['k', 'v']),
    ).toBeUndefined();
    expect(
      findCorrelatedSessionContext(nonSessionCols, 1, ['k', 'v']),
    ).toBeUndefined();
  });

  it('links decoded attributes._inngest.event.sessions {key, id} objects', () => {
    const attrHints = [
      {
        path: [
          { key: '_inngest.event.sessions', wildcard: false },
          { key: null, wildcard: true },
        ],
        hint: InsightsColumnHint.Session,
      },
    ];
    const rendered = buildJsonCellRender(
      attrHints,
      {
        '_inngest.event.sessions': [{ key: 'conversation_id', id: 'c1' }],
      },
      pathCreator,
    );
    expect(rendered.monacoLinks?.map((l) => l.href)).toEqual([
      '/sessions/conversation_id',
      '/sessions/conversation_id/c1',
    ]);
  });

  it('resolves function UUID links via functionSlugByID and omits unresolved UUID links', () => {
    const fnUUID = '550e8400-e29b-41d4-a716-446655440000';
    const rootFnHint = [{ path: [], hint: InsightsColumnHint.FunctionId }];
    const slugMap = new Map([[fnUUID, 'demo-app-fn']]);

    expect(
      buildScalarPathHintLink(rootFnHint, fnUUID, pathCreator),
    ).toBeUndefined();
    expect(
      buildScalarPathHintLink(
        rootFnHint,
        fnUUID,
        pathCreator,
        undefined,
        slugMap,
      )?.map((l) => l.href),
    ).toEqual(['/functions/demo-app-fn']);
    expect(
      buildScalarPathHintLink(rootFnHint, 'demo-app-fn', pathCreator)?.map(
        (l) => l.href,
      ),
    ).toEqual(['/functions/demo-app-fn']);
  });
});
