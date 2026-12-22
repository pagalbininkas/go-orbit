import { Store, useSelector } from '@tanstack/react-store'
import { API_PREFIX } from './api/client'

/**
 * Live changes: one EventSource on `GET /api/v1/watch` (docs/contracts/core-api.md
 * "Live changes"). `?live=1` starts at the newest change, which the server
 * names in `position`; `?after=` resumes after the last one seen. `change`
 * events carry ids; `gap` means our resume point is gone and everything
 * should be refetched.
 *
 * The client owns reconnection instead of the browser's fixed retry: on any
 * error the stream is closed and reopened after an exponential backoff with
 * jitter (1 s doubling to 30 s), resuming from the last seen id (EventSource
 * cannot set Last-Event-ID itself on a new connection). Coming back online
 * reconnects at once.
 *
 * The server ends the stream when the session is signed out or revoked, after
 * an `end` event that needs no handling: the closed connection is an error here
 * (and a new one answers 401, which EventSource reports as one too). So after
 * an error the client asks whether the session still holds (`checkSession`):
 * when it does not, the stream stops instead of retrying forever, and the
 * session refresh sends the app to sign-in.
 */

export type WatchState = 'idle' | 'connecting' | 'online' | 'reconnecting' | 'offline'

export interface ChangeEvent {
  seq: number
  /** Unix milliseconds. */
  at: number
  type: 'item' | 'attachment' | 'view' | 'label_key' | string
  id: string
  action: 'created' | 'updated' | 'deleted'
  /** The only user the change concerns; absent when it concerns everyone. */
  scope?: string
}

/** The subset of EventSource the client uses (tests pass a fake). */
export interface EventSourceLike {
  addEventListener(type: string, listener: (e: MessageEvent) => void): void
  onerror: ((e: Event) => void) | null
  close(): void
}

export interface WatchOptions {
  onChange: (c: ChangeEvent) => void
  onReset: () => void
  onState?: (s: WatchState) => void
  url?: string
  createEventSource?: (url: string) => EventSourceLike
  minDelayMs?: number
  maxDelayMs?: number
  random?: () => number
  isOnline?: () => boolean
  setTimer?: (fn: () => void, ms: number) => unknown
  clearTimer?: (t: unknown) => void
  /** Asked after a stream error while online: false when the session has ended (no reconnect). A throw counts as "still signed in". */
  checkSession?: () => Promise<boolean>
  /** Called once the stream stopped because the session ended. */
  onSignedOut?: () => void
}

/** backoffDelay is the wait before reconnect attempt `attempt` (0-based): half fixed, half random, capped. */
export function backoffDelay(attempt: number, min = 1000, max = 30_000, random: () => number = Math.random): number {
  const exp = Math.min(max, min * 2 ** Math.min(attempt, 20))
  return Math.round(exp / 2 + random() * (exp / 2))
}

export interface Watch {
  start: () => void
  stop: () => void
  /** reconnectNow skips the remaining backoff (the browser came back online). */
  reconnectNow: () => void
  state: () => WatchState
  lastEventId: () => string | undefined
}

export function createWatch(o: WatchOptions): Watch {
  const base = o.url ?? `${API_PREFIX}/watch`
  const make = o.createEventSource ?? ((url: string) => new EventSource(url, { withCredentials: true }) as unknown as EventSourceLike)
  const setTimer = o.setTimer ?? ((fn: () => void, ms: number) => setTimeout(fn, ms))
  const clearTimer = o.clearTimer ?? ((t: unknown) => clearTimeout(t as ReturnType<typeof setTimeout>))
  const online = o.isOnline ?? (() => (typeof navigator === 'undefined' ? true : navigator.onLine !== false))
  let es: EventSourceLike | null = null
  let timer: unknown
  let attempt = 0
  let lastId: string | undefined
  let stopped = true
  let state: WatchState = 'idle'
  /** Bumped on every error and stop, so a late session check does not act on a newer state. */
  let generation = 0

  const setState = (s: WatchState) => {
    if (s === state) return
    state = s
    o.onState?.(s)
  }

  function connect() {
    timer = undefined
    if (stopped) return
    const url = lastId === undefined ? `${base}?live=1` : `${base}?after=${encodeURIComponent(lastId)}`
    setState(attempt > 0 ? 'reconnecting' : 'connecting')
    const src = make(url)
    es = src
    src.addEventListener('open', () => {
      if (es !== src) return
      attempt = 0
      setState('online')
    })
    src.addEventListener('position', (e) => {
      if (es !== src) return
      // Without a change yet, a reconnect replays whatever happened after this.
      const seq = parseNumber(e.data, 'seq')
      if (seq !== undefined) lastId = String(seq)
    })
    src.addEventListener('change', (e) => {
      if (es !== src) return
      let c: ChangeEvent
      try {
        c = JSON.parse(e.data) as ChangeEvent
      } catch {
        return
      }
      lastId = e.lastEventId || (c.seq !== undefined ? String(c.seq) : lastId)
      o.onChange(c)
    })
    src.addEventListener('gap', (e) => {
      if (es !== src) return
      // The stream goes on from the oldest change it still has. After a restored
      // backup that is before our old position, which must not be used again.
      const oldest = parseNumber(e.data, 'oldest')
      if (oldest !== undefined) lastId = String(Math.max(0, oldest - 1))
      o.onReset()
    })
    src.onerror = () => {
      if (es !== src) return
      src.close()
      es = null
      if (stopped) return
      const wait = backoffDelay(attempt++, o.minDelayMs, o.maxDelayMs, o.random)
      const isOnline = online()
      setState(isOnline ? 'reconnecting' : 'offline')
      if (!isOnline || !o.checkSession) {
        timer = setTimer(connect, wait)
        return
      }
      const gen = ++generation
      void o.checkSession().then(
        (ok) => {
          if (stopped || gen !== generation) return
          if (!ok) {
            stopped = true
            setState('idle')
            o.onSignedOut?.()
            return
          }
          timer = setTimer(connect, wait)
        },
        () => {
          if (stopped || gen !== generation) return
          timer = setTimer(connect, wait)
        },
      )
    }
  }

  return {
    start() {
      if (!stopped) return
      stopped = false
      attempt = 0
      connect()
    },
    stop() {
      stopped = true
      generation++
      if (timer !== undefined) clearTimer(timer)
      timer = undefined
      es?.close()
      es = null
      setState('idle')
    },
    reconnectNow() {
      if (stopped || es) return
      generation++
      if (timer !== undefined) clearTimer(timer)
      attempt = 0
      connect()
    },
    state: () => state,
    lastEventId: () => lastId,
  }
}

function parseNumber(data: unknown, key: string): number | undefined {
  if (typeof data !== 'string') return undefined
  try {
    const v = (JSON.parse(data) as Record<string, unknown>)[key]
    return typeof v === 'number' ? v : undefined
  } catch {
    return undefined
  }
}

/** watchStore holds the live stream's state for the connection indicator. */
export const watchStore = new Store<WatchState>('idle')

export function useWatchState(): WatchState {
  return useSelector(watchStore, (s) => s)
}
