import type { FileEntry } from '@/api/types'

/** What the user picked from a row's menu; the page opens the matching dialog. */
export type FileAction =
  | { kind: 'download'; entry: FileEntry }
  | { kind: 'rename'; entry: FileEntry }
  | { kind: 'move'; entry: FileEntry }
  | { kind: 'delete'; entry: FileEntry }
  | { kind: 'history'; entry: FileEntry }
  | { kind: 'share'; entry: FileEntry }
  | { kind: 'members'; entry: FileEntry }

export const isMount = (e: FileEntry) => e.mountNsId !== '0' && e.mountNsId !== ''
