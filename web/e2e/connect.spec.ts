import { createHash, randomBytes } from 'node:crypto'
import type { Page } from '@playwright/test'
import { DEMO, expect, expectAccessible, expectNoPageScroll, signIn, test } from './fixtures'

const REDIRECT = 'https://app.example.test/callback'
const CALLBACK = 'https://app.example.test/**'

interface App {
  clientId: string
  verifier: string
  challenge: string
}

/** registerApp registers a public client the way an assistant does (dynamic client registration). */
async function registerApp(baseURL: string, name: string): Promise<App> {
  const res = await fetch(`${baseURL}/oauth/register`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ client_name: name, redirect_uris: [REDIRECT], token_endpoint_auth_method: 'none', grant_types: ['authorization_code', 'refresh_token'], response_types: ['code'] }),
  })
  expect(res.status).toBe(201)
  const verifier = randomBytes(32).toString('base64url')
  return { clientId: (await res.json()).client_id, verifier, challenge: createHash('sha256').update(verifier).digest('base64url') }
}

function authorizeURL(a: App, scope: string, state = 'st-1') {
  const q = new URLSearchParams({ response_type: 'code', client_id: a.clientId, redirect_uri: REDIRECT, code_challenge: a.challenge, code_challenge_method: 'S256', scope, state })
  return `/oauth/authorize?${q}`
}

/** captureCallback answers the app's redirect address with a stub page and records the URL the browser was sent to. */
async function captureCallback(page: Page): Promise<{ url: () => URL | undefined }> {
  let seen: URL | undefined
  await page.route(CALLBACK, (route) => {
    seen = new URL(route.request().url())
    return route.fulfill({ status: 200, contentType: 'text/html', body: '<!doctype html><title>App</title><p>App callback</p>' })
  })
  return { url: () => seen }
}

const box = (page: Page, scope: string) => page.locator(`[id="scope-${scope}"]`)

test('approve with a chosen subset of scopes, then the app can redeem the code', async ({ page, baseURL }) => {
  const app = await registerApp(baseURL!, 'Notes Assistant')
  const cb = await captureCallback(page)
  await signIn(page)
  await page.goto(authorizeURL(app, 'items.read items.write settings.read users.manage'))
  await expect(page).toHaveURL(/\/connect\?request=/)
  await expect(page.getByRole('heading', { level: 1, name: 'Connect Notes Assistant?' })).toBeVisible()
  await expect(page.getByText('Unverified app')).toBeVisible()
  await expect(page.getByText('app.example.test')).toBeVisible()
  // items.read is required; the others start ticked because the app asked for them.
  await expect(box(page, 'items.read')).toBeChecked()
  await expect(box(page, 'items.read')).toBeDisabled()
  await expect(box(page, 'items.write')).toBeChecked()
  await expect(box(page, 'settings.read')).toBeChecked()
  // users.manage can never go to an app.
  await expect(page.getByText('Not available to apps')).toBeVisible()
  await expect(page.getByText('users.manage')).toBeVisible()
  await expectAccessible(page)
  await expectNoPageScroll(page)

  await box(page, 'settings.read').click()
  await expect(box(page, 'settings.read')).not.toBeChecked()
  const connectURL = page.url()
  await page.getByRole('button', { name: 'Approve' }).click()
  await expect.poll(() => cb.url()?.searchParams.get('code')).toBeTruthy()
  expect(cb.url()!.searchParams.get('state')).toBe('st-1')
  // A decided request cannot be decided again.
  await page.goto(connectURL)
  await expect(page.getByRole('heading', { level: 1, name: 'This request has expired' })).toBeVisible()

  const tok = await fetch(`${baseURL}/oauth/token`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/x-www-form-urlencoded' },
    body: new URLSearchParams({ grant_type: 'authorization_code', code: cb.url()!.searchParams.get('code')!, client_id: app.clientId, redirect_uri: REDIRECT, code_verifier: app.verifier }),
  })
  expect(tok.status).toBe(200)
  expect((await tok.json()).scope.split(' ').sort()).toEqual(['items.read', 'items.write'])
})

test('a later connection pre-selects what was granted before and keeps unticked scopes unticked', async ({ page, baseURL }) => {
  const app = await registerApp(baseURL!, 'Returning App')
  const cb = await captureCallback(page)
  await signIn(page)
  await page.goto(authorizeURL(app, 'items.read items.write'))
  await box(page, 'items.write').click()
  await page.getByRole('button', { name: 'Approve' }).click()
  await expect.poll(() => cb.url()?.searchParams.get('code')).toBeTruthy()

  // The same app asks again for everything: what was granted stays ticked, what was left out stays unticked.
  await page.goto(authorizeURL(app, 'items.read items.write settings.read'))
  await expect(box(page, 'items.read')).toBeChecked()
  await expect(box(page, 'items.write')).not.toBeChecked()
})

