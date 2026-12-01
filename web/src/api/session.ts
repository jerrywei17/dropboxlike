// Web session (design.md §7.9). The refresh token lives in an HttpOnly
// cookie the page cannot read; the access token only in this module's
// memory. Refreshes are serialized across tabs with the Web Locks API:
// two tabs presenting the same (rotated) refresh token would look like
// token theft and revoke the device.

export interface Session {
  accessToken: string
  accessExpiresUnix: number
  userId: string
  rootNsId: string
  deviceId: string
}

export type SessionState =
  | { status: 'loading' }
  | { status: 'anonymous'; reason?: 'expired' | 'revoked' }
  | { status: 'authenticated'; session: Session }

const WEB_HEADER = { 'X-DBX-Web': '1', 'Content-Type': 'application/json' }
/** Refresh this long before the access token expires. */
const EARLY_REFRESH_MS = 60_000

let state: SessionState = { status: 'loading' }
const listeners = new Set<() => void>()

function setState(next: SessionState) {
  state = next
  for (const l of listeners) l()
}

export const sessionStore = {
  get: () => state,
  subscribe(listener: () => void) {
    listeners.add(listener)
    return () => listeners.delete(listener)
  },
}

export class AuthError extends Error {
  constructor(
    message: string,
    readonly code: number,
  ) {
    super(message)
    this.name = 'AuthError'
  }
}

async function postSession(path: string, body?: unknown): Promise<Response> {
  return fetch(`/api/web/${path}`, {
    method: 'POST',
    headers: WEB_HEADER,
    body: body === undefined ? undefined : JSON.stringify(body),
    credentials: 'same-origin',
  })
}

async function readSession(res: Response): Promise<Session> {
  return (await res.json()) as Session
}

export async function login(email: string, password: string): Promise<Session> {
  const res = await postSession('login', { email, password })
  if (!res.ok) {
    const err = (await res.json().catch(() => ({}))) as { code?: number; message?: string }
    throw new AuthError(err.message ?? res.statusText, err.code ?? 0)
  }
  const s = await readSession(res)
  setState({ status: 'authenticated', session: s })
  return s
}

let inflight: Promise<Session | null> | null = null

function withRefreshLock<T>(fn: () => Promise<T>): Promise<T> {
  if (typeof navigator !== 'undefined' && navigator.locks) {
    return navigator.locks.request('dbx-session-refresh', fn)
  }
  return fn()
}

/**
 * Exchanges the cookie for a new access token. Concurrent callers in this
 * tab share one request; other tabs wait for the lock. Resolves to null
 * (and the anonymous state) when the cookie is missing or rejected.
 */
export function refresh(): Promise<Session | null> {
  inflight ??= withRefreshLock(async () => {
    try {
      const res = await postSession('refresh')
      // 204: no session cookie; 401: the cookie was rejected (expired, revoked).
      if (res.status === 204 || res.status === 401) {
        // Keep a reason already known (e.g. revoked, from the notify socket).
        const reason = state.status === 'authenticated' ? 'expired' : state.status === 'anonymous' ? state.reason : undefined
        setState({ status: 'anonymous', reason })
        return null
      }
      if (!res.ok) throw new AuthError(`refresh failed: ${res.status}`, 0)
      const s = await readSession(res)
      setState({ status: 'authenticated', session: s })
      return s
    } finally {
      inflight = null
    }
  })
  return inflight
}

/** Returns a valid access token, refreshing first when it is about to expire. */
export async function accessToken(): Promise<string | null> {
  const s = state.status === 'authenticated' ? state.session : await refresh()
  if (!s) return null
  if (s.accessExpiresUnix * 1000 - Date.now() > EARLY_REFRESH_MS) return s.accessToken
  return (await refresh())?.accessToken ?? null
}

/** Revokes this browser's device and forgets the session. */
export async function logout(): Promise<void> {
  try {
    await postSession('logout')
  } finally {
    setState({ status: 'anonymous' })
  }
}

/** Marks the session as gone, e.g. after the device was revoked elsewhere. */
export function signedOut(reason: 'expired' | 'revoked') {
  setState({ status: 'anonymous', reason })
}

/** The session, restoring it from the cookie on first use; null if signed out. */
export async function ensureSession(): Promise<Session | null> {
  if (state.status === 'authenticated') return state.session
  if (state.status === 'anonymous') return null
  return refresh()
}
