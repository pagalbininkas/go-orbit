import { afterEach, describe, expect, it, vi } from 'vitest'
import { api, ApiError, setCSRFToken } from './client'

afterEach(() => vi.restoreAllMocks())

describe('api client', () => {
  it('maps a problem document and its field errors', async () => {
    vi.spyOn(globalThis, 'fetch').mockResolvedValue(
      new Response(JSON.stringify({ code: 'validation_failed', detail: 'Invalid', request_id: 'req_1', errors: [{ field: 'name', message: 'required' }] }), { status: 422 }),
    )
    const err = (await api('/x', { method: 'POST', body: {} }).catch((e: unknown) => e)) as ApiError
    expect(err).toBeInstanceOf(ApiError)
    expect(err.code).toBe('validation_failed')
    expect(err.fieldErrors()).toEqual({ name: 'required' })
    expect(err.requestId).toBe('req_1')
  })
  it('keeps the extension members as details', async () => {
    const expressions = [{ field: 'when', message: 'unexpected end', position: 3 }]
    const body = { type: 'about:blank', title: 'Unprocessable Entity', status: 422, code: 'invalid_expression', detail: 'bad', request_id: 'r', errors: [], position: 3, expressions, current_etag: '"r9"', retry_after_seconds: 30 }
    vi.spyOn(globalThis, 'fetch').mockResolvedValue(new Response(JSON.stringify(body), { status: 422, headers: { 'Content-Type': 'application/problem+json' } }))
    const err = (await api('/x').catch((e: unknown) => e)) as ApiError
    expect(err.message).toBe('bad')
    expect(err.details).toEqual({ fields: [], position: 3, expressions, current_etag: '"r9"', retry_after_seconds: 30 })
  })
  it('falls back to the status and header for a body that is not a problem', async () => {
    vi.spyOn(globalThis, 'fetch').mockResolvedValue(new Response('<html>Bad gateway</html>', { status: 502, headers: { 'X-Request-ID': 'req_h' } }))
    const err = (await api('/x').catch((e: unknown) => e)) as ApiError
    expect([err.code, err.message, err.requestId]).toEqual(['error', 'Request failed (HTTP 502)', 'req_h'])
  })
  it('sends the CSRF token and If-Match on writes', async () => {
    const f = vi.spyOn(globalThis, 'fetch').mockResolvedValue(new Response(null, { status: 204 }))
    setCSRFToken('tok')
    await api('/x', { method: 'PATCH', body: { a: 1 }, ifMatch: '"r2"' })
    const init = f.mock.calls[0]![1]!
    const h = init.headers as Record<string, string>
    expect(h['X-CSRF-Token']).toBe('tok')
    expect(h['If-Match']).toBe('"r2"')
  })
  it('reports network failures as a typed error', async () => {
    vi.spyOn(globalThis, 'fetch').mockRejectedValue(new TypeError('failed'))
    const err = (await api('/x').catch((e: unknown) => e)) as ApiError
    expect(err.code).toBe('network_error')
  })
})
