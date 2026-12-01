import { formatBytes } from '@/lib/format'
import { cn } from '@/lib/utils'

/** Used / quota bar; turns warning at 80 % and danger at 95 %. */
export function QuotaMeter({ used, quota, className }: { used: number; quota: number; className?: string }) {
  const ratio = quota > 0 ? Math.min(used / quota, 1) : 0
  const tone = ratio >= 0.95 ? 'bg-quota-danger' : ratio >= 0.8 ? 'bg-quota-warning' : 'bg-quota-fill'
  return (
    <div className={cn('space-y-1.5', className)}>
      <div
        className="h-1.5 overflow-hidden rounded-full bg-quota-track"
        role="meter"
        aria-valuemin={0}
        aria-valuemax={quota}
        aria-valuenow={used}
        aria-label="已使用空間"
      >
        <div className={cn('h-full rounded-full transition-[width] duration-500', tone)} style={{ width: `${ratio * 100}%` }} />
      </div>
      <p className="text-xs text-muted-foreground">
        已使用 {formatBytes(used)}，共 {formatBytes(quota)}
      </p>
    </div>
  )
}
