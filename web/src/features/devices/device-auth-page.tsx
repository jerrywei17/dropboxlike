import { useMutation, useQuery } from '@tanstack/react-query'
import { useSearch } from '@tanstack/react-router'
import { CircleCheck, CircleX, KeyRound, ShieldAlert } from 'lucide-react'
import { useState, type FormEvent } from 'react'
import { accountApi } from '@/api/account'
import { ApiError, Code } from '@/api/client'
import { EmptyState } from '@/components/empty-state'
import { PageHeader } from '@/components/page-header'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Skeleton } from '@/components/ui/skeleton'
import { errorText } from '@/lib/errors'
import { formatRelative } from '@/lib/format'
import { queryClient } from '@/queries/client'
import { qk } from '@/queries/keys'
import { deviceAuthQuery } from '@/queries/queries'
import { platformLabel } from './platform'

/** "bcdf ghjk" → "BCDF-GHJK"; anything else is left for the server to reject. */
function formatCode(s: string) {
  const c = s.toUpperCase().replace(/[^A-Z]/g, '')
  return c.length === 8 ? `${c.slice(0, 4)}-${c.slice(4)}` : s.trim().toUpperCase()
}

/**
 * Approves a desktop client that logs in with the Device Authorization
 * Grant (design.md §9.2): the client shows a code, the user checks it here
 * and approves the device for this account.
 */
export function DeviceAuthPage() {
  const { code: initial = '' } = useSearch({ from: '/_app/device' })
  const [typed, setTyped] = useState(formatCode(initial))
  const [code, setCode] = useState(initial ? formatCode(initial) : '')
  const [answer, setAnswer] = useState<'approved' | 'denied' | null>(null)

  function lookup(e: FormEvent) {
    e.preventDefault()
    setAnswer(null)
    setCode(formatCode(typed))
  }

  return (
    <div className="mx-auto max-w-lg">
      <PageHeader title="授權裝置" description="桌面客戶端執行 `client login` 時會顯示一組代碼，在這裡核准後即可登入，不需要在該電腦輸入密碼。" />
      {answer ? (
        <Answered answer={answer} onAgain={() => (setAnswer(null), setCode(''), setTyped(''))} />
      ) : (
        <div className="grid gap-6">
          <form onSubmit={lookup} className="grid gap-2">
            <Label htmlFor="user-code">裝置代碼</Label>
            <div className="flex gap-2">
              <Input
                id="user-code"
                value={typed}
                onChange={(e) => setTyped(e.target.value)}
                placeholder="XXXX-XXXX"
                autoComplete="off"
                spellCheck={false}
                className="font-mono tracking-widest uppercase"
                autoFocus={!initial}
                required
              />
              <Button type="submit" variant="outline">
                查詢
              </Button>
            </div>
          </form>
          {code && <Pending code={code} onAnswered={setAnswer} />}
        </div>
      )}
    </div>
  )
}

function Pending({ code, onAnswered }: { code: string; onAnswered: (a: 'approved' | 'denied') => void }) {
  const { data, isPending, error } = useQuery(deviceAuthQuery(code))
  const answer = useMutation({
    mutationFn: (approve: boolean) => accountApi.answerDeviceAuth(code, approve),
    onSuccess: (_, approve) => {
      onAnswered(approve ? 'approved' : 'denied')
      void queryClient.invalidateQueries({ queryKey: qk.devices })
    },
  })
  if (isPending) return <Skeleton className="h-40 w-full" />
  if (error) {
    const unknown = error instanceof ApiError && error.code === Code.NotFound
    return (
      <EmptyState
        icon={KeyRound}
        tone="error"
        title={unknown ? '找不到這組代碼' : '無法查詢代碼'}
        description={unknown ? '代碼可能打錯、已過期（10 分鐘）或已經用過。請在電腦上重新執行 client login。' : errorText(error)}
      />
    )
  }
  return (
    <div className="grid gap-4 rounded-lg border bg-card p-5">
      <dl className="grid grid-cols-[auto_1fr] gap-x-4 gap-y-1 text-sm">
        <dt className="text-muted-foreground">裝置名稱</dt>
        <dd className="font-medium">{data.deviceName}</dd>
        <dt className="text-muted-foreground">平台</dt>
        <dd>{platformLabel[data.platform] ?? data.platform}</dd>
        <dt className="text-muted-foreground">要求時間</dt>
        <dd>{formatRelative(data.createdUnixMs)}</dd>
        <dt className="text-muted-foreground">代碼</dt>
        <dd className="font-mono tracking-widest">{code}</dd>
      </dl>
      <p className="flex gap-2 rounded-md bg-warning-subtle px-3 py-2 text-sm text-warning">
        <ShieldAlert className="mt-0.5 size-4 shrink-0" />
        只核准你自己剛在電腦上啟動的登入，並確認代碼與電腦上顯示的相同。有人傳代碼給你、要你核准，就是想取得你的帳號。
      </p>
      {answer.error && <p className="text-sm text-destructive">{errorText(answer.error)}</p>}
      <div className="flex justify-end gap-2">
        <Button variant="outline" disabled={answer.isPending} onClick={() => answer.mutate(false)}>
          拒絕
        </Button>
        <Button disabled={answer.isPending} onClick={() => answer.mutate(true)}>
          核准這台裝置
        </Button>
      </div>
    </div>
  )
}

function Answered({ answer, onAgain }: { answer: 'approved' | 'denied'; onAgain: () => void }) {
  return answer === 'approved' ? (
    <EmptyState
      icon={CircleCheck}
      title="已核准"
      description="回到電腦上，客戶端會在幾秒內完成登入。新裝置會出現在「裝置」頁面，可隨時撤銷。"
      action={
        <Button variant="outline" onClick={onAgain}>
          授權另一台裝置
        </Button>
      }
    />
  ) : (
    <EmptyState icon={CircleX} title="已拒絕" description="這台裝置無法登入你的帳號。" />
  )
}
