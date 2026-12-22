import { QueryClient } from '@tanstack/react-query'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { qk } from '@/lib/api/queries'
import type { Item } from '@/lib/api/types'
import { findCachedItem, type ItemPages } from './cache'
import { createItemActions, pendingDeletes } from './mutations'
import { jsonResponse, makeItem, pages } from './test-fixtures'

const toastMock = vi.hoisted(() => Object.assign(vi.fn(), { success: vi.fn(), error: vi.fn(), dismiss: vi.fn() }))
vi.mock('sonner', () => ({ toast: toastMock }))

interface Call {
  method: string
  path: string
  ifMatch: string | null
  body: unknown
}

let calls: Call[]
let respond: (c: Call) => Response | Promise<Response>

beforeEach(() => {
  calls = []
  toastMock.mockClear()
  toastMock.success.mockClear()
  toastMock.error.mockClear()
  vi.stubGlobal(
    'fetch',
    vi.fn(async (url: URL | string, init: RequestInit = {}) => {
      const u = new URL(String(url))
      const h = new Headers(init.headers)
      const c: Call = { method: init.method ?? 'GET', path: u.pathname.replace('/api/v1', ''), ifMatch: h.get('If-Match'), body: init.body ? JSON.parse(String(init.body)) : undefined }
      calls.push(c)
      return respond(c)
    }),
  )
})
afterEach(() => {
  vi.unstubAllGlobals()
  vi.useRealTimers()
})

function setup(item: Item = makeItem({ id: 'itm_a', revision: 4 })) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  qc.setQueryData(qk.itemList({ view: 'inbox' }), pages([item, makeItem({ id: 'itm_b', title: 'Other' })]))
  qc.setQueryData(qk.itemList({ view: 'today' }), pages([item]))
  const ids = (view: string) => qc.getQueryData<ItemPages>(qk.itemList({ view }))!.pages.flatMap((p) => p.items.map((i) => i.id))
  return { qc, item, ids, actions: createItemActions(qc, { undoMs: 5000 }) }
}

describe('complete', () => {
  it('shows done at once, stores the server copy and offers Undo', async () => {
    const { qc, item, actions } = setup()
    let release!: () => void
    respond = (c) =>
      c.path === '/items/itm_a/complete'
        ? new Promise((r) => (release = () => r(jsonResponse(200, { ...item, status: 'done', completed_at: '2026-11-15T10:00:00Z', revision: 5 }))))
        : jsonResponse(200, { ...item, status: 'open', revision: 6 })
    const p = actions.complete(item)
    await vi.waitFor(() => expect(calls).toHaveLength(1))
    expect(findCachedItem(qc, 'itm_a')!.status).toBe('done')
    release()
    await p
    expect(findCachedItem(qc, 'itm_a')!.revision).toBe(5)
    expect(toastMock).toHaveBeenCalledWith('Completed', expect.objectContaining({ action: expect.objectContaining({ label: 'Undo' }) }))

    // Undo puts the previous status back.
    const undo = toastMock.mock.calls[0]![1].action.onClick as () => void
    undo()
    await vi.waitFor(() => expect(calls).toHaveLength(2))
    expect(calls[1]).toMatchObject({ method: 'POST', path: '/items/itm_a/reopen' })
    expect(calls[1]!.ifMatch ?? null).toBeNull()
  })

  it('undo puts an in-progress item back in progress after reopening it', async () => {
    const item = makeItem({ id: 'itm_a', revision: 4, status: 'in_progress' })
    const { qc, actions } = setup(item)
    respond = (c) =>
      c.path === '/items/itm_a/complete'
        ? jsonResponse(200, { ...item, status: 'done', revision: 5 })
        : c.path === '/items/itm_a/reopen'
          ? jsonResponse(200, { ...item, status: 'open', revision: 6 })
          : jsonResponse(200, { ...item, status: 'in_progress', revision: 7 })
    await actions.complete(item)
    const undo = toastMock.mock.calls[0]![1].action.onClick as () => void
    undo()
    await vi.waitFor(() => expect(calls).toHaveLength(3))
    expect(calls[1]).toMatchObject({ method: 'POST', path: '/items/itm_a/reopen' })
    expect(calls[2]).toMatchObject({ method: 'PATCH', path: '/items/itm_a', ifMatch: '"r6"', body: { status: 'in_progress' } })
    await vi.waitFor(() => expect(findCachedItem(qc, 'itm_a')!.revision).toBe(7))
  })

  it('toggleDone on a done item reopens it through reopen-item', async () => {
    const item = makeItem({ id: 'itm_a', revision: 4, status: 'done', completed_at: '2026-11-15T10:00:00Z' })
    const { qc, actions } = setup(item)
    respond = () => jsonResponse(200, { ...item, status: 'open', completed_at: null, revision: 5 })
    await actions.toggleDone(item)
    expect(calls.map((c) => [c.method, c.path])).toEqual([['POST', '/items/itm_a/reopen']])
    expect(findCachedItem(qc, 'itm_a')!.status).toBe('open')
  })

  it('rolls back when the server refuses', async () => {
    const { qc, item, actions } = setup()
    respond = () => jsonResponse(500, { code: 'internal', detail: 'boom' })
    await actions.complete(item)
    expect(findCachedItem(qc, 'itm_a')!.status).toBe('open')
    expect(toastMock.error).toHaveBeenCalled()
    expect(toastMock).not.toHaveBeenCalledWith('Completed', expect.anything())
  })
})

