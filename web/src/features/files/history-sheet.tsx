import { useQuery } from '@tanstack/react-query'
import { History, RotateCcw } from 'lucide-react'
import type { FileEntry, Revision } from '@/api/types'
import { EmptyState } from '@/components/empty-state'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Sheet, SheetContent, SheetDescription, SheetHeader, SheetTitle } from '@/components/ui/sheet'
import { Skeleton } from '@/components/ui/skeleton'
import { errorText } from '@/lib/errors'
import { formatBytes, formatDateTime } from '@/lib/format'
import { basename } from '@/lib/paths'
import { revisionsQuery } from '@/queries/queries'
import { useRestoreRevision } from './mutations'

const opLabel: Record<string, string> = {
  add: '建立',
  modify: '修改',
  move: '移動或改名',
  restore: '還原',
  '': '分享前的版本',
}

/** Versions of a file, newest first; any older one can be restored (design.md §6.7). */
export function HistorySheet({
  entry,
  nsId,
  readOnly,
  onOpenChange,
}: {
  entry: FileEntry | null
  nsId: string
  readOnly: boolean
  onOpenChange: (o: boolean) => void
}) {
  return (
    <Sheet open={!!entry} onOpenChange={onOpenChange}>
      <SheetContent className="w-full gap-0 sm:max-w-md">
        <SheetHeader className="border-b">
          <SheetTitle className="truncate">{entry ? basename(entry.path) : ''}</SheetTitle>
          <SheetDescription>版本紀錄。被取代的版本保留 30 天。</SheetDescription>
        </SheetHeader>
        {entry && <HistoryList entry={entry} nsId={nsId} readOnly={readOnly} />}
      </SheetContent>
    </Sheet>
  )
}

function HistoryList({ entry, nsId, readOnly }: { entry: FileEntry; nsId: string; readOnly: boolean }) {
  const { data, isPending, error } = useQuery(revisionsQuery(nsId, entry.fileId))
  const restore = useRestoreRevision(nsId)

  if (isPending) {
    return (
      <div className="space-y-4 p-4">
        {[0, 1, 2].map((i) => (
          <Skeleton key={i} className="h-14 w-full" />
        ))}
      </div>
    )
  }
  if (error) return <EmptyState icon={History} tone="error" title="無法載入版本紀錄" description={errorText(error)} />

  return (
    <ol className="flex-1 divide-y overflow-y-auto">
      {data.revisions.map((r: Revision) => {
        const latest = r.rev === data.latestRev
        return (
          <li key={r.rev} className="flex items-center gap-3 px-4 py-3">
            <div className="min-w-0 flex-1 space-y-0.5">
              <div className="flex items-center gap-2 text-sm font-medium">
                {formatDateTime(r.createdUnixMs)}
                {latest && <Badge variant="success">目前版本</Badge>}
              </div>
              <p className="truncate text-xs text-muted-foreground">
                {opLabel[r.op] ?? r.op} · {formatBytes(r.size)}
                {r.deviceName && ` · ${r.deviceName}`}
              </p>
            </div>
            {!latest && !readOnly && (
              <Button
                variant="outline"
                size="sm"
                disabled={restore.isPending}
                onClick={() => restore.mutate({ fileId: entry.fileId, rev: r.rev, latestRev: data.latestRev })}
              >
                <RotateCcw /> 還原
              </Button>
            )}
          </li>
        )
      })}
    </ol>
  )
}
