import { describe, expect, it } from 'vitest';

import { daysRemainingLabel, formatPeriod } from './CreditsOverview';

describe('formatPeriod', () => {
  it.each([
    // The end is exclusive, and dates are UTC whatever the local timezone.
    ['2026-11-01T00:00:00Z', '2026-12-01T00:00:00Z', 'November 1–30'],
    ['2027-02-01T00:00:00Z', '2027-03-01T00:00:00Z', 'February 1–28'],
    ['2026-11-15T00:00:00Z', '2026-12-15T00:00:00Z', 'Nov 15 – Dec 14'],
    ['2026-12-01T00:00:00Z', '2027-01-01T00:00:00Z', 'December 1–31'],
  ])('%s to %s', (start, end, want) => {
    expect(formatPeriod(new Date(start), new Date(end))).toBe(want);
  });
});

describe('daysRemainingLabel', () => {
  const end = new Date('2026-12-01T00:00:00Z');
  it.each([
    ['2026-11-04T12:00:00Z', '27 days remaining'],
    ['2026-11-30T23:00:00Z', '1 day remaining'],
    ['2026-12-01T00:00:00Z', '0 days remaining'],
  ])('at %s', (now, want) => {
    expect(daysRemainingLabel(end, new Date(now))).toBe(want);
  });
});
