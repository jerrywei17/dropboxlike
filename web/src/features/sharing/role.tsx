import type { Role } from '@/api/types'
import { Badge } from '@/components/ui/badge'

export const roleLabel: Record<Role, string> = { owner: '擁有者', editor: '可編輯', viewer: '僅檢視' }

export function RoleBadge({ role }: { role: Role }) {
  return <Badge variant={role === 'owner' ? 'secondary' : role === 'editor' ? 'outline' : 'muted'}>{roleLabel[role]}</Badge>
}
