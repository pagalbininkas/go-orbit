import { mkdirSync } from 'node:fs'
import path from 'node:path'
import type { BrowserContext, Page } from '@playwright/test'
import { expect, expectAccessible, expectNoPageScroll, isPhone, signIn, test } from './fixtures'

// Screenshots are written only when ORBIT_SCREENSHOTS_DIR is set.
const SHOTS = process.env.ORBIT_SCREENSHOTS_DIR
async function shot(page: Page, name: string) {
  if (!SHOTS) return
  mkdirSync(SHOTS, { recursive: true })
  await page.waitForTimeout(450) // let a sheet finish sliding in
  await page.screenshot({ path: path.join(SHOTS, `${isPhone(page) ? 'phone' : 'desktop'}-calendar-${name}.png`) })
}

interface Mock {
  accounts: Record<string, unknown>[]
  google: boolean
  bodies: { method: string; path: string; body: unknown }[]
  createAttempts: number
}

const json = (body: unknown, status = 200) => ({ status, contentType: 'application/json', body: JSON.stringify(body) })
const err = (status: number, code: string, message: string, fields: { field: string; message: string }[] = []) => json({ type: 'about:blank', status, code, detail: message, request_id: 'req_e2e', errors: fields.length ? fields : undefined }, status)

const CALS = [
  { id: '/dav/home/', name: 'Home' },
  { id: '/dav/work/', name: 'Work' },
]
const account = (over: Record<string, unknown> = {}) => ({
  id: 'cal_01E2EA', provider: 'caldav', display_name: 'caldav.fastmail.com', server_url: 'https://caldav.fastmail.com', username: 'ann@fastmail.com',
  default_calendar_id: '/dav/home/', default_calendar_name: 'Home', calendars: CALS, status: 'active', last_checked_at: '2026-11-15T08:00:00Z', links: 3,
  created_at: '2026-11-01T08:00:00Z', updated_at: '2026-11-15T08:00:00Z', revision: 1, ...over,
})

/** mockCalendar stands in for the calendar API: the demo server has no CalDAV server to talk to. */
async function mockCalendar(context: BrowserContext, init: Partial<Mock> = {}): Promise<Mock> {
  const m: Mock = { accounts: [], google: false, bodies: [], createAttempts: 0, ...init }
  await context.route('**/api/v1/calendar/accounts**', async (r) => {
    const req = r.request()
    const p = new URL(req.url()).pathname.replace('/api/v1', '')
    const method = req.method()
    const body = req.postData() ? JSON.parse(req.postData()!) : undefined
    if (method !== 'GET') m.bodies.push({ method, path: p, body })
    if (p === '/calendar/accounts' && method === 'GET') return r.fulfill(json({ items: m.accounts }))
    if (p === '/calendar/accounts' && method === 'POST') {
      m.createAttempts++
      if (body.password !== 'right-app-password') return r.fulfill(err(422, 'unprocessable', 'validation failed', [{ field: 'password', message: 'the server refused this user name and password (HTTP 401); use an app password' }]))
      const a = account({ id: 'cal_01E2EN', display_name: 'caldav.fastmail.com' })
      m.accounts = [...m.accounts, a]
      return r.fulfill(json(a, 201))
    }
    const id = p.split('/')[3]
    const idx = m.accounts.findIndex((a) => a.id === id)
    if (p.endsWith('/test')) return r.fulfill(json({ ok: true, status: 'active', calendars: 2 }))
    if (method === 'PATCH') {
      m.accounts[idx] = { ...m.accounts[idx], ...body, status: 'active', last_error: undefined, revision: (m.accounts[idx]!.revision as number) + 1 }
      return r.fulfill(json(m.accounts[idx]))
    }
    if (method === 'DELETE') {
      m.accounts.splice(idx, 1)
      return r.fulfill({ status: 204 })
    }
    return r.fulfill(err(404, 'not_found', 'not found'))
  })
  await context.route('**/api/v1/integrations/status', async (r) => {
    const real = await r.fetch()
    const body = (await real.json()) as Record<string, unknown>
    return r.fulfill(json({ ...body, calendar: { caldav: { configured: true }, google: { configured: m.google }, accounts: m.accounts.map((a) => ({ id: a.id, provider: a.provider, display_name: a.display_name, status: a.status })) } }))
  })
  return m
}

async function open(page: Page) {
  await signIn(page)
  await page.goto('/settings/calendar')
  await expect(page.getByRole('heading', { level: 1, name: 'Calendar' })).toBeVisible()
}

