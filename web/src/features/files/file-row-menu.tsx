import { Download, FolderInput, History, MoreHorizontal, Pencil, Share2, Trash2, Users } from 'lucide-react'
import type { FileEntry } from '@/api/types'
import { Button } from '@/components/ui/button'
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import { basename } from '@/lib/paths'
import { isMount, type FileAction } from './file-actions'

export function FileRowMenu({
  entry,
  readOnly,
  canShare,
  onAction,
}: {
  entry: FileEntry
  readOnly: boolean
  /** Sharing only works for plain folders of the root namespace. */
  canShare: boolean
  onAction: (a: FileAction) => void
}) {
  const mount = isMount(entry)
  const act = (kind: FileAction['kind']) => () => onAction({ kind, entry } as FileAction)
  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <Button variant="ghost" size="icon-sm" aria-label={`「${basename(entry.path)}」的操作`}>
          <MoreHorizontal />
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end" className="w-48">
        {!entry.isDir && (
          <DropdownMenuItem onSelect={act('download')}>
            <Download /> 下載
          </DropdownMenuItem>
        )}
        {!entry.isDir && (
          <DropdownMenuItem onSelect={act('history')}>
            <History /> 版本紀錄
          </DropdownMenuItem>
        )}
        {mount && (
          <DropdownMenuItem onSelect={act('members')}>
            <Users /> 成員
          </DropdownMenuItem>
        )}
        {canShare && entry.isDir && !mount && (
          <DropdownMenuItem onSelect={act('share')}>
            <Share2 /> 分享
          </DropdownMenuItem>
        )}
        {!readOnly && (
          <>
            <DropdownMenuSeparator />
            <DropdownMenuItem onSelect={act('rename')}>
              <Pencil /> 重新命名
            </DropdownMenuItem>
            <DropdownMenuItem onSelect={act('move')}>
              <FolderInput /> 移動到…
            </DropdownMenuItem>
            <DropdownMenuSeparator />
            <DropdownMenuItem variant="destructive" onSelect={act('delete')}>
              <Trash2 /> {mount ? '從我的檔案移除' : '刪除'}
            </DropdownMenuItem>
          </>
        )}
      </DropdownMenuContent>
    </DropdownMenu>
  )
}
