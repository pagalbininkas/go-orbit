import 'fake-indexeddb/auto'
import { QueryClient } from '@tanstack/react-query'
import { afterAll, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest'
import { findCachedItem } from '@/features/items/cache'
import { createItemActions } from '@/features/items/mutations'
import { jsonResponse, makeItem, pages } from '@/features/items/test-fixtures'
import { createFromComposer } from '@/features/composer/useCreateItem'
import { api, ApiError, setOfflineHandler } from '@/lib/api/client'
import { qk } from '@/lib/api/queries'
import { flushNow, getQueue, isQueued, startOffline } from './index'

/**
 * The offline layer end to end on the page side: the client hook queues item
 * writes, the optimistic copy stays, and replay stores the server's answers.
 */

const toastMock = vi.hoisted(() => Object.assign(vi.fn(), { success: vi.fn(), error: vi.fn(), info: vi.fn(), dismiss: vi.fn() }))
vi.mock('sonner', () => ({ toast: toastMock }))

interface Call {
  method: string
  path: string
  ifMatch: string | null
  csrf: string | null
  idempotencyKey: string | null
  body: any // eslint-disable-line @typescript-eslint/no-explicit-any
}

let online = true
let reachable = true
let calls: Call[] = []
let respond: (c: Call) => Response | Promise<Response> = () => jsonResponse(500, {})
const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
const session = { authenticated: true, kind: 'user', user: { id: 'usr_1', username: 'demo' }, permissions: ['items.read', 'items.write'], csrf_token: 'tok', auth_config: {} }

beforeAll(async () => {
  Object.defineProperty(navigator, 'onLine', { configurable: true, get: () => online })
  vi.stubGlobal(
    'fetch',
    vi.fn(async (url: URL | string, init: RequestInit = {}) => {
      if (!online || !reachable) throw new TypeError('Failed to fetch')
      const u = new URL(String(url))
      const h = new Headers(init.headers)
      const c: Call = { method: init.method ?? 'GET', path: u.pathname.replace('/api/v1', '') + u.search, ifMatch: h.get('If-Match'), csrf: h.get('X-CSRF-Token'), idempotencyKey: h.get('Idempotency-Key'), body: init.body ? JSON.parse(String(init.body)) : undefined }
      if (c.path === '/session') return jsonResponse(200, session)
      calls.push(c)
      return respond(c)
    }),
  )
  await startOffline(qc, { timeoutMs: 500 })
})

afterAll(() => {
  setOfflineHandler(undefined)
  vi.unstubAllGlobals()
})

beforeEach(async () => {
  online = true
  reachable = true
  calls = []
  toastMock.mockClear()
  toastMock.success.mockClear()
  toastMock.error.mockClear()
  await getQueue()!.clear()
  qc.removeQueries({ queryKey: qk.items })
  qc.setQueryData(qk.itemList({ view: 'today' }), pages([makeItem({ id: 'itm_a', title: 'Buy milk', revision: 4 }), makeItem({ id: 'itm_b', title: 'Eggs', revision: 2 })]))
})

const status = (id: string) => findCachedItem(qc, id)?.status

describe('offline write queue (page)', () => {
  it('queues a completion made offline, keeps it done, and replays it when back online', async () => {
    online = false
    const actions = createItemActions(qc)
    await actions.complete(findCachedItem(qc, 'itm_a')!)
    expect(status('itm_a')).toBe('done')
    expect(getQueue()!.count()).toBe(1)
    expect(calls).toEqual([])
    expect(toastMock.error).not.toHaveBeenCalled()

    online = true
    respond = () => jsonResponse(200, makeItem({ id: 'itm_a', title: 'Buy milk', status: 'done', revision: 5 }))
    window.dispatchEvent(new Event('online'))
    await vi.waitFor(() => expect(getQueue()!.count()).toBe(0))
    expect(calls.map((c) => `${c.method} ${c.path}`)).toContain('POST /items/itm_a/complete')
    expect(calls.find((c) => c.method === 'POST')!.csrf).toBe('tok')
    expect(findCachedItem(qc, 'itm_a')).toMatchObject({ status: 'done', revision: 5 })
    await vi.waitFor(() => expect(toastMock.success).toHaveBeenCalledWith('Offline change synced.'))
  })

  it('keeps later writes for the same item behind earlier ones, with the server revision', async () => {
    online = false
    const actions = createItemActions(qc)
    await actions.complete(findCachedItem(qc, 'itm_a')!)
    await actions.update(findCachedItem(qc, 'itm_a')!, { title: 'Buy oat milk' })
    expect(findCachedItem(qc, 'itm_a')).toMatchObject({ status: 'done', title: 'Buy oat milk', revision: 6 })
    online = true
    respond = (c) => jsonResponse(200, makeItem({ id: 'itm_a', status: 'done', title: c.method === 'PATCH' ? 'Buy oat milk' : 'Buy milk', revision: c.method === 'PATCH' ? 11 : 10 }))
    await flushNow()
    const writes = calls.filter((c) => c.method !== 'GET')
    expect(writes.map((c) => [c.method, c.path, c.ifMatch])).toEqual([
      ['POST', '/items/itm_a/complete', null],
      ['PATCH', '/items/itm_a', '"r10"'],
    ])
  })

  it('queues a write that fails to reach the server while the browser says online', async () => {
    reachable = false
    await createItemActions(qc).triage(findCachedItem(qc, 'itm_b')!)
    expect(getQueue()!.pending()[0]).toMatchObject({ kind: 'triage', itemId: 'itm_b', ambiguous: true, title: 'Eggs' })
    expect(toastMock.error).not.toHaveBeenCalled()
    await flushNow() // still unreachable: kept
    expect(getQueue()!.count()).toBe(1)
  })

  it('drops a conflicting change and tells the user which item', async () => {
    online = false
    await createItemActions(qc).update(findCachedItem(qc, 'itm_a')!, { due_at: '2026-11-16T09:00:00Z' })
    online = true
    respond = (c) => (c.method === 'PATCH' ? jsonResponse(412, { code: 'precondition_failed', detail: 'changed' }) : jsonResponse(200, { items: [] }))
    const r = await flushNow()
    expect(r).toMatchObject({ dropped: 1, remaining: 0 })
    expect(toastMock.error).toHaveBeenCalledWith('“Buy milk” changed elsewhere, so your offline change was not applied.', expect.anything())
  })

  it('re-applies waiting changes when a refetch brings the server copy back', async () => {
    online = false
    await createItemActions(qc).complete(findCachedItem(qc, 'itm_a')!)
    // A refetch (e.g. on reconnect, before replay) returns the item still open.
    qc.setQueryData(qk.itemList({ view: 'today' }), pages([makeItem({ id: 'itm_a', title: 'Buy milk', revision: 4 })]))
    expect(status('itm_a')).toBe('done')
    expect(findCachedItem(qc, 'itm_a')!.revision).toBe(5)
  })

  it('queues a composer create offline under its Idempotency-Key, and creates it on replay with the same key', async () => {
    online = false
    const res = await createFromComposer({ title: 'Bread' }, 'key-1')
    expect(isQueued(res)).toBe(true)
    expect(getQueue()!.pending()[0]).toMatchObject({ kind: 'create', key: 'key-1', title: 'Bread', body: { title: 'Bread' } })
    online = true
    respond = (c) => (c.method === 'POST' ? jsonResponse(201, makeItem({ id: 'itm_new', title: 'Bread' })) : jsonResponse(200, { items: [] }))
    await flushNow()
    const posts = calls.filter((c) => c.method === 'POST')
    expect(posts.map((c) => c.body)).toEqual([{ title: 'Bread' }])
    expect(posts.map((c) => c.idempotencyKey)).toEqual(['key-1'])
  })

  it('sends the same Idempotency-Key again when a create failed mid-request and replays', async () => {
    reachable = false
    const res = await createFromComposer({ title: 'Jam' }, 'key-2')
    expect(isQueued(res)).toBe(true)
    expect(getQueue()!.pending()[0]).toMatchObject({ kind: 'create', key: 'key-2', ambiguous: true })
    reachable = true
    // The first attempt did reach the server: it answers the replay with the same item.
    respond = (c) => (c.method === 'POST' ? jsonResponse(200, makeItem({ id: 'itm_jam', title: 'Jam' })) : jsonResponse(200, { items: [] }))
    expect(await flushNow()).toMatchObject({ applied: 1, remaining: 0 })
    expect(calls.filter((c) => c.method === 'POST').map((c) => c.idempotencyKey)).toEqual(['key-2'])
    expect(calls.some((c) => c.method === 'GET' && c.path.startsWith('/items?'))).toBe(false)
  })

  it('leaves other writes alone: they fail offline as before', async () => {
    online = false
    await expect(api('/items/itm_a', { method: 'DELETE' })).rejects.toBeInstanceOf(ApiError)
    await expect(api('/items', { method: 'POST', body: { title: 'not opted in' } })).rejects.toMatchObject({ code: 'network_error' })
    await expect(api('/items/itm_a', { method: 'PATCH', body: { reminders: [] }, ifMatch: '"r4"' })).rejects.toMatchObject({ code: 'network_error' })
    expect(getQueue()!.count()).toBe(0)
  })

  it('sends online writes straight through when nothing waits for that item', async () => {
    respond = () => jsonResponse(200, makeItem({ id: 'itm_a', status: 'done', revision: 5 }))
    await createItemActions(qc).complete(findCachedItem(qc, 'itm_a')!)
    expect(getQueue()!.count()).toBe(0)
    expect(calls.map((c) => c.path)).toContain('/items/itm_a/complete')
  })
})