test('deny sends the app access_denied', async ({ page, baseURL }) => {
  const app = await registerApp(baseURL!, 'Nosy App')
  const cb = await captureCallback(page)
  await signIn(page)
  await page.goto(authorizeURL(app, 'items.read', 'deny-me'))
  await page.getByRole('button', { name: 'Deny' }).click()
  await expect.poll(() => cb.url()?.searchParams.get('error')).toBe('access_denied')
  expect(cb.url()!.searchParams.get('state')).toBe('deny-me')
  expect(cb.url()!.searchParams.get('code')).toBeNull()
})

test('an unknown or expired request says so and offers no decision', async ({ page }) => {
  await signIn(page)
  await page.goto('/connect?request=oar_doesnotexist')
  await expect(page.getByRole('heading', { level: 1, name: 'This request has expired' })).toBeVisible()
  await expect(page.getByRole('button', { name: 'Approve' })).toHaveCount(0)
  await expectAccessible(page)
  await expectNoPageScroll(page)
})

test('a signed-out browser signs in first and returns to the request', async ({ page, baseURL }) => {
  const app = await registerApp(baseURL!, 'Late Sign-in')
  await page.goto(authorizeURL(app, 'items.read'))
  await expect(page).toHaveURL(/\/sign-in\?/)
  await page.getByLabel('Username').fill(DEMO.username)
  await page.getByLabel('Password').fill(DEMO.password)
  await page.getByRole('button', { name: 'Sign in', exact: true }).click()
  await expect(page.getByRole('heading', { level: 1, name: 'Connect Late Sign-in?' })).toBeVisible()
})

test('approving after a stale sign-in asks to confirm the password, then connects', async ({ page, baseURL }) => {
  const app = await registerApp(baseURL!, 'Careful App')
  const cb = await captureCallback(page)
  await signIn(page)
  await page.goto(authorizeURL(app, 'items.read'))
  // The first approval is answered as if the sign-in were old; the retry goes to the server.
  let refused = false
  await page.route('**/api/v1/oauth/requests/*/approve', (route) => {
    if (refused) return route.continue()
    refused = true
    return route.fulfill({ status: 403, contentType: 'application/json', body: JSON.stringify({ code: 'reauth_required', detail: 'confirm your password to continue', request_id: 'r' }) })
  })
  await page.getByRole('button', { name: 'Approve' }).click()
  const dialog = page.getByRole('dialog', { name: "Confirm it's you" })
  await expect(dialog).toBeVisible()
  await expectAccessible(page)
  await dialog.getByLabel('Password').fill(DEMO.password)
  await dialog.getByRole('button', { name: 'Confirm' }).click()
  await expect.poll(() => cb.url()?.searchParams.get('code')).toBeTruthy()
})

test('fits a 320 px screen', async ({ page, baseURL }) => {
  const app = await registerApp(baseURL!, 'A Rather Long Application Name That Keeps Going And Going')
  await page.setViewportSize({ width: 320, height: 640 })
  await signIn(page)
  await page.goto(authorizeURL(app, 'items.read items.write settings.read automations.manage users.manage tokens.manage'))
  await expect(page.getByRole('button', { name: 'Approve' })).toBeVisible()
  await expectNoPageScroll(page)
  await expectAccessible(page)
})

test('a metadata-document app shows its address prominently, as the only checked identity', async ({ page, baseURL }) => {
  const app = await registerApp(baseURL!, 'Totally Official Bank')
  // Offline there is no real metadata document, so mark the registered client as one in the response.
  await page.route('**/api/v1/oauth/requests/*', async (route) => {
    if (route.request().method() !== 'GET') return route.continue()
    const res = await route.fetch()
    const body = await res.json()
    body.client.client_id_host = 'chatgpt.example.test'
    return route.fulfill({ response: res, json: body })
  })
  await signIn(page)
  await page.goto(authorizeURL(app, 'items.read'))
  const line = page.getByText(/This app is identified by/)
  await expect(line).toBeVisible()
  await expect(line.getByText('chatgpt.example.test')).toBeVisible()
  await expect(line).toContainText("the app's own claim")
  await expectAccessible(page)
  await expectNoPageScroll(page)
})
