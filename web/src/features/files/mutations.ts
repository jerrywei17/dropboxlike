// Writes from the file browser. Each sends the parent_rev it saw, so a
// concurrent change elsewhere is reported instead of overwritten
// (design.md §6.4); every success or conflict refreshes the namespace.
import { useMutation } from '@tanstack/react-query'
import { toast } from 'sonner'
import { metadataApi } from '@/api/metadata'
import { sharingApi } from '@/api/sharing'
import type { FileEntry } from '@/api/types'
import { useSession } from '@/api/use-session'
import { toastError } from '@/lib/errors'
import { basename } from '@/lib/paths'
import { invalidateNamespace, invalidateSharing } from '@/queries/invalidate'

export class StaleError extends Error {}

export function useCreateFolder(nsId: string) {
  return useMutation({
    mutationFn: (path: string) => metadataApi.createFolder(nsId, path),
    onSuccess: (r, path) => {
      if (!r.created) toast.info(`「${basename(path)}」已經存在`)
    },
    onError: (err) => toastError(err, '無法建立資料夾'),
    onSettled: () => invalidateNamespace(nsId),
  })
}

/** Rename and move are both MoveFile within one namespace. */
export function useMove(nsId: string) {
  return useMutation({
    mutationFn: async ({ entry, newPath }: { entry: FileEntry; newPath: string }) => {
      const r = await metadataApi.move(nsId, entry.fileId, entry.rev, newPath)
      if (r.status === 'CONFLICT') throw new StaleError('這個項目剛被其他裝置修改，已重新整理，請再試一次')
      return r
    },
    onError: (err) => toastError(err, '無法移動或重新命名'),
    onSettled: () => invalidateNamespace(nsId),
  })
}

export function useDelete(nsId: string) {
  return useMutation({
    mutationFn: async ({ entry, cursor }: { entry: FileEntry; cursor: string }) => {
      // A folder delete carries the cursor of the listing the user saw:
      // writes inside it the user has not seen make it CONFLICT.
      const r = await metadataApi.delete(nsId, entry.fileId, entry.rev, entry.isDir ? cursor : undefined)
      if (r.status === 'CONFLICT') {
        throw new StaleError(
          entry.isDir ? '資料夾裡有你還沒看到的變更，已重新整理，請確認後再刪除' : '這個檔案剛被其他裝置修改，已重新整理',
        )
      }
      return r
    },
    onSuccess: (_, { entry }) => {
      if (entry.mountNsId !== '0') toast.success(`已從我的檔案移除「${basename(entry.path)}」`)
      else toast.success(`已將「${basename(entry.path)}」移到回收站`)
    },
    onError: (err) => toastError(err, '無法刪除'),
    onSettled: (_, __, { entry }) => {
      invalidateNamespace(nsId)
      if (entry.mountNsId !== '0') invalidateSharing(nsId)
    },
  })
}

export function useRestoreRevision(nsId: string) {
  return useMutation({
    mutationFn: async ({ fileId, rev, latestRev }: { fileId: string; rev: string; latestRev: string }) => {
      const r = await metadataApi.restore({ nsId, fileId, rev, parentRev: latestRev })
      if (r.status === 'CONFLICT') throw new StaleError('檔案剛被其他裝置修改，已重新整理')
      if (r.status === 'QUOTA_EXCEEDED') throw new Error('空間不足')
      return r
    },
    onSuccess: () => toast.success('已還原為新的版本'),
    onError: (err) => toastError(err, '無法還原'),
    onSettled: () => invalidateNamespace(nsId),
  })
}

export function useShareFolder() {
  const { rootNsId } = useSession()
  return useMutation({
    mutationFn: (path: string) => sharingApi.share(path),
    onSuccess: (_, path) => toast.success(`「${basename(path)}」已成為共用資料夾`),
    onError: (err) => toastError(err, '無法分享'),
    onSettled: (r) => invalidateSharing(rootNsId, r?.nsId),
  })
}
