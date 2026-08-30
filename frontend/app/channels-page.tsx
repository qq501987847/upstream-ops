import { ChannelCards } from "@/components/monitor/channel-cards"
import { StableUpstreamOverview } from "@/components/monitor/stable-upstream-overview"

export default function ChannelsPage() {
  return (
    <section className="space-y-4">
      <header className="space-y-1">
        <h1 className="text-lg font-semibold text-foreground text-balance">
          渠道管理
        </h1>
        <p className="text-xs text-muted-foreground text-pretty">
          集中筛选、比较和维护所有上游渠道。
        </p>
      </header>
      <StableUpstreamOverview />
      <ChannelCards variant="table" />
    </section>
  )
}
