// @vitest-environment jsdom
import { useContext, type ReactNode } from 'react';
import { act, cleanup, renderHook } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { Context, Provider, type IngestKey } from './Context';
import { mergeIngestKeyMetadata } from './transformHelpers';

const mocks = vi.hoisted(() => ({
  updateIngestKey: vi.fn(),
}));

vi.mock('urql', () => ({
  useMutation: () => [{ fetching: false }, mocks.updateIngestKey],
}));

const makeKey = (metadata: Record<string, unknown> = {}): IngestKey => ({
  id: 'key-1',
  name: 'Meta Webhook',
  createdAt: '2026-12-16T00:00:00Z',
  presharedKey: 'psk-1',
  url: 'https://inn.gs/e/psk-1',
  filter: { type: 'deny', ips: [], events: [] },
  metadata,
  source: 'webhook',
});

beforeEach(() => {
  vi.resetAllMocks();
});

afterEach(() => {
  cleanup();
});

describe('Manage Context Provider', () => {
  it('serializes overlapping saves so the second sees the first commit', async () => {
    type Deferred = {
      resolve: (value: unknown) => void;
      variables: { id: string; input: { metadata: Record<string, unknown> } };
    };
    const calls: Deferred[] = [];
    mocks.updateIngestKey.mockImplementation((variables) => {
      return new Promise((resolve) => {
        calls.push({ resolve, variables });
      });
    });

    const initial = makeKey({
      transform: 'function transform(e) { return e; }',
    });
    const wrapper = ({ children }: { children: ReactNode }) => (
      <Provider initialState={initial}>{children}</Provider>
    );
    const { result } = renderHook(() => useContext(Context), { wrapper });

    let firstPromise: Promise<{ error: unknown }> | undefined;
    let secondPromise: Promise<{ error: unknown }> | undefined;

    await act(async () => {
      firstPromise = result.current.save((current) => ({
        id: 'key-1',
        metadata: mergeIngestKeyMetadata(
          current.metadata,
          'response',
          'function respond() { return { status: 200, body: "ok" }; }',
        ),
      }));
      secondPromise = result.current.save((current) => ({
        id: 'key-1',
        metadata: mergeIngestKeyMetadata(
          current.metadata,
          'transform',
          'function transform(e) { return { name: "x", data: e }; }',
        ),
      }));
      await Promise.resolve();
    });

    // Only the first mutation should be in flight until it completes.
    expect(calls).toHaveLength(1);
    expect(calls[0]?.variables.input.metadata).toEqual({
      transform: 'function transform(e) { return e; }',
      response: 'function respond() { return { status: 200, body: "ok" }; }',
    });

    await act(async () => {
      calls[0]?.resolve({
        data: {
          updateIngestKey: makeKey(calls[0].variables.input.metadata),
        },
      });
      await firstPromise;
    });

    expect(calls).toHaveLength(2);
    expect(calls[1]?.variables.input.metadata).toEqual({
      transform: 'function transform(e) { return { name: "x", data: e }; }',
      response: 'function respond() { return { status: 200, body: "ok" }; }',
    });

    await act(async () => {
      calls[1]?.resolve({
        data: {
          updateIngestKey: makeKey(calls[1].variables.input.metadata),
        },
      });
      await secondPromise;
    });

    expect(result.current.state?.metadata).toEqual({
      transform: 'function transform(e) { return { name: "x", data: e }; }',
      response: 'function respond() { return { status: 200, body: "ok" }; }',
    });
  });

  it('keeps cleared metadata as an empty object and preserves prior state on error', async () => {
    mocks.updateIngestKey
      .mockResolvedValueOnce({
        data: { updateIngestKey: makeKey({}) },
      })
      .mockResolvedValueOnce({
        error: new Error('invalid js'),
      });

    const initial = makeKey({
      response: 'function respond() { return { status: 200, body: "ok" }; }',
    });
    const wrapper = ({ children }: { children: ReactNode }) => (
      <Provider initialState={initial}>{children}</Provider>
    );
    const { result } = renderHook(() => useContext(Context), { wrapper });

    await act(async () => {
      await result.current.save((current) => ({
        id: 'key-1',
        metadata: mergeIngestKeyMetadata(
          current.metadata,
          'response',
          undefined,
        ),
      }));
    });

    expect(result.current.state?.metadata).toEqual({});

    await act(async () => {
      const res = await result.current.save((current) => ({
        id: 'key-1',
        metadata: mergeIngestKeyMetadata(current.metadata, 'response', 'bad'),
      }));
      expect(res.error).toBeDefined();
    });

    expect(result.current.state?.metadata).toEqual({});
  });
});
