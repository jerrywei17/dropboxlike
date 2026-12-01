import { useQuery } from '@tanstack/react-query'
import { UserMinus } from 'lucide-react'
import { useState, type FormEvent } from 'react'
import type { Role } from '@/api/types'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Skeleton } from '@/components/ui/skeleton'
import { membersQuery, namespacesQuery } from '@/queries/queries'
import { useSharingMutations } from './mutations'
import { roleLabel, RoleBadge } from './role'

type MemberRole = Exclude<Role, 'owner'>

function RoleSelect({ value, onChange, disabled }: { value: MemberRole; onChange: (r: MemberRole) => void; disabled?: boolean }) {
  return (
    <Select value={value} onValueChange={(v) => onChange(v as MemberRole)} disabled={disabled}>
      <SelectTrigger className="w-28" size="sm" aria-label="權限">
        <SelectValue />
      </SelectTrigger>
      <SelectContent>
        <SelectItem value="editor">{roleLabel.editor}</SelectItem>
        <SelectItem value="viewer">{roleLabel.viewer}</SelectItem>
      </SelectContent>
    </Select>
  )
}

/**
 * Members of a shared folder. The owner invites people by email (the
 * folder reaches them once they accept, design.md §8.1), changes roles and
 * removes members or withdraws invitations; everyone else sees the list.
 */
export function MembersDialog({ nsId, onOpenChange }: { nsId: string | null; onOpenChange: (o: boolean) => void }) {
  return (
    <Dialog open={!!nsId} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-lg">{nsId && <Members nsId={nsId} />}</DialogContent>
    </Dialog>
  )
}

function Members({ nsId }: { nsId: string }) {
  const { data: namespaces } = useQuery(namespacesQuery())
  const ns = namespaces?.find((n) => n.nsId === nsId)
  const { data: members, isPending } = useQuery(membersQuery(nsId))
  const m = useSharingMutations(nsId)
  const isOwner = ns?.role === 'owner'
  const [email, setEmail] = useState('')
  const [role, setRole] = useState<MemberRole>('editor')

  async function add(e: FormEvent) {
    e.preventDefault()
    await m.setMember.mutateAsync({ email: email.trim(), role }).then(
      () => setEmail(''),
      () => undefined,
    )
  }

  return (
    <div className="grid gap-4">
      <DialogHeader>
        <DialogTitle>「{ns?.name ?? '共用資料夾'}」的成員</DialogTitle>
        <DialogDescription>
          {isOwner ? '被邀請的人接受後，才會在自己的檔案中看到這個資料夾。' : `擁有者：${ns?.ownerEmail ?? ''}`}
        </DialogDescription>
      </DialogHeader>
      {isOwner && (
        <form onSubmit={add} className="flex gap-2">
          <Input
            type="email"
            required
            placeholder="成員的 Email"
            value={email}
            onChange={(e) => setEmail(e.target.value)}
            aria-label="成員的 Email"
          />
          <RoleSelect value={role} onChange={setRole} />
          <Button type="submit" disabled={m.setMember.isPending || !email.trim()}>
            邀請
          </Button>
        </form>
      )}
      <ul className="max-h-80 divide-y overflow-y-auto rounded-lg border">
        {isPending
          ? [0, 1].map((i) => (
              <li key={i} className="p-3">
                <Skeleton className="h-5 w-2/3" />
              </li>
            ))
          : members?.map((mem) => (
              <li key={mem.userId} className="flex items-center gap-2 px-3 py-2">
                <span className="min-w-0 flex-1 truncate text-sm">{mem.email}</span>
                {mem.pending && <Badge variant="warning">邀請中</Badge>}
                {isOwner && mem.role !== 'owner' ? (
                  <>
                    <RoleSelect
                      value={mem.role as MemberRole}
                      disabled={m.setMember.isPending}
                      onChange={(r) => m.setMember.mutate({ email: mem.email, role: r })}
                    />
                    <Button
                      variant="ghost"
                      size="icon-sm"
                      aria-label={mem.pending ? `撤回給 ${mem.email} 的邀請` : `移除 ${mem.email}`}
                      disabled={m.removeMember.isPending}
                      onClick={() => m.removeMember.mutate(mem.email)}
                    >
                      <UserMinus />
                    </Button>
                  </>
                ) : (
                  <RoleBadge role={mem.role} />
                )}
              </li>
            ))}
      </ul>
    </div>
  )
}
