import { useSyncExternalStore } from 'react'
import { sessionStore, type Session } from './session'

export function useSessionState() {
  return useSyncExternalStore(sessionStore.subscribe, sessionStore.get)
}

/** The signed-in session; only for components under the signed-in layout. */
export function useSession(): Session {
  const s = useSessionState()
  if (s.status !== 'authenticated') throw new Error('useSession outside the signed-in layout')
  return s.session
}
