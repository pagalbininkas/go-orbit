import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { qk } from '@/lib/api/queries'
import type { Item } from '@/lib/api/types'
import { jsonResponse, makeItem, pages } from '../test-fixtures'
import { CalendarSection } from './CalendarSection'

const toastMock = vi.hoisted(() => Object.assign(vi.fn(), { success: vi.fn(), error: vi.fn(), dismiss: vi.fn() }))
vi.mock('sonner', () => ({ toast: toastMock }))
vi.mock('@tanstack/react-router', () => ({ Link: ({ to, children, ...p }: { to: string; children: React.ReactNode }) => <a href={to} {...p}>{children}</a> }))

const accounts = [
  { id: 'cal_1', provider: 'caldav', display_name: 'Fastmail', default_calendar_id: 'cal-home', default_calendar_name: 'Home', status: 'active', calendars: [{ id: 'cal-home', name: 'Home' }, { id: 'cal-work', name: 'Work' }] },
]

let calls: { method: string; path: string; body: unknown }[]
let accountList: unknown[]
let promoteStatus: number

beforeEach(() => {
  calls = []
  accountList = accounts
  promoteStatus = 200
  vi.stubGlobal(
    'fetch',
    vi.fn(async (url: URL | string, init: RequestInit = {}) => {
      const u = new URL(String(url))
      const c = { method: init.method ?? 'GET', path: u.pathname.replace('/api/v1', ''), body: init.body ? JSON.parse(String(init.body)) : undefined }
      calls.push(c)
      if (c.path === '/calendar/accounts') return jsonResponse(200, { items: accountList })
      if (c.method === 'POST') return promoteStatus === 200 ? jsonResponse(200, makeItem({ id: 'itm_1', calendar: { account_id: 'cal_1', provider: 'caldav', calendar_id: c.body ? (c.body as { calendar_id: string }).calendar_id : '', calendar_name: 'Work', state: 'pending', last_synced_at: null } })) : jsonResponse(promoteStatus, { code: 'unprocessable', detail: 'The item needs a start or due time', request_id: 'r1' })
      return jsonResponse(200, makeItem({ id: 'itm_1' }))
    }),
  )
})
afterEach(() => vi.unstubAllGlobals())

function setup(item: Item) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  qc.setQueryData(qk.item(item.id), item)
  qc.setQueryData(qk.itemList({ view: 'today' }), pages([item]))
  render(
    <QueryClientProvider client={qc}>
      <CalendarSection item={item} />
    </QueryClientProvider>,
  )
  return { qc, user: userEvent.setup() }
}

describe('CalendarSection', () => {
  it('is a disabled row with a hint when no calendar is connected', async () => {
    accountList = []
    setup(makeItem({ due_at: '2026-11-15T16:00:00Z' }))
    await waitFor(() => expect(screen.getByRole('link', { name: 'Settings' })).toHaveAttribute('href', '/settings/calendar'))
    expect(screen.getByText(/Connect a calendar in/)).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Add to calendar' })).toBeDisabled()
  })

  it('says to reconnect, with the same link, when every account needs it', async () => {
    accountList = [{ ...accounts[0], status: 'needs_reauth' }]
    setup(makeItem({ due_at: '2026-11-15T16:00:00Z' }))
    await waitFor(() => expect(screen.getByText(/Reconnect your calendar in/)).toBeInTheDocument())
    expect(screen.getByRole('link', { name: 'Settings' })).toHaveAttribute('href', '/settings/calendar')
    expect(screen.getByRole('button', { name: 'Add to calendar' })).toBeDisabled()
  })

  it('needs a start or due time', async () => {
    setup(makeItem())
    await waitFor(() => expect(screen.getByText('Needs a start or due time')).toBeInTheDocument())
    expect(screen.getByRole('button', { name: 'Add to calendar' })).toBeDisabled()
  })

  it('promotes to the chosen account and calendar and shows it pending', async () => {
    const item = makeItem({ id: 'itm_1', due_at: '2026-11-15T16:00:00Z' })
    const { qc, user } = setup(item)
    const add = await screen.findByRole('button', { name: 'Add to calendar' })
    await waitFor(() => expect(add).toBeEnabled())
    await user.click(add)
    await user.selectOptions(screen.getByRole('combobox', { name: 'Calendar' }), 'Work')
    await user.click(screen.getAllByRole('button', { name: 'Add to calendar' }).find((b) => b.getAttribute('type') === 'submit')!)
    await waitFor(() => expect(calls.some((c) => c.method === 'POST')).toBe(true))
    expect(calls.find((c) => c.method === 'POST')).toMatchObject({ path: '/items/itm_1/calendar', body: { account_id: 'cal_1', calendar_id: 'cal-work' } })
    await waitFor(() => expect((qc.getQueryData(qk.item('itm_1')) as Item).calendar).toMatchObject({ state: 'pending', calendar_name: 'Work' }))
  })

  it('puts the row back and says why when the server refuses', async () => {
    promoteStatus = 422
    const item = makeItem({ id: 'itm_1', due_at: '2026-11-15T16:00:00Z' })
    const { qc, user } = setup(item)
    const add = await screen.findByRole('button', { name: 'Add to calendar' })
    await waitFor(() => expect(add).toBeEnabled())
    await user.click(add)
    await user.click(screen.getAllByRole('button', { name: 'Add to calendar' }).find((b) => b.getAttribute('type') === 'submit')!)
    await waitFor(() => expect(toastMock.error).toHaveBeenCalledWith(expect.stringContaining('needs a start or due time'), expect.anything()))
    expect((qc.getQueryData(qk.item('itm_1')) as Item).calendar).toBeNull()
  })

  it('shows state, the error reason, Open in calendar and Remove for an item on a calendar', async () => {
    const item = makeItem({ id: 'itm_1', calendar: { account_id: 'cal_1', provider: 'google', calendar_id: 'primary', calendar_name: 'Home', state: 'error', error: 'Google answered 403', html_url: 'https://calendar.google.com/e/1', last_synced_at: null } })
    setup(item)
    expect(screen.getByText('Sync error')).toBeInTheDocument()
    expect(screen.getByText('Google answered 403')).toBeInTheDocument()
    expect(screen.getByRole('link', { name: 'Open in calendar' })).toHaveAttribute('href', 'https://calendar.google.com/e/1')
    expect(screen.getByRole('button', { name: 'Try again' })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Remove from calendar' })).toBeEnabled()
  })
})
