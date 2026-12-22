export interface FieldError {
  field?: string
  message: string
}

/**
 * Orbit answers errors as RFC 9457 problem documents
 * (application/problem+json): `code`, `detail`, `errors` and `request_id`,
 * plus members of the single error (`position`, `expressions`,
 * `current_etag`, `retry_after_seconds`). Used by the page and the service
 * worker, so this file must not touch window or document.
 */
export interface Problem {
  code?: string
  detail?: string
  request_id?: string
  /** The invalid fields and the error's own members, in one object: { fields, position, … }. */
  details?: ProblemDetails
}

export interface ProblemDetails {
  fields?: FieldError[]
  position?: number
  expressions?: { field: string; message: string; position: number }[]
  current_etag?: string
  retry_after_seconds?: number
  [member: string]: unknown
}

const text = (v: unknown) => (typeof v === 'string' && v ? v : undefined)

/** parseProblem reads an error body; anything else (a proxy's HTML page, nothing) gives an empty problem. */
export function parseProblem(body: unknown): Problem {
  if (typeof body !== 'object' || body === null || Array.isArray(body)) return {}
  const { type: _type, title: _title, status: _status, instance: _instance, code, detail, request_id, errors, ...members } = body as Record<string, unknown>
  const details: ProblemDetails = { ...members }
  if (Array.isArray(errors)) details.fields = errors as FieldError[]
  return { code: text(code), detail: text(detail), request_id: text(request_id), details: Object.keys(details).length ? details : undefined }
}
