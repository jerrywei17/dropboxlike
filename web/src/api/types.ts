// protojson shapes of the gRPC messages the web client uses (proto/dbx/v1).
// protojson writes int64 as strings and bytes as standard base64; requests
// accept either strings or numbers for int64. Ids stay strings; sizes and
// times are converted with Number() where they are displayed.

export type Int64 = string
export type Bytes = string

export interface BlockRef {
  hash: Bytes
  size: Int64
}

export interface BlockTransfer {
  hash: Bytes
  method: string
  url: string
  headers: Record<string, string>
}

export interface FileEntry {
  fileId: string
  path: string
  isDir: boolean
  rev: Int64
  size: Int64
  blocks: BlockRef[]
  contentHash: Bytes
  clientMtimeUnixMs: Int64
  /** Non-zero on a mount point: the namespace mounted there. */
  mountNsId: Int64
}

export type CommitStatus = 'OK' | 'NEED_BLOCKS' | 'CONFLICT' | 'QUOTA_EXCEEDED'

export interface CommitFileRequest {
  nsId: Int64
  path: string
  fileId?: string
  parentRev?: Int64
  size: number
  blocks: { hash: Bytes; size: number }[]
  clientMtimeUnixMs: number
}

export interface CommitFileResponse {
  status: CommitStatus
  rev: Int64
  fileId: string
  need: BlockTransfer[]
  latestRev: Int64
}

export interface CreateFolderResponse {
  fileId: string
  rev: Int64
  created: boolean
}

export interface MoveFileResponse {
  status: 'OK' | 'CONFLICT'
  rev: Int64
  latestRev: Int64
}

export interface DeleteFileResponse {
  status: 'OK' | 'CONFLICT'
  seq: Int64
  latestRev: Int64
}

export interface Revision {
  rev: Int64
  op: string
  size: Int64
  contentHash: Bytes
  clientMtimeUnixMs: Int64
  createdUnixMs: Int64
  deviceName: string
}

export interface ListRevisionsResponse {
  fileId: string
  path: string
  deleted: boolean
  latestRev: Int64
  revisions: Revision[]
}

export interface RestoreRevisionResponse {
  status: 'OK' | 'CONFLICT' | 'QUOTA_EXCEEDED'
  rev: Int64
  path: string
  restored: number
  latestRev: Int64
}

export interface DeletedEntry {
  fileId: string
  path: string
  isDir: boolean
  size: Int64
  latestRev: Int64
  deletedUnixMs: Int64
  entries: number
}

export type Role = 'owner' | 'editor' | 'viewer'

export interface NamespaceInfo {
  nsId: Int64
  kind: 'root' | 'shared'
  name: string
  role: Role
  ownerUserId: Int64
  ownerEmail: string
  /** Empty when not mounted (and for the root namespace). */
  mountPath: string
  mountFileId: string
}

export interface Invite {
  nsId: Int64
  name: string
  role: Exclude<Role, 'owner'>
  ownerEmail: string
  createdUnixMs: Int64
}

/** A device asking for access with the Device Authorization Grant. */
export interface DeviceAuthInfo {
  deviceName: string
  platform: string
  createdUnixMs: Int64
  expiresUnixMs: Int64
}

export interface Member {
  userId: Int64
  email: string
  role: Role
  /** Invited, has not accepted yet: no access. */
  pending: boolean
}

export interface Account {
  userId: Int64
  email: string
  rootNsId: Int64
  quotaBytes: Int64
  usedBytes: Int64
  createdUnixMs: Int64
}

export interface Device {
  deviceId: string
  name: string
  platform: string
  createdUnixMs: Int64
  lastSeenUnixMs: Int64
  /** "0" when not revoked. */
  revokedUnixMs: Int64
  current: boolean
}
