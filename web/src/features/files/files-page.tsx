import { useQuery } from '@tanstack/react-query'
import { useParams } from '@tanstack/react-router'
import { Eye, FolderOpen, FolderX } from 'lucide-react'
import { useState } from 'react'
import { toast } from 'sonner'
import { ApiError, Code } from '@/api/client'
import { useSession } from '@/api/use-session'
import { ConfirmDialog } from '@/components/confirm-dialog'
import { EmptyState } from '@/components/empty-state'
import { Badge } from '@/components/ui/badge'
import { MembersDialog, RoleBadge } from '@/features/sharing'
import { errorText } from '@/lib/errors'
import { basename, join, parent, toDisplay } from '@/lib/paths'
import { useLiveStatus } from '@/notify/live-updates'
import { folderQuery } from '@/queries/queries'
import { MAX_BROWSER_DOWNLOAD } from '@/transfer/download'
import { enqueueDownload, enqueueUploads, type PickedFile } from '@/transfer/store'
import { Dropzone } from './dropzone'
import type { FileAction } from './file-actions'
import { FileBreadcrumbs } from './file-breadcrumbs'
import { FileTable, FileTableSkeleton } from './file-table'
import { HistorySheet } from './history-sheet'
import { MoveDialog } from './move-dialog'
import { useCreateFolder, useDelete, useMove, useShareFolder } from './mutations'
import { NameDialog } from '@/components/name-dialog'
import { UploadMenu } from './upload-menu'
import { useFileLocation, type FileLocation } from './use-location'

export function FilesPage() {
  const { _splat = '' } = useParams({ from: '/_app/files/$' })
  let loc: FileLocation | undefined
  let badPath: string | undefined
  try {
    loc = useFileLocation(_splat)
  } catch (err) {
    badPath = errorText(err)
  }
  if (badPath) return <EmptyState icon={FolderX} tone="error" title="無效的路徑" description={badPath} />
  if (!loc) return <FileTableSkeleton />
  return <Folder loc={loc} />
}

