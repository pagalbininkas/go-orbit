import { QueryClient } from '@tanstack/react-query'
import { describe, expect, it, vi } from 'vitest'
import { qk } from './api/queries'
import { backoffDelay, createWatch, type ChangeEvent, type EventSourceLike, type WatchState } from './watch'
import { applyChanges, resetAll } from './watch-sync'

class FakeES implements EventSourceLike {
  listeners = new Map<string, ((e: MessageEvent) => void)[]>()
  onerror: ((e: Event) => void) | null = null
  closed = false
  constructor(public url: string) {}
  addEventListener(type: string, l: (e: MessageEvent) => void) {
    this.listeners.set(type, [...(this.listeners.get(type) ?? []), l])
  }
  close() {
    this.closed = true
  }
  emit(type: string, data: unknown, lastEventId = '') {
    const e = { data: typeof data === 'string' ? data : JSON.stringify(data), lastEventId } as MessageEvent
    for (const l of this.listeners.get(type) ?? []) l(e)
  }
  fail() {
    this.onerror?.(new Event('error'))
  }
}

function harness(opts: { online?: boolean; checkSession?: () => Promise<boolean>; onSignedOut?: () => void } = {}) {
  const sources: FakeES[] = []
  const timers: { fn: () => void; ms: number; cleared: boolean }[] = []
  const states: WatchState[] = []
  const changes: ChangeEvent[] = []
  const onReset = vi.fn()
  let online = opts.online ?? true
  const w = createWatch({
    url: '/api/v1/watch',
    createEventSource: (url) => {
      const s = new FakeES(url)
      sources.push(s)
      return s
    },
    onChange: (c) => changes.push(c),
    onReset,
    onState: (s) => states.push(s),
    random: () => 0.5,
    isOnline: () => online,
    setTimer: (fn, ms) => {
      const t = { fn, ms, cleared: false }
      timers.push(t)
      return t
    },
    clearTimer: (t) => ((t as { cleared: boolean }).cleared = true),
    checkSession: opts.checkSession,
    onSignedOut: opts.onSignedOut,
  })
  const runTimer = () => {
    const t = timers.filter((x) => !x.cleared).at(-1)!
    t.cleared = true
    t.fn()
    return t.ms
  }
  return { w, sources, timers, states, changes, onReset, runTimer, setOnline: (o: boolean) => (online = o) }
}

const change = (seq: number, type = 'item', id = 'itm_1'): ChangeEvent => ({ seq, type, id, action: 'updated', at: 1794733200000 })

describe('backoffDelay', () => {
  it('doubles from 1 s with equal jitter and caps at 30 s', () => {
    expect(backoffDelay(0, 1000, 30_000, () => 0)).toBe(500)
    expect(backoffDelay(0, 1000, 30_000, () => 1)).toBe(1000)
    expect(backoffDelay(3, 1000, 30_000, () => 1)).toBe(8000)
    expect(backoffDelay(10, 1000, 30_000, () => 1)).toBe(30_000)
    expect(backoffDelay(50, 1000, 30_000, () => 0)).toBe(15_000)
  })
})

