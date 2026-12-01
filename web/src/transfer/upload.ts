// Upload one file: the same two-phase commit as the desktop client
// (design.md §6.2): commit → NEED_BLOCKS → PUT the missing blocks → commit.
import { metadataApi } from '@/api/metadata'
import type { CommitFileRequest, CommitFileResponse, FileEntry } from '@/api/types'
import { ExpiredURLError, pool, putBlock } from './blockio'
import { sha256, toBase64 } from './hash'
import { hashFile } from './hasher'

export class ConflictError extends Error {
  constructor() {
    super('伺服器上的版本已被其他裝置修改，未覆蓋')
    this.name = 'ConflictError'
  }
}

export class QuotaError extends Error {
  constructor() {
    super('空間不足')
    this.name = 'QuotaError'
  }
}

export interface UploadProgress {
  phase: 'hashing' | 'uploading' | 'committing'
  /** 0..1 within the phase */
  fraction: number
}

export interface UploadInput {
  nsId: string
  path: string
  file: File
  /** The entry currently at path, if any: the upload becomes its next revision. */
  existing?: FileEntry
  onProgress?: (p: UploadProgress) => void
  signal?: AbortSignal
}

export type UploadResult = { status: 'uploaded'; response: CommitFileResponse; uploadedBytes: number } | { status: 'unchanged' }

const MAX_ROUNDS = 50
const PARALLEL_BLOCKS = 4

export async function uploadFile({ nsId, path, file, existing, onProgress, signal }: UploadInput): Promise<UploadResult> {
  if (existing?.isDir) throw new Error('同名的資料夾已存在')
  const hashed = await hashFile(file, (bytes) =>
    onProgress?.({ phase: 'hashing', fraction: file.size ? bytes / file.size : 1 }),
  )
  if (existing && existing.contentHash === hashed.contentHash) return { status: 'unchanged' }

  const req: CommitFileRequest = {
    nsId,
    path,
    fileId: existing?.fileId,
    parentRev: existing?.rev,
    size: file.size,
    blocks: hashed.blocks.map((b) => ({ hash: b.hash, size: b.size })),
    clientMtimeUnixMs: file.lastModified,
  }
  const byHash = new Map(hashed.blocks.map((b) => [b.hash, b]))
  let uploadedBytes = 0

  for (let round = 0; round < MAX_ROUNDS; round++) {
    signal?.throwIfAborted()
    onProgress?.({ phase: 'committing', fraction: 0 })
    const resp = await metadataApi.commitFile(req, signal)
    switch (resp.status) {
      case 'OK':
        return { status: 'uploaded', response: resp, uploadedBytes }
      case 'CONFLICT':
        throw new ConflictError()
      case 'QUOTA_EXCEEDED':
        throw new QuotaError()
      case 'NEED_BLOCKS': {
        const total = resp.need.reduce((n, t) => n + (byHash.get(t.hash)?.size ?? 0), 0)
        let done = 0
        try {
          await pool(resp.need, PARALLEL_BLOCKS, async (t) => {
            const b = byHash.get(t.hash)
            if (!b) throw new Error('server asked for a block that is not in this file')
            const data = new Uint8Array(await file.slice(b.offset, b.offset + b.size).arrayBuffer())
            // The file may have changed on disk since it was hashed.
            if (toBase64(await sha256(data)) !== b.hash) throw new Error('檔案在上傳期間被修改')
            await putBlock(t, data, signal)
            done += b.size
            uploadedBytes += b.size
            onProgress?.({ phase: 'uploading', fraction: total ? done / total : 1 })
          })
        } catch (err) {
          if (!(err instanceof ExpiredURLError)) throw err
          // Commit again for fresh URLs.
        }
        break
      }
    }
  }
  throw new Error('commit 次數過多，已放棄')
}
