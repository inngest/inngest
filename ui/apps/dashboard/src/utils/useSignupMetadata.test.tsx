// @vitest-environment jsdom
import { act, renderHook } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

const mocks = vi.hoisted(() => ({
  current: {} as Record<string, string>,
  getSignupMetadata: vi.fn(),
}));

vi.mock('./signupAttribution', () => ({
  getSignupMetadata: mocks.getSignupMetadata,
}));

import { useSignupMetadata } from './useSignupMetadata';

const gaIds = { gaClientId: '123.456', gaSessionId: '789' };

const advance = (ms: number) => {
  act(() => {
    vi.advanceTimersByTime(ms);
  });
};

beforeEach(() => {
  vi.useFakeTimers();
  mocks.current = {};
  mocks.getSignupMetadata.mockImplementation(() => ({ ...mocks.current }));
});

afterEach(() => {
  vi.useRealTimers();
  vi.clearAllMocks();
});

describe('useSignupMetadata', () => {
  it('picks up cookies that appear after mount', () => {
    const { result } = renderHook(() => useSignupMetadata());
    expect(result.current).toEqual({});

    mocks.current = { ...gaIds };
    advance(1000);

    expect(result.current).toEqual(gaIds);
  });

  it('picks up an ad pixel cookie written after the Google IDs', () => {
    mocks.current = { ...gaIds, gclid: 'click_id' };
    const { result } = renderHook(() => useSignupMetadata());

    // The Meta pixel writes _fbp after the Google cookies are already there.
    mocks.current = { ...gaIds, gclid: 'click_id', fbp: 'fb.1.1.123' };
    advance(3000);

    expect(result.current).toEqual({
      ...gaIds,
      gclid: 'click_id',
      fbp: 'fb.1.1.123',
    });
  });

  it('stops after a bounded number of refreshes', () => {
    mocks.current = { ...gaIds };
    renderHook(() => useSignupMetadata());

    advance(30_000);
    const calls = mocks.getSignupMetadata.mock.calls.length;
    advance(30_000);

    expect(mocks.getSignupMetadata.mock.calls.length).toBe(calls);
    // Initial read, the effect's first read, and 20 refreshes.
    expect(calls).toBe(22);
  });

  it('stops polling on unmount', () => {
    const { unmount } = renderHook(() => useSignupMetadata());
    advance(2000);
    unmount();
    const calls = mocks.getSignupMetadata.mock.calls.length;

    advance(5000);

    expect(mocks.getSignupMetadata.mock.calls.length).toBe(calls);
  });
});
