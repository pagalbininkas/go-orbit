import * as React from 'react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act, renderHook } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { fetchLinkPreview, previewsPaused, PREVIEW_DEBOUNCE_MS, resetPreviewLimits, useLinkPreview } from './link-preview'

const ok = (url: string) => ({ url, status: 'ok', title: 'Kitchen tap repair', site_name: 'Example', cached: false, fetched_at: '2026-12-08T10:00:00Z', expires_at: '2026-12-15T10:00:00Z' })
let calls: { url: string; signal?: AbortSignal | null }[]
let respond: (url: string) => Response | Promise<Response>

beforeEach(() => {
  resetPreviewLimits()
  calls = []
  respond = (u) => Response.json(ok(u))
  vi.stubGlobal(
    'fetch',
    vi.fn(async (_u: URL | string, init: RequestInit = {}) => {
      const url = JSON.parse(String(init.body)).url as string
      calls.push({ url, signal: init.signal })
      return respond(url)
    }),
  )
})
afterEach(() => {
  vi.useRealTimers()
  vi.unstubAllGlobals()
})

describe('fetchLinkPreview', () => {
  it('returns the preview, including a failed one', async () => {
    expect(await fetchLinkPreview('https://example.com/a')).toMatchObject({ title: 'Kitchen tap repair' })
    respond = (u) => Response.json({ ...ok(u), status: 'failed', error: 'timeout', title: undefined })
    expect(await fetchLinkPreview('https://example.com/b')).toMatchObject({ status: 'failed' })
  })

  it('stops asking while rate limited, for as long as the server says', async () => {
    vi.useFakeTimers({ toFake: ['Date'] })
    respond = () => Response.json({ code: 'rate_limited', detail: 'slow down', retry_after_seconds: 30 }, { status: 429 })
    expect(await fetchLinkPreview('https://example.com/a')).toBeNull()
    expect(previewsPaused()).toBe(true)
    expect(await fetchLinkPreview('https://example.com/b')).toBeNull()
    expect(calls).toHaveLength(1)
    vi.setSystemTime(Date.now() + 31_000)
    expect(previewsPaused()).toBe(false)
  })

  it('stops asking for good when the server has previews off', async () => {
    respond = () => Response.json({ code: 'link_previews_disabled', detail: 'off' }, { status: 404 })
    expect(await fetchLinkPreview('https://example.com/a')).toBeNull()
    expect(await fetchLinkPreview('https://example.com/b')).toBeNull()
    expect(calls).toHaveLength(1)
  })
})

describe('useLinkPreview', () => {
  const wrap = () => {
    const qc = new QueryClient()
    return ({ children }: { children: React.ReactNode }) => <QueryClientProvider client={qc}>{children}</QueryClientProvider>
  }

  it('asks once typing has paused, only for the link that stayed', async () => {
    vi.useFakeTimers()
    const { result, rerender } = renderHook(({ url }) => useLinkPreview(url), { wrapper: wrap(), initialProps: { url: 'https://exa' as string | undefined } })
    rerender({ url: 'https://example.com/tap' })
    await act(() => vi.advanceTimersByTimeAsync(PREVIEW_DEBOUNCE_MS - 100))
    expect(calls).toHaveLength(0)
    await act(() => vi.advanceTimersByTimeAsync(200))
    expect(calls.map((c) => c.url)).toEqual(['https://example.com/tap'])
    await act(() => vi.advanceTimersByTimeAsync(0))
    expect(result.current?.title).toBe('Kitchen tap repair')
    rerender({ url: undefined })
    expect(result.current).toBeUndefined()
  })

  it('cancels a request when the link goes away, and shows nothing for a failed preview', async () => {
    vi.useFakeTimers()
    let release!: () => void
    respond = (u) => new Promise((r) => (release = () => r(Response.json({ ...ok(u), status: 'failed', title: undefined, site_name: undefined }))))
    const { result, rerender } = renderHook(({ url }) => useLinkPreview(url), { wrapper: wrap(), initialProps: { url: 'https://example.com/slow' as string | undefined } })
    await act(() => vi.advanceTimersByTimeAsync(PREVIEW_DEBOUNCE_MS + 10))
    expect(calls).toHaveLength(1)
    rerender({ url: 'https://example.com/other' })
    expect(result.current).toBeUndefined()
    release()
    await act(() => vi.advanceTimersByTimeAsync(0))
    expect(result.current).toBeUndefined()
  })
})
