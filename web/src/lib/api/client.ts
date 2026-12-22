/**
 * Minimal fetch wrapper for the Orbit API. It sends the CSRF
 * token on state-changing requests, optional If-Match revisions, and turns
 * problem documents into ApiError.
 */
import { parseProblem, type FieldError } from './problem'

export type { FieldError }

export class ApiError extends Error {
  status: number
  code: string
  requestId?: string
  fields: FieldError[]
  details: unknown

  constructor(status: number, code: string, message: string, requestId?: string, details?: unknown) {
    super(message)
    this.status = status
    this.code = code
    this.requestId = requestId
    this.details = details
    const f = (details as { fields?: FieldError[] } | undefined)?.fields
    this.fields = Array.isArray(f) ? f : []
  }

  /** fieldErrors maps body field names to messages for inline display. */
  fieldErrors(): Record<string, string> {
    const out: Record<string, string> = {}
    for (const f of this.fields) {
      if (f.field && !out[f.field]) out[f.field] = f.message
    }
    return out
  }
}

/** apiError is the ApiError for an error answer; `fallback` is the message when the body has none. */
export function apiError(status: number, body: unknown, requestId: string | null, fallback: string): ApiError {
  const p = parseProblem(body)
  return new ApiError(status, p.code ?? 'error', p.detail ?? `${fallback} (HTTP ${status})`, p.request_id ?? requestId ?? undefined, p.details)
}

let csrf = ''
export function setCSRFToken(t: string) {
  csrf = t
}

/** csrfToken returns the current session's CSRF token for raw fetches (uploads). */
export function csrfToken() {
  return csrf
}

export interface RequestOptions {
  method?: string
  body?: unknown
  ifMatch?: string
  query?: Record<string, string | number | boolean | undefined | null>
  signal?: AbortSignal
  /** The write may be queued while offline (lib/offline). Item updates opt in by path; creates opt in here. */
  offline?: boolean
  /**
   * `Idempotency-Key` for create-item and capture: one key per user intent,
   * kept across retries and offline replays, so a create the server already
   * applied answers 200 with the same item instead of making a second one.
   */
  idempotencyKey?: string
}

export const API_PREFIX = '/api/v1'

/** A write handed to the offline queue: `before` sending (offline, or earlier writes to it wait) or after it `failed` to reach the server. */
export interface OfflineRequest {
  method: string
  path: string
  body?: unknown
  ifMatch?: string
  idempotencyKey?: string
  optIn: boolean
  phase: 'before' | 'failed'
}

/** Returns the stand-in response when the write was queued, or undefined to send (or fail) as usual. */
export type OfflineHandler = (req: OfflineRequest) => Promise<unknown> | undefined

let offlineHandler: OfflineHandler | undefined

/** setOfflineHandler installs the offline write queue (lib/offline/index.ts). */
export function setOfflineHandler(h: OfflineHandler | undefined) {
  offlineHandler = h
}

export async function api<T>(path: string, opts: RequestOptions = {}): Promise<T> {
  const method = opts.method ?? 'GET'
  const url = new URL(API_PREFIX + path, window.location.origin)
  for (const [k, v] of Object.entries(opts.query ?? {})) {
    if (v !== undefined && v !== null && v !== '') url.searchParams.set(k, String(v))
  }
  const headers: Record<string, string> = { Accept: 'application/json' }
  if (opts.body !== undefined) headers['Content-Type'] = 'application/json'
  if (method !== 'GET' && method !== 'HEAD' && csrf) headers['X-CSRF-Token'] = csrf
  if (opts.ifMatch) headers['If-Match'] = opts.ifMatch
  if (opts.idempotencyKey) headers['Idempotency-Key'] = opts.idempotencyKey
  const write = method !== 'GET' && method !== 'HEAD'
  const offline = (phase: OfflineRequest['phase']) =>
    write && offlineHandler ? (offlineHandler({ method, path, body: opts.body, ifMatch: opts.ifMatch, idempotencyKey: opts.idempotencyKey, optIn: !!opts.offline, phase }) as Promise<T> | undefined) : undefined
  const queued = offline('before')
  if (queued) return queued
  let res: Response
  try {
    res = await fetch(url, {
      method,
      headers,
      body: opts.body === undefined ? undefined : JSON.stringify(opts.body),
      credentials: 'same-origin',
      signal: opts.signal,
    })
  } catch (e) {
    if ((e as Error).name === 'AbortError') throw e
    const later = offline('failed')
    if (later) return later
    throw new ApiError(0, 'network_error', 'Orbit could not be reached. Check that the server is running and try again.')
  }
  if (res.status === 204) return undefined as T
  const text = await res.text()
  const data = text ? safeJSON(text) : undefined
  if (!res.ok) {
    throw apiError(res.status, data, res.headers.get('X-Request-ID'), 'Request failed')
  }
  const etag = res.headers.get('ETag')
  if (etag && data && typeof data === 'object' && !Array.isArray(data)) {
    Object.defineProperty(data, '__etag', { value: etag, enumerable: false })
  }
  if (res.headers.get('Idempotent-Replayed') === 'true' && data && typeof data === 'object' && !Array.isArray(data)) {
    Object.defineProperty(data, '__replayed', { value: true, enumerable: false })
  }
  return data as T
}

function safeJSON(t: string): unknown {
  try {
    return JSON.parse(t)
  } catch {
    return undefined
  }
}

/** etagOf returns the ETag captured from the response that produced obj. */
export function etagOf(obj: unknown): string | undefined {
  return (obj as { __etag?: string } | undefined)?.__etag
}

/** wasReplayed tells a create the server had already applied (same Idempotency-Key: 200 with `Idempotent-Replayed`) from a new one. */
export function wasReplayed(obj: unknown): boolean {
  return (obj as { __replayed?: boolean } | undefined)?.__replayed === true
}

/** errorMessage returns a user-facing message with the request id for support. */
export function errorMessage(e: unknown): string {
  if (e instanceof ApiError) return e.requestId ? `${e.message} (request ${e.requestId})` : e.message
  return 'Something went wrong. Try again.'
}
