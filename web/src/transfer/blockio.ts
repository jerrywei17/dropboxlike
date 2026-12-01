// Presigned block transfers from the browser. Content-Length (and Host) are
// signed but set by fetch itself; every other presigned header is sent as is.
import type { BlockTransfer } from '@/api/types'

const FORBIDDEN = new Set(['content-length', 'host'])

/** The presigned URL expired (403); ask the server for a new one. */
export class ExpiredURLError extends Error {
  constructor() {
    super('presigned URL expired')
  }
}

function headers(t: BlockTransfer): Headers {
  const h = new Headers()
  for (const [k, v] of Object.entries(t.headers ?? {})) {
    if (!FORBIDDEN.has(k.toLowerCase())) h.set(k, v)
  }
  return h
}

const ATTEMPTS = 4

async function withRetry<T>(fn: () => Promise<T>, signal?: AbortSignal): Promise<T> {
  let delay = 500
  for (let i = 0; ; i++) {
    try {
      return await fn()
    } catch (err) {
      if (err instanceof ExpiredURLError || signal?.aborted || i === ATTEMPTS - 1) throw err
      if (err instanceof Error && err.name === 'PermanentError') throw err
      await new Promise((r) => setTimeout(r, delay / 2 + Math.random() * delay))
      delay *= 2
    }
  }
}

function statusError(res: Response): Error {
  if (res.status === 403) return new ExpiredURLError()
  const err = new Error(`object store: HTTP ${res.status}`)
  if (res.status < 500 && res.status !== 408 && res.status !== 429) err.name = 'PermanentError'
  return err
}

export function putBlock(t: BlockTransfer, data: Uint8Array<ArrayBuffer>, signal?: AbortSignal): Promise<void> {
  return withRetry(async () => {
    const res = await fetch(t.url, { method: t.method || 'PUT', headers: headers(t), body: data, signal })
    if (!res.ok) throw statusError(res)
  }, signal)
}

export function getBlock(t: BlockTransfer, signal?: AbortSignal): Promise<Uint8Array<ArrayBuffer>> {
  return withRetry(async () => {
    const res = await fetch(t.url, { method: t.method || 'GET', headers: headers(t), signal })
    if (!res.ok) throw statusError(res)
    return new Uint8Array(await res.arrayBuffer())
  }, signal)
}

/** Runs fn over items with at most `limit` in flight. */
export async function pool<T>(items: T[], limit: number, fn: (item: T) => Promise<void>): Promise<void> {
  let next = 0
  const run = async () => {
    while (next < items.length) await fn(items[next++]!)
  }
  await Promise.all(Array.from({ length: Math.min(limit, items.length) }, run))
}
