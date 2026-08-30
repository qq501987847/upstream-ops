"use client"

import { Suspense } from "react"
import { Outlet } from "react-router-dom"
import { AppSidebar } from "@/components/app-sidebar"
import { AppTopbar } from "@/components/app-topbar"
import { SidebarInset, SidebarProvider } from "@/components/ui/sidebar"

/**
 * AppShell：左侧导航 + 右侧内容区（顶栏操作 + 页面 Outlet）。
 * 页面走路由级懒加载，Suspense 只兜内容区，切页时侧边栏 / 顶栏保持不动。
 */
export function AppShell() {
  return (
    <SidebarProvider className="ops-shell">
      <AppSidebar />
      <SidebarInset className="ops-content">
        <AppTopbar />
        <div className="ops-content-inner mx-auto w-full max-w-[120rem] flex-1 space-y-5 px-3 py-4 sm:space-y-6 sm:px-6 sm:py-6 lg:px-8 lg:py-8">
          <Suspense
            fallback={
              <div className="flex min-h-64 items-center justify-center text-sm text-muted-foreground">
                {"加载中…"}
              </div>
            }
          >
            <Outlet />
          </Suspense>
        </div>
      </SidebarInset>
    </SidebarProvider>
  )
}
