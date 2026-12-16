import { describe, expect, it } from 'vitest';

import { defaultResponse, mergeIngestKeyMetadata } from './transformHelpers';

describe('mergeIngestKeyMetadata', () => {
  it('preserves response and other keys when updating transform', () => {
    const existing = {
      transform: 'function transform(evt) { return evt; }',
      response: 'function respond() { return { status: 200, body: "ok" }; }',
      custom: { keep: true },
    };

    expect(
      mergeIngestKeyMetadata(
        existing,
        'transform',
        'function transform(evt) { return { name: "x", data: evt }; }',
      ),
    ).toEqual({
      transform: 'function transform(evt) { return { name: "x", data: evt }; }',
      response: 'function respond() { return { status: 200, body: "ok" }; }',
      custom: { keep: true },
    });
  });

  it('preserves transform when adding or updating response', () => {
    const existing = {
      transform: 'function transform(evt) { return evt; }',
    };

    expect(
      mergeIngestKeyMetadata(
        existing,
        'response',
        'function respond() { return { status: 200, body: "ok" }; }',
      ),
    ).toEqual({
      transform: 'function transform(evt) { return evt; }',
      response: 'function respond() { return { status: 200, body: "ok" }; }',
    });
  });

  it('removes only the cleared key and keeps sibling keys', () => {
    const existing = {
      transform: 'function transform(evt) { return evt; }',
      response: 'function respond() { return { status: 200, body: "ok" }; }',
    };

    expect(mergeIngestKeyMetadata(existing, 'response', undefined)).toEqual({
      transform: 'function transform(evt) { return evt; }',
    });
    expect(mergeIngestKeyMetadata(existing, 'transform', '')).toEqual({
      response: 'function respond() { return { status: 200, body: "ok" }; }',
    });
  });

  it('returns an empty object when removing the last key', () => {
    expect(
      mergeIngestKeyMetadata({ response: 'fn' }, 'response', undefined),
    ).toEqual({});
    expect(mergeIngestKeyMetadata(null, 'transform', '')).toEqual({});
  });
});

describe('defaultResponse', () => {
  it('validates hub.verify_token and rejects unauthorized GET requests', () => {
    expect(defaultResponse).toContain('hub.verify_token');
    expect(defaultResponse).toContain('YOUR_VERIFY_TOKEN');
    expect(defaultResponse).toContain('403');
  });
});
