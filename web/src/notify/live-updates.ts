// Live updates from the notify WebSocket (design.md §6.1, §7.9). A
// "changed" message only invalidates cached queries of that namespace; the
// data itself always comes from the API. Without a connection the folder
// queries fall back to polling (see useLiveStatus).
import { useQuery } from '@tanstack/react-query'
import { useEffect, useRef, useSyncExternalStore } from 'react'
import { refresh, signedOut, accessToken } from '@/api/session'
import { qk } from '@/queries/keys'
import { invalidateNamespace } from '@/queries/invalidate'
import { queryClient } from '@/queries/client'
import { namespacesQuery, webConfigQuery } from '@/queries/queries'

const SUBPROTOCOL = 'dbx.v1'
const BEARER_PREFIX = 'bearer.'
const CLOSE_TOKEN_EXPIRED = 4001
const CLOSE_DEVICE_REVOKED = 4003

let connected = false
const listeners = new Set<() => void>()
function setConnected(v: boolean) {
  if (connected === v) return
  connected = v
  for (const l of listeners) l()
}

/** Whether notifications are live; folder queries poll when they are not. */
export function useLiveStatus(): boolean {
  return useSyncExternalStore(
    (l) => {
      listeners.add(l)
      return () => listeners.delete(l)
    },
    () => connected,
  )
}

/**
 * Keeps a notify connection subscribed to the root and every shared
 * namespace while mounted. Mount it once, in the signed-in layout.
 */
export function useLiveUpdates(rootNsId: string) {
  const { data: config } = useQuery(webConfigQuery())
  const { data: namespaces } = useQuery(namespacesQuery())
  const notifyUrl = config?.notifyUrl ?? ''
  const nsIds = [rootNsId, ...(namespaces ?? []).filter((n) => n.kind === 'shared').map((n) => n.nsId)]
  const key = [...new Set(nsIds)].sort().join(',')
  const ids = useRef<number[]>([])
  const socket = useRef<WebSocket | null>(null)

  // Subscriptions are additive: a new shared folder is subscribed on the
  // open connection instead of reconnecting.
  useEffect(() => {
    ids.current = key.split(',').filter(Boolean).map(Number)
    const ws = socket.current
    if (ws?.readyState === WebSocket.OPEN) ws.send(JSON.stringify({ type: 'subscribe', ns_ids: ids.current }))
  }, [key])

  useEffect(() => {
    if (!notifyUrl) return
    let stopped = false
    let backoff = 1000
    let timer: ReturnType<typeof setTimeout> | undefined

    const connect = async (forceRefresh: boolean) => {
      const token = forceRefresh ? (await refresh())?.accessToken : await accessToken()
      if (stopped || !token) return
      const ws = new WebSocket(notifyUrl.replace(/\/$/, '') + '/v1/notify', [SUBPROTOCOL, BEARER_PREFIX + token])
      socket.current = ws
      ws.onopen = () => {
        backoff = 1000
        setConnected(true)
        ws.send(JSON.stringify({ type: 'subscribe', ns_ids: ids.current }))
        // Catch up on anything missed while disconnected.
        for (const id of ids.current) invalidateNamespace(String(id))
      }
      ws.onmessage = (e) => {
        const msg = JSON.parse(String(e.data)) as { type: string; ns_id?: number }
        if (msg.type === 'changed' && msg.ns_id) {
          const ns = String(msg.ns_id)
          invalidateNamespace(ns)
          // Mount points are rows of the root namespace; an invitation
          // arriving or going away also pokes the root (design.md §8.1).
          if (ns === rootNsId) {
            void queryClient.invalidateQueries({ queryKey: qk.namespaces })
            void queryClient.invalidateQueries({ queryKey: qk.invites })
          }
        }
      }
      ws.onclose = (e) => {
        setConnected(false)
        socket.current = null
        if (stopped) return
        if (e.code === CLOSE_DEVICE_REVOKED) {
          signedOut('revoked')
          return
        }
        const expired = e.code === CLOSE_TOKEN_EXPIRED
        const delay = expired ? 0 : e.code === 1001 ? Math.random() * 10_000 : backoff
        backoff = Math.min(backoff * 2, 60_000)
        timer = setTimeout(() => void connect(expired), delay)
      }
    }
    void connect(false)
    return () => {
      stopped = true
      clearTimeout(timer)
      socket.current?.close(1000)
      socket.current = null
      setConnected(false)
    }
  }, [notifyUrl, rootNsId])
}
