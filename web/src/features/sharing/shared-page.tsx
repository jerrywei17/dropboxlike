import { useQuery } from '@tanstack/react-query'
import { Link } from '@tanstack/react-router'
import { FolderPlus, LogOut, MoreHorizontal, Unlink, Users } from 'lucide-react'
import { useState } from 'react'
import type { NamespaceInfo } from '@/api/types'
import { ConfirmDialog } from '@/components/confirm-dialog'
import { EmptyState } from '@/components/empty-state'
import { FileIcon } from '@/components/file-icon'
import { PageHeader } from '@/components/page-header'
import { Button } from '@/components/ui/button'
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import { Skeleton } from '@/components/ui/skeleton'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { errorText } from '@/lib/errors'
import { invitesQuery, namespacesQuery } from '@/queries/queries'
import { InviteList } from './invites'
import { MembersDialog } from './members-dialog'
import { useSharingMutations } from './mutations'
import { RoleBadge } from './role'

type Pending = { kind: 'unshare' | 'leave'; ns: NamespaceInfo } | null

export function SharedPage() {
  const { data, isPending, error } = useQuery(namespacesQuery())
  const shared = (data ?? []).filter((n) => n.kind === 'shared')
  const { data: invites } = useQuery(invitesQuery())
  const [members, setMembers] = useState<string | null>(null)
  const [pending, setPending] = useState<Pending>(null)

  return (
    <>
      <PageHeader title="共用資料夾" description="你擁有或被加入的共用資料夾。在「我的檔案」中對資料夾選「分享」即可建立。" />
      {invites && invites.length > 0 && <InviteList invites={invites} />}
      {isPending ? (
        <Skeleton className="h-40 w-full" />
      ) : error ? (
        <EmptyState icon={Users} tone="error" title="無法載入共用資料夾" description={errorText(error)} />
      ) : shared.length === 0 ? (
        <EmptyState icon={Users} title="還沒有共用資料夾" description="分享自己的資料夾，或請別人邀請你加入他的共用資料夾。" />
      ) : (
        <Table>
          <TableHeader>
            <TableRow className="hover:bg-transparent">
              <TableHead>名稱</TableHead>
              <TableHead className="hidden md:table-cell">擁有者</TableHead>
              <TableHead className="w-28">權限</TableHead>
              <TableHead className="w-12">
                <span className="sr-only">操作</span>
              </TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {shared.map((ns) => (
              <SharedRow key={ns.nsId} ns={ns} onMembers={() => setMembers(ns.nsId)} onConfirm={setPending} />
            ))}
          </TableBody>
        </Table>
      )}
      <MembersDialog nsId={members} onOpenChange={(o) => !o && setMembers(null)} />
      {pending && <ConfirmSharing pending={pending} onClose={() => setPending(null)} />}
    </>
  )
}

function SharedRow({ ns, onMembers, onConfirm }: { ns: NamespaceInfo; onMembers: () => void; onConfirm: (p: Pending) => void }) {
  const { mount } = useSharingMutations(ns.nsId)
  return (
    <TableRow className="h-row">
      <TableCell className="max-w-0">
        <div className="flex min-w-0 items-center gap-3">
          <FileIcon name={ns.name} isDir shared />
          <div className="min-w-0">
            {ns.mountPath ? (
              <Link to="/files/$" params={{ _splat: ns.mountPath.slice(1) }} className="block truncate font-medium hover:underline">
                {ns.name}
              </Link>
            ) : (
              <span className="block truncate font-medium">{ns.name}</span>
            )}
            <span className="block truncate text-xs text-muted-foreground">{ns.mountPath || '未加到我的檔案'}</span>
          </div>
        </div>
      </TableCell>
      <TableCell className="hidden truncate text-muted-foreground md:table-cell">{ns.ownerEmail}</TableCell>
      <TableCell>
        <RoleBadge role={ns.role} />
      </TableCell>
      <TableCell className="text-right">
        <DropdownMenu>
          <DropdownMenuTrigger asChild>
            <Button variant="ghost" size="icon-sm" aria-label={`「${ns.name}」的操作`}>
              <MoreHorizontal />
            </Button>
          </DropdownMenuTrigger>
          <DropdownMenuContent align="end" className="w-48">
            <DropdownMenuItem onSelect={onMembers}>
              <Users /> 成員
            </DropdownMenuItem>
            {!ns.mountPath && (
              <DropdownMenuItem onSelect={() => mount.mutate()}>
                <FolderPlus /> 加到我的檔案
              </DropdownMenuItem>
            )}
            <DropdownMenuSeparator />
            {ns.role === 'owner' ? (
              <DropdownMenuItem variant="destructive" onSelect={() => onConfirm({ kind: 'unshare', ns })}>
                <Unlink /> 取消分享
              </DropdownMenuItem>
            ) : (
              <DropdownMenuItem variant="destructive" onSelect={() => onConfirm({ kind: 'leave', ns })}>
                <LogOut /> 離開
              </DropdownMenuItem>
            )}
          </DropdownMenuContent>
        </DropdownMenu>
      </TableCell>
    </TableRow>
  )
}

function ConfirmSharing({ pending, onClose }: { pending: NonNullable<Pending>; onClose: () => void }) {
  const { unshare, removeMember } = useSharingMutations(pending.ns.nsId)
  const unsharing = pending.kind === 'unshare'
  return (
    <ConfirmDialog
      open
      onOpenChange={(o) => !o && onClose()}
      destructive
      title={unsharing ? `取消分享「${pending.ns.name}」？` : `離開「${pending.ns.name}」？`}
      description={
        unsharing
          ? '其他成員都會失去這個資料夾（他們裝置上改過的檔案會保留）。內容與回收站會搬回你的檔案中。'
          : '這個資料夾會從你的檔案與裝置中移除（裝置上改過的檔案會保留），其他成員不受影響。之後要擁有者重新邀請你才能再存取。'
      }
      confirmLabel={unsharing ? '取消分享' : '離開'}
      onConfirm={() => (unsharing ? unshare.mutateAsync() : removeMember.mutateAsync(''))}
    />
  )
}
