import { describe, expect, it } from 'vitest';
import { localBoundToUTC } from './activityTimeBounds';

// The tests hold in any zone the suite runs in: they check that the UTC
// instant sent names the same local wall clock the user typed.
describe('localBoundToUTC', () => {
  it('sends the local wall clock as a UTC instant', () => {
    const out = localBoundToUTC('2026-12-06T14:15');
    expect(out).toMatch(/Z$/);
    const at = new Date(out!);
    expect([at.getFullYear(), at.getMonth(), at.getDate(), at.getHours(), at.getMinutes()]).toEqual(
      [2026, 11, 6, 14, 15],
    );
    expect(at.getSeconds()).toBe(0);
    expect(out).toBe(new Date(2026, 11, 6, 14, 15).toISOString());
  });

  it('keeps a summer-time date on its own offset', () => {
    expect(localBoundToUTC('2026-07-01T09:00')).toBe(new Date(2026, 6, 1, 9, 0).toISOString());
  });

  it('covers the whole last minute (or second) of an upper bound', () => {
    expect(localBoundToUTC('2026-12-06T14:45', true)).toBe(
      new Date(2026, 11, 6, 14, 45, 59, 999).toISOString(),
    );
    expect(localBoundToUTC('2026-12-06T14:45:30', true)).toBe(
      new Date(2026, 11, 6, 14, 45, 30, 999).toISOString(),
    );
    expect(localBoundToUTC('2026-12-06T14:45:30')).toBe(
      new Date(2026, 11, 6, 14, 45, 30).toISOString(),
    );
  });

  it('gives no bound for an empty or unparseable value', () => {
    expect(localBoundToUTC('')).toBeUndefined();
    expect(localBoundToUTC('  ')).toBeUndefined();
    expect(localBoundToUTC('garbage', true)).toBeUndefined();
  });
});
