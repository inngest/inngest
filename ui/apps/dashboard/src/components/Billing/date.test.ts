import { afterEach, describe, expect, it, vi } from 'vitest';

const originalTZ = process.env.TZ;

afterEach(() => {
  if (originalTZ === undefined) {
    delete process.env.TZ;
  } else {
    process.env.TZ = originalTZ;
  }
});

describe('formatPaymentDueDate', () => {
  describe.each(['America/Los_Angeles', 'Asia/Tokyo', 'UTC'])(
    'with TZ=%s',
    (tz) => {
      it.each([
        // Midnight UTC stays on the UTC calendar day regardless of local timezone.
        ['2027-01-01T00:00:00Z', 'January 1, 2027'],
        ['2026-12-01T00:00:00Z', 'December 1, 2026'],
        ['2026-12-31T23:59:59Z', 'December 31, 2026'],
        ['2026-07-15T12:00:00Z', 'July 15, 2026'],
      ])('%s -> %s', async (iso, want) => {
        process.env.TZ = tz;
        vi.resetModules();
        const { formatPaymentDueDate } = await import('./date');
        expect(formatPaymentDueDate(new Date(iso))).toBe(want);
      });
    },
  );
});