/** checks runs axe (WCAG 2.2 A/AA, the whole page) and the overflow check. */
async function checks(page: Page) {
  await expectAccessible(page)
  await expectNoPageScroll(page)
}

test('empty state: nothing connected, both ways to add, how it works', async ({ page, context }) => {
  await mockCalendar(context)
  await open(page)
  await expect(page.getByText('No calendar connected yet')).toBeVisible()
  await expect(page.getByRole('button', { name: 'Add CalDAV account' })).toBeVisible()
  await expect(page.getByText('Sync is one way, from Orbit to your calendar.')).toBeVisible()
  await expect(page.getByText('Edits made in the calendar are overwritten')).toBeVisible()
  await checks(page)
  await shot(page, 'empty')
})

test('add CalDAV: preset prefill, wrong password (422), then success and calendar pick', async ({ page, context }) => {
  const m = await mockCalendar(context)
  await open(page)
  await page.getByRole('button', { name: 'Add CalDAV account' }).click()
  const sheet = page.getByRole('dialog', { name: 'Add CalDAV account' })
  await expect(sheet).toBeVisible()

  await expect(sheet.getByLabel(/^Server address/)).toHaveValue('https://caldav.icloud.com')
  await sheet.getByRole('radio', { name: 'Fastmail' }).click()
  await expect(sheet.getByLabel(/^Server address/)).toHaveValue('https://caldav.fastmail.com')
  await expect(sheet.getByText(/Manage app passwords/)).toBeVisible()
  await sheet.getByRole('radio', { name: 'Nextcloud' }).click()
  await expect(sheet.getByLabel(/^Server address/)).toHaveValue('https://cloud.example.com/remote.php/dav')
  await sheet.getByRole('radio', { name: 'Fastmail' }).click()

  // The password field never shows what was typed.
  const pw = sheet.getByLabel(/^App password/)
  await expect(pw).toHaveAttribute('type', 'password')
  await sheet.getByLabel(/^Full Fastmail address/).fill('ann@fastmail.com')
  await pw.fill('wrong-password')
  await checks(page)
  await sheet.evaluate((el) => el.querySelector('.overflow-y-auto')?.scrollTo(0, 0))
  await shot(page, 'add-sheet')

  await sheet.getByRole('button', { name: 'Connect account' }).click()
  await expect(sheet.getByText(/the server refused this user name and password/)).toBeVisible()
  await expect(pw).toHaveAttribute('aria-invalid', 'true')

  await pw.fill('right-app-password')
  await sheet.getByRole('button', { name: 'Connect account' }).click()
  const pick = page.getByRole('dialog', { name: 'Choose a calendar' })
  await expect(pick).toBeVisible()
  await pick.getByLabel('Default calendar').selectOption({ label: 'Work' })
  await pick.getByRole('button', { name: 'Done' }).click()
  await expect(pick).toBeHidden()
  await expect(page.getByRole('list', { name: 'Calendar accounts' })).toContainText('caldav.fastmail.com')

  expect(m.createAttempts).toBe(2)
  expect(m.bodies.find((b) => b.method === 'PATCH')?.body).toEqual({ default_calendar_id: '/dav/work/' })
  // The saved account and everything the page renders never contain the password.
  await expect(page.locator('body')).not.toContainText('right-app-password')
})

