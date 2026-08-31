"use client"

import { useEffect, useState } from "react"
import { Link, useLocation } from "react-router-dom"
import { useTheme } from "next-themes"
import {
  Activity,
  Bell,
  Cable,
  CircleDollarSign,
  Github,
  LayoutDashboard,
  LogOut,
  Moon,
  Network,
  Plus,
  Settings,
  ShieldCheck,
  RadioTower,
  Sun,
  Tags,
  Workflow,
  type LucideIcon,
} from "lucide-react"
import {
  Sidebar,
  SidebarContent,
  SidebarFooter,
  SidebarGroup,
  SidebarGroupContent,
  SidebarGroupLabel,
  SidebarHeader,
  SidebarMenu,
  SidebarMenuButton,
  SidebarMenuItem,
  SidebarRail,
  SidebarSeparator,
  useSidebar,
} from "@/components/ui/sidebar"
import { useAuth } from "@/lib/auth-context"
import { useAddChannel } from "@/lib/add-channel-context"
import { apiFetch } from "@/lib/api"
import { useAppVersion } from "@/lib/queries"
import type { AppVersion } from "@/lib/api-types"
import { toast } from "sonner"

interface NavItem {
  title: string
  path: string
  icon: LucideIcon
}

const NAV_ITEMS: NavItem[] = [
  { title: "监控面板", path: "/", icon: LayoutDashboard },
  { title: "渠道管理", path: "/channels", icon: Cable },
  { title: "上游状态", path: "/upstream-monitors", icon: RadioTower },
  { title: "渠道分组", path: "/groups", icon: Tags },
  { title: "收支账本", path: "/finance", icon: CircleDollarSign },
  {
    title: "上游动态同步",
    path: "/upstream-sync",
    icon: Workflow,
  },
  { title: "打码平台", path: "/captcha", icon: ShieldCheck },
  { title: "通知渠道", path: "/notifications", icon: Bell },
  { title: "请求网关", path: "/gateway", icon: Network },
  { title: "系统设置", path: "/settings", icon: Settings },
]

