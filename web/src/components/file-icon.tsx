import {
  File,
  FileArchive,
  FileAudio,
  FileCode,
  FileImage,
  FileSpreadsheet,
  FileText,
  FileVideo,
  Folder,
  FolderSync,
  type LucideIcon,
} from 'lucide-react'
import { extension } from '@/lib/paths'
import { cn } from '@/lib/utils'

type Kind = 'folder' | 'shared' | 'doc' | 'sheet' | 'image' | 'archive' | 'code' | 'audio' | 'video' | 'other'

const byExt: Record<string, Kind> = {}
const groups: [Kind, string][] = [
  ['doc', 'txt md pdf doc docx odt rtf pages key ppt pptx'],
  ['sheet', 'csv xls xlsx ods numbers tsv'],
  ['image', 'png jpg jpeg gif webp svg heic bmp tif tiff avif psd'],
  ['archive', 'zip tar gz tgz bz2 xz 7z rar zst dmg iso'],
  ['code', 'js ts tsx jsx go py rb rs java c h cpp cs php sh json yaml yml toml xml html css sql proto'],
  ['audio', 'mp3 wav flac aac ogg m4a'],
  ['video', 'mp4 mov mkv avi webm m4v'],
]
for (const [kind, exts] of groups) for (const e of exts.split(' ')) byExt[e] = kind

// Icon and its component token (--file-icon-*, styles/tokens.css).
const look: Record<Kind, [LucideIcon, string]> = {
  folder: [Folder, 'text-file-folder fill-file-folder/15'],
  shared: [FolderSync, 'text-file-shared'],
  doc: [FileText, 'text-file-doc'],
  sheet: [FileSpreadsheet, 'text-file-code'],
  image: [FileImage, 'text-file-image'],
  archive: [FileArchive, 'text-file-archive'],
  code: [FileCode, 'text-file-code'],
  audio: [FileAudio, 'text-file-media'],
  video: [FileVideo, 'text-file-media'],
  other: [File, 'text-file-other'],
}

export function FileIcon({
  name,
  isDir,
  shared,
  className,
}: {
  name: string
  isDir: boolean
  shared?: boolean
  className?: string
}) {
  const kind: Kind = shared ? 'shared' : isDir ? 'folder' : (byExt[extension(name)] ?? 'other')
  const [Icon, color] = look[kind]
  return <Icon aria-hidden className={cn('size-5 shrink-0', color, className)} />
}
