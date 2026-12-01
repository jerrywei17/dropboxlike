// Paths inside a namespace, mirroring internal/dbxpath: NFC, leading "/",
// no trailing "/", "/" is the root. Uniqueness is case-insensitive.
import type { NamespaceInfo } from '@/api/types'

export const ROOT = '/'
const MAX_NAME_BYTES = 255
const utf8 = new TextEncoder()

/** Why name cannot be a file or folder name, or null if it can. */
export function nameError(name: string): string | null {
  const n = name.normalize('NFC')
  if (n.trim() === '') return '名稱不可為空'
  if (n === '.' || n === '..') return '名稱不可為 . 或 ..'
  if (n.includes('/')) return '名稱不可包含 /'
  if (n.includes('\0')) return '名稱不可包含 NUL 字元'
  if (utf8.encode(n).length > MAX_NAME_BYTES) return `名稱不可超過 ${MAX_NAME_BYTES} 位元組`
  return null
}

/** Canonical form of p; throws on an invalid component. */
export function clean(p: string): string {
  const parts = p.normalize('NFC').split('/').filter((s) => s !== '')
  for (const part of parts) {
    const err = nameError(part)
    if (err) throw new Error(err)
  }
  return '/' + parts.join('/')
}

export function join(dir: string, ...rel: string[]): string {
  return clean([dir, ...rel].join('/'))
}

export function parent(p: string): string {
  const i = p.lastIndexOf('/')
  return i <= 0 ? ROOT : p.slice(0, i)
}

export function basename(p: string): string {
  return p.slice(p.lastIndexOf('/') + 1)
}

/** Case-insensitive key (files.path_lower). */
export function lower(p: string): string {
  return p.toLowerCase()
}

/** Whether p is dir or below it, ignoring case. */
export function isWithin(p: string, dir: string): boolean {
  const a = lower(p)
  const d = lower(dir)
  return d === ROOT || a === d || a.startsWith(d + '/')
}

export function segments(p: string): string[] {
  return p.split('/').filter(Boolean)
}

/** Splits "name.ext" for conflict-free renames and icons. */
export function extension(name: string): string {
  const i = name.lastIndexOf('.')
  return i > 0 ? name.slice(i + 1).toLowerCase() : ''
}

/**
 * Where a path of the user's tree (as in the URL) lives: the namespace and
 * the path inside it. Shared folders are mounted in the root namespace;
 * the longest mount path that contains p wins (design.md §8.4).
 */
export interface Location {
  nsId: string
  /** Path inside nsId. */
  path: string
  /** The path as the user sees it, from their root. */
  displayPath: string
  /** The shared namespace p is in; null in the root namespace. */
  mount: NamespaceInfo | null
}

export function resolve(displayPath: string, rootNsId: string, namespaces: NamespaceInfo[]): Location {
  const p = clean(displayPath)
  let best: NamespaceInfo | null = null
  for (const ns of namespaces) {
    if (ns.kind !== 'shared' || !ns.mountPath) continue
    if (isWithin(p, ns.mountPath) && (!best || ns.mountPath.length > best.mountPath.length)) best = ns
  }
  if (!best) return { nsId: rootNsId, path: p, displayPath: p, mount: null }
  const rest = p.slice(best.mountPath.length)
  return { nsId: best.nsId, path: rest === '' ? ROOT : rest, displayPath: p, mount: best }
}

/** The display path of path inside the location's namespace. */
export function toDisplay(loc: Location, path: string): string {
  if (!loc.mount) return path
  return path === ROOT ? loc.mount.mountPath : loc.mount.mountPath + path
}
