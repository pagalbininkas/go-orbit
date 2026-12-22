import { QueryClient } from '@tanstack/react-query'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { qk } from '@/lib/api/queries'
import type { View } from '@/lib/api/types'
import { createOrderSaver, reorderIds, sortCustomViews, withOrder } from './view-order'
import { draftInput } from './editor/save'
import { BLANK_DRAFT } from './editor/editor-store'

const v = (id: string, name: string, position: number, owner = 'usr_me'): View =>
  ({
    id,
    name,
    slug: name.toLowerCase(),
    position,
    owner_id: owner,
    system: false,
    icon: 'layers',
    icon_style: {},
    description: '',
    filter: '',
    layout: 'list',
    group_by: '',
    sort: '',
    visible_fields: [],
    options: {},
    shared_with: [],
    folder_id: null,
    item_count: 0,
    personalized: false,
    revision: 1,
    created_at: '',
    updated_at: '',
  }) as View

describe('sortCustomViews', () => {
  it('orders by position, then name', () => {
    const list = [v('3', 'Zeta', 2), v('1', 'Beta', 1), v('2', 'Alpha', 2)]
    expect(sortCustomViews(list).map((x) => x.name)).toEqual(['Beta', 'Alpha', 'Zeta'])
  })
})

describe('reorderIds', () => {
  const list = [v('a', 'A', 1), v('b', 'B', 2), v('c', 'C', 3), v('d', 'D', 4)]
  it('moves down and up, listing every custom view once', () => {
    expect(reorderIds(list, 'a', 'c')).toEqual(['b', 'c', 'a', 'd'])
    expect(reorderIds(list, 'd', 'b')).toEqual(['a', 'd', 'b', 'c'])
  })
  it('includes views shared with you (they move for you only)', () => {
    const mixed = [v('a', 'A', 0), v('b', 'B', 0, 'usr_other'), v('c', 'C', 0)]
    expect(reorderIds(mixed, 'c', 'a')).toEqual(['c', 'a', 'b'])
  })
  it('ignores a no-op or unknown ids', () => {
    expect(reorderIds(list, 'a', 'a')).toBeNull()
    expect(reorderIds(list, 'x', 'a')).toBeNull()
  })
  it('withOrder renumbers custom views and leaves built-in ones alone', () => {
    const sys = { ...v('s', 'Inbox', 0), system: true } as View
    expect(withOrder([sys, ...list], ['d', 'c', 'b', 'a']).map((x) => [x.id, x.position])).toEqual([
      ['s', 0],
      ['a', 4],
      ['b', 3],
      ['c', 2],
      ['d', 1],
    ])
  })
})

describe('createOrderSaver', () => {
  const list = () => [v('a', 'A', 1), v('b', 'B', 2), v('c', 'C', 3)]
  const order = (qc: QueryClient) => sortCustomViews(qc.getQueryData<View[]>(qk.views)!).map((x) => x.id)
  let calls: string[][]
  let respond: (ids: string[]) => Promise<Response>
  beforeEach(() => {
    calls = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (_url: URL | string, init: RequestInit = {}) => {
        const ids = JSON.parse(String(init.body)).ids as string[]
        calls.push(ids)
        return respond(ids)
      }),
    )
  })
  afterEach(() => vi.unstubAllGlobals())
  const ok = (ids: string[]) => Promise.resolve(Response.json({ items: withOrder(list(), ids) }))

  it('shows the new order at once and saves it in one call', async () => {
    const qc = new QueryClient()
    qc.setQueryData(qk.views, list())
    respond = ok
    const p = createOrderSaver(qc)(['c', 'a', 'b'])
    expect(order(qc)).toEqual(['c', 'a', 'b'])
    await p
    expect(calls).toEqual([['c', 'a', 'b']])
    expect(order(qc)).toEqual(['c', 'a', 'b'])
  })

  it('never lets an older answer put an older order back', async () => {
    const qc = new QueryClient()
    qc.setQueryData(qk.views, list())
    let release!: () => void
    respond = (ids) => (calls.length === 1 ? new Promise((r) => (release = () => r(Response.json({ items: withOrder(list(), ids) })))) : ok(ids))
    const save = createOrderSaver(qc)
    const first = save(['b', 'a', 'c'])
    const second = save(['c', 'b', 'a'])
    expect(order(qc)).toEqual(['c', 'b', 'a'])
    await vi.waitFor(() => expect(calls).toHaveLength(1))
    release()
    await first
    expect(order(qc)).toEqual(['c', 'b', 'a'])
    await second
    expect(calls).toEqual([
      ['b', 'a', 'c'],
      ['c', 'b', 'a'],
    ])
    expect(order(qc)).toEqual(['c', 'b', 'a'])
  })

  it('puts the confirmed order back when the server refuses', async () => {
    const qc = new QueryClient()
    qc.setQueryData(qk.views, list())
    respond = () => Promise.resolve(Response.json({ code: 'validation_failed', detail: 'nope' }, { status: 422 }))
    await createOrderSaver(qc)(['c', 'b', 'a'])
    expect(order(qc)).toEqual(['a', 'b', 'c'])
  })
})

describe('draftInput', () => {
  it('creates with a free slug at the end of the custom order', () => {
    const all = [v('a', 'Groceries', 3), { ...v('s', 'Inbox', 0), system: true, slug: 'inbox' } as View]
    const input = draftInput({ ...BLANK_DRAFT, name: ' Groceries ', filter: ' status != "done" ' }, null, all)
    expect(input).toMatchObject({ name: 'Groceries', slug: 'groceries-2', position: 4, filter: 'status != "done"', shared_with: [] })
  })
  it('sends the icon style compacted, and none for a default style', () => {
    const styled = draftInput({ ...BLANK_DRAFT, name: 'Trips', icon_style: { color: 'urgent', rotate: 90, h_flip: false } }, null, [])
    expect(styled.icon_style).toEqual({ color: 'urgent', rotate: 90 })
    const plain = draftInput({ ...BLANK_DRAFT, name: 'Trips', icon_style: { rotate: 0 } }, null, [])
    expect(plain.icon_style).toEqual({})
  })
  it('keeps the edited view’s slug, position and sharing', () => {
    const base = { ...v('a', 'Trip', 5), shared_with: ['usr_x'] }
    const input = draftInput({ ...BLANK_DRAFT, name: 'Trip to Rome', layout: 'timeline' }, base, [base])
    expect(input).toMatchObject({ name: 'Trip to Rome', slug: 'trip', position: 5, shared_with: ['usr_x'], layout: 'timeline' })
  })
})
