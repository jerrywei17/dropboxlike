// Download the current revision of a file: presigned GETs per block,
// verified, assembled into a Blob and saved through an <a download>.
import { blocksApi } from '@/api/blocks'
import type { BlockTransfer, FileEntry } from '@/api/types'
import { basename } from '@/lib/paths'
import { getBlock, pool } from './blockio'
import { sha256, toBase64 } from './hash'

/** The whole file is held in memory; larger files need the desktop client. */
export const MAX_BROWSER_DOWNLOAD = 2 * 1024 ** 3
const URL_BATCH = 1000
const PARALLEL_BLOCKS = 6

export async function downloadFile(
  nsId: string,
  entry: FileEntry,
  onProgress?: (fraction: number) => void,
  signal?: AbortSignal,
): Promise<void> {
  const size = Number(entry.size)
  if (size > MAX_BROWSER_DOWNLOAD) throw new Error('檔案超過 2 GB，請使用桌面客戶端下載')
  const hashes = entry.blocks.map((b) => b.hash)
  const transfers: BlockTransfer[] = []
  for (let i = 0; i < hashes.length; i += URL_BATCH) {
    transfers.push(...(await blocksApi.urls(nsId, entry.fileId, entry.rev, hashes.slice(i, i + URL_BATCH))))
  }
  const parts: Uint8Array<ArrayBuffer>[] = new Array(transfers.length)
  let done = 0
  await pool(
    transfers.map((t, i) => ({ t, i })),
    PARALLEL_BLOCKS,
    async ({ t, i }) => {
      const data = await getBlock(t, signal)
      if (toBase64(await sha256(data)) !== hashes[i]) throw new Error('下載的內容與 hash 不符')
      parts[i] = data
      done += data.length
      onProgress?.(size ? done / size : 1)
    },
  )
  saveBlob(new Blob(parts), basename(entry.path))
}

export function saveBlob(blob: Blob, name: string) {
  const url = URL.createObjectURL(blob)
  const a = document.createElement('a')
  a.href = url
  a.download = name
  a.rel = 'noopener'
  document.body.append(a)
  a.click()
  a.remove()
  setTimeout(() => URL.revokeObjectURL(url), 60_000)
}
