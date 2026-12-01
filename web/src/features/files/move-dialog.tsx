import { useQuery } from '@tanstack/react-query'
import { ChevronLeft, ChevronRight } from 'lucide-react'
import { useState } from 'react'
import type { FileEntry } from '@/api/types'
import { FileIcon } from '@/components/file-icon'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Skeleton } from '@/components/ui/skeleton'
import { basename, isWithin, join, lower, parent, ROOT } from '@/lib/paths'
import { folderQuery } from '@/queries/queries'
import { isMount } from './file-actions'

/**
 * Picks a destination folder inside the same namespace (MoveFile cannot
 * cross namespaces) and moves the entry there under the same name.
 */
export function MoveDialog({
  entry,
  nsId,
  rootLabel,
  onOpenChange,
  onMove,
}: {
  entry: FileEntry | null
  nsId: string
  /** What the namespace root is called: 我的檔案, or the shared folder's name. */
  rootLabel: string
  onOpenChange: (o: boolean) => void
  onMove: (entry: FileEntry, newPath: string) => Promise<unknown>
}) {
  return (
    <Dialog open={!!entry} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-lg">
        {entry && (
          <MoveForm
            entry={entry}
            nsId={nsId}
            rootLabel={rootLabel}
            onCancel={() => onOpenChange(false)}
            onMove={async (p) => {
              await onMove(entry, p)
              onOpenChange(false)
            }}
          />
        )}
      </DialogContent>
    </Dialog>
  )
}

function MoveForm({
  entry,
  nsId,
  rootLabel,
  onCancel,
  onMove,
}: {
  entry: FileEntry
  nsId: string
  rootLabel: string
  onCancel: () => void
  onMove: (newPath: string) => Promise<void>
}) {
  const [dir, setDir] = useState(parent(entry.path))
  const [busy, setBusy] = useState(false)
  const { data, isPending } = useQuery(folderQuery(nsId, dir))
  // Plain folders only: nothing can go under a mount point, nor into itself.
  const folders = (data?.entries ?? []).filter((e) => e.isDir && !isMount(e) && !isWithin(e.path, entry.path))
  const unchanged = lower(dir) === lower(parent(entry.path))
  const name = basename(entry.path)

  return (
    <div className="grid gap-4">
      <DialogHeader>
        <DialogTitle>移動「{name}」</DialogTitle>
        <DialogDescription>選擇目的資料夾。共用資料夾與我的檔案之間不能直接移動。</DialogDescription>
      </DialogHeader>
      <div className="rounded-lg border">
        <div className="flex h-10 items-center gap-1 border-b px-2 text-sm">
          <Button variant="ghost" size="icon-sm" disabled={dir === ROOT} onClick={() => setDir(parent(dir))} aria-label="上一層">
            <ChevronLeft />
          </Button>
          <span className="truncate font-medium">{dir === ROOT ? rootLabel : basename(dir)}</span>
        </div>
        <div className="h-64 overflow-y-auto p-1">
          {isPending ? (
            <div className="space-y-2 p-2">
              <Skeleton className="h-6 w-1/2" />
              <Skeleton className="h-6 w-1/3" />
            </div>
          ) : folders.length === 0 ? (
            <p className="p-4 text-center text-sm text-muted-foreground">沒有子資料夾</p>
          ) : (
            folders.map((f) => (
              <button
                key={f.fileId}
                type="button"
                onClick={() => setDir(f.path)}
                className="flex h-9 w-full items-center gap-2 rounded-md px-2 text-left text-sm hover:bg-accent"
              >
                <FileIcon name={basename(f.path)} isDir />
                <span className="flex-1 truncate">{basename(f.path)}</span>
                <ChevronRight className="size-4 text-muted-foreground" />
              </button>
            ))
          )}
        </div>
      </div>
      <DialogFooter>
        <Button variant="outline" onClick={onCancel}>
          取消
        </Button>
        <Button
          disabled={busy || unchanged}
          onClick={async () => {
            setBusy(true)
            try {
              await onMove(join(dir, name))
            } catch {
              // reported by the mutation
            } finally {
              setBusy(false)
            }
          }}
        >
          移到這裡
        </Button>
      </DialogFooter>
    </div>
  )
}
