// Main-thread side of chunk.worker.ts: one shared worker, requests queued.
import type { HashMessage, HashedBlock } from './chunk.worker'

export type { HashedBlock }

export interface Hashed {
  blocks: HashedBlock[]
  contentHash: string
}

let worker: Worker | null = null
let nextId = 1
const pending = new Map<number, { resolve: (h: Hashed) => void; reject: (e: Error) => void; onProgress?: (n: number) => void }>()

function getWorker(): Worker {
  if (worker) return worker
  worker = new Worker(new URL('./chunk.worker.ts', import.meta.url), { type: 'module' })
  worker.onmessage = (e: MessageEvent<HashMessage>) => {
    const m = e.data
    const p = pending.get(m.id)
    if (!p) return
    if (m.type === 'progress') {
      p.onProgress?.(m.bytes)
      return
    }
    pending.delete(m.id)
    if (m.type === 'done') p.resolve({ blocks: m.blocks, contentHash: m.contentHash })
    else p.reject(new Error(m.message))
  }
  worker.onerror = (e) => {
    for (const p of pending.values()) p.reject(new Error(e.message || 'hash worker failed'))
    pending.clear()
    worker?.terminate()
    worker = null
  }
  return worker
}

/** Chunks and hashes file in the worker; onProgress gets bytes hashed so far. */
export function hashFile(file: Blob, onProgress?: (bytes: number) => void): Promise<Hashed> {
  return new Promise((resolve, reject) => {
    const id = nextId++
    pending.set(id, { resolve, reject, onProgress })
    getWorker().postMessage({ id, file })
  })
}
