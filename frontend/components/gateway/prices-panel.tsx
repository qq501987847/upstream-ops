import { useEffect, useState } from "react"
import { Plus, Trash2 } from "lucide-react"
import { toast } from "sonner"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Card, CardContent } from "@/components/ui/card"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Switch } from "@/components/ui/switch"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table"
import { TableStateRow } from "@/components/table-state-row"
import { apiFetch } from "@/lib/api"
import type { ModelPeakWindow, ModelPriceOverride, ModelPriceTier } from "@/lib/api-types"
import {
  emptyPriceForm,
  mTokToPerToken,
  perTokenToMTok,
  type PriceFormState,
} from "./gateway-utils"

type PricesPanelProps = {
  busy: boolean
  prices: ModelPriceOverride[]
  priceForm: PriceFormState
  setPriceForm: (form: PriceFormState) => void
  onSavePrice: () => void
  onOpenDefaults: () => void
  onFillFromOverride: (p: ModelPriceOverride) => void
  onLoadPrices: () => void
}

function parseArray<T>(raw: string | undefined, fallback?: T[]): T[] {
  if (!raw?.trim()) return fallback ?? []
  try {
    const value: unknown = JSON.parse(raw)
    return Array.isArray(value) ? (value as T[]) : (fallback ?? [])
  } catch {
    return fallback ?? []
  }
}

function minuteToTime(value: number) {
  const n = Math.max(0, Math.min(1440, Math.round(Number(value) || 0)))
  if (n === 1440) return "24:00"
  return `${String(Math.floor(n / 60)).padStart(2, "0")}:${String(n % 60).padStart(2, "0")}`
}

function parseClockTime(value: string, allowDayEnd: boolean) {
  const match = /^(\d{1,2}):(\d{2})$/.exec(value.trim())
  if (!match) return null
  const hours = Number(match[1])
  const minutes = Number(match[2])
  if (hours === 24 && minutes === 0 && allowDayEnd) return 1440
  if (hours < 0 || hours > 23 || minutes < 0 || minutes > 59) return null
  return hours * 60 + minutes
}

function ClockTimeInput({
  value,
  allowDayEnd = false,
  placeholder,
  label,
  onChange,
}: {
  value: number
  allowDayEnd?: boolean
  placeholder: string
  label: string
  onChange: (value: number) => void
}) {
  const formatted = minuteToTime(value)
  const [draft, setDraft] = useState(formatted)

  useEffect(() => setDraft(formatted), [formatted])

  const updateDraft = (next: string) => {
    setDraft(next)
    const parsed = parseClockTime(next, allowDayEnd)
    if (parsed != null) onChange(parsed)
  }

  const normalizeDraft = () => {
    const parsed = parseClockTime(draft, allowDayEnd)
    if (parsed == null) {
      setDraft(formatted)
      toast.error(allowDayEnd ? "时间格式应为 HH:MM，日终可填 24:00" : "时间格式应为 HH:MM")
      return
    }
    onChange(parsed)
    setDraft(minuteToTime(parsed))
  }

  return (
    <Input
      type="text"
      inputMode="numeric"
      aria-label={label}
      placeholder={placeholder}
      pattern={allowDayEnd ? "(?:(?:[01][0-9]|2[0-3]):[0-5][0-9]|24:00)" : "(?:[01][0-9]|2[0-3]):[0-5][0-9]"}
      value={draft}
      onChange={(event) => updateDraft(event.target.value)}
      onBlur={normalizeDraft}
      onKeyDown={(event) => {
        if (event.key === "Enter") event.currentTarget.blur()
      }}
    />
  )
}

function cnyLabel(currency: string | undefined) {
  return currency === "CNY_EQ_USD" || currency === "RMB" || currency === "CNY"
    ? "人民币（内部 1:1）"
    : "USD"
}

