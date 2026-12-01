import { Upload } from 'lucide-react'
import { useRef, useState, type DragEvent, type ReactNode } from 'react'
import type { PickedFile } from '@/transfer/store'
import { cn } from '@/lib/utils'
import { filesFromDrop } from './pick-files'

/** Accepts files and folders dropped anywhere on its area. */
export function Dropzone({
  disabled,
  onFiles,
  children,
  className,
}: {
  disabled?: boolean
  onFiles: (files: PickedFile[]) => void
  children: ReactNode
  className?: string
}) {
  const [over, setOver] = useState(false)
  const depth = useRef(0)
  const hasFiles = (e: DragEvent) => e.dataTransfer.types.includes('Files')

  return (
    <div
      className={cn('relative', className)}
      onDragEnter={(e) => {
        if (disabled || !hasFiles(e)) return
        e.preventDefault()
        depth.current++
        setOver(true)
      }}
      onDragOver={(e) => {
        if (disabled || !hasFiles(e)) return
        e.preventDefault()
        e.dataTransfer.dropEffect = 'copy'
      }}
      onDragLeave={() => {
        if (disabled) return
        depth.current = Math.max(0, depth.current - 1)
        if (depth.current === 0) setOver(false)
      }}
      onDrop={(e) => {
        if (disabled || !hasFiles(e)) return
        e.preventDefault()
        depth.current = 0
        setOver(false)
        void filesFromDrop(e.dataTransfer).then((files) => files.length > 0 && onFiles(files))
      }}
    >
      {children}
      {over && (
        <div className="pointer-events-none absolute inset-0 z-20 flex items-center justify-center rounded-lg border-2 border-dashed border-dropzone-border bg-dropzone">
          <div className="flex items-center gap-2 rounded-full bg-background px-4 py-2 text-sm font-medium shadow-elevation-2">
            <Upload className="size-4 text-primary" />
            放開以上傳到這個資料夾
          </div>
        </div>
      )}
    </div>
  )
}
