import { Check, MailOpen, X } from 'lucide-react'
import type { Invite } from '@/api/types'
import { FileIcon } from '@/components/file-icon'
import { Button } from '@/components/ui/button'
import { formatRelative } from '@/lib/format'
import { useSharingMutations } from './mutations'
import { RoleBadge } from './role'

/**
 * Invitations waiting for an answer (design.md §8.1). Accepting mounts the
 * folder in the user's files; until then the owner's content is not
 * reachable and nothing reaches the user's devices.
 */
export function InviteList({ invites }: { invites: Invite[] }) {
  return (
    <section aria-labelledby="invites-title" className="mb-6 rounded-lg border bg-card">
      <h2 id="invites-title" className="flex items-center gap-2 border-b px-4 py-3 text-sm font-medium">
        <MailOpen className="size-4 text-muted-foreground" />
        待處理的邀請
      </h2>
      <ul className="divide-y">
        {invites.map((i) => (
          <InviteRow key={i.nsId} invite={i} />
        ))}
      </ul>
    </section>
  )
}

function InviteRow({ invite }: { invite: Invite }) {
  const { acceptInvite, declineInvite } = useSharingMutations(invite.nsId)
  const busy = acceptInvite.isPending || declineInvite.isPending
  return (
    <li className="flex flex-wrap items-center gap-3 px-4 py-3">
      <FileIcon name={invite.name} isDir shared />
      <div className="min-w-0 flex-1">
        <p className="truncate font-medium">{invite.name}</p>
        <p className="truncate text-xs text-muted-foreground">
          {invite.ownerEmail} 邀請你 · {formatRelative(invite.createdUnixMs)}
        </p>
      </div>
      <RoleBadge role={invite.role} />
      <div className="flex gap-2">
        <Button size="sm" variant="outline" disabled={busy} onClick={() => declineInvite.mutate()}>
          <X /> 拒絕
        </Button>
        <Button size="sm" disabled={busy} onClick={() => acceptInvite.mutate()}>
          <Check /> 接受
        </Button>
      </div>
    </li>
  )
}
