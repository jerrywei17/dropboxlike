import { toast } from 'sonner'
import { ApiError, Code } from '@/api/client'

/** A message for people, from any error the API layer throws. */
export function errorText(err: unknown): string {
  if (err instanceof ApiError) {
    switch (err.code) {
      case Code.AlreadyExists:
        return '目標位置已有同名的項目'
      case Code.PermissionDenied:
        return '你沒有權限執行這個操作'
      case Code.Unauthenticated:
        return '登入已過期，請重新登入'
      case Code.Unavailable:
        return '伺服器暫時無法連線，請稍後再試'
      default:
        return err.message
    }
  }
  if (err instanceof TypeError) return '網路連線失敗'
  return err instanceof Error ? err.message : String(err)
}

export function toastError(err: unknown, title?: string) {
  toast.error(title ?? errorText(err), title ? { description: errorText(err) } : undefined)
}
