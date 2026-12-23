import { describe, expect, it } from 'vitest';

import { turnOutcome } from './threadShared';
import type { Thread, ThreadToolCall, ThreadTurn } from './threadTypes';

const turn = (toolCalls: Partial<ThreadToolCall>[]) =>
  ({ kind: 'turn', status: 'COMPLETED', startedAt: 0, endedAt: 100, toolCalls } as ThreadTurn);

describe('turnOutcome', () => {
  it('is the model call when it called nothing', () => {
    expect(turnOutcome({ runs: [] } as unknown as Thread, turn([]))).toEqual({
      status: 'COMPLETED',
      ms: 100,
    });
  });

  it('takes the worst status and runs to the end of the started agent', () => {
    const thread = { runs: [{ id: 'child', endedAt: 900, items: [] }] } as unknown as Thread;
    const calls = [
      { status: 'RUNNING', endedAt: 120, childRunIds: [] },
      { status: 'FAILED', endedAt: 130, childRunIds: ['child'] },
    ] as Partial<ThreadToolCall>[];
    expect(turnOutcome(thread, turn(calls))).toEqual({ status: 'FAILED', ms: 900 });
  });
});
