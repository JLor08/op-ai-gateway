// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Shared transport primitives used by every domain module below: the Fetcher
// type, the request/requestBinary/requestText helpers, the SSE reconnect
// scaffold, and the query-string builder. Kept import-free (no cross-domain
// types) so every domain module can depend on it without creating cycles.

export type Fetcher = typeof fetch;

export class PortalApiError extends Error {
  status: number;
  code: string;
  // The agent feature a runtime.agent_feature_missing refusal names beside its
  // code (error.feature on the wire); undefined for every other error.
  feature?: string;
  // Fields a relayed storage-listener answer keeps at its top level beside the
  // error envelope: the bytes the listener holds (upload.offset_mismatch), its
  // own error code (upload.session_failed) and the Retry-After header in
  // seconds. Undefined for every other error.
  receivedBytes?: number;
  errorCode?: string;
  retryAfterSeconds?: number;

  constructor(status: number, code: string, message: string, feature?: string) {
    super(message);
    this.name = 'PortalApiError';
    this.status = status;
    this.code = code;
    if (feature !== undefined) this.feature = feature;
  }
}

export function buildQueryString(params: Record<string, string | number | undefined>): string {
  const search = new URLSearchParams();
  for (const [key, value] of Object.entries(params)) {
    if (value === undefined || value === '') continue;
    search.set(key, String(value));
  }
  const query = search.toString();
  return query ? `?${query}` : '';
}

// Shared reconnect-with-backoff scaffold for the SSE subscription methods
// across the domain modules (subscribeActivity, subscribeServerPerf,
// subscribeModelServers, subscribeLogs, subscribeBenchmark). Opens `url` with
// credentials, wires one named-event listener per `handlers` entry (resetting
// the backoff attempt counter before every dispatch, matching each event
// handler's original `attempt = 0` line), retries with exponential backoff
// (1000 * 2**attempt, capped at 30000ms) on error, and returns an idempotent
// unsubscribe that stops further reconnects, clears any pending timer, and
// closes the live source. `opts.onOpen` fires on every (re)open with whether a
// prior connection had already succeeded (true only from the second open
// onward, i.e. a genuine reconnect rather than the initial connect);
// `opts.onError` fires when the connection drops, before a reconnect is
// scheduled.
export function subscribeSSE(
  url: string,
  handlers: Record<string, (e: MessageEvent) => void>,
  opts?: { onOpen?: (reconnected: boolean) => void; onError?: () => void },
): () => void {
  let source: EventSource | null = null;
  let attempt = 0;
  let timer: ReturnType<typeof setTimeout> | null = null;
  let stopped = false;
  let hasConnected = false;

  const open = () => {
    if (stopped) return;
    source = new EventSource(url, { withCredentials: true });
    source.onopen = () => {
      attempt = 0;
      opts?.onOpen?.(hasConnected);
      hasConnected = true;
    };
    for (const [type, handler] of Object.entries(handlers)) {
      source.addEventListener(type, (e: Event) => {
        attempt = 0;
        handler(e as MessageEvent);
      });
    }
    source.onerror = () => {
      source?.close();
      source = null;
      if (stopped) return;
      opts?.onError?.();
      const delay = Math.min(1000 * 2 ** attempt, 30000);
      attempt += 1;
      timer = setTimeout(open, delay);
    };
  };
  open();

  return () => {
    stopped = true;
    if (timer) clearTimeout(timer);
    source?.close();
    source = null;
  };
}

export async function request<T>(
  fetcher: Fetcher,
  path: string,
  options: {
    method?: string;
    body?: unknown;
    headers?: Record<string, string>;
    signal?: AbortSignal;
  } = {},
): Promise<T> {
  const headers: Record<string, string> = { ...options.headers };
  const init: RequestInit = { headers, credentials: 'include' };
  if (options.signal) init.signal = options.signal;
  if (options.method) {
    init.method = options.method;
  }
  const isMutating = options.method && options.method !== 'GET';
  if (isMutating) {
    headers['X-OP-CSRF'] = '1';
  }
  if (options.body instanceof FormData) {
    // The browser sets the multipart Content-Type (with its boundary) itself.
    init.body = options.body;
  } else if (options.body !== undefined) {
    headers['Content-Type'] = 'application/json';
    init.body = JSON.stringify(options.body);
  }
  const response = await fetcher(path, init);
  const payload = await readJSON(response);
  if (!response.ok) {
    const error = isErrorPayload(payload) ? payload.error : undefined;
    // A 413 without a JSON error body is a proxy's size limit (nginx answers
    // with an HTML page), not an unknown failure: name it.
    const fallbackCode = response.status === 413 ? 'request.body_too_large' : 'request.failed';
    throw new PortalApiError(
      response.status,
      error?.code ?? fallbackCode,
      error?.message ?? (response.statusText || 'request failed'),
      typeof error?.feature === 'string' ? error.feature : undefined,
    );
  }
  if (payload === null) {
    throw new PortalApiError(response.status, 'request.invalid_response', 'invalid JSON response');
  }
  return payload as T;
}

// The PortalApiError of a failed raw-body request: the error envelope plus the
// relayed top-level fields and the Retry-After hint.
function rawBodyError(response: Response, payload: unknown): PortalApiError {
  const error = isErrorPayload(payload) ? payload.error : undefined;
  const fallbackCode = response.status === 413 ? 'request.body_too_large' : 'request.failed';
  const err = new PortalApiError(
    response.status,
    error?.code ?? fallbackCode,
    error?.message ?? (response.statusText || 'request failed'),
  );
  const top = payload && typeof payload === 'object' ? (payload as Record<string, unknown>) : {};
  if (typeof top.received_bytes === 'number') err.receivedBytes = top.received_bytes;
  if (typeof top.error_code === 'string' && top.error_code !== '') err.errorCode = top.error_code;
  const retryAfter = Number(response.headers.get('Retry-After'));
  if (Number.isFinite(retryAfter) && retryAfter > 0) err.retryAfterSeconds = retryAfter;
  return err;
}

