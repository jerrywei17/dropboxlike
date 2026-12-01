import { Link, useNavigate } from '@tanstack/react-router'
import { useState, type FormEvent } from 'react'
import { authApi } from '@/api/auth'
import { Button } from '@/components/ui/button'
import { errorText } from '@/lib/errors'
import { AuthLayout } from './auth-layout'
import { Field } from './field'

const MIN_PASSWORD = 8

export function RegisterPage() {
  const navigate = useNavigate()
  const [errors, setErrors] = useState<{ password?: string; confirm?: string; form?: string }>({})
  const [busy, setBusy] = useState(false)

  async function submit(e: FormEvent<HTMLFormElement>) {
    e.preventDefault()
    const form = new FormData(e.currentTarget)
    const email = String(form.get('email'))
    const password = String(form.get('password'))
    if (password.length < MIN_PASSWORD) return setErrors({ password: `密碼至少 ${MIN_PASSWORD} 個字元` })
    if (password !== form.get('confirm')) return setErrors({ confirm: '兩次輸入的密碼不同' })
    setBusy(true)
    setErrors({})
    try {
      await authApi.register(email, password)
      await navigate({ to: '/login', search: { registered: true } })
    } catch (err) {
      setErrors({ form: errorText(err) })
    } finally {
      setBusy(false)
    }
  }

  return (
    <AuthLayout title="建立帳號" description="用 Email 註冊，之後在桌面客戶端與瀏覽器登入。">
      <form className="grid gap-4" onSubmit={submit}>
        <Field id="email" name="email" type="email" label="Email" autoComplete="username" required autoFocus error={errors.form} />
        <Field id="password" name="password" type="password" label="密碼" autoComplete="new-password" required error={errors.password} />
        <Field id="confirm" name="confirm" type="password" label="確認密碼" autoComplete="new-password" required error={errors.confirm} />
        <Button type="submit" disabled={busy}>
          {busy ? '建立中…' : '建立帳號'}
        </Button>
        <p className="text-center text-sm text-muted-foreground">
          已經有帳號？{' '}
          <Link to="/login" className="font-medium text-primary underline-offset-4 hover:underline">
            登入
          </Link>
        </p>
      </form>
    </AuthLayout>
  )
}
