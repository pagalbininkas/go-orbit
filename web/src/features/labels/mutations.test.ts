import { QueryClient } from '@tanstack/react-query'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { qk } from '@/lib/api/queries'
import type { LabelKey } from '@/lib/api/types'
import { labelKeysWithValuesQuery } from './api'
import { createLabelKeyWriter } from './mutations'

vi.mock('sonner', () => ({ toast: Object.assign(vi.fn(), { success: vi.fn(), error: vi.fn(), info: vi.fn() }) }))

const key = (k: string, position: number, over: Partial<LabelKey> = {}): LabelKey =>
  ({ id: `lbk_${k}`, key: k, name: k[0]!.toUpperCase() + k.slice(1), type: 'text', icon: '', values: [], position, item_count: 1, revision: 2, created_at: '', updated_at: '', ...over }) as LabelKey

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
  vi.stubGlobal(
    'fetch',
    vi.fn(async (url: URL | string, init: RequestInit = {}) => {
      const c: Call = {
        method: init.method ?? 'GET',
        path: new URL(String(url)).pathname.replace('/api/v1', ''),
        ifMatch: new Headers(init.headers).get('If-Match'),
        body: init.body ? JSON.parse(String(init.body)) : undefined,
      }
      calls.push(c)
      return respond(c)
    }),
  )
})
afterEach(() => vi.unstubAllGlobals())

function setup() {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  const list = [key('store', 0), key('urgency', 1, { known_values: [{ value: 'high', count: 3 }] })]
  qc.setQueryData(qk.labelKeys, list)
  qc.setQueryData(labelKeysWithValuesQuery.queryKey, list)
  return { qc, w: createLabelKeyWriter(qc), names: (k: readonly unknown[] = qk.labelKeys) => qc.getQueryData<LabelKey[]>(k)!.map((x) => x.name) }
}

describe('label key writer', () => {
  it('updates with If-Match, shows the change at once and keeps the values in use', async () => {
    const { qc, w, names } = setup()
    let release!: () => void
    respond = (c) => new Promise((r) => (release = () => r(Response.json({ ...key('urgency', 1), name: 'Priority', revision: 3, ...(c.body as object) }))))
    const p = w.update(qc.getQueryData<LabelKey[]>(qk.labelKeys)![1]!, { key: 'urgency', name: 'Priority', type: 'text', icon: '', values: [] })
    expect(names()).toEqual(['Store', 'Priority'])
    expect(names(labelKeysWithValuesQuery.queryKey)).toEqual(['Store', 'Priority'])
    await vi.waitFor(() => expect(calls).toHaveLength(1))
    expect(calls[0]).toMatchObject({ method: 'PUT', path: '/label-keys/urgency', ifMatch: '"r2"' })
    release()
    expect((await p).ok).toBe(true)
    expect(qc.getQueryData<LabelKey[]>(labelKeysWithValuesQuery.queryKey)![1]!.known_values).toEqual([{ value: 'high', count: 3 }])
  })

  it('puts the list back when the server refuses (412 conflict)', async () => {
    const { qc, w, names } = setup()
    respond = () => Response.json({ code: 'precondition_failed', detail: 'stale' }, { status: 412 })
    const r = await w.update(qc.getQueryData<LabelKey[]>(qk.labelKeys)![1]!, { key: 'urgency', name: 'Priority' })
    expect(r.ok).toBe(false)
    expect(names(labelKeysWithValuesQuery.queryKey)).toEqual(['Store', 'Urgency'])
  })

  it('creates with a placeholder row that the answer replaces', async () => {
    const { w, names } = setup()
    respond = () => Response.json(key('budget', 2, { name: 'Budget', id: 'lbk_real' }), { status: 201 })
    const p = w.create({ key: 'budget', name: 'Budget', type: 'number' })
    expect(names()).toEqual(['Store', 'Urgency', 'Budget'])
    const r = await p
    expect(r.ok && r.key.id).toBe('lbk_real')
    expect(calls[0]).toMatchObject({ method: 'POST', path: '/label-keys', body: { key: 'budget', type: 'number' } })
  })

  it('removes at once and restores on failure', async () => {
    const { qc, w, names } = setup()
    respond = () => Response.json({ code: 'internal', detail: 'boom' }, { status: 500 })
    const p = w.remove(qc.getQueryData<LabelKey[]>(qk.labelKeys)![0]!)
    expect(names()).toEqual(['Urgency'])
    expect(await p).toBe(false)
    expect(names()).toEqual(['Store', 'Urgency'])
    expect(calls[0]).toMatchObject({ method: 'DELETE', path: '/label-keys/store', ifMatch: '"r2"' })
  })
})
