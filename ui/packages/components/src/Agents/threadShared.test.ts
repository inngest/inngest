import { describe, expect, it } from 'vitest';

import { turnOutcome, withGaps } from './threadShared';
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

describe('withGaps', () => {
  const gaps = (shown: string) =>
    withGaps([...'abcdef'], (item) => shown.includes(item)).map((entry) =>
      'hidden' in entry ? `${entry.where}:${entry.hidden.join('')}` : entry.item
    );

  it('says what was left out, and where', () => {
    expect(gaps('cd')).toEqual(['before:ab', 'c', 'd', 'after:ef']);
    expect(gaps('af')).toEqual(['a', 'between:bcde', 'f']);
  });

  it('has none when all of it is shown', () => {
    expect(gaps('abcdef')).toEqual([...'abcdef']);
  });
});
