import { useMutation, useQuery } from '@tanstack/react-query'
import { ChevronLeft, RotateCcw, Trash2 } from 'lucide-react'
import { useState } from 'react'
import { toast } from 'sonner'
import { metadataApi } from '@/api/metadata'
import type { DeletedEntry } from '@/api/types'
import { useSession } from '@/api/use-session'
import { EmptyState } from '@/components/empty-state'
import { FileIcon } from '@/components/file-icon'
import { PageHeader } from '@/components/page-header'
import { Button } from '@/components/ui/button'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Skeleton } from '@/components/ui/skeleton'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { NameDialog } from '@/components/name-dialog'
import { errorText, toastError } from '@/lib/errors'
import { formatBytes, formatRelative } from '@/lib/format'
import { basename, join, parent, ROOT } from '@/lib/paths'
import { invalidateNamespace } from '@/queries/invalidate'
import { namespacesQuery, trashQuery } from '@/queries/queries'

class PathTakenError extends Error {}

function useRestore(nsId: string) {
  return useMutation({
    mutationFn: async ({ entry, path }: { entry: DeletedEntry; path?: string }) => {
      const r = await metadataApi.restore({ nsId, fileId: entry.fileId, rev: '0', parentRev: entry.latestRev, path })
      if (r.status === 'CONFLICT') throw new PathTakenError('原位置已有同名的項目')
      if (r.status === 'QUOTA_EXCEEDED') throw new Error('空間不足')
      return r
    },
    onSuccess: (r) => toast.success(r.restored > 1 ? `已還原 ${r.restored} 個項目到 ${r.path}` : `已還原到 ${r.path}`),
    onError: (err) => !(err instanceof PathTakenError) && toastError(err, '無法還原'),
    onSettled: () => invalidateNamespace(nsId),
  })
}

/** Deleted items of the last 30 days, per namespace (design.md §6.7). */
export function TrashPage() {
  const { rootNsId } = useSession()
  const { data: namespaces } = useQuery(namespacesQuery())
  const [nsId, setNsId] = useState(rootNsId)
  const [path, setPath] = useState(ROOT)
  const ns = namespaces?.find((n) => n.nsId === nsId)
  const readOnly = ns?.role === 'viewer'
  const { data, isPending, error } = useQuery(trashQuery(nsId, path))
  const restore = useRestore(nsId)
  const [renaming, setRenaming] = useState<DeletedEntry | null>(null)

  const doRestore = (entry: DeletedEntry) =>
    restore.mutate({ entry }, { onError: (err) => err instanceof PathTakenError && setRenaming(entry) })

  return (
    <>
      <PageHeader
        title="回收站"
        description="刪除的項目保留 30 天，之後永久刪除。"
        actions={
          (namespaces?.length ?? 0) > 1 && (
            <Select
              value={nsId}
              onValueChange={(v) => {
                setNsId(v)
                setPath(ROOT)
              }}
            >
              <SelectTrigger className="w-48" aria-label="空間">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {namespaces?.map((n) => (
                  <SelectItem key={n.nsId} value={n.nsId}>
                    {n.kind === 'root' ? '我的檔案' : n.name}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          )
        }
      />
      {path !== ROOT && (
        <Button variant="ghost" size="sm" className="mb-2" onClick={() => setPath(ROOT)}>
          <ChevronLeft /> 回到回收站
        </Button>
      )}
      {isPending ? (
        <Skeleton className="h-40 w-full" />
      ) : error ? (
        <EmptyState icon={Trash2} tone="error" title="無法載入回收站" description={errorText(error)} />
      ) : data.length === 0 ? (
        <EmptyState icon={Trash2} title="回收站是空的" />
      ) : (
        <Table>
          <TableHeader>
            <TableRow className="hover:bg-transparent">
              <TableHead>名稱</TableHead>
              <TableHead className="hidden w-40 sm:table-cell">刪除時間</TableHead>
              <TableHead className="hidden w-28 text-right md:table-cell">大小</TableHead>
              <TableHead className="w-28">
                <span className="sr-only">操作</span>
              </TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {data.map((e) => (
              <TableRow key={e.fileId} className="h-row">
                <TableCell className="max-w-0">
                  <div className="flex min-w-0 items-center gap-3">
                    <FileIcon name={basename(e.path)} isDir={e.isDir} />
                    <div className="min-w-0">
                      {e.isDir && path === ROOT ? (
                        <button type="button" className="block truncate font-medium hover:underline" onClick={() => setPath(e.path)}>
                          {basename(e.path)}
                        </button>
                      ) : (
                        <span className="block truncate font-medium">{basename(e.path)}</span>
                      )}
                      <span className="block truncate text-xs text-muted-foreground">
                        {parent(e.path)}
                        {e.isDir && e.entries > 1 && ` · 共 ${e.entries} 個項目`}
                      </span>
                    </div>
                  </div>
                </TableCell>
                <TableCell className="hidden text-muted-foreground sm:table-cell">{formatRelative(e.deletedUnixMs)}</TableCell>
                <TableCell className="hidden text-right text-muted-foreground tabular-nums md:table-cell">
                  {e.isDir ? '—' : formatBytes(e.size)}
                </TableCell>
                <TableCell className="text-right">
                  {!readOnly && (
                    <Button variant="outline" size="sm" disabled={restore.isPending} onClick={() => doRestore(e)}>
                      <RotateCcw /> 還原
                    </Button>
                  )}
                </TableCell>
              </TableRow>
            ))}
          </TableBody>
        </Table>
      )}
      <NameDialog
        open={!!renaming}
        onOpenChange={(o) => !o && setRenaming(null)}
        title="原位置已有同名的項目"
        description="以新的名稱還原到同一個資料夾。"
        initial={renaming ? basename(renaming.path) : ''}
        submitLabel="還原"
        onSubmit={(name) =>
          renaming ? restore.mutateAsync({ entry: renaming, path: join(parent(renaming.path), name) }) : Promise.resolve()
        }
      />
    </>
  )
}
