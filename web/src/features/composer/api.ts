import { queryOptions } from '@tanstack/react-query'
import { API_PREFIX, api, ApiError, apiError, csrfToken } from '@/lib/api/client'
import type { components } from '@/lib/api/schema.gen'
import { randomKey } from '@/lib/offline/items'

/**
 * The composer's API calls. Item list caches belong to features/items; the
 * composer only invalidates their keys after a create.
 */

type S = components['schemas']
export type Attachment = S['Attachment']
export type CreateItemInput = S['CreateItemInput']
export type Item = S['Item']
export type LabelKey = S['LabelKey']

/**
 * createFromComposer sends create-item and lets the offline queue keep it
 * when Orbit cannot be reached (lib/offline); the composer and the palette's
 * quick capture both create through it. `key` is the create's
 * `Idempotency-Key` (core-api.md "Idempotency-Key"): one per submit, reused by
 * the offline queue's replays, so a create that reached the server before the
 * connection dropped answers 200 with the same item instead of making a second.
 */
export async function createFromComposer(input: CreateItemInput, key: string = randomKey()): Promise<Item> {
  try {
    return await api<Item>('/items', { method: 'POST', body: input, offline: true, idempotencyKey: key })
  } catch (e) {
    // Only possible when the key's item was created and deleted since (each submit has its own key).
    if (e instanceof ApiError && e.status === 409 && e.code === 'idempotency_key_reused') {
      throw new ApiError(409, e.code, 'This was already saved once and the item has since been deleted.', e.requestId, e.details)
    }
    throw e
  }
}

export function deleteAttachment(id: string): Promise<void> {
  return api<void>(`/attachments/${encodeURIComponent(id)}`, { method: 'DELETE' })
}

/** updateAttachmentMeta merges browser-computed metadata (audio duration, waveform). */
export function updateAttachmentMeta(id: string, revision: number, meta: Record<string, unknown>): Promise<Attachment> {
  return api<Attachment>(`/attachments/${encodeURIComponent(id)}`, { method: 'PATCH', body: { meta }, ifMatch: `"r${revision}"` })
}

/** listUnlinkedUploads returns the caller's uploads not yet attached to an item. */
export function listUnlinkedUploads(signal?: AbortSignal): Promise<Attachment[]> {
  return api<{ items: Attachment[] }>('/attachments', { signal }).then((r) => r.items)
}

export interface UploadHandle {
  promise: Promise<Attachment>
  abort: () => void
}

/**
 * uploadFile sends the raw file to the browser upload route
 * (POST /attachments?filename=…, not an OpenAPI operation) with XHR, so the
 * composer can show progress. The upload is unlinked until create-item lists
 * it in attachment_ids.
 */
export function uploadFile(file: File, onProgress?: (fraction: number) => void): UploadHandle {
  const xhr = new XMLHttpRequest()
  const promise = new Promise<Attachment>((resolve, reject) => {
    const url = new URL(`${API_PREFIX}/attachments`, window.location.origin)
    url.searchParams.set('filename', file.name || 'file')
    xhr.open('POST', url)
    xhr.setRequestHeader('Accept', 'application/json')
    xhr.setRequestHeader('Content-Type', file.type || 'application/octet-stream')
    const csrf = csrfToken()
    if (csrf) xhr.setRequestHeader('X-CSRF-Token', csrf)
    xhr.withCredentials = true
    xhr.upload.onprogress = (e) => {
      if (e.lengthComputable && e.total > 0) onProgress?.(e.loaded / e.total)
    }
    xhr.onload = () => {
      let data: unknown
      try {
        data = xhr.responseText ? JSON.parse(xhr.responseText) : undefined
      } catch {
        data = undefined
      }
      if (xhr.status === 201 || xhr.status === 200) {
        resolve(data as Attachment)
        return
      }
      reject(apiError(xhr.status, data, xhr.getResponseHeader('X-Request-ID'), 'Upload failed'))
    }
    xhr.onerror = () => reject(new ApiError(0, 'network_error', 'The upload did not reach Orbit. Check the connection and try again.'))
    xhr.onabort = () => reject(new DOMException('Upload cancelled', 'AbortError'))
    xhr.send(file)
  })
  return { promise, abort: () => xhr.abort() }
}

/** Label keys with their defined values and the values in use, for chips and autocomplete. */
export const labelKeysQuery = queryOptions({
  // Shares the 'label-keys' prefix so invalidating label keys refreshes it too.
  queryKey: ['label-keys', 'composer'] as const,
  queryFn: ({ signal }) => api<{ items: LabelKey[] }>('/label-keys', { query: { include_values: true }, signal }).then((r) => r.items),
  staleTime: 60_000,
})

export function fetchTags(prefix: string, signal?: AbortSignal): Promise<{ tag: string; count: number }[]> {
  return api<{ items: { tag: string; count: number }[] }>('/tags', { query: { prefix, limit: 20 }, signal }).then((r) => r.items)
}

export function fetchMentions(prefix: string, signal?: AbortSignal): Promise<{ handle: string; count: number }[]> {
  return api<{ items: { handle: string; count: number }[] }>('/mentions', { query: { prefix, limit: 20 }, signal }).then((r) => r.items)
}
