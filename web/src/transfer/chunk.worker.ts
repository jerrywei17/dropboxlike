/// <reference lib="webworker" />
// Chunks and hashes a file off the main thread (design.md §7.9).
import { chunkBlob } from './fastcdc'
import { contentHash, sha256, toBase64 } from './hash'

export interface HashRequest {
  id: number
  file: Blob
}

export interface HashedBlock {
  offset: number
  size: number
  /** base64 SHA-256 */
  hash: string
}

export type HashMessage =
  | { id: number; type: 'progress'; bytes: number }
  | { id: number; type: 'done'; blocks: HashedBlock[]; contentHash: string }
  | { id: number; type: 'error'; message: string }

declare const self: DedicatedWorkerGlobalScope

self.onmessage = async (e: MessageEvent<HashRequest>) => {
  const { id, file } = e.data
  try {
    const blocks: HashedBlock[] = []
    const raw: Uint8Array[] = []
    for await (const c of chunkBlob(file)) {
      const h = await sha256(c.data)
      raw.push(h)
      blocks.push({ offset: c.offset, size: c.data.length, hash: toBase64(h) })
      self.postMessage({ id, type: 'progress', bytes: c.offset + c.data.length } satisfies HashMessage)
    }
    const ch = toBase64(await contentHash(raw))
    self.postMessage({ id, type: 'done', blocks, contentHash: ch } satisfies HashMessage)
  } catch (err) {
    self.postMessage({ id, type: 'error', message: err instanceof Error ? err.message : String(err) } satisfies HashMessage)
  }
}
