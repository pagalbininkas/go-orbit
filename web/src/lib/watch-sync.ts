import * as React from 'react'
import { useQueryClient, type QueryClient } from '@tanstack/react-query'
import { calendarAccountsKey } from '@/features/items/inspector/calendar-api'
import { notifyKeys } from '@/features/notifications/api'
import { peopleKeys } from '@/features/people/api'
import { trashKeys } from '@/features/trash/keys'
import { deliveryKeys } from '@/features/webhooks/api'
import { qk } from './api/queries'
import { sessionQuery } from './session'
import { createWatch, watchStore, type ChangeEvent, type Watch } from './watch'

/** isFolderList matches the item lists of a folder's "All items" (query key ['items', 'list', { folder }]). */
function isFolderList(q: { queryKey: readonly unknown[] }): boolean {
  const p = q.queryKey[2]
  return typeof p === 'object' && p !== null && 'folder' in p
}

/**
 * applyChanges invalidates the queries a batch of changes affects (types in
 * docs/contracts/core-api.md "Live changes"; unknown types are ignored).
 * Item changes refresh every item list (membership and order can change), the
 * item itself and the view counts; attachments and reminders live inside
 * items; the rest refresh the screens that show them. Only active queries
 * refetch; the others are marked stale for their next use.
 */
export function applyChanges(qc: QueryClient, changes: ChangeEvent[]) {
  const types = new Set(changes.map((c) => c.type))
  if (types.has('item') || types.has('attachment') || types.has('reminder')) {
    void qc.invalidateQueries({ queryKey: qk.itemLists })
    void qc.invalidateQueries({ queryKey: qk.views })
    void qc.invalidateQueries({ queryKey: trashKeys.all })
    // Facets (tag and label value counts) follow items; refetch when next used.
    void qc.invalidateQueries({ queryKey: ['tags'], refetchType: 'none' })
    void qc.invalidateQueries({ queryKey: qk.labelKeys, refetchType: 'none' })
  }
  for (const c of changes) {
    if (c.type === 'item') void qc.invalidateQueries({ queryKey: qk.item(c.id), exact: true })
  }
  if (types.has('attachment') || types.has('reminder')) {
    // Attachment and reminder events carry their own id, not the item's: refresh open items.
    void qc.invalidateQueries({ queryKey: ['items', 'one'] })
  }
  // People & bots, the bot filter on Webhooks, and @mention suggestions and counts.
  if (types.has('person')) {
    void qc.invalidateQueries({ queryKey: peopleKeys.all })
    void qc.invalidateQueries({ queryKey: ['mentions'], refetchType: 'none' })
  }
  // Webhook deliveries: the log, a bot's recent deliveries, and the open delivery sheet.
  if (types.has('webhook_delivery')) {
    void qc.invalidateQueries({ queryKey: [...deliveryKeys.all, 'list'] })
    void qc.invalidateQueries({ queryKey: [...deliveryKeys.all, 'recent'] })
    for (const c of changes) if (c.type === 'webhook_delivery') void qc.invalidateQueries({ queryKey: deliveryKeys.one(c.id), exact: true })
  }
  // The caller's own notification settings, Telegram chats, push devices and calendar accounts.
  if (types.has('notification_prefs')) void qc.invalidateQueries({ queryKey: notifyKeys.preferences })
  if (types.has('telegram_link')) {
    void qc.invalidateQueries({ queryKey: notifyKeys.telegramStatus })
    void qc.invalidateQueries({ queryKey: notifyKeys.telegramLinks })
    void qc.invalidateQueries({ queryKey: notifyKeys.integrations })
  }
  if (types.has('push_subscription')) void qc.invalidateQueries({ queryKey: notifyKeys.pushSubscriptions })
  if (types.has('calendar_account')) {
    void qc.invalidateQueries({ queryKey: calendarAccountsKey })
    void qc.invalidateQueries({ queryKey: notifyKeys.integrations })
  }
  if (types.has('view')) {
    void qc.invalidateQueries({ queryKey: qk.views })
    // A view's filter or place changed: what a folder's "All items" combines changes with it.
    void qc.invalidateQueries({ queryKey: qk.itemLists, predicate: isFolderList })
  }
  // A folder share, unshare or move writes one change for the folder only, never for the views and folders
  // inside it, so recipients (and the owner's other devices) refetch the folder tree, the views and every
  // folder's "All items".
  if (types.has('view_folder')) {
    void qc.invalidateQueries({ queryKey: qk.viewFolders })
    void qc.invalidateQueries({ queryKey: qk.views })
    void qc.invalidateQueries({ queryKey: qk.itemLists, predicate: isFolderList })
  }
  if (types.has('label_key')) void qc.invalidateQueries({ queryKey: qk.labelKeys })
  // Pulse (features/pulse/api.ts pulseKeys): rule changes refresh the rules and the status (consumers);
  // a new event log row refreshes the stream's newest page, which merges it in (or holds it while paused).
  if (types.has('pulse_rule')) {
    void qc.invalidateQueries({ queryKey: ['pulse', 'rules'] })
    void qc.invalidateQueries({ queryKey: ['pulse', 'status'] })
  }
  if (types.has('pulse_event')) {
    void qc.invalidateQueries({ queryKey: ['pulse', 'events', 'head'] })
    void qc.invalidateQueries({ queryKey: ['pulse', 'events', 'recent'], refetchType: 'none' })
  }
}

/** resetAll refetches everything but the session (the server could not replay what we missed). */
export function resetAll(qc: QueryClient) {
  void qc.invalidateQueries({ predicate: (q) => q.queryKey[0] !== qk.session[0] })
}

/** Changes arriving within this window are applied together. */
const BATCH_MS = 120

/**
 * useLiveUpdates keeps one /watch stream open while the app shell is mounted
 * and turns its events into query invalidations, so an item created on
 * another device or by the assistant appears without a refresh.
 */
export function useLiveUpdates() {
  const qc = useQueryClient()
  React.useEffect(() => {
    if (typeof EventSource === 'undefined') return
    let batch: ChangeEvent[] = []
    let flushTimer: ReturnType<typeof setTimeout> | undefined
    const flush = () => {
      flushTimer = undefined
      const b = batch
      batch = []
      if (b.length) applyChanges(qc, b)
    }
    const w: Watch = createWatch({
      onChange: (c) => {
        batch.push(c)
        flushTimer ??= setTimeout(flush, BATCH_MS)
      },
      onReset: () => resetAll(qc),
      onState: (s) => watchStore.setState(() => s),
      // The stream ends when the session does: refresh the session (the route guard then goes to sign-in) and stop.
      checkSession: async () => {
        const s = await qc.fetchQuery({ ...sessionQuery, staleTime: 0, retry: false })
        return !!s.authenticated && !s.limit
      },
    })
    w.start()
    const online = () => w.reconnectNow()
    window.addEventListener('online', online)
    return () => {
      window.removeEventListener('online', online)
      if (flushTimer) clearTimeout(flushTimer)
      w.stop()
    }
  }, [qc])
}
