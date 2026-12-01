// Route tree (TanStack Router, code-based). Signed-in pages sit under the
// pathless _app layout, whose beforeLoad restores the session from the
// cookie or sends the user to /login.
import type { QueryClient } from '@tanstack/react-query'
import {
  createRootRouteWithContext,
  createRoute,
  createRouter,
  Outlet,
  redirect,
  useRouter,
} from '@tanstack/react-router'
import { CircleAlert } from 'lucide-react'
import { useEffect } from 'react'
import { ensureSession } from '@/api/session'
import { useSessionState } from '@/api/use-session'
import { AppShell } from '@/components/app-shell'
import { EmptyState } from '@/components/empty-state'
import { Button } from '@/components/ui/button'
import { AccountPage } from '@/features/account/account-page'
import { LoginPage } from '@/features/auth/login-page'
import { RegisterPage } from '@/features/auth/register-page'
import { DeviceAuthPage } from '@/features/devices/device-auth-page'
import { DevicesPage } from '@/features/devices/devices-page'
import { FilesPage } from '@/features/files/files-page'
import { SharedPage } from '@/features/sharing/shared-page'
import { TransferPanel } from '@/features/transfers/transfer-panel'
import { TrashPage } from '@/features/trash/trash-page'
import { errorText } from '@/lib/errors'
import { useLiveUpdates } from '@/notify/live-updates'
import { queryClient } from '@/queries/client'

const rootRoute = createRootRouteWithContext<{ queryClient: QueryClient }>()({
  component: Outlet,
  errorComponent: ({ error }) => (
    <EmptyState
      icon={CircleAlert}
      tone="error"
      title="發生錯誤"
      description={errorText(error)}
      action={<Button onClick={() => location.reload()}>重新載入</Button>}
      className="min-h-svh"
    />
  ),
})

const toFiles = { to: '/files/$', params: { _splat: '' } } as const

const loginRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/login',
  validateSearch: (s: Record<string, unknown>): { redirect?: string; registered?: boolean } => ({
    redirect: typeof s.redirect === 'string' && s.redirect.startsWith('/') ? s.redirect : undefined,
    registered: s.registered === true || s.registered === 'true' ? true : undefined,
  }),
  beforeLoad: async () => {
    if (await ensureSession()) throw redirect(toFiles)
  },
  component: LoginPage,
})

const registerRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/register',
  component: RegisterPage,
})

function AppLayout() {
  const state = useSessionState()
  const router = useRouter()
  // Signed out while on a page (logout, revoked device, expired session):
  // forget the cached data and go to /login once. The location is read,
  // not subscribed to, so the navigation itself cannot retrigger this.
  useEffect(() => {
    if (state.status !== 'anonymous') return
    queryClient.clear()
    const href = router.state.resolvedLocation?.href
    void router.navigate({ to: '/login', search: { redirect: href?.startsWith('/login') ? undefined : href }, replace: true })
  }, [state.status, router])
  if (state.status !== 'authenticated') return null
  return <SignedIn rootNsId={state.session.rootNsId} />
}

function SignedIn({ rootNsId }: { rootNsId: string }) {
  useLiveUpdates(rootNsId)
  return (
    <AppShell overlay={<TransferPanel />}>
      <Outlet />
    </AppShell>
  )
}

const appRoute = createRoute({
  getParentRoute: () => rootRoute,
  id: '_app',
  beforeLoad: async ({ location }) => {
    if (!(await ensureSession())) throw redirect({ to: '/login', search: { redirect: location.href } })
  },
  component: AppLayout,
})

const indexRoute = createRoute({
  getParentRoute: () => appRoute,
  path: '/',
  beforeLoad: () => {
    throw redirect(toFiles)
  },
})

const filesRoute = createRoute({ getParentRoute: () => appRoute, path: '/files/$', component: FilesPage })
const sharedRoute = createRoute({ getParentRoute: () => appRoute, path: '/shared', component: SharedPage })
const trashRoute = createRoute({ getParentRoute: () => appRoute, path: '/trash', component: TrashPage })
const devicesRoute = createRoute({ getParentRoute: () => appRoute, path: '/devices', component: DevicesPage })
const accountRoute = createRoute({ getParentRoute: () => appRoute, path: '/account', component: AccountPage })
const deviceAuthRoute = createRoute({
  getParentRoute: () => appRoute,
  path: '/device',
  validateSearch: (s: Record<string, unknown>): { code?: string } => ({
    code: typeof s.code === 'string' ? s.code : undefined,
  }),
  component: DeviceAuthPage,
})

const routeTree = rootRoute.addChildren([
  loginRoute,
  registerRoute,
  appRoute.addChildren([indexRoute, filesRoute, sharedRoute, trashRoute, devicesRoute, accountRoute, deviceAuthRoute]),
])

export const router = createRouter({
  routeTree,
  context: { queryClient },
  defaultPreload: 'intent',
  defaultNotFoundComponent: () => (
    <EmptyState icon={CircleAlert} title="找不到這個頁面" className="min-h-[60vh]" />
  ),
})

declare module '@tanstack/react-router' {
  interface Register {
    router: typeof router
  }
}