function Folder({ loc }: { loc: FileLocation }) {
  const { rootNsId } = useSession()
  const live = useLiveStatus()
  const { data, isPending, error } = useQuery({ ...folderQuery(loc.nsId, loc.path), refetchInterval: live ? false : 60_000 })
  const [action, setAction] = useState<FileAction | null>(null)
  const [newFolder, setNewFolder] = useState(false)
  const [membersNs, setMembersNs] = useState<string | null>(null)
  const createFolder = useCreateFolder(loc.nsId)
  const move = useMove(loc.nsId)
  const del = useDelete(loc.nsId)
  const share = useShareFolder()

  const inRoot = loc.nsId === rootNsId
  const close = () => setAction(null)
  const upload = (files: PickedFile[]) => {
    enqueueUploads({ nsId: loc.nsId, path: loc.path }, files)
    toast.info(`開始上傳 ${files.length} 個檔案`)
  }

  function onAction(a: FileAction) {
    switch (a.kind) {
      case 'download':
        if (Number(a.entry.size) > MAX_BROWSER_DOWNLOAD) toast.error('檔案超過 2 GB，請使用桌面客戶端下載')
        else enqueueDownload(loc.nsId, a.entry, basename(a.entry.path))
        return
      case 'members':
        setMembersNs(a.entry.mountNsId)
        return
      default:
        setAction(a)
    }
  }

  const notFound = error instanceof ApiError && error.code === Code.NotFound
  return (
    <Dropzone disabled={loc.readOnly || !!error} onFiles={upload} className="min-h-[60vh]">
      <div className="flex flex-wrap items-center justify-between gap-3 pb-4">
        <div className="min-w-0 space-y-1">
          <FileBreadcrumbs displayPath={loc.displayPath} />
          {loc.mount && (
            <div className="flex items-center gap-2 text-xs text-muted-foreground">
              <span>{loc.mount.ownerEmail} 的共用資料夾</span>
              <RoleBadge role={loc.mount.role} />
            </div>
          )}
        </div>
        <div className="flex items-center gap-2">
          {loc.readOnly ? (
            <Badge variant="muted">
              <Eye /> 僅檢視
            </Badge>
          ) : (
            !error && <UploadMenu onFiles={upload} onNewFolder={() => setNewFolder(true)} />
          )}
        </div>
      </div>

      {isPending ? (
        <FileTableSkeleton />
      ) : error ? (
        <EmptyState
          icon={FolderX}
          tone="error"
          title={notFound ? '找不到這個資料夾' : '無法載入資料夾'}
          description={notFound ? '它可能已被移動或刪除。' : errorText(error)}
        />
      ) : data.entries.length === 0 ? (
        <EmptyState
          icon={FolderOpen}
          title="這個資料夾是空的"
          description={loc.readOnly ? undefined : '把檔案或資料夾拖放到這裡，或使用「上傳」。'}
        />
      ) : (
        <FileTable
          entries={data.entries}
          toDisplay={(p) => toDisplay(loc, p)}
          readOnly={loc.readOnly}
          canShare={inRoot}
          onAction={onAction}
        />
      )}

      <NameDialog
        open={newFolder}
        onOpenChange={setNewFolder}
        title="新資料夾"
        submitLabel="建立"
        onSubmit={(name) => createFolder.mutateAsync(join(loc.path, name))}
      />
      <NameDialog
        open={action?.kind === 'rename'}
        onOpenChange={(o) => !o && close()}
        title="重新命名"
        initial={action?.kind === 'rename' ? basename(action.entry.path) : ''}
        submitLabel="重新命名"
        onSubmit={(name) =>
          action?.kind === 'rename'
            ? move.mutateAsync({ entry: action.entry, newPath: join(parent(action.entry.path), name) })
            : Promise.resolve()
        }
      />
      <MoveDialog
        entry={action?.kind === 'move' ? action.entry : null}
        nsId={loc.nsId}
        rootLabel={loc.mount?.name ?? '我的檔案'}
        onOpenChange={(o) => !o && close()}
        onMove={(entry, newPath) => move.mutateAsync({ entry, newPath })}
      />
      <HistorySheet
        entry={action?.kind === 'history' ? action.entry : null}
        nsId={loc.nsId}
        readOnly={loc.readOnly}
        onOpenChange={(o) => !o && close()}
      />
      {action?.kind === 'delete' && data && (
        <ConfirmDialog
          open
          onOpenChange={(o) => !o && close()}
          destructive
          title={action.entry.mountNsId !== '0' ? `從我的檔案移除「${basename(action.entry.path)}」？` : `刪除「${basename(action.entry.path)}」？`}
          description={
            action.entry.mountNsId !== '0'
              ? '只移除你這邊的共用資料夾，內容與其他成員不受影響；之後可在「共用資料夾」重新加入。'
              : action.entry.isDir
                ? '資料夾與其中所有項目會移到回收站，30 天內可以還原。'
                : '檔案會移到回收站，30 天內可以還原。'
          }
          confirmLabel={action.entry.mountNsId !== '0' ? '移除' : '刪除'}
          onConfirm={() => del.mutateAsync({ entry: action.entry, cursor: data.cursor })}
        />
      )}
      {action?.kind === 'share' && (
        <ConfirmDialog
          open
          onOpenChange={(o) => !o && close()}
          title={`分享「${basename(action.entry.path)}」？`}
          description="資料夾會變成共用資料夾，接著可以加入成員。你的裝置不需要重新上傳任何檔案。"
          confirmLabel="分享"
          onConfirm={async () => {
            const r = await share.mutateAsync(action.entry.path)
            setMembersNs(r.nsId)
          }}
        />
      )}
      <MembersDialog nsId={membersNs} onOpenChange={(o) => !o && setMembersNs(null)} />
    </Dropzone>
  )
}
