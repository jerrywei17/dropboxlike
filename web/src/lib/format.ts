const units = ['B', 'KB', 'MB', 'GB', 'TB', 'PB']

/** 1536 → "1.5 KB" (binary units, the way file managers show sizes). */
export function formatBytes(n: number | string): string {
  let v = Number(n)
  if (!Number.isFinite(v) || v < 0) return '—'
  let u = 0
  while (v >= 1024 && u < units.length - 1) {
    v /= 1024
    u++
  }
  const digits = u === 0 || v >= 100 ? 0 : v >= 10 ? 1 : 2
  return `${v.toFixed(digits)} ${units[u]}`
}

const dateTime = new Intl.DateTimeFormat('zh-Hant', { dateStyle: 'medium', timeStyle: 'short' })
const relative = new Intl.RelativeTimeFormat('zh-Hant', { numeric: 'auto' })

/** Absolute date and time from unix milliseconds; "—" for 0. */
export function formatDateTime(ms: number | string): string {
  const v = Number(ms)
  return v > 0 ? dateTime.format(v) : '—'
}

/** "3 分鐘前" for recent times, the date otherwise. */
export function formatRelative(ms: number | string, now = Date.now()): string {
  const v = Number(ms)
  if (!(v > 0)) return '—'
  const s = Math.round((v - now) / 1000)
  const abs = Math.abs(s)
  if (abs < 60) return relative.format(s, 'second')
  if (abs < 3600) return relative.format(Math.round(s / 60), 'minute')
  if (abs < 86400) return relative.format(Math.round(s / 3600), 'hour')
  if (abs < 86400 * 7) return relative.format(Math.round(s / 86400), 'day')
  return formatDateTime(v)
}

const collator = new Intl.Collator('zh-Hant', { numeric: true, sensitivity: 'base' })
export const compareNames = (a: string, b: string) => collator.compare(a, b)
