import { QueryClient } from '@tanstack/react-query'
import { describe, expect, it } from 'vitest'
import { applyChanges } from '@/lib/watch-sync'
import { pulseKeys, type LogEntry } from './api'
import type { PaletteEnv } from '@/components/shell/palette'
import { pulsePaletteEntries } from './palette'
import { initialStream, pendingLabel, streamReducer, type StreamAction, type StreamState } from './stream'
import type { SessionInfo } from '@/lib/session'

const ev = (n: number): LogEntry => ({
  id: `pev_${String(n).padStart(4, '0')}`,
  rule_id: 'rul_1',
  event_id: `e${n}`,
  subject: 'evt.a.b.c',
  type: '',
  source: '',
  event_time: null,
  outcome: 'matched',
  action: 'created',
  received_at: '2026-11-15T09:00:00Z',
})
/** page lists events newest first. */
const page = (from: number, to: number) => Array.from({ length: from - to + 1 }, (_, i) => ev(from - i))
const run = (...actions: StreamAction[]) => actions.reduce<StreamState>(streamReducer, initialStream)
const ids = (rows: LogEntry[]) => rows.map((r) => Number(r.id.slice(4)))

describe('event stream', () => {
  it('shows the first head, then prepends new rows', () => {
    let s = run({ type: 'head', items: page(10, 1), nextCursor: 'c1' })
    expect(ids(s.rows)).toEqual([10, 9, 8, 7, 6, 5, 4, 3, 2, 1])
    expect(s.cursor).toBe('c1')
    s = streamReducer(s, { type: 'head', items: page(12, 3), nextCursor: 'c2' })
    expect(ids(s.rows).slice(0, 3)).toEqual([12, 11, 10])
    expect(s.rows).toHaveLength(12)
    // The cursor still points past the oldest shown row.
    expect(s.cursor).toBe('c1')
  })

  it('ignores a head with nothing new', () => {
    const s = run({ type: 'head', items: page(3, 1) })
    expect(streamReducer(s, { type: 'head', items: page(3, 1) })).toBe(s)
  })

  it('holds new rows while paused and releases them on resume', () => {
    let s = run({ type: 'head', items: page(3, 1) }, { type: 'pause' })
    s = streamReducer(s, { type: 'head', items: page(5, 1) })
    expect(ids(s.rows)).toEqual([3, 2, 1])
    expect(ids(s.pending)).toEqual([5, 4])
    expect(pendingLabel(s)).toBe('2 new events')
    s = streamReducer(s, { type: 'head', items: page(6, 1) })
    expect(ids(s.pending)).toEqual([6, 5, 4])
    expect(pendingLabel(s)).toBe('3 new events')
    s = streamReducer(s, { type: 'resume' })
    expect(ids(s.rows)).toEqual([6, 5, 4, 3, 2, 1])
    expect(s.pending).toEqual([])
    expect(s.paused).toBe(false)
    expect(pendingLabel(s)).toBe('')
  })

  it('says 1 new event', () => {
    const s = run({ type: 'head', items: page(1, 1) }, { type: 'pause' }, { type: 'head', items: page(2, 1) })
    expect(pendingLabel(s)).toBe('1 new event')
  })

  it('restarts from the head when more arrived than a page holds', () => {
    // Live: a full page with no overlap replaces the list (the rows in between were never seen).
    let s = run({ type: 'head', items: page(3, 1), nextCursor: 'old' })
    s = streamReducer(s, { type: 'head', items: page(60, 11), nextCursor: 'c60' })
    expect(ids(s.rows)[0]).toBe(60)
    expect(s.rows).toHaveLength(50)
    expect(s.cursor).toBe('c60')

    // Paused: the pill says there are more, and resume restarts from that head.
    s = run({ type: 'head', items: page(3, 1), nextCursor: 'old' }, { type: 'pause' }, { type: 'head', items: page(60, 11), nextCursor: 'c60' })
    expect(ids(s.rows)).toEqual([3, 2, 1])
    expect(s.gap).toBe(true)
    expect(pendingLabel(s)).toBe('50+ new events')
    s = streamReducer(s, { type: 'resume' })
    expect(ids(s.rows)[0]).toBe(60)
    expect(s.cursor).toBe('c60')
    expect(s.gap).toBe(false)
  })

  it('a short head without overlap is not a gap (rows were pruned)', () => {
    const s = run({ type: 'head', items: page(3, 1) }, { type: 'head', items: page(5, 4) })
    expect(ids(s.rows)).toEqual([5, 4, 3, 2, 1])
  })

  it('appends older pages without duplicates', () => {
    let s = run({ type: 'head', items: page(5, 3), nextCursor: 'c' })
    s = streamReducer(s, { type: 'older', items: page(3, 1), nextCursor: undefined })
    expect(ids(s.rows)).toEqual([5, 4, 3, 2, 1])
    expect(s.cursor).toBeUndefined()
  })

  it('reset keeps the pause', () => {
    const s = run({ type: 'head', items: page(3, 1) }, { type: 'pause' }, { type: 'reset' })
    expect(s).toEqual({ ...initialStream, paused: true })
  })
})

describe('change feed', () => {
  it('maps pulse_event and pulse_rule to the Pulse queries', () => {
    const qc = new QueryClient()
    const keys = [pulseKeys.head('', ''), pulseKeys.ruleList, pulseKeys.status, pulseKeys.event('pev_1'), pulseKeys.recent]
    for (const k of keys) qc.setQueryData(k, {})
    const stale = (k: readonly unknown[]) => qc.getQueryState(k)?.isInvalidated
    applyChanges(qc, [{ seq: 1, type: 'pulse_event', id: 'pev_2', action: 'created', at: 0 }])
    expect(stale(pulseKeys.head('', ''))).toBe(true)
    expect(stale(pulseKeys.recent)).toBe(true)
    expect(stale(pulseKeys.event('pev_1'))).toBe(false)
    expect(stale(pulseKeys.ruleList)).toBe(false)
    applyChanges(qc, [{ seq: 2, type: 'pulse_rule', id: 'rul_1', action: 'updated', at: 0 }])
    expect(stale(pulseKeys.ruleList)).toBe(true)
    expect(stale(pulseKeys.status)).toBe(true)
  })
})

describe('palette', () => {
  const session = (perms: string[]) => ({ authenticated: true, kind: 'user', permissions: perms }) as unknown as SessionInfo
  const env = (perms: string[]) => ({ session: session(perms), views: {} as PaletteEnv['views'], layout: 'desktop' as const })
  it('opens the editor and the stream', () => {
    const go: string[] = []
    for (const e of pulsePaletteEntries(env(['automations.manage']))) {
      expect(e.description).toBeUndefined()
      e.perform({ navigate: (to) => go.push(to), signOut: () => {}, query: '' })
    }
    expect(go).toEqual(['/pulse?rule=new', '/pulse?section=events'])
  })
  it('marks the missing permission and lands on the explanation', () => {
    const entries = pulsePaletteEntries(env([]))
    expect(entries.map((e) => e.label)).toEqual(['New Pulse rule', 'Pulse events'])
    expect(entries.every((e) => e.description === 'Needs the automations.manage permission')).toBe(true)
    const go: string[] = []
    entries[0]!.perform({ navigate: (to) => go.push(to), signOut: () => {}, query: '' })
    expect(go).toEqual(['/pulse'])
  })
})
