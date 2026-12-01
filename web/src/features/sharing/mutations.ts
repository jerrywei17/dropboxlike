import { useMutation } from '@tanstack/react-query'
import { toast } from 'sonner'
import { sharingApi } from '@/api/sharing'
import type { Role } from '@/api/types'
import { useSession } from '@/api/use-session'
import { toastError } from '@/lib/errors'
import { invalidateSharing } from '@/queries/invalidate'

export function useSharingMutations(nsId: string) {
  const { rootNsId } = useSession()
  const settle = () => invalidateSharing(rootNsId, nsId)
  return {
    setMember: useMutation({
      mutationFn: ({ email, role }: { email: string; role: Exclude<Role, 'owner'> }) => sharingApi.setMember(nsId, email, role),
      onSuccess: (r, { email }) => toast.success(r.added ? `已加入 ${email}` : `已更新 ${email} 的權限`),
      onError: (err) => toastError(err, '無法更新成員'),
      onSettled: settle,
    }),
    removeMember: useMutation({
      mutationFn: (email: string) => sharingApi.removeMember(nsId, email),
      onSuccess: (_, email) => toast.success(email ? `已移除 ${email}` : '已離開共用資料夾'),
      onError: (err) => toastError(err, '無法移除'),
      onSettled: settle,
    }),
    mount: useMutation({
      mutationFn: () => sharingApi.mount(nsId),
      onSuccess: (r) => toast.success(`已加到我的檔案：${r.path}`),
      onError: (err) => toastError(err, '無法加到我的檔案'),
      onSettled: settle,
    }),
    unshare: useMutation({
      mutationFn: () => sharingApi.unshare(nsId),
      onSuccess: (r) => toast.success(`已取消分享，內容留在 ${r.path}`),
      onError: (err) => toastError(err, '無法取消分享'),
      onSettled: settle,
    }),
  }
}
