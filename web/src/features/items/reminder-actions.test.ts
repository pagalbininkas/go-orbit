import { QueryClient } from '@tanstack/react-query'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { qk } from '@/lib/api/queries'
import type { Item } from '@/lib/api/types'
import { findCachedItem } from './cache'
import { createReminderActions } from './reminder-actions'
import { jsonResponse, makeItem, makeReminder, pages } from './test-fixtures'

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
  toastMock.error.mockClear()
  vi.stubGlobal(
    'fetch',
    vi.fn(async (url: URL | string, init: RequestInit = {}) => {
      const u = new URL(String(url))
      const c: Call = {
        method: init.method ?? 'GET',
        path: u.pathname.replace('/api/v1', ''),
        ifMatch: new Headers(init.headers).get('If-Match'),
        body: init.body ? JSON.parse(String(init.body)) : undefined,
      }
      calls.push(c)
      return respond(c)
    }),
  )
})
afterEach(() => vi.unstubAllGlobals())

function setup(item: Item) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  qc.setQueryData(qk.itemList({ view: 'today' }), pages([item]))
  qc.setQueryData(qk.item(item.id), item)
  const reminders = () => findCachedItem(qc, item.id)!.reminders
  return { qc, reminders, actions: createReminderActions(qc) }
}

describe('add', () => {
  it('shows the reminder at once, then swaps in the saved one', async () => {
    const item = makeItem({ id: 'itm_a', due_at: '2026-11-15T16:00:00Z' })
    const { actions, reminders } = setup(item)
    const saved = makeReminder({ id: 'rem_new', item_id: 'itm_a' })
    let release!: () => void
    respond = (c) => (c.method === 'POST' ? new Promise((r) => (release = () => r(jsonResponse(201, saved)))) : jsonResponse(200, item))
    const p = actions.add(item, { offset: '-15m', anchor: 'due_at', channels: ['telegram'] })
    await vi.waitFor(() => expect(calls).toHaveLength(1))
    expect(calls[0]).toMatchObject({ method: 'POST', path: '/items/itm_a/reminders', body: { offset: '-15m', anchor: 'due_at', channels: ['telegram'] } })
    expect(reminders()).toHaveLength(1)
    expect(reminders()[0]!.id).toMatch(/^rem_pending_/)
    expect(reminders()[0]!.state).toBe('scheduled')
    release()
    await p
    expect(reminders().map((r) => r.id)).toEqual(['rem_new'])
  })

  it('takes the reminder back out when the server refuses', async () => {
    const item = makeItem({ id: 'itm_a', due_at: '2026-11-15T16:00:00Z' })
    const { actions, reminders } = setup(item)
    respond = (c) => (c.method === 'POST' ? jsonResponse(422, { code: 'invalid', detail: 'At most 20 reminders per item', request_id: 'r1' }) : jsonResponse(200, item))
    expect(await actions.add(item, { offset: '-5m', anchor: 'due_at' })).toBeUndefined()
    expect(reminders()).toEqual([])
    expect(toastMock.error).toHaveBeenCalledWith(expect.stringContaining('At most 20 reminders'), expect.anything())
  })
})

describe('snooze', () => {
  it('shows it snoozed at once and sends If-Match with the duration', async () => {
    const r = makeReminder({ id: 'rem_a', item_id: 'itm_a', state: 'fired', fired_at: '2026-11-15T08:45:00Z', next_fire_at: null, revision: 3 })
    const item = makeItem({ id: 'itm_a', reminders: [r] })
    const { actions, reminders } = setup(item)
    const until = new Date(Date.now() + 3600_000)
    let release!: () => void
    respond = (c) =>
      c.path === '/reminders/rem_a/snooze'
        ? new Promise((res) => (release = () => res(jsonResponse(200, { ...r, state: 'snoozed', snoozed_until: until.toISOString(), next_fire_at: until.toISOString(), revision: 4 }))))
        : jsonResponse(200, item)
    const p = actions.snooze(item, r, until, { duration: '1h' })
    await vi.waitFor(() => expect(calls).toHaveLength(1))
    expect(calls[0]).toMatchObject({ method: 'POST', ifMatch: '"r3"', body: { duration: '1h' } })
    expect(reminders()[0]).toMatchObject({ state: 'snoozed', fired_at: null })
    release()
    await p
    expect(reminders()[0]!.revision).toBe(4)
  })

  it('puts the reminder back when the item is done (409)', async () => {
    const r = makeReminder({ id: 'rem_a', item_id: 'itm_a' })
    const item = makeItem({ id: 'itm_a', reminders: [r] })
    const { actions, reminders } = setup(item)
    respond = (c) => (c.method === 'POST' ? jsonResponse(409, { code: 'conflict', detail: 'The item is done', request_id: 'r2' }) : jsonResponse(200, item))
    await actions.snooze(item, r, new Date(), { duration: '1h' })
    expect(reminders()[0]).toEqual(r)
  })
})

describe('remove', () => {
  it('removes at once and puts it back where it was on failure', async () => {
    const a = makeReminder({ id: 'rem_a', item_id: 'itm_a' })
    const b = makeReminder({ id: 'rem_b', item_id: 'itm_a' })
    const item = makeItem({ id: 'itm_a', reminders: [a, b] })
    const { actions, reminders } = setup(item)
    respond = (c) => (c.method === 'DELETE' ? jsonResponse(500, { code: 'internal', detail: 'boom', request_id: 'r3' }) : jsonResponse(200, item))
    await actions.remove(item, a)
    expect(calls[0]).toMatchObject({ method: 'DELETE', path: '/reminders/rem_a', ifMatch: '"r1"' })
    expect(reminders().map((r) => r.id)).toEqual(['rem_a', 'rem_b'])
  })

  it('stays removed on success', async () => {
    const a = makeReminder({ id: 'rem_a', item_id: 'itm_a' })
    const item = makeItem({ id: 'itm_a', reminders: [a] })
    const { actions, reminders } = setup(item)
    respond = (c) => (c.method === 'DELETE' ? new Response(null, { status: 204 }) : jsonResponse(200, { ...item, reminders: [] }))
    await actions.remove(item, a)
    expect(reminders()).toEqual([])
  })
})
