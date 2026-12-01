import { useQuery } from '@tanstack/react-query'
import { useSession } from '@/api/use-session'
import { resolve, type Location } from '@/lib/paths'
import { namespacesQuery } from '@/queries/queries'

export interface FileLocation extends Location {
  readOnly: boolean
}

/**
 * Resolves a path of the user's tree (the URL splat) to its namespace.
 * Undefined until the namespace list is loaded; throws on a malformed path.
 */
export function useFileLocation(splat: string): FileLocation | undefined {
  const { rootNsId } = useSession()
  const { data: namespaces } = useQuery(namespacesQuery())
  if (!namespaces) return undefined
  const loc = resolve('/' + splat, rootNsId, namespaces)
  return { ...loc, readOnly: loc.mount?.role === 'viewer' }
}
