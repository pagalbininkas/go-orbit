import { describe, expect, it } from 'vitest'
import type { OAuthClient } from '@/lib/api/types'
import { authLabel, hostOf, kindLabel, OAUTH_OFF, parseStatus, redirectLines, unusedClients } from './model'

const client = (id: string, kind: OAuthClient['kind']) => ({ id, kind }) as OAuthClient

describe('parseStatus', () => {
  it('reads the authorization server metadata', () => {
    expect(
      parseStatus({ issuer: 'https://o.example.com', scopes_supported: ['items.read', 'items.write'], client_id_metadata_document_supported: true, registration_endpoint: 'https://o.example.com/oauth/register' }),
    ).toEqual({ enabled: true, scopes: ['items.read', 'items.write'], metadataDocuments: true, registration: true })
    expect(parseStatus({ issuer: 'https://o.example.com' })).toEqual({ enabled: true, scopes: [], metadataDocuments: false, registration: false })
  })
  it('is off for anything else', () => {
    expect(parseStatus(null)).toEqual(OAUTH_OFF)
    expect(parseStatus({ code: 'not_found' })).toEqual(OAUTH_OFF)
    expect(parseStatus('x')).toEqual(OAUTH_OFF)
  })
})

describe('redirectLines', () => {
  it('trims, drops blanks and repeats and keeps the order', () => {
    expect(redirectLines(' https://a.example.com/cb \r\n\n http://localhost:3000/cb\nhttps://a.example.com/cb\n')).toEqual(['https://a.example.com/cb', 'http://localhost:3000/cb'])
    expect(redirectLines('   \n')).toEqual([])
  })
})

describe('unusedClients', () => {
  it('lists only self-registered clients without a connection', () => {
    const clients = [client('ocl_1', 'dcr'), client('ocl_2', 'cimd'), client('ocl_3', 'static'), client('ocl_4', 'dcr')]
    expect(unusedClients(clients, [{ client_ref: 'ocl_4' }]).map((c) => c.id)).toEqual(['ocl_1', 'ocl_2'])
    expect(unusedClients(clients, [])).toHaveLength(3)
  })
  it('spares clients with a pending consent request', () => {
    const clients = [client('ocl_1', 'dcr'), { ...client('ocl_2', 'cimd'), has_pending_request: true }]
    expect(unusedClients(clients, []).map((c) => c.id)).toEqual(['ocl_1'])
  })
})

describe('labels', () => {
  it('describes kinds and authentication', () => {
    expect(kindLabel('static')).toBe('Added by an administrator')
    expect(kindLabel('cimd')).toMatch(/metadata document/)
    expect(kindLabel('dcr')).toBe('Registered itself')
    expect(authLabel({ token_endpoint_auth_method: 'none' })).toBe('Public client (PKCE)')
    expect(authLabel({ token_endpoint_auth_method: 'client_secret_basic', secret_last4: 'ab12' })).toBe('Secret ••••ab12')
  })
  it('hostOf', () => {
    expect(hostOf('https://chatgpt.com/oauth/client.json')).toBe('chatgpt.com')
    expect(hostOf('not a url')).toBe('')
    expect(hostOf(undefined)).toBe('')
  })
})
