import { rpc } from './client'
import type { BlockTransfer } from './types'

export const blocksApi = {
  /** Presigned GETs for blocks of one revision; at most 1000 hashes per call. */
  urls: (nsId: string, fileId: string, rev: string, hashes: string[]) =>
    rpc<{ blocks: BlockTransfer[] }>('BlockService/GetBlockURLs', { nsId, fileId, rev, hashes }).then((r) => r.blocks),
}
