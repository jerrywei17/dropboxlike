// Every query key is built here (design.md §7.9). Keys are hierarchical so
// a whole namespace can be invalidated with its prefix, e.g. qk.folderNs(ns).
export const qk = {
  account: ['account'] as const,
  namespaces: ['namespaces'] as const,
  webConfig: ['web-config'] as const,
  devices: ['devices'] as const,
  invites: ['invites'] as const,
  deviceAuth: (code: string) => ['device-auth', code] as const,
  folderNs: (ns: string) => ['folder', ns] as const,
  folder: (ns: string, path: string) => ['folder', ns, path] as const,
  revisionsNs: (ns: string) => ['revisions', ns] as const,
  revisions: (ns: string, fileId: string) => ['revisions', ns, fileId] as const,
  trashNs: (ns: string) => ['trash', ns] as const,
  trash: (ns: string, path: string) => ['trash', ns, path] as const,
  members: (ns: string) => ['members', ns] as const,
}
