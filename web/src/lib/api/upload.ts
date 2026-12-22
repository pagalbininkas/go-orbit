import { API_PREFIX, ApiError, apiError, csrfToken } from './client'
import type { Attachment } from './types'

export interface UploadOptions {
  /** Attach straight to this item; omit to upload first and link with attachment_ids on create. */
  itemId?: string
  /** Called with 0..1 as the body is sent. */
  onProgress?: (fraction: number) => void
  signal?: AbortSignal
}

/**
 * uploadFile sends one file as a raw body to `POST /attachments` (the browser
 * upload route, not an OpenAPI operation): session cookie plus CSRF token,
 * Content-Type set to the file's type. XHR rather than fetch so callers get
 * upload progress. Errors use the same ApiError as api().
 */
export function uploadFile(file: File | Blob, opts: UploadOptions = {}): Promise<Attachment> {
  const name = file instanceof File && file.name ? file.name : 'pasted-file'
  const url = new URL(API_PREFIX + '/attachments', window.location.origin)
  url.searchParams.set('filename', name)
  if (opts.itemId) url.searchParams.set('item_id', opts.itemId)

  return new Promise<Attachment>((resolve, reject) => {
    const xhr = new XMLHttpRequest()
    xhr.open('POST', url.toString())
    xhr.withCredentials = true
    xhr.setRequestHeader('Accept', 'application/json')
    xhr.setRequestHeader('Content-Type', file.type || 'application/octet-stream')
    const csrf = csrfToken()
    if (csrf) xhr.setRequestHeader('X-CSRF-Token', csrf)
    xhr.upload.onprogress = (e) => {
      if (e.lengthComputable) opts.onProgress?.(e.loaded / e.total)
    }
    xhr.onload = () => {
      let data: unknown
      try {
        data = xhr.responseText ? JSON.parse(xhr.responseText) : undefined
      } catch {
        data = undefined
      }
      if (xhr.status >= 200 && xhr.status < 300) {
        opts.onProgress?.(1)
        resolve(data as Attachment)
        return
      }
      reject(apiError(xhr.status, data, xhr.getResponseHeader('X-Request-ID'), 'Upload failed'))
    }
    xhr.onerror = () => reject(new ApiError(0, 'network_error', 'Orbit could not be reached. Check that the server is running and try again.'))
    xhr.onabort = () => reject(new DOMException('Upload cancelled', 'AbortError'))
    if (opts.signal) {
      if (opts.signal.aborted) {
        reject(new DOMException('Upload cancelled', 'AbortError'))
        return
      }
      opts.signal.addEventListener('abort', () => xhr.abort(), { once: true })
    }
    xhr.send(file)
  })
}
