import { rpc } from './client'
import type { Member, NamespaceInfo, Role } from './types'

export const sharingApi = {
  namespaces: () =>
    rpc<{ namespaces: NamespaceInfo[] }>('SharingService/ListNamespaces').then((r) => r.namespaces),
  share: (path: string) =>
    rpc<{ nsId: string; mountFileId: string; moved: number }>('SharingService/ShareFolder', { path }),
  members: (nsId: string) => rpc<{ members: Member[] }>('SharingService/ListMembers', { nsId }).then((r) => r.members),
  setMember: (nsId: string, email: string, role: Exclude<Role, 'owner'>) =>
    rpc<{ userId: string; added: boolean; mountPath: string }>('SharingService/SetMember', { nsId, email, role }),
  /** An empty email removes the caller (leave). */
  removeMember: (nsId: string, email: string) => rpc<object>('SharingService/RemoveMember', { nsId, email }),
  mount: (nsId: string, path = '') => rpc<{ fileId: string; path: string }>('SharingService/Mount', { nsId, path }),
  unshare: (nsId: string) =>
    rpc<{ path: string; fileId: string; moved: number; membersRemoved: number }>('SharingService/Unshare', { nsId }),
}
