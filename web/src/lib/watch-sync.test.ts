import { QueryClient } from '@tanstack/react-query'
import { applyChanges } from './watch-sync'
import type { ChangeEvent } from './watch'

const ev = (type: string, id = 'x_1'): ChangeEvent => ({ seq: 1, type, id, action: 'updated', at: 1796720400000 })

/** invalidated runs applyChanges on a client holding `keys` and returns the keys that became stale. */
function invalidated(keys: readonly (readonly unknown[])[], changes: ChangeEvent[]): string[] {
  const qc = new QueryClient()
  for (const k of keys) qc.setQueryData(k, { ok: true })
  applyChanges(qc, changes)
  return qc
    .getQueryCache()
    .getAll()
    .filter((q) => q.state.isInvalidated)
    .map((q) => JSON.stringify(q.queryKey))
    .sort()
}

const ALL = [
  ['items', 'list', { view: 'today' }],
  ['items', 'one', 'itm_1'],
  ['views'],
  ['people', 'list'],
  ['people', 'mentions'],
  ['mentions', 'an'],
  ['webhook-deliveries', 'list', '', ''],
  ['webhook-deliveries', 'recent', 'per_1'],
  ['webhook-deliveries', 'one', 'dlv_1'],
  ['webhook-deliveries', 'one', 'dlv_2'],
  ['webhook-deliveries', 'item-title', 'itm_1'],
  ['notifications', 'preferences'],
  ['notifications', 'push-subscriptions'],
  ['notifications', 'telegram', 'status'],
  ['notifications', 'telegram', 'links'],
  ['integrations', 'status'],
  ['calendar', 'accounts'],
] as const

describe('applyChanges', () => {
  it('refreshes people lists and mention counts on person changes', () => {
    expect(invalidated(ALL, [ev('person', 'per_1')])).toEqual(['["mentions","an"]', '["people","list"]', '["people","mentions"]'])
  })

  it('refreshes delivery lists and only the delivery that changed', () => {
    expect(invalidated(ALL, [ev('webhook_delivery', 'dlv_1')])).toEqual([
      '["webhook-deliveries","list","",""]',
      '["webhook-deliveries","one","dlv_1"]',
      '["webhook-deliveries","recent","per_1"]',
    ])
  })

  it('refreshes item lists and open items on reminder changes (they ride on the item)', () => {
    const got = invalidated(ALL, [ev('reminder', 'rem_1')])
    expect(got).toContain('["items","list",{"view":"today"}]')
    expect(got).toContain('["items","one","itm_1"]')
    expect(got).not.toContain('["people","list"]')
  })

  it.each([
    ['notification_prefs', ['["notifications","preferences"]']],
    ['push_subscription', ['["notifications","push-subscriptions"]']],
    ['telegram_link', ['["integrations","status"]', '["notifications","telegram","links"]', '["notifications","telegram","status"]']],
    ['calendar_account', ['["calendar","accounts"]', '["integrations","status"]']],
    ['something_new', []],
  ])('%s refreshes only its own screens', (kind, want) => {
    expect(invalidated(ALL, [ev(kind)])).toEqual(want)
  })
})

describe('applyChanges for view folders', () => {
  const keys = [...ALL, ['view-folders'], ['view-folders', 'one', 'vfd_1'], ['items', 'list', { folder: 'vfd_1' }]] as const

  it('refetches the folder tree, the views and every folder\'s All items on a folder change (a share or move writes one row for the folder only)', () => {
    expect(invalidated(keys, [ev('view_folder', 'vfd_1')])).toEqual(['["items","list",{"folder":"vfd_1"}]', '["view-folders","one","vfd_1"]', '["view-folders"]', '["views"]'])
  })

  it('refreshes the All items lists, but not other item lists, when a view changes', () => {
    const got = invalidated(keys, [ev('view', 'viw_1')])
    expect(got).toContain('["items","list",{"folder":"vfd_1"}]')
    expect(got).toContain('["views"]')
    expect(got).not.toContain('["items","list",{"view":"today"}]')
  })
})