export function AppSidebar() {
  const location = useLocation()
  const { isMobile, setOpenMobile } = useSidebar()
  const { theme, setTheme } = useTheme()
  const { username, authDisabled, logout } = useAuth()
  const { openAdd } = useAddChannel()
  const appVersion = useAppVersion()
  const [mounted, setMounted] = useState(false)
  const [checkingVersion, setCheckingVersion] = useState(false)

  // 路由变化时收起移动端抽屉，避免遮住页面内容
  useEffect(() => {
    if (isMobile) setOpenMobile(false)
  }, [location.pathname, isMobile, setOpenMobile])

  const appTitle = appVersion.data?.title?.trim() || "中转上游监控"
  const version = appVersion.data?.version?.trim()
  const latestVersion = appVersion.data?.latest_version?.trim()
  const updateAvailable = Boolean(appVersion.data?.update_available && latestVersion)
  const updateURL =
    appVersion.data?.release_url?.trim() || appVersion.data?.repo_url?.trim()

  useEffect(() => setMounted(true), [])

  useEffect(() => {
    document.title = appTitle
  }, [appTitle])

  async function handleCheckVersion() {
    setCheckingVersion(true)
    try {
      const result = await apiFetch<AppVersion>("/version?force=1")
      appVersion.setData(result)
      if (result.update_error) {
        toast.error(result.update_error)
      } else if (result.update_available && result.latest_version) {
        toast.warning(`发现新版本 ${result.latest_version}`)
      } else {
        toast.success("当前已是最新版本")
      }
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "检测更新失败")
    } finally {
      setCheckingVersion(false)
    }
  }

  const isDark = mounted && theme === "dark"

  function isActive(item: NavItem) {
    if (item.path === "/") return location.pathname === "/"
    return (
      location.pathname === item.path ||
      location.pathname.startsWith(`${item.path}/`)
    )
  }

  return (
    <Sidebar collapsible="icon" variant="sidebar" className="ops-sidebar">
      <SidebarHeader className="ops-sidebar-header border-b border-sidebar-border">
        <div className="flex items-center gap-3 px-1 py-2 group-data-[collapsible=icon]:justify-center group-data-[collapsible=icon]:px-0">
          <div className="ops-brand-mark flex size-9 shrink-0 items-center justify-center rounded-none">
            <Activity className="size-4" strokeWidth={2.5} />
          </div>
          <div className="min-w-0 flex-1 group-data-[collapsible=icon]:hidden">
            <p className="ops-brand-title truncate text-base font-semibold tracking-tight text-sidebar-foreground text-balance">
              {appTitle}
            </p>
            {version ? (
              <p className="truncate text-[10px] leading-4 text-muted-foreground">
                <button
                  type="button"
                  className="font-medium underline-offset-2 hover:text-foreground hover:underline"
                  onClick={handleCheckVersion}
                  disabled={checkingVersion}
                  title="点击检测更新"
                >
                  {checkingVersion ? "检测中..." : `v${version}`}
                </button>
                {updateAvailable ? (
                  <a
                    href={updateURL || "https://github.com/qq501987847/upstream-ops"}
                    target="_blank"
                    rel="noopener noreferrer"
                    className="ml-1.5 font-medium text-emerald-600 underline-offset-2 hover:text-emerald-700 hover:underline"
                  >
                    有新版本 {latestVersion}
                  </a>
                ) : null}
              </p>
            ) : null}
          </div>
        </div>
      </SidebarHeader>

      <SidebarContent>
        <SidebarGroup>
          <SidebarGroupLabel className="ops-nav-kicker">导航</SidebarGroupLabel>
          <SidebarGroupContent>
            <SidebarMenu>
              {NAV_ITEMS.map((item) => {
                const Icon = item.icon
                return (
                  <SidebarMenuItem key={item.path}>
                    <SidebarMenuButton
                      asChild
                      isActive={isActive(item)}
                      tooltip={item.title}
                    >
                      <Link to={item.path}>
                        <Icon />
                        <span>{item.title}</span>
                      </Link>
                    </SidebarMenuButton>
                  </SidebarMenuItem>
                )
              })}
            </SidebarMenu>
          </SidebarGroupContent>
        </SidebarGroup>

        <SidebarGroup>
          <SidebarGroupLabel className="ops-nav-kicker">快捷操作</SidebarGroupLabel>
          <SidebarGroupContent>
            <SidebarMenu>
              <SidebarMenuItem>
                <SidebarMenuButton
                  tooltip="添加渠道"
                  onClick={openAdd}
                  className="active:scale-[0.96] transition-transform"
                >
                  <Plus />
                  <span>添加渠道</span>
                </SidebarMenuButton>
              </SidebarMenuItem>
            </SidebarMenu>
          </SidebarGroupContent>
        </SidebarGroup>
      </SidebarContent>

      <SidebarFooter className="ops-sidebar-footer border-t border-sidebar-border">
        <SidebarMenu>
          <SidebarMenuItem>
            <SidebarMenuButton asChild tooltip="GitHub 仓库">
              <a
                href="https://github.com/qq501987847/upstream-ops"
                target="_blank"
                rel="noopener noreferrer"
              >
                <Github />
                <span>GitHub 仓库</span>
              </a>
            </SidebarMenuButton>
          </SidebarMenuItem>

          <SidebarMenuItem>
            <SidebarMenuButton
              tooltip={isDark ? "切换浅色主题" : "切换深色主题"}
              onClick={() => setTheme(isDark ? "light" : "dark")}
            >
              {isDark ? <Moon /> : <Sun />}
              <span>{isDark ? "浅色主题" : "深色主题"}</span>
            </SidebarMenuButton>
          </SidebarMenuItem>

          {authDisabled ? null : (
            <>
              <SidebarSeparator className="mx-0" />
              <SidebarMenuItem>
                <SidebarMenuButton
                  tooltip={username ? `${username} · 退出登录` : "退出登录"}
                  onClick={logout}
                >
                  <LogOut />
                  <span>{username ? `${username} · 退出` : "退出登录"}</span>
                </SidebarMenuButton>
              </SidebarMenuItem>
            </>
          )}
        </SidebarMenu>
      </SidebarFooter>

      <SidebarRail />
    </Sidebar>
  )
}