test('accounts list: needs reconnecting, test, update password, disconnect', async ({ page, context }) => {
  const m = await mockCalendar(context, {
    google: true,
    accounts: [
      account({ status: 'needs_reauth', last_error: 'the server refused this user name and password (HTTP 401)' }),
      account({ id: 'cal_01E2EG', provider: 'google', display_name: 'Google (ann@example.org)', server_url: undefined, username: 'ann@example.org', default_calendar_id: 'ann@example.org', default_calendar_name: 'ann@example.org', links: 0, calendars: [{ id: 'ann@example.org', name: 'ann@example.org', primary: true }] }),
    ],
  })
  await open(page)
  const list = page.getByRole('list', { name: 'Calendar accounts' })
  await expect(list.getByText('Needs reconnecting')).toBeVisible()
  await expect(list.getByText('Active')).toBeVisible()
  await expect(list.getByText('the server refused this user name and password (HTTP 401)')).toBeVisible()
  await expect(list.getByText('3 items on it')).toBeVisible()
  await checks(page)
  await shot(page, 'accounts')

  // Test connection shows its result inline.
  await page.getByRole('button', { name: 'Test connection for Google (ann@example.org)' }).click()
  await expect(page.getByText(/Connected\. 2 calendars found/)).toBeVisible()

  // Update password sends only the password.
  await page.getByRole('button', { name: 'Update password', exact: true }).first().click()
  const sheet = page.getByRole('dialog', { name: 'Update password' })
  await expect(sheet).toBeVisible()
  await sheet.getByLabel('New app password').fill('a-new-app-password')
  await sheet.getByRole('button', { name: 'Update password' }).click()
  await expect(sheet).toBeHidden()
  expect(m.bodies.find((b) => b.method === 'PATCH')?.body).toEqual({ password: 'a-new-app-password' })
  await expect(list.getByText('Needs reconnecting')).toBeHidden()

  // Rename does not resend the password.
  await page.getByRole('button', { name: /^Edit caldav/ }).click()
  const edit = page.getByRole('dialog', { name: 'Edit account' })
  await edit.getByLabel('Name', { exact: true }).fill('Fastmail')
  await edit.getByRole('button', { name: 'Save' }).click()
  await expect(edit).toBeHidden()
  expect(m.bodies.filter((b) => b.method === 'PATCH')[1]?.body).toEqual({ display_name: 'Fastmail' })

  // Disconnect confirms, and says the events stay.
  await page.getByRole('button', { name: 'Disconnect Fastmail' }).click()
  const confirm = page.getByRole('alertdialog')
  await expect(confirm).toContainText('Events already in the calendar stay there')
  await confirm.getByRole('button', { name: 'Disconnect' }).click()
  await expect(list).not.toContainText('Fastmail')
})

test('google needs reconnecting links to the connect route with the account id', async ({ page, context }) => {
  await mockCalendar(context, { google: true, accounts: [account({ id: 'cal_01E2EG', provider: 'google', display_name: 'Google (ann@example.org)', status: 'needs_reauth', username: 'ann@example.org' })] })
  await open(page)
  await expect(page.getByRole('link', { name: 'Reconnect' })).toHaveAttribute('href', '/api/v1/calendar/google/connect?account_id=cal_01E2EG')
  await expect(page.getByRole('link', { name: /Connect Google Calendar/ })).toHaveAttribute('href', '/api/v1/calendar/google/connect')
})

test('google not configured: an explainer naming the keys instead of the button', async ({ page, context }) => {
  await mockCalendar(context, { google: false })
  await open(page)
  await expect(page.getByText('Not set up on this server.')).toBeVisible()
  await expect(page.getByText('calendar.google.client_id')).toBeVisible()
  await expect(page.getByRole('link', { name: /Connect Google Calendar/ })).toHaveCount(0)
  await checks(page)
})

test('callback: connected shows a toast and strips the params; denied shows an inline message', async ({ page, context }) => {
  await mockCalendar(context, { google: true, accounts: [account({ id: 'cal_01E2EG', provider: 'google', display_name: 'Google (ann@example.org)', username: 'ann@example.org' })] })
  await signIn(page)
  await page.goto('/settings/calendar?connected=cal_01E2EG')
  await expect(page.getByText('Google Calendar connected')).toBeVisible()
  await expect(page).toHaveURL(/\/settings\/calendar$/)
  await expect(page.getByRole('list', { name: 'Calendar accounts' })).toContainText('Google (ann@example.org)')

  await page.goto('/settings/calendar?error=denied')
  const alert = page.getByRole('alert').filter({ hasText: 'access was declined' })
  await expect(alert).toBeVisible()
  await expect(page).toHaveURL(/\/settings\/calendar$/)
  await checks(page)
  await alert.getByRole('button', { name: 'Dismiss' }).click()
  await expect(alert).toBeHidden()
})

test('the real server refuses a loopback CalDAV address and says how to allow it', async ({ page, baseURL }) => {
  await open(page)
  await page.getByRole('button', { name: 'Add CalDAV account' }).click()
  const sheet = page.getByRole('dialog', { name: 'Add CalDAV account' })
  await sheet.getByRole('radio', { name: 'Other' }).click()
  await sheet.getByLabel(/^Server address/).fill(baseURL!)
  await sheet.getByLabel(/^User name/).fill('demo')
  await sheet.getByLabel(/^App password/).fill('not-a-real-password')
  await sheet.getByRole('button', { name: 'Connect account' }).click()
  await expect(sheet.getByText(/private, local or cloud metadata address/)).toBeVisible()
  await expect(sheet.getByText('calendar.allowed_cidrs').first()).toBeVisible()
  await checks(page)
})
