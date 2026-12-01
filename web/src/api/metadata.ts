import { rpc, rpcStream } from './client'
import type {
  CommitFileRequest,
  CommitFileResponse,
  CreateFolderResponse,
  DeleteFileResponse,
  DeletedEntry,
  FileEntry,
  ListRevisionsResponse,
  MoveFileResponse,
  RestoreRevisionResponse,
} from './types'

export const metadataApi = {
  latestCursor: (nsId: string) =>
    rpc<{ cursor: string }>('MetadataService/GetLatestCursor', { nsId }).then((r) => r.cursor),
  listFolder: (nsId: string, path: string, recursive = false) =>
    rpcStream<FileEntry>('MetadataService/ListFolder', { nsId, path, recursive }),
  commitFile: (req: CommitFileRequest, signal?: AbortSignal) =>
    rpc<CommitFileResponse>('MetadataService/CommitFile', req, { signal }),
  createFolder: (nsId: string, path: string) =>
    rpc<CreateFolderResponse>('MetadataService/CreateFolder', { nsId, path }),
  move: (nsId: string, fileId: string, parentRev: string, newPath: string) =>
    rpc<MoveFileResponse>('MetadataService/MoveFile', { nsId, fileId, parentRev, newPath }),
  /** cursor: for folders, the journal position the caller has seen (design.md §6.4). */
  delete: (nsId: string, fileId: string, parentRev: string, cursor?: string) =>
    rpc<DeleteFileResponse>('MetadataService/DeleteFile', { nsId, fileId, parentRev, cursor }),
  revisions: (nsId: string, fileId: string) =>
    rpc<ListRevisionsResponse>('MetadataService/ListRevisions', { nsId, fileId }),
  restore: (req: { nsId: string; fileId: string; rev?: string; parentRev: string; path?: string }) =>
    rpc<RestoreRevisionResponse>('MetadataService/RestoreRevision', req),
  listDeleted: (nsId: string, path = '/') =>
    rpc<{ entries: DeletedEntry[] }>('MetadataService/ListDeleted', { nsId, path }).then((r) => r.entries),
}