describe('update', () => {
  it('sends If-Match with the cached revision', async () => {
    const { item, actions } = setup()
    respond = () => jsonResponse(200, { ...item, title: 'New', revision: 5 })
    await actions.update(item, { title: 'New' })
    expect(calls[0]).toMatchObject({ method: 'PATCH', ifMatch: '"r4"', body: { title: 'New' } })
  })

  it('on 412 rolls back, says the item changed, and refetches it', async () => {
    const { qc, item, actions } = setup()
    qc.setQueryData(qk.item('itm_a'), item)
    respond = (c) => (c.method === 'PATCH' ? jsonResponse(412, { code: 'revision_mismatch', detail: 'changed', current_etag: '"r9"' }) : jsonResponse(200, { ...item, revision: 9, title: 'Theirs' }))
    await actions.update(item, { title: 'Mine' })
    expect(qc.getQueryData<Item>(qk.item('itm_a'))!.title).not.toBe('Mine')
    expect(toastMock).toHaveBeenCalledWith('This item changed elsewhere. Showing the latest version.', expect.anything())
    expect(qc.getQueryState(qk.item('itm_a'))!.isInvalidated).toBe(true)
  })
})

describe('triage', () => {
  it('drops the item from the Inbox only', async () => {
    const { item, ids, actions } = setup(makeItem({ id: 'itm_a', triaged_at: null }))
    respond = () => jsonResponse(200, { ...item, triaged_at: '2026-11-15T10:00:00Z', revision: 2 })
    await actions.triage(item)
    expect(ids('inbox')).toEqual(['itm_b'])
    expect(ids('today')).toEqual(['itm_a'])
  })
})

describe('remove', () => {
  it('hides the item at once and moves it to the trash', async () => {
    const { item, ids, actions } = setup()
    respond = () => new Response(null, { status: 204 })
    actions.remove(item)
    expect(ids('inbox')).toEqual(['itm_b'])
    expect(pendingDeletes.state.has('itm_a')).toBe(true)
    await vi.waitFor(() => expect(pendingDeletes.state.has('itm_a')).toBe(false))
    expect(calls[0]).toMatchObject({ method: 'DELETE', path: '/items/itm_a', ifMatch: '"r4"' })
    expect(ids('inbox')).toEqual(['itm_b'])
    expect(toastMock).toHaveBeenCalledWith('Moved to trash', expect.objectContaining({ description: item.title }))
  })

  it('Undo restores the item from the trash', async () => {
    const { qc, item, actions } = setup()
    respond = (c) => (c.method === 'DELETE' ? new Response(null, { status: 204 }) : jsonResponse(200, { ...item, revision: 6 }))
    actions.remove(item)
    await vi.waitFor(() => expect(toastMock).toHaveBeenCalledWith('Moved to trash', expect.anything()))
    const undo = toastMock.mock.calls.find((c) => c[0] === 'Moved to trash')![1].action.onClick as () => void
    undo()
    await vi.waitFor(() => expect(calls.some((c) => c.method === 'POST' && c.path === '/items/itm_a/restore')).toBe(true))
    await vi.waitFor(() => expect(qc.getQueryData<Item>(qk.item('itm_a'))).toMatchObject({ id: 'itm_a', revision: 6 }))
  })

  it('puts the item back when the delete conflicts', async () => {
    const { item, ids, actions } = setup()
    respond = () => jsonResponse(412, { code: 'revision_mismatch', detail: 'changed' })
    actions.remove(item)
    await vi.waitFor(() => expect(toastMock).toHaveBeenCalledWith(expect.stringContaining('was not deleted'), expect.anything()))
    expect(ids('inbox')).toEqual(['itm_a', 'itm_b'])
  })

  it('leaves the item out when it was already deleted elsewhere', async () => {
    const { item, ids, actions } = setup()
    respond = () => jsonResponse(409, { code: 'item_trashed', detail: 'in the trash' })
    actions.remove(item)
    await vi.waitFor(() => expect(pendingDeletes.state.has('itm_a')).toBe(false))
    expect(ids('inbox')).toEqual(['itm_b'])
  })
})
