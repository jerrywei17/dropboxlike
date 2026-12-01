import { Link } from '@tanstack/react-router'
import { ArrowDown, ArrowUp } from 'lucide-react'
import { useMemo, useState } from 'react'
import type { FileEntry } from '@/api/types'
import { FileIcon } from '@/components/file-icon'
import { Skeleton } from '@/components/ui/skeleton'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { compareNames, formatBytes, formatRelative } from '@/lib/format'
import { basename } from '@/lib/paths'
import { cn } from '@/lib/utils'
import { isMount, type FileAction } from './file-actions'
import { FileRowMenu } from './file-row-menu'

type SortKey = 'name' | 'modified' | 'size'

function sorted(entries: FileEntry[], key: SortKey, asc: boolean): FileEntry[] {
  const dir = asc ? 1 : -1
  return [...entries].sort((a, b) => {
    if (a.isDir !== b.isDir) return a.isDir ? -1 : 1 // folders always first
    switch (key) {
      case 'size':
        return dir * (Number(a.size) - Number(b.size)) || compareNames(basename(a.path), basename(b.path))
      case 'modified':
        return dir * (Number(a.clientMtimeUnixMs) - Number(b.clientMtimeUnixMs))
      default:
        return dir * compareNames(basename(a.path), basename(b.path))
    }
  })
}

function SortHead({
  label,
  k,
  sort,
  onSort,
  className,
}: {
  label: string
  k: SortKey
  sort: [SortKey, boolean]
  onSort: (k: SortKey) => void
  className?: string
}) {
  const active = sort[0] === k
  return (
    <TableHead className={className} aria-sort={active ? (sort[1] ? 'ascending' : 'descending') : 'none'}>
      <button type="button" className="inline-flex items-center gap-1 hover:text-foreground" onClick={() => onSort(k)}>
        {label}
        {active && (sort[1] ? <ArrowUp className="size-3.5" /> : <ArrowDown className="size-3.5" />)}
      </button>
    </TableHead>
  )
}

export function FileTable({
  entries,
  toDisplay,
  readOnly,
  canShare,
  onAction,
}: {
  entries: FileEntry[]
  /** Display path (for links) of an entry path inside the namespace. */
  toDisplay: (path: string) => string
  readOnly: boolean
  canShare: boolean
  onAction: (a: FileAction) => void
}) {
  const [sort, setSort] = useState<[SortKey, boolean]>(['name', true])
  const rows = useMemo(() => sorted(entries, sort[0], sort[1]), [entries, sort])
  const onSort = (k: SortKey) => setSort(([cur, asc]) => (cur === k ? [k, !asc] : [k, true]))

  return (
    <Table>
      <TableHeader>
        <TableRow className="hover:bg-transparent">
          <SortHead label="名稱" k="name" sort={sort} onSort={onSort} />
          <SortHead label="修改時間" k="modified" sort={sort} onSort={onSort} className="hidden w-40 sm:table-cell" />
          <SortHead label="大小" k="size" sort={sort} onSort={onSort} className="hidden w-28 text-right md:table-cell" />
          <TableHead className="w-12">
            <span className="sr-only">操作</span>
          </TableHead>
        </TableRow>
      </TableHeader>
      <TableBody>
        {rows.map((e) => {
          const name = basename(e.path)
          const mount = isMount(e)
          return (
            <TableRow key={e.fileId} className="h-row">
              <TableCell className="max-w-0">
                <div className="flex min-w-0 items-center gap-3">
                  <FileIcon name={name} isDir={e.isDir} shared={mount} />
                  {e.isDir ? (
                    <Link
                      to="/files/$"
                      params={{ _splat: toDisplay(e.path).slice(1) }}
                      className="truncate font-medium hover:underline"
                    >
                      {name}
                    </Link>
                  ) : (
                    <button
                      type="button"
                      className="truncate text-left hover:underline"
                      onClick={() => onAction({ kind: 'download', entry: e })}
                      title="下載"
                    >
                      {name}
                    </button>
                  )}
                </div>
              </TableCell>
              <TableCell className="hidden text-muted-foreground sm:table-cell">
                {e.isDir ? '—' : formatRelative(e.clientMtimeUnixMs)}
              </TableCell>
              <TableCell className="hidden text-right text-muted-foreground tabular-nums md:table-cell">
                {e.isDir ? '—' : formatBytes(e.size)}
              </TableCell>
              <TableCell className="text-right">
                <FileRowMenu entry={e} readOnly={readOnly} canShare={canShare} onAction={onAction} />
              </TableCell>
            </TableRow>
          )
        })}
      </TableBody>
    </Table>
  )
}

export function FileTableSkeleton({ rows = 6 }: { rows?: number }) {
  return (
    <div className="space-y-2 pt-2" aria-busy="true" aria-label="載入中">
      {Array.from({ length: rows }, (_, i) => (
        <div key={i} className="flex h-row items-center gap-3 px-2">
          <Skeleton className="size-5 rounded" />
          <Skeleton className={cn('h-4', i % 3 === 0 ? 'w-1/3' : i % 3 === 1 ? 'w-1/2' : 'w-1/4')} />
        </div>
      ))}
    </div>
  )
}
