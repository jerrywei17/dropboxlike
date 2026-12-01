import { queryClient } from './client'
import { qk } from './keys'

/** After a write in ns: its listings, history and trash, and the quota. */
export function invalidateNamespace(ns: string) {
  void queryClient.invalidateQueries({ queryKey: qk.folderNs(ns) })
  void queryClient.invalidateQueries({ queryKey: qk.revisionsNs(ns) })
  void queryClient.invalidateQueries({ queryKey: qk.trashNs(ns) })
  void queryClient.invalidateQueries({ queryKey: qk.account })
}

/** After sharing changes: mount points live in the root namespace. */
export function invalidateSharing(rootNs: string, ns?: string) {
  void queryClient.invalidateQueries({ queryKey: qk.namespaces })
  void queryClient.invalidateQueries({ queryKey: qk.invites })
  invalidateNamespace(rootNs)
  if (ns) {
    void queryClient.invalidateQueries({ queryKey: qk.members(ns) })
    invalidateNamespace(ns)
  }
}
