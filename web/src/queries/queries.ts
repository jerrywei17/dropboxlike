import { queryOptions } from '@tanstack/react-query'
import { accountApi } from '@/api/account'
import { metadataApi } from '@/api/metadata'
import { sharingApi } from '@/api/sharing'
import type { FileEntry } from '@/api/types'
import { compareNames } from '@/lib/format'
import { basename } from '@/lib/paths'
import { qk } from './keys'

export const accountQuery = () => queryOptions({ queryKey: qk.account, queryFn: accountApi.get })

export const namespacesQuery = () =>
  queryOptions({ queryKey: qk.namespaces, queryFn: sharingApi.namespaces, staleTime: 60_000 })

export const devicesQuery = () => queryOptions({ queryKey: qk.devices, queryFn: accountApi.devices })

export const invitesQuery = () => queryOptions({ queryKey: qk.invites, queryFn: sharingApi.invites })

/** Not retried: an unknown code is an answer, not a failure. */
export const deviceAuthQuery = (code: string) =>
  queryOptions({ queryKey: qk.deviceAuth(code), queryFn: () => accountApi.deviceAuth(code), retry: false, staleTime: 0 })

export const webConfigQuery = () =>
  queryOptions({
    queryKey: qk.webConfig,
    queryFn: async () => {
      const res = await fetch('/api/web/config')
      if (!res.ok) throw new Error(`config: HTTP ${res.status}`)
      return (await res.json()) as { notifyUrl: string }
    },
    staleTime: Infinity,
  })

export interface FolderListing {
  /** Journal position before the listing; folder deletes send it (design.md §6.4). */
  cursor: string
  entries: FileEntry[]
}

/** Folders first, then by name in natural order. */
export function sortEntries(entries: FileEntry[]): FileEntry[] {
  return [...entries].sort((a, b) =>
    a.isDir !== b.isDir ? (a.isDir ? -1 : 1) : compareNames(basename(a.path), basename(b.path)),
  )
}

export const folderQuery = (ns: string, path: string) =>
  queryOptions({
    queryKey: qk.folder(ns, path),
    queryFn: async (): Promise<FolderListing> => {
      const cursor = await metadataApi.latestCursor(ns)
      const entries = await metadataApi.listFolder(ns, path)
      return { cursor, entries: sortEntries(entries) }
    },
  })

export const revisionsQuery = (ns: string, fileId: string) =>
  queryOptions({ queryKey: qk.revisions(ns, fileId), queryFn: () => metadataApi.revisions(ns, fileId) })

export const trashQuery = (ns: string, path = '/') =>
  queryOptions({ queryKey: qk.trash(ns, path), queryFn: () => metadataApi.listDeleted(ns, path) })

export const membersQuery = (ns: string) =>
  queryOptions({ queryKey: qk.members(ns), queryFn: () => sharingApi.members(ns) })
