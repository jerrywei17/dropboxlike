import { FilePlus, FolderPlus, FolderUp, Upload } from 'lucide-react'
import { useRef } from 'react'
import { Button } from '@/components/ui/button'
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import type { PickedFile } from '@/transfer/store'
import { filesFromInput } from './pick-files'

// React does not type the non-standard folder-picker attribute.
const folderInputProps = { webkitdirectory: '', directory: '' } as Record<string, string>

export function UploadMenu({ onFiles, onNewFolder }: { onFiles: (f: PickedFile[]) => void; onNewFolder: () => void }) {
  const fileInput = useRef<HTMLInputElement>(null)
  const folderInput = useRef<HTMLInputElement>(null)
  const pick = (e: React.ChangeEvent<HTMLInputElement>) => {
    const files = filesFromInput(e.target.files)
    e.target.value = ''
    if (files.length > 0) onFiles(files)
  }
  return (
    <>
      <input ref={fileInput} type="file" multiple hidden onChange={pick} />
      <input ref={folderInput} type="file" multiple hidden onChange={pick} {...folderInputProps} />
      <Button variant="outline" onClick={onNewFolder}>
        <FolderPlus /> <span className="hidden sm:inline">新資料夾</span>
      </Button>
      <DropdownMenu>
        <DropdownMenuTrigger asChild>
          <Button>
            <Upload /> 上傳
          </Button>
        </DropdownMenuTrigger>
        <DropdownMenuContent align="end">
          <DropdownMenuItem onSelect={() => fileInput.current?.click()}>
            <FilePlus /> 上傳檔案
          </DropdownMenuItem>
          <DropdownMenuItem onSelect={() => folderInput.current?.click()}>
            <FolderUp /> 上傳資料夾
          </DropdownMenuItem>
          <DropdownMenuSeparator />
          <p className="px-2 py-1.5 text-xs text-muted-foreground">也可以直接拖放到列表上</p>
        </DropdownMenuContent>
      </DropdownMenu>
    </>
  )
}