export function PricesPanel({
  busy,
  prices,
  priceForm,
  setPriceForm,
  onSavePrice,
  onOpenDefaults,
  onFillFromOverride,
  onLoadPrices,
}: PricesPanelProps) {
  const tiers = parseArray<ModelPriceTier>(priceForm.tiers_json)
  const windows = parseArray<ModelPeakWindow>(priceForm.peak_windows_json)
  const patchForm = (patch: Partial<PriceFormState>) => setPriceForm({ ...priceForm, ...patch })
  const writeTiers = (next: ModelPriceTier[]) => patchForm({ tiers_json: JSON.stringify(next) })
  const writeWindows = (next: ModelPeakWindow[]) => patchForm({ peak_windows_json: JSON.stringify(next) })
  const updateTier = (index: number, patch: Partial<ModelPriceTier>) =>
    writeTiers(tiers.map((tier, i) => (i === index ? { ...tier, ...patch } : tier)))
  const addTier = () => {
    const previous = tiers[tiers.length - 1]
    const min = previous && previous.max_input_tokens > 0 ? previous.max_input_tokens : 0
    writeTiers([
      ...tiers,
      {
        min_input_tokens: min,
        max_input_tokens: 0,
        input_price_per_token: mTokToPerToken(priceForm.input_mtok),
        output_price_per_token: mTokToPerToken(priceForm.output_mtok),
        cache_creation_price_per_token: mTokToPerToken(priceForm.cache_create_mtok),
        cache_read_price_per_token: mTokToPerToken(priceForm.cache_read_mtok),
      },
    ])
  }
  const updateWindow = (index: number, patch: Partial<ModelPeakWindow>) =>
    writeWindows(windows.map((window, i) => (i === index ? { ...window, ...patch } : window)))
  const addWindow = () =>
    writeWindows([
      ...windows,
      {
        weekdays: [1, 2, 3, 4, 5],
        start_minute: 9 * 60,
        end_minute: 18 * 60,
        timezone: "Asia/Shanghai",
        multiplier: 2,
      },
    ])

  return (
    <div className="space-y-4">
      <Card className="overflow-hidden border-border shadow-none">
        <CardContent className="space-y-5 p-4 sm:p-5">
          <p className="text-sm leading-6 text-muted-foreground">
            价格覆盖优先于系统默认价。基础价格单位是每百万 token，保存时按每 token 存储。
            人民币价格按 1:1 数值计入内部余额，不读取汇率。
          </p>

          <div className="grid gap-2 sm:grid-cols-2 lg:grid-cols-3">
            <div className="space-y-1">
              <Label className="text-xs">模型名</Label>
              <Input placeholder="deepseek-v4-flash" value={priceForm.model_name} onChange={(e) => patchForm({ model_name: e.target.value })} />
            </div>
            <div className="space-y-1">
              <Label className="text-xs">价格单位</Label>
              <select className="border-input bg-background flex h-9 w-full rounded-md border px-3 text-sm" value={priceForm.currency} onChange={(e) => patchForm({ currency: e.target.value })}>
                <option value="CNY_EQ_USD">人民币（内部 1:1）</option>
                <option value="USD">USD</option>
              </select>
            </div>
            {([
              ["输入 / MTok", "input_mtok"],
              ["输出 / MTok", "output_mtok"],
              ["缓存创建 / MTok", "cache_create_mtok"],
              ["缓存读取 / MTok", "cache_read_mtok"],
            ] as const).map(([label, key]) => (
              <div className="space-y-1" key={key}>
                <Label className="text-xs">{label}</Label>
                <Input type="number" min="0" step="0.000001" value={priceForm[key]} onChange={(e) => patchForm({ [key]: e.target.value })} />
              </div>
            ))}
            <div className="flex items-end gap-2 pb-1">
              <div className="flex items-center gap-2">
                <Switch checked={priceForm.enabled} onCheckedChange={(v) => patchForm({ enabled: v })} />
                <Label className="text-sm">启用覆盖</Label>
              </div>
            </div>
          </div>

          <section className="space-y-3 rounded-md border border-border/70 p-3">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <div>
                <h3 className="text-sm font-medium">输入上下文阶梯</h3>
                <p className="text-[11px] leading-5 text-muted-foreground">按新鲜输入 + 缓存读写 token 选择；上限为开区间，0 表示不限。</p>
              </div>
              <Button type="button" size="sm" variant="outline" onClick={addTier} disabled={busy}><Plus className="size-3.5" /> 添加阶梯</Button>
            </div>
            {tiers.length === 0 ? <p className="text-xs text-muted-foreground">未设置阶梯，所有上下文使用基础价格。</p> : (
              <div className="space-y-2">
                {tiers.map((tier, index) => (
                  <div className="grid gap-2 rounded-md bg-muted/30 p-2 sm:grid-cols-7" key={`${index}-${tier.min_input_tokens}`}>
                    <div className="space-y-1"><Label className="text-[11px]">起始 token</Label><Input type="number" min="0" value={tier.min_input_tokens} onChange={(e) => updateTier(index, { min_input_tokens: Number(e.target.value) || 0 })} /></div>
                    <div className="space-y-1"><Label className="text-[11px]">结束 token</Label><Input type="number" min="0" value={tier.max_input_tokens} onChange={(e) => updateTier(index, { max_input_tokens: Number(e.target.value) || 0 })} /></div>
                    {([
                      ["输入", "input_price_per_token"],
                      ["输出", "output_price_per_token"],
                      ["缓存写", "cache_creation_price_per_token"],
                      ["缓存读", "cache_read_price_per_token"],
                    ] as const).map(([label, key]) => (
                      <div className="space-y-1" key={key}><Label className="text-[11px]">{label} / MTok</Label><Input type="number" min="0" step="0.000001" value={perTokenToMTok(tier[key])} onChange={(e) => updateTier(index, { [key]: mTokToPerToken(e.target.value) })} /></div>
                    ))}
                    <div className="flex items-end justify-end"><Button type="button" size="icon" variant="ghost" title="删除阶梯" onClick={() => writeTiers(tiers.filter((_, i) => i !== index))}><Trash2 className="size-4" /></Button></div>
                  </div>
                ))}
              </div>
            )}
          </section>

          <section className="space-y-3 rounded-md border border-border/70 p-3">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <div>
                <h3 className="text-sm font-medium">晚高峰 / 闲时</h3>
                <p className="text-[11px] leading-5 text-muted-foreground">时间按窗口时区解释；星期一到日为 1 到 7。重叠窗口取较高倍率。</p>
              </div>
              <Button type="button" size="sm" variant="outline" onClick={addWindow} disabled={busy}><Plus className="size-3.5" /> 添加窗口</Button>
            </div>
            {windows.length === 0 ? <p className="text-xs text-muted-foreground">未设置晚高峰窗口，始终使用基础价格。</p> : (
              <div className="space-y-2">
                {windows.map((window, index) => (
                  <div className="grid gap-2 rounded-md bg-muted/30 p-2 sm:grid-cols-5" key={`${index}-${window.start_minute}`}>
                    <div className="space-y-1"><Label className="text-[11px]">星期（1-7）</Label><Input value={(window.weekdays ?? []).join(",")} placeholder="1,2,3,4,5；空=每天" onChange={(e) => updateWindow(index, { weekdays: e.target.value.split(",").map((v) => Number(v.trim())).filter((v) => Number.isInteger(v) && v >= 1 && v <= 7) })} /></div>
                    <div className="space-y-1"><Label className="text-[11px]">开始</Label><ClockTimeInput value={window.start_minute} placeholder="09:00" label="开始时间" onChange={(value) => updateWindow(index, { start_minute: value })} /></div>
                    <div className="space-y-1"><Label className="text-[11px]">结束</Label><ClockTimeInput value={window.end_minute} allowDayEnd placeholder="18:00 或 24:00" label="结束时间" onChange={(value) => updateWindow(index, { end_minute: value })} /></div>
                    <div className="space-y-1"><Label className="text-[11px]">价格倍率</Label><Input type="number" min="0.01" step="0.01" value={window.multiplier} onChange={(e) => updateWindow(index, { multiplier: Number(e.target.value) || 1 })} /></div>
                    <div className="flex items-end justify-end gap-1"><Input className="max-w-40" value={window.timezone ?? "Asia/Shanghai"} onChange={(e) => updateWindow(index, { timezone: e.target.value })} aria-label="窗口时区" /><Button type="button" size="icon" variant="ghost" title="删除窗口" onClick={() => writeWindows(windows.filter((_, i) => i !== index))}><Trash2 className="size-4" /></Button></div>
                  </div>
                ))}
              </div>
            )}
          </section>

          <div className="flex flex-wrap gap-2">
            <Button onClick={() => void onSavePrice()} disabled={busy}>保存价格覆盖</Button>
            <Button variant="outline" onClick={() => void onOpenDefaults()} disabled={busy}>查看系统默认价</Button>
            <Button variant="ghost" onClick={() => setPriceForm(emptyPriceForm())} disabled={busy}>清空表单</Button>
          </div>

          <div className="overflow-x-auto">
            <Table className="min-w-[760px]">
              <TableHeader><TableRow><TableHead>模型</TableHead><TableHead>单位</TableHead><TableHead>输入 / MTok</TableHead><TableHead>输出 / MTok</TableHead><TableHead>缓存读写</TableHead><TableHead>规则</TableHead><TableHead>状态</TableHead><TableHead /></TableRow></TableHeader>
              <TableBody>
                {prices.map((p) => {
                  const pTiers = p.tiers?.length ? p.tiers : parseArray<ModelPriceTier>(p.tiers_json)
                  const pWindows = p.peak_windows?.length ? p.peak_windows : parseArray<ModelPeakWindow>(p.peak_windows_json)
                  return (
                    <TableRow key={p.id} className="cursor-pointer" onClick={() => onFillFromOverride(p)}>
                      <TableCell className="font-medium">{p.model_name}</TableCell><TableCell className="text-xs">{cnyLabel(p.currency)}</TableCell><TableCell className="text-xs">{perTokenToMTok(p.input_price_per_token)}</TableCell><TableCell className="text-xs">{perTokenToMTok(p.output_price_per_token)}</TableCell><TableCell className="text-xs">{perTokenToMTok(p.cache_creation_price_per_token)} / {perTokenToMTok(p.cache_read_price_per_token)}</TableCell>
                      <TableCell className="space-x-1">{pTiers.length > 0 ? <Badge variant="outline">阶梯 {pTiers.length}</Badge> : null}{pWindows.length > 0 ? <Badge variant="outline">峰谷 {pWindows.length}</Badge> : null}{pTiers.length === 0 && pWindows.length === 0 ? <span className="text-xs text-muted-foreground">基础</span> : null}</TableCell>
                      <TableCell><Badge variant={p.enabled ? "default" : "secondary"}>{p.enabled ? "启用" : "禁用"}</Badge></TableCell>
                      <TableCell className="text-right"><Button size="sm" variant="outline" onClick={async (e) => { e.stopPropagation(); try { await apiFetch(`/gateway/prices/${p.id}`, { method: "DELETE" }); toast.success("已删除覆盖"); await onLoadPrices() } catch (err) { toast.error(err instanceof Error ? err.message : "删除失败") } }}>删除</Button></TableCell>
                    </TableRow>
                  )
                })}
                {prices.length === 0 && <TableStateRow colSpan={8} variant="empty">暂无价格覆盖，计费使用系统内置默认价</TableStateRow>}
              </TableBody>
            </Table>
          </div>
        </CardContent>
      </Card>
    </div>
  )
}
