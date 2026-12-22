import { expect, signIn, test } from './fixtures'
import { api, post } from './seed'
import { at, iso } from './time'

// page.route does not see requests of a page that a service worker controls.
test.use({ serviceWorkers: 'block' })

const today = () => iso(at(0, 23))

test('live updates: a change elsewhere appears, and a dropped stream catches up on what it missed', async ({ page }) => {
  const streams: string[] = []
  let reconnect = () => {}
  const allowed = new Promise<void>((resolve) => (reconnect = resolve))
  let dropped = false
  await page.route('**/api/v1/watch*', async (route) => {
    const url = new URL(route.request().url())
    streams.push(url.search)
    if (!url.searchParams.has('after')) {
      // The connection drops right after the stream has named its position.
      dropped = true
      await route.fulfill({ contentType: 'text/event-stream', body: 'event: position\nid: 1\ndata: {"seq":1}\n\n' })
      return
    }
    await allowed
    await route.continue()
  })
  await signIn(page)
  const a = await api(page)
  await expect.poll(() => dropped).toBe(true)
  await expect.poll(() => streams.at(-1), { timeout: 10_000 }).toBe('?after=1')

  // Made while the stream is down.
  await post(a, '/items', { title: 'Missed while offline', due_at: today() })
  const missed = page.getByRole('link', { name: 'Missed while offline' })
  await expect(missed).toHaveCount(0)
  reconnect()
  await expect(missed).toBeVisible({ timeout: 10_000 })

  await post(a, '/items', { title: 'Made while connected', due_at: today() })
  await expect(page.getByRole('link', { name: 'Made while connected' })).toBeVisible({ timeout: 10_000 })
  expect(streams).toEqual(['?live=1', '?after=1'])
})

test('live updates: another user learns of household items only', async ({ page, browser, baseURL }) => {
  await signIn(page)
  const a = await api(page)
  await post(a, '/users', { username: 'cleo', role: 'member', password: 'cleo password 123', display_name: 'Cleo' })
  const context = await browser.newContext({ baseURL, locale: 'en-GB', timezoneId: 'Europe/Vilnius' })
  const other = await context.newPage()
  try {
    await other.goto('/sign-in')
    await other.getByLabel('Username').fill('cleo')
    await other.getByLabel('Password').fill('cleo password 123')
    await other.getByRole('button', { name: 'Sign in', exact: true }).click()
    await expect(other).toHaveURL(/\/today$/)
    // A second stream of the same session, to read what the server says.
    await other.evaluate(() => {
      const seen: string[] = []
      Object.assign(window, { seen })
      const es = new EventSource('/api/v1/watch?live=1')
      es.addEventListener('position', () => seen.push('position'))
      es.addEventListener('change', (e) => seen.push((JSON.parse((e as MessageEvent<string>).data) as { id: string }).id))
    })
    const seen = () => other.evaluate(() => (window as unknown as { seen: string[] }).seen)
    await expect.poll(seen).toEqual(['position'])
    const secret = await post<{ id: string }>(a, '/items', { title: 'Surprise party', due_at: today() })
    const shared = await post<{ id: string }>(a, '/items', { title: 'Shared dinner', due_at: today(), visibility: 'household' })
    await expect(other.getByRole('link', { name: 'Shared dinner' })).toBeVisible({ timeout: 10_000 })
    await expect(other.getByRole('link', { name: 'Surprise party' })).toHaveCount(0)
    expect(await seen()).toContain(shared.id)
    expect(await seen()).not.toContain(secret.id)
  } finally {
    await context.close()
  }
})
