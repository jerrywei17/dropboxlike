import { Globe, Laptop, Monitor, type LucideIcon } from 'lucide-react'

export const platformIcon: Record<string, LucideIcon> = { web: Globe, macos: Laptop, windows: Monitor, linux: Monitor }
export const platformLabel: Record<string, string> = { web: '瀏覽器', macos: 'macOS', windows: 'Windows', linux: 'Linux' }