// PUT/POST of a raw Blob body (an upload chunk). Sets the same session cookie
// and X-OP-CSRF header as request<T>; the browser derives Content-Length from
// the Blob. A failure throws a PortalApiError that also carries the relayed
// top-level fields (received_bytes, error_code) and the Retry-After header, so
// the upload engine can resync after an offset mismatch or honour the hint.
export async function requestRawBody<T>(
  fetcher: Fetcher,
  path: string,
  options: { method: string; body: Blob; signal?: AbortSignal; contentType?: string },
): Promise<T> {
  const headers: Record<string, string> = {
    'X-OP-CSRF': '1',
    'Content-Type': options.contentType ?? 'application/octet-stream',
  };
  const init: RequestInit = {
    method: options.method,
    headers,
    credentials: 'include',
    body: options.body,
  };
  if (options.signal) init.signal = options.signal;
  const response = await fetcher(path, init);
  const payload = await readJSON(response);
  if (!response.ok) throw rawBodyError(response, payload);
  if (payload === null) {
    throw new PortalApiError(response.status, 'request.invalid_response', 'invalid JSON response');
  }
  return payload as T;
}

// Counterpart to request<T> for an endpoint that answers 204 No Content on
// success: request<T> treats an empty body as an invalid response, so a delete
// that returns nothing needs its own reader. A failure still carries the JSON
// error body and throws the same PortalApiError.
export async function requestNoContent(
  fetcher: Fetcher,
  path: string,
  options: { method?: string; body?: unknown } = {},
): Promise<void> {
  const headers: Record<string, string> = {};
  const init: RequestInit = { headers, credentials: 'include' };
  if (options.method) {
    init.method = options.method;
  }
  if (options.method && options.method !== 'GET') {
    headers['X-OP-CSRF'] = '1';
  }
  if (options.body !== undefined) {
    headers['Content-Type'] = 'application/json';
    init.body = JSON.stringify(options.body);
  }
  const response = await fetcher(path, init);
  if (response.ok) return;
  const payload = await readJSON(response);
  const error = isErrorPayload(payload) ? payload.error : undefined;
  const fallbackCode = response.status === 413 ? 'request.body_too_large' : 'request.failed';
  throw new PortalApiError(
    response.status,
    error?.code ?? fallbackCode,
    error?.message ?? (response.statusText || 'request failed'),
    typeof error?.feature === 'string' ? error.feature : undefined,
  );
}

// Binary counterpart to request<T> for an endpoint that answers with raw bytes (a synthesized
// audio clip) rather than JSON -- reading that body as JSON would throw on perfectly valid
// audio. The request is set up exactly like request<T>'s (session cookie, X-OP-CSRF on a mutating
// method, a JSON body when one is given); only the SUCCESS body differs, handed back as a Blob
// whose type is the response's Content-Type. A failure still carries a JSON error body, parsed
// into the same PortalApiError request<T> throws, fallback codes included.
export async function requestBinary(
  fetcher: Fetcher,
  path: string,
  options: { method?: string; body?: unknown } = {},
): Promise<Blob> {
  const headers: Record<string, string> = {};
  const init: RequestInit = { headers, credentials: 'include' };
  if (options.method) {
    init.method = options.method;
  }
  const isMutating = options.method && options.method !== 'GET';
  if (isMutating) {
    headers['X-OP-CSRF'] = '1';
  }
  if (options.body !== undefined) {
    headers['Content-Type'] = 'application/json';
    init.body = JSON.stringify(options.body);
  }
  const response = await fetcher(path, init);
  if (!response.ok) {
    const payload = await readJSON(response);
    const error = isErrorPayload(payload) ? payload.error : undefined;
    const fallbackCode = response.status === 413 ? 'request.body_too_large' : 'request.failed';
    throw new PortalApiError(
      response.status,
      error?.code ?? fallbackCode,
      error?.message ?? (response.statusText || 'request failed'),
    );
  }
  return response.blob();
}

// GET-only counterpart to request<T> for an endpoint that returns plain text
// (PEM material, a generated configuration file) rather than JSON -- reading the
// body as JSON here would throw on perfectly valid non-JSON text. Mirrors
// downloadAgentBinary's error handling exactly: a bare fetcher call, credentials
// included, and on !response.ok a PortalApiError carrying the JSON error body's
// CODE (falling back to a generic one when the error body itself is not JSON),
// so a caller can distinguish e.g. a 409 from a 404 from a generic 500.
export async function requestText(fetcher: Fetcher, path: string): Promise<string> {
  const response = await fetcher(path, { credentials: 'include' });
  if (!response.ok) {
    const payload = await response.json().catch(() => null);
    const error =
      payload && typeof payload === 'object'
        ? (payload as { error?: { code?: string; message?: string } }).error
        : undefined;
    throw new PortalApiError(
      response.status,
      error?.code ?? 'request.failed',
      error?.message ?? 'request failed',
    );
  }
  return response.text();
}

async function readJSON(response: Response): Promise<unknown> {
  const text = await response.text();
  if (text.trim() === '') {
    return null;
  }
  try {
    return JSON.parse(text) as unknown;
  } catch {
    return null;
  }
}

function isErrorPayload(
  payload: unknown,
): payload is { error: { code?: string; message?: string; feature?: unknown } } {
  if (!payload || typeof payload !== 'object' || !('error' in payload)) {
    return false;
  }
  const error = (payload as { error: unknown }).error;
  return !!error && typeof error === 'object';
}
