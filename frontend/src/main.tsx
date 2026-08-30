import { StrictMode, lazy } from 'react'
import { createRoot } from 'react-dom/client'
import { BrowserRouter, Route, Routes } from 'react-router-dom'
import '@fontsource-variable/geist'
import '@fontsource-variable/geist-mono'
import { ThemeProvider } from '@/components/theme-provider'
import { AuthProvider } from '@/lib/auth-context'
import { RefreshProvider } from '@/lib/refresh-context'
import { AddChannelProvider } from '@/lib/add-channel-context'
import { AuthGate } from '@/components/auth/auth-gate'
import { AppShell } from '@/components/app-shell'
import { PublicPortalPage } from '@/components/public-portal-page'
import { Toaster } from '@/components/ui/sonner'
import '@/app/globals.css'

// 路由级代码分割：页面按需加载，减小首屏包体；Suspense 兜底放在 AppShell 内容区。
const DashboardPage = lazy(() => import('@/app/page'))
const CaptchaPage = lazy(() => import('@/app/captcha-page'))
const ChannelsPage = lazy(() => import('@/app/channels-page'))
const GroupsPage = lazy(() => import('@/app/groups-page'))
const NotificationsPage = lazy(() => import('@/app/notifications-page'))
const SettingsPage = lazy(() => import('@/app/settings-page'))
const UpstreamSyncPage = lazy(() => import('@/app/upstream-sync-page'))
const GatewayPage = lazy(() => import('@/app/gateway-page'))
const FinancePage = lazy(() => import('@/app/finance-page'))
const UpstreamMonitorsPage = lazy(() => import('@/app/upstream-monitors-page'))

/** 管理端专属依赖不包裹对外门户，避免 /status、/portal 触发管理员登录流程。 */
function AdminApp() {
  return (
    <AuthProvider>
      <AuthGate>
        <RefreshProvider>
          <AddChannelProvider>
            <AppShell />
          </AddChannelProvider>
        </RefreshProvider>
      </AuthGate>
    </AuthProvider>
  )
}

createRoot(document.getElementById('root')!).render(
  <StrictMode>
    <ThemeProvider attribute="class" defaultTheme="dark" enableSystem disableTransitionOnChange>
      <BrowserRouter>
        <Routes>
          {/* 公开页面没有 AppShell、AuthGate 或管理员 token。 */}
          <Route path="status" element={<PublicPortalPage />} />
          <Route path="portal" element={<PublicPortalPage />} />

          <Route element={<AdminApp />}>
            <Route index element={<DashboardPage />} />
            <Route path="channels" element={<ChannelsPage />} />
            <Route path="upstream-monitors" element={<UpstreamMonitorsPage />} />
            <Route path="groups" element={<GroupsPage />} />
            <Route path="finance" element={<FinancePage />} />
            <Route path="captcha" element={<CaptchaPage />} />
            <Route path="notifications" element={<NotificationsPage />} />
            <Route path="gateway" element={<GatewayPage />} />
            <Route path="upstream-sync" element={<UpstreamSyncPage />} />
            <Route path="settings" element={<SettingsPage />} />
          </Route>
        </Routes>
      </BrowserRouter>
      <Toaster richColors closeButton position="top-right" />
    </ThemeProvider>
  </StrictMode>,
)