describe('createWatch', () => {
  it('connects, goes online when the stream opens and forwards changes', () => {
    const h = harness()
    h.w.start()
    expect(h.sources[0]!.url).toBe('/api/v1/watch?live=1')
    expect(h.states).toEqual(['connecting'])
    h.sources[0]!.emit('open', '')
    expect(h.w.state()).toBe('online')
    h.sources[0]!.emit('position', { seq: 10 }, '10')
    h.sources[0]!.emit('change', change(11), '11')
    expect(h.changes.map((c) => c.seq)).toEqual([11])
    expect(h.w.lastEventId()).toBe('11')
  })

  it('reconnects with growing backoff and resumes from the last event id', () => {
    const h = harness()
    h.w.start()
    h.sources[0]!.emit('open', '')
    h.sources[0]!.emit('change', change(12), '12')
    h.sources[0]!.fail()
    expect(h.sources[0]!.closed).toBe(true)
    expect(h.w.state()).toBe('reconnecting')
    expect(h.runTimer()).toBe(750) // attempt 0: 1 s with jitter 0.5
    expect(h.sources[1]!.url).toBe('/api/v1/watch?after=12')
    h.sources[1]!.fail()
    expect(h.runTimer()).toBe(1500) // attempt 1: 2 s
    h.sources[2]!.fail()
    expect(h.runTimer()).toBe(3000) // attempt 2: 4 s
    // A stream that opens resets the backoff.
    h.sources[3]!.emit('open', '')
    expect(h.w.state()).toBe('online')
    h.sources[3]!.fail()
    expect(h.runTimer()).toBe(750)
  })

  it('without any change yet, resumes from the position the stream reported', () => {
    const h = harness()
    h.w.start()
    h.sources[0]!.emit('position', { seq: 40 }, '40')
    h.sources[0]!.fail()
    h.runTimer()
    expect(h.sources[1]!.url).toBe('/api/v1/watch?after=40')
  })

  it('reports offline while the browser is offline, and reconnectNow skips the wait', () => {
    const h = harness({ online: false })
    h.w.start()
    h.sources[0]!.fail()
    expect(h.w.state()).toBe('offline')
    h.setOnline(true)
    h.w.reconnectNow()
    expect(h.sources).toHaveLength(2)
    expect(h.timers.every((t) => t.cleared)).toBe(true)
  })

  it('a gap asks for a full refetch and moves the resume point to where the stream goes on', () => {
    const h = harness()
    h.w.start()
    h.sources[0]!.emit('change', change(12), '12')
    h.sources[0]!.emit('gap', { after: 12, oldest: 40 })
    expect(h.onReset).toHaveBeenCalledOnce()
    expect(h.w.lastEventId()).toBe('39')
    // The server went back to an older backup: its feed is at 5.
    h.sources[0]!.emit('gap', { after: 39, oldest: 6 })
    expect(h.onReset).toHaveBeenCalledTimes(2)
    h.sources[0]!.fail()
    h.runTimer()
    expect(h.sources[1]!.url).toBe('/api/v1/watch?after=5')
  })

  it('stop closes the stream, cancels the retry and ignores late events', () => {
    const h = harness()
    h.w.start()
    const s = h.sources[0]!
    s.fail()
    h.w.stop()
    expect(h.timers.every((t) => t.cleared)).toBe(true)
    expect(h.w.state()).toBe('idle')
    s.emit('change', change(1))
    expect(h.changes).toHaveLength(0)
  })

  it('stops instead of reconnecting when the session has ended (the server closed the stream on sign-out)', async () => {
    const onSignedOut = vi.fn()
    const h = harness({ checkSession: async () => false, onSignedOut })
    h.w.start()
    h.sources[0]!.emit('open', '')
    h.sources[0]!.fail()
    await vi.waitFor(() => expect(onSignedOut).toHaveBeenCalledTimes(1))
    expect(h.timers.filter((t) => !t.cleared)).toHaveLength(0)
    expect(h.sources).toHaveLength(1)
    expect(h.w.state()).toBe('idle')
    h.w.reconnectNow()
    expect(h.sources).toHaveLength(1)
  })

  it('keeps reconnecting while the session holds, or when it cannot be checked', async () => {
    let answer: () => Promise<boolean> = async () => true
    const h = harness({ checkSession: () => answer() })
    h.w.start()
    h.sources[0]!.fail()
    await vi.waitFor(() => expect(h.timers.filter((t) => !t.cleared)).toHaveLength(1))
    h.runTimer()
    expect(h.sources).toHaveLength(2)
    answer = () => Promise.reject(new Error('offline'))
    h.sources[1]!.fail()
    await vi.waitFor(() => expect(h.timers.filter((t) => !t.cleared)).toHaveLength(1))
    h.w.stop()
  })

  it('ignores malformed change data', () => {
    const h = harness()
    h.w.start()
    h.sources[0]!.emit('change', 'not json')
    expect(h.changes).toHaveLength(0)
  })
})

describe('applyChanges', () => {
  function client() {
    const qc = new QueryClient()
    for (const key of [qk.itemList({ view: 'inbox' }), qk.item('itm_1'), qk.item('itm_2'), qk.views, qk.labelKeys, qk.session]) qc.setQueryData(key, {})
    const stale = (key: readonly unknown[]) => qc.getQueryState(key)!.isInvalidated
    return { qc, stale }
  }

  it('an item change refreshes lists, that item and view counts', () => {
    const { qc, stale } = client()
    applyChanges(qc, [change(1, 'item', 'itm_1')])
    expect(stale(qk.itemList({ view: 'inbox' }))).toBe(true)
    expect(stale(qk.item('itm_1'))).toBe(true)
    expect(stale(qk.item('itm_2'))).toBe(false)
    expect(stale(qk.views)).toBe(true)
    expect(stale(qk.session)).toBe(false)
  })

  it('view and label key changes refresh their own lists', () => {
    const { qc, stale } = client()
    applyChanges(qc, [change(1, 'label_key', 'lbk_1')])
    expect(stale(qk.labelKeys)).toBe(true)
    expect(stale(qk.itemList({ view: 'inbox' }))).toBe(false)
    applyChanges(qc, [change(2, 'view', 'viw_1')])
    expect(stale(qk.views)).toBe(true)
  })

  it('resetAll refreshes everything except the session', () => {
    const { qc, stale } = client()
    resetAll(qc)
    expect(stale(qk.item('itm_2'))).toBe(true)
    expect(stale(qk.session)).toBe(false)
  })
})
