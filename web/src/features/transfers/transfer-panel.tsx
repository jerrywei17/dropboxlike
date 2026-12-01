import { CircleAlert, CircleCheck, Download, Upload, X } from 'lucide-react'
import { useState } from 'react'
import { Button } from '@/components/ui/button'
import { Progress } from '@/components/ui/progress'
import { formatBytes } from '@/lib/format'
import { cn } from '@/lib/utils'
import { ACTIVE, cancelTransfer, clearFinished, useTransfers, type TransferItem } from '@/transfer/store'

const statusText: Record<TransferItem['status'], string> = {
  queued: '等待中',
  hashing: '計算中',
  uploading: '上傳中',
  committing: '提交中',
  downloading: '下載中',
  done: '完成',
  unchanged: '內容相同，略過',
  conflict: '衝突',
  error: '失敗',
  cancelled: '已取消',
}

function Row({ item }: { item: TransferItem }) {
  const active = ACTIVE.includes(item.status)
  const failed = item.status === 'error' || item.status === 'conflict'
  const Icon = failed ? CircleAlert : !active ? CircleCheck : item.kind === 'upload' ? Upload : Download
  return (
    <li className="flex items-center gap-3 px-4 py-2.5">
      <Icon className={cn('size-4 shrink-0', failed ? 'text-destructive' : active ? 'text-primary' : 'text-success')} />
      <div className="min-w-0 flex-1 space-y-1">
        <p className="truncate text-sm" title={item.name}>
          {item.name}
        </p>
        {active ? (
          <Progress value={item.progress * 100} className="h-1" />
        ) : (
          <p className={cn('truncate text-xs', failed ? 'text-destructive' : 'text-muted-foreground')} title={item.error}>
            {item.error ?? `${statusText[item.status]} · ${formatBytes(item.size)}`}
          </p>
        )}
      </div>
      {active && (
        <Button variant="ghost" size="icon-xs" onClick={() => cancelTransfer(item.id)} aria-label="取消">
          <X />
        </Button>
      )}
    </li>
  )
}

/** Floating list of uploads and downloads; hidden while there are none. */
export function TransferPanel() {
  const items = useTransfers()
  const [collapsed, setCollapsed] = useState(false)
  if (items.length === 0) return null
  const active = items.filter((i) => ACTIVE.includes(i.status))
  const current = active.find((i) => i.status !== 'queued')
  const title = active.length > 0 ? `${statusText[current?.status ?? 'queued']} ${active.length} 個項目` : '傳輸完成'

  return (
    <section
      aria-label="傳輸"
      className="fixed right-4 bottom-4 z-30 w-[min(24rem,calc(100vw-2rem))] overflow-hidden rounded-xl border bg-popover text-popover-foreground shadow-elevation-3"
    >
      <header className="flex items-center gap-2 border-b px-4 py-2.5">
        <button type="button" className="flex-1 text-left text-sm font-medium" onClick={() => setCollapsed((c) => !c)}>
          {title}
        </button>
        {active.length === 0 && (
          <Button variant="ghost" size="icon-xs" onClick={clearFinished} aria-label="關閉">
            <X />
          </Button>
        )}
      </header>
      {!collapsed && (
        <ul className="max-h-72 divide-y overflow-y-auto">
          {[...items].reverse().map((i) => (
            <Row key={i.id} item={i} />
          ))}
        </ul>
      )}
    </section>
  )
}
