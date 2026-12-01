import { useQuery } from '@tanstack/react-query'
import { Link, useNavigate } from '@tanstack/react-router'
import { FolderClosed, LogOut, Menu, MonitorSmartphone, Trash2, UserRound, Users, type LucideIcon } from 'lucide-react'
import { useState, type ReactNode } from 'react'
import { logout } from '@/api/session'
import { useSession } from '@/api/use-session'
import { Button } from '@/components/ui/button'
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import { Sheet, SheetContent, SheetTitle } from '@/components/ui/sheet'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import { useLiveStatus } from '@/notify/live-updates'
import { accountQuery, invitesQuery } from '@/queries/queries'
import { cn } from '@/lib/utils'
import { QuotaMeter } from './quota-meter'
import { ThemeToggle } from './theme-toggle'

interface NavItem {
  label: string
  icon: LucideIcon
  to: '/files/$' | '/shared' | '/trash' | '/devices' | '/account'
}

const nav: NavItem[] = [
  { label: '我的檔案', icon: FolderClosed, to: '/files/$' },
  { label: '共用資料夾', icon: Users, to: '/shared' },
  { label: '回收站', icon: Trash2, to: '/trash' },
  { label: '裝置', icon: MonitorSmartphone, to: '/devices' },
  { label: '帳號', icon: UserRound, to: '/account' },
]

function Brand() {
  return (
    <Link to="/files/$" params={{ _splat: '' }} className="flex items-center gap-2 px-2 font-semibold tracking-tight">
      <img src="/favicon.svg" alt="" className="size-7" />
      Dropboxlike
    </Link>
  )
}

function SidebarNav({ onNavigate }: { onNavigate?: () => void }) {
  const { data: account } = useQuery(accountQuery())
  const { data: invites } = useQuery(invitesQuery())
  const badges: Partial<Record<NavItem['to'], number>> = { '/shared': invites?.length ?? 0 }
  return (
    <div className="flex h-full flex-col gap-6 p-3">
      <div className="flex h-10 items-center">
        <Brand />
      </div>
      <nav className="flex flex-col gap-0.5" aria-label="主要">
        {nav.map(({ label, icon: Icon, to }) => (
          <Link
            key={to}
            to={to}
            params={to === '/files/$' ? { _splat: '' } : undefined}
            onClick={onNavigate}
            activeOptions={{ includeSearch: false }}
            className="flex h-9 items-center gap-3 rounded-md px-3 text-sm font-medium text-sidebar-foreground transition-colors hover:bg-sidebar-accent hover:text-sidebar-accent-foreground"
            activeProps={{ className: 'bg-sidebar-accent text-sidebar-accent-foreground' }}
          >
            <Icon className="size-4" />
            {label}
            {!!badges[to] && (
              <span
                className="ml-auto min-w-5 rounded-full bg-primary px-1.5 text-center text-xs leading-5 text-primary-foreground"
                aria-label={`${badges[to]} 個待處理的邀請`}
              >
                {badges[to]}
              </span>
            )}
          </Link>
        ))}
      </nav>
      <div className="mt-auto px-3 pb-2">
        {account && <QuotaMeter used={Number(account.usedBytes)} quota={Number(account.quotaBytes)} />}
      </div>
    </div>
  )
}

function LiveIndicator() {
  const live = useLiveStatus()
  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <span className="flex items-center gap-1.5 text-xs text-muted-foreground">
          <span className={cn('size-2 rounded-full', live ? 'bg-success' : 'bg-muted-foreground/40')} />
          <span className="hidden sm:inline">{live ? '即時同步' : '定期更新'}</span>
        </span>
      </TooltipTrigger>
      <TooltipContent>{live ? '其他裝置的變更會立即顯示' : '無法連線通知服務，每分鐘重新整理'}</TooltipContent>
    </Tooltip>
  )
}

function UserMenu() {
  const { data: account } = useQuery(accountQuery())
  const navigate = useNavigate()
  const email = account?.email ?? ''
  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <Button variant="ghost" size="icon" className="rounded-full" aria-label="帳號選單">
          <span className="flex size-8 items-center justify-center rounded-full bg-primary text-sm font-medium text-primary-foreground">
            {email.slice(0, 1).toUpperCase() || '?'}
          </span>
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end" className="w-56">
        <DropdownMenuLabel className="truncate font-normal text-muted-foreground">{email}</DropdownMenuLabel>
        <DropdownMenuSeparator />
        <DropdownMenuItem onSelect={() => void navigate({ to: '/account' })}>
          <UserRound /> 帳號
        </DropdownMenuItem>
        <DropdownMenuItem onSelect={() => void logout()}>
          <LogOut /> 登出
        </DropdownMenuItem>
      </DropdownMenuContent>
    </DropdownMenu>
  )
}

/** Signed-in layout: sidebar (a sheet on small screens), top bar, content. */
export function AppShell({ children, overlay }: { children: ReactNode; overlay?: ReactNode }) {
  const [menuOpen, setMenuOpen] = useState(false)
  useSession() // only rendered when signed in
  return (
    <div className="flex min-h-svh">
      <aside className="sticky top-0 hidden h-svh w-sidebar shrink-0 border-r border-sidebar-border bg-sidebar md:block">
        <SidebarNav />
      </aside>
      <Sheet open={menuOpen} onOpenChange={setMenuOpen}>
        <SheetContent side="left" className="w-sidebar bg-sidebar p-0">
          <SheetTitle className="sr-only">選單</SheetTitle>
          <SidebarNav onNavigate={() => setMenuOpen(false)} />
        </SheetContent>
      </Sheet>
      <div className="flex min-w-0 flex-1 flex-col">
        <header className="sticky top-0 z-10 flex h-topbar items-center gap-2 border-b bg-background/80 px-4 backdrop-blur">
          <Button variant="ghost" size="icon" className="md:hidden" onClick={() => setMenuOpen(true)} aria-label="開啟選單">
            <Menu />
          </Button>
          <div className="ml-auto flex items-center gap-2">
            <LiveIndicator />
            <ThemeToggle />
            <UserMenu />
          </div>
        </header>
        <main className="mx-auto w-full max-w-content flex-1 px-4 py-6 md:px-8">{children}</main>
      </div>
      {overlay}
    </div>
  )
}
