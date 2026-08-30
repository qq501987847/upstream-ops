import { UpstreamSyncSettings } from "@/components/settings/upstream-sync-settings"

export default function UpstreamSyncPage() {
  return (
    <section className="space-y-6">
      <header className="ops-page-header border-b pb-5 sm:pb-6">
        <p className="ops-eyebrow mb-2">Routing orchestration</p>
        <h1 className="text-2xl font-semibold tracking-[-0.025em] text-foreground text-balance sm:text-3xl">
          上游动态同步
        </h1>
        <p className="mt-2 max-w-2xl text-xs leading-5 text-muted-foreground text-pretty sm:text-sm">
          管理 Sub2API 目标上游、平台同步分组与应用记录。
        </p>
      </header>
      <UpstreamSyncSettings />
    </section>
  )
}
