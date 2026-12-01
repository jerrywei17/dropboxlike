import { Link, useNavigate, useRouter, useSearch } from '@tanstack/react-router'
import { useState, type FormEvent } from 'react'
import { login } from '@/api/session'
import { useSessionState } from '@/api/use-session'
import { Button } from '@/components/ui/button'
import { AuthLayout } from './auth-layout'
import { Field } from './field'

export function LoginPage() {
  const search = useSearch({ from: '/login' })
  const navigate = useNavigate()
  const router = useRouter()
  const state = useSessionState()
  const [error, setError] = useState<string>()
  const [busy, setBusy] = useState(false)

  const notice =
    state.status === 'anonymous' && state.reason === 'revoked'
      ? '這個瀏覽器已被登出（裝置已撤銷），請重新登入。'
      : state.status === 'anonymous' && state.reason === 'expired'
        ? '登入已過期，請重新登入。'
        : search.registered
          ? '註冊完成，請登入。'
          : undefined

  async function submit(e: FormEvent<HTMLFormElement>) {
    e.preventDefault()
    const form = new FormData(e.currentTarget)
    setBusy(true)
    setError(undefined)
    try {
      await login(String(form.get('email')), String(form.get('password')))
      // The redirect is a full href (path and query, e.g. /device?code=…).
      if (search.redirect) router.history.replace(search.redirect)
      else await navigate({ to: '/files/$', params: { _splat: '' }, replace: true })
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err))
    } finally {
      setBusy(false)
    }
  }

  return (
    <AuthLayout title="登入" description="每次登入都是一台裝置，可在「裝置」頁面撤銷。">
      <form className="grid gap-4" onSubmit={submit}>
        {notice && <p className="rounded-md bg-muted px-3 py-2 text-sm text-muted-foreground">{notice}</p>}
        <Field id="email" name="email" type="email" label="Email" autoComplete="username" required autoFocus />
        <Field id="password" name="password" type="password" label="密碼" autoComplete="current-password" required error={error} />
        <Button type="submit" disabled={busy}>
          {busy ? '登入中…' : '登入'}
        </Button>
        <p className="text-center text-sm text-muted-foreground">
          還沒有帳號？{' '}
          <Link to="/register" className="font-medium text-primary underline-offset-4 hover:underline">
            註冊
          </Link>
        </p>
      </form>
    </AuthLayout>
  )
}
