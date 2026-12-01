// Upload and download queue shown in the transfer panel. Lives outside
// React so transfers survive navigation; components subscribe with
// useTransfers().
import { useSyncExternalStore } from 'react'
import { ApiError, Code } from '@/api/client'
import { metadataApi } from '@/api/metadata'
import type { FileEntry } from '@/api/types'
import { join, lower, parent, segments } from '@/lib/paths'
import { invalidateNamespace } from '@/queries/invalidate'
import { downloadFile } from './download'
import { ConflictError, QuotaError, uploadFile } from './upload'

export type TransferStatus =
  | 'queued'
  | 'hashing'
  | 'uploading'
  | 'committing'
  | 'downloading'
  | 'done'
  | 'unchanged'
  | 'conflict'
  | 'error'
  | 'cancelled'

export interface TransferItem {
  id: string
  kind: 'upload' | 'download'
  name: string
  size: number
  status: TransferStatus
  /** 0..1 */
  progress: number
  error?: string
}

export const ACTIVE: TransferStatus[] = ['queued', 'hashing', 'uploading', 'committing', 'downloading']

let items: TransferItem[] = []
const controllers = new Map<string, AbortController>()
const listeners = new Set<() => void>()

function emit() {
  for (const l of listeners) l()
}

function add(item: TransferItem) {
  items = [...items, item]
  controllers.set(item.id, new AbortController())
  emit()
}

function update(id: string, patch: Partial<TransferItem>) {
  items = items.map((it) => (it.id === id ? { ...it, ...patch } : it))
  emit()
}

const store = {
  subscribe(l: () => void) {
    listeners.add(l)
    return () => listeners.delete(l)
  },
  get: () => items,
}

export function useTransfers(): TransferItem[] {
  return useSyncExternalStore(store.subscribe, store.get)
}

export function cancelTransfer(id: string) {
  controllers.get(id)?.abort()
  const it = items.find((i) => i.id === id)
  if (it && ACTIVE.includes(it.status)) update(id, { status: 'cancelled' })
}

export function clearFinished() {
  items = items.filter((i) => ACTIVE.includes(i.status))
  for (const id of controllers.keys()) if (!items.some((i) => i.id === id)) controllers.delete(id)
  emit()
}

let seq = 0
const newId = () => `t${Date.now().toString(36)}${(seq++).toString(36)}`

function errorMessage(err: unknown): { status: TransferStatus; error: string } {
  if (err instanceof ConflictError) return { status: 'conflict', error: err.message }
  if (err instanceof QuotaError) return { status: 'error', error: err.message }
  if (err instanceof DOMException && err.name === 'AbortError') return { status: 'cancelled', error: '已取消' }
  return { status: 'error', error: err instanceof Error ? err.message : String(err) }
}

/** Runs queued jobs with a small fixed concurrency. */
const FILE_CONCURRENCY = 2
const queue: (() => Promise<void>)[] = []
let running = 0

function schedule(job: () => Promise<void>) {
  queue.push(job)
  pump()
}

function pump() {
  while (running < FILE_CONCURRENCY && queue.length > 0) {
    const job = queue.shift()!
    running++
    void job().finally(() => {
      running--
      pump()
    })
  }
}

export interface UploadTarget {
  nsId: string
  /** Folder inside nsId that receives the files. */
  path: string
}

export interface PickedFile {
  file: File
  /** Path relative to the target folder, "/"-separated (e.g. "photos/a.jpg"). */
  relPath: string
}

/**
 * Uploads files into target. Folders in the relative paths are created
 * first (CreateFolder is idempotent); a file already at the destination
 * gets a new revision, so the old content stays in its history.
 */
export function enqueueUploads(target: UploadTarget, files: PickedFile[]) {
  const jobs = files.map((f) => ({
    ...f,
    id: newId(),
    dest: join(target.path, f.relPath),
  }))
  for (const j of jobs) {
    add({ id: j.id, kind: 'upload', name: j.relPath, size: j.file.size, status: 'queued', progress: 0 })
  }
  void (async () => {
    // Parent folders, shallowest first.
    const dirs = new Set<string>()
    for (const j of jobs) {
      const parts = segments(j.relPath).slice(0, -1)
      for (let i = 1; i <= parts.length; i++) dirs.add(join(target.path, ...parts.slice(0, i)))
    }
    const failedDirs = new Map<string, string>()
    for (const dir of [...dirs].sort((a, b) => segments(a).length - segments(b).length)) {
      if ([...failedDirs.keys()].some((f) => dir.startsWith(f + '/'))) continue
      try {
        await metadataApi.createFolder(target.nsId, dir)
      } catch (err) {
        failedDirs.set(dir, err instanceof Error ? err.message : String(err))
      }
    }

    // What is already at each destination, one listing per parent folder.
    const existing = new Map<string, FileEntry>()
    for (const dir of new Set(jobs.map((j) => parent(j.dest)))) {
      try {
        for (const e of await metadataApi.listFolder(target.nsId, dir)) existing.set(lower(e.path), e)
      } catch (err) {
        if (!(err instanceof ApiError && err.code === Code.NotFound)) throw err
      }
    }

    for (const j of jobs) {
      const failed = [...failedDirs].find(([d]) => j.dest.startsWith(d + '/'))
      if (failed) {
        update(j.id, { status: 'error', error: `無法建立資料夾：${failed[1]}` })
        continue
      }
      schedule(async () => {
        const ctrl = controllers.get(j.id)
        if (!ctrl || ctrl.signal.aborted) return
        try {
          const res = await uploadFile({
            nsId: target.nsId,
            path: j.dest,
            file: j.file,
            existing: existing.get(lower(j.dest)),
            signal: ctrl.signal,
            onProgress: (p) => update(j.id, { status: p.phase, progress: p.fraction }),
          })
          update(j.id, { status: res.status === 'unchanged' ? 'unchanged' : 'done', progress: 1 })
        } catch (err) {
          update(j.id, errorMessage(err))
        } finally {
          invalidateNamespace(target.nsId)
        }
      })
    }
  })().catch((err) => {
    for (const j of jobs) update(j.id, errorMessage(err))
  })
}

export function enqueueDownload(nsId: string, entry: FileEntry, name: string) {
  const id = newId()
  add({ id, kind: 'download', name, size: Number(entry.size), status: 'queued', progress: 0 })
  schedule(async () => {
    const ctrl = controllers.get(id)
    if (!ctrl || ctrl.signal.aborted) return
    try {
      update(id, { status: 'downloading' })
      await downloadFile(nsId, entry, (f) => update(id, { progress: f }), ctrl.signal)
      update(id, { status: 'done', progress: 1 })
    } catch (err) {
      update(id, errorMessage(err))
    }
  })
}
