// A datetime-local input yields the browser's wall clock with no zone
// ("2026-12-06T14:15", or with seconds "2026-12-06T14:15:30"), and the
// Activity table shows created_at in that same local time. The server reads a
// zoneless bound as UTC, so the bound is sent as the UTC instant the user's
// wall clock names instead.

/** localBoundToUTC turns a datetime-local value into an RFC3339 UTC instant
 *  for time_from / time_to. An empty or unparseable value gives undefined
 *  (no bound). With `end`, the bound covers the whole last unit the input
 *  names: the server's upper bound is inclusive, so "To 14:45" includes a
 *  request at 14:45:30 (a value with seconds covers that whole second). */
export function localBoundToUTC(value: string, end = false): string | undefined {
  const raw = value.trim();
  if (raw === '') return undefined;
  const at = new Date(raw);
  if (Number.isNaN(at.getTime())) return undefined;
  if (end) {
    // "YYYY-MM-DDTHH:MM" names a minute, a value with seconds names a second.
    const unitMs = /T\d{2}:\d{2}$/.test(raw) ? 60_000 : 1_000;
    at.setTime(at.getTime() + unitMs - 1);
  }
  return at.toISOString();
}
