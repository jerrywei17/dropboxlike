import { useMutation, useQuery } from '@tanstack/react-query'
import { KeyRound, MonitorSmartphone } from 'lucide-react'
import { Link } from '@tanstack/react-router'
import { useState } from 'react'
import { toast } from 'sonner'
import { accountApi } from '@/api/account'
import type { Device } from '@/api/types'
import { signedOut } from '@/api/session'
import { ConfirmDialog } from '@/components/confirm-dialog'
import { EmptyState } from '@/components/empty-state'
import { PageHeader } from '@/components/page-header'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Skeleton } from '@/components/ui/skeleton'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { errorText, toastError } from '@/lib/errors'
import { formatDateTime, formatRelative } from '@/lib/format'
import { cn } from '@/lib/utils'
import { queryClient } from '@/queries/client'
import { qk } from '@/queries/keys'
import { devicesQuery } from '@/queries/queries'

import { platformIcon, platformLabel } from './platform'

/** Devices of the account; revoking one signs it out at once (design.md §9.1). */
export function DevicesPage() {
  const { data, isPending, error } = useQuery(devicesQuery())
  const [revoking, setRevoking] = useState<Device | null>(null)
  const revoke = useMutation({
    mutationFn: (d: Device) => accountApi.revokeDevice(d.deviceId),
    onSuccess: (_, d) => {
      if (d.current) signedOut('revoked')
      else toast.success(`已登出「${d.name}」`)
    },
    onError: (err) => toastError(err, '無法撤銷裝置'),
    onSettled: () => queryClient.invalidateQueries({ queryKey: qk.devices }),
  })
  const devices = [...(data ?? [])].sort(
    (a, b) => Number(a.revokedUnixMs !== '0') - Number(b.revokedUnixMs !== '0') || Number(b.lastSeenUnixMs) - Number(a.lastSeenUnixMs),
  )

  return (
    <>
      <PageHeader
        title="裝置"
        description="登入過這個帳號的電腦與瀏覽器。撤銷後該裝置會立即登出，無法再同步。"
        actions={
          <Button variant="outline" size="sm" asChild>
            <Link to="/device" search={{}}>
              <KeyRound /> 授權裝置
            </Link>
          </Button>
        }
      />
      {isPending ? (
        <Skeleton className="h-40 w-full" />
      ) : error ? (
        <EmptyState icon={MonitorSmartphone} tone="error" title="無法載入裝置" description={errorText(error)} />
      ) : (
        <Table>
          <TableHeader>
            <TableRow className="hover:bg-transparent">
              <TableHead>裝置</TableHead>
              <TableHead className="hidden w-44 md:table-cell">登入時間</TableHead>
              <TableHead className="w-36">最後活動</TableHead>
              <TableHead className="w-24">
                <span className="sr-only">操作</span>
              </TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {devices.map((d) => {
              const revoked = d.revokedUnixMs !== '0'
              const Icon = platformIcon[d.platform] ?? MonitorSmartphone
              return (
                <TableRow key={d.deviceId} className={cn('h-row', revoked && 'text-muted-foreground')}>
                  <TableCell className="max-w-0">
                    <div className="flex min-w-0 items-center gap-3">
                      <Icon className="size-5 shrink-0 text-muted-foreground" />
                      <div className="min-w-0">
                        <div className="flex items-center gap-2">
                          <span className="truncate font-medium">{d.name}</span>
                          {d.current && <Badge variant="success">這個瀏覽器</Badge>}
                          {revoked && <Badge variant="muted">已撤銷</Badge>}
                        </div>
                        <span className="text-xs text-muted-foreground">{platformLabel[d.platform] ?? d.platform}</span>
                      </div>
                    </div>
                  </TableCell>
                  <TableCell className="hidden text-muted-foreground md:table-cell">{formatDateTime(d.createdUnixMs)}</TableCell>
                  <TableCell className="text-muted-foreground">
                    {revoked ? formatRelative(d.revokedUnixMs) : formatRelative(d.lastSeenUnixMs)}
                  </TableCell>
                  <TableCell className="text-right">
                    {!revoked && (
                      <Button variant="outline" size="sm" onClick={() => setRevoking(d)}>
                        {d.current ? '登出' : '撤銷'}
                      </Button>
                    )}
                  </TableCell>
                </TableRow>
              )
            })}
          </TableBody>
        </Table>
      )}
      <ConfirmDialog
        open={!!revoking}
        onOpenChange={(o) => !o && setRevoking(null)}
        destructive
        title={revoking?.current ? '登出這個瀏覽器？' : `撤銷「${revoking?.name ?? ''}」？`}
        description={
          revoking?.current
            ? '需要重新登入才能再使用。'
            : '該裝置會立即登出並停止同步，本機的檔案不會被刪除。要再使用需重新登入（成為新的裝置）。'
        }
        confirmLabel={revoking?.current ? '登出' : '撤銷'}
        onConfirm={() => (revoking ? revoke.mutateAsync(revoking) : undefined)}
      />
    </>
  )
}
