import { useQuery } from '@tanstack/react-query'
import { UserRound } from 'lucide-react'
import { EmptyState } from '@/components/empty-state'
import { PageHeader } from '@/components/page-header'
import { QuotaMeter } from '@/components/quota-meter'
import { type Theme, useTheme } from '@/components/theme'
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Skeleton } from '@/components/ui/skeleton'
import { errorText } from '@/lib/errors'
import { formatDateTime } from '@/lib/format'
import { accountQuery } from '@/queries/queries'

export function AccountPage() {
  const { data, isPending, error } = useQuery(accountQuery())
  const { theme, setTheme } = useTheme()
  if (isPending) return <Skeleton className="h-64 w-full" />
  if (error) return <EmptyState icon={UserRound} tone="error" title="無法載入帳號" description={errorText(error)} />
  return (
    <>
      <PageHeader title="帳號" />
      <div className="grid gap-4 lg:grid-cols-2">
        <Card>
          <CardHeader>
            <CardTitle>基本資料</CardTitle>
          </CardHeader>
          <CardContent>
            <dl className="grid grid-cols-[auto_1fr] gap-x-6 gap-y-3 text-sm">
              <dt className="text-muted-foreground">Email</dt>
              <dd className="truncate">{data.email}</dd>
              <dt className="text-muted-foreground">建立時間</dt>
              <dd>{formatDateTime(data.createdUnixMs)}</dd>
            </dl>
          </CardContent>
        </Card>
        <Card>
          <CardHeader>
            <CardTitle>儲存空間</CardTitle>
            <CardDescription>計算你擁有的檔案（含你分享出去的資料夾）的目前版本；歷史版本與回收站不計入。</CardDescription>
          </CardHeader>
          <CardContent>
            <QuotaMeter used={Number(data.usedBytes)} quota={Number(data.quotaBytes)} />
          </CardContent>
        </Card>
        <Card>
          <CardHeader>
            <CardTitle>外觀</CardTitle>
          </CardHeader>
          <CardContent>
            <Select value={theme} onValueChange={(v) => setTheme(v as Theme)}>
              <SelectTrigger className="w-40" aria-label="主題">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="system">跟隨系統</SelectItem>
                <SelectItem value="light">淺色</SelectItem>
                <SelectItem value="dark">深色</SelectItem>
              </SelectContent>
            </Select>
          </CardContent>
        </Card>
      </div>
    </>
  )
}
