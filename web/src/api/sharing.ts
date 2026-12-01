import { rpc } from './client'
import type { Invite, Member, NamespaceInfo, Role } from './types'

export const sharingApi = {
  namespaces: () =>
    rpc<{ namespaces: NamespaceInfo[] }>('SharingService/ListNamespaces').then((r) => r.namespaces),
  share: (path: string) =>
    rpc<{ nsId: string; mountFileId: string; moved: number }>('SharingService/ShareFolder', { path }),
  members: (nsId: string) => rpc<{ members: Member[] }>('SharingService/ListMembers', { nsId }).then((r) => r.members),
  setMember: (nsId: string, email: string, role: Exclude<Role, 'owner'>) =>
    rpc<{ userId: string; added: boolean; mountPath: string; invited: boolean }>('SharingService/SetMember', {
      nsId,
      email,
      role,
    }),
  /** An empty email removes the caller (leave); an invited user's email withdraws the invitation. */
  removeMember: (nsId: string, email: string) => rpc<object>('SharingService/RemoveMember', { nsId, email }),
  mount: (nsId: string, path = '') => rpc<{ fileId: string; path: string }>('SharingService/Mount', { nsId, path }),
  invites: () => rpc<{ invites: Invite[] }>('SharingService/ListInvites').then((r) => r.invites),
  acceptInvite: (nsId: string, path = '') =>
    rpc<{ fileId: string; path: string }>('SharingService/AcceptInvite', { nsId, path }),
  declineInvite: (nsId: string) => rpc<object>('SharingService/DeclineInvite', { nsId }),
  unshare: (nsId: string) =>
    rpc<{ path: string; fileId: string; moved: number; membersRemoved: number }>('SharingService/Unshare', { nsId }),
}
