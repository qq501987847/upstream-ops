"use client"

import { useMemo, useState } from "react"
import { CircleDollarSign, Pencil, Plus, Trash2, WalletCards } from "lucide-react"
import { toast } from "sonner"
import { Button } from "@/components/ui/button"
import { Card, CardContent } from "@/components/ui/card"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { Textarea } from "@/components/ui/textarea"
import { TableStateRow } from "@/components/table-state-row"
import { apiFetch } from "@/lib/api"
import { dateTime, money } from "@/lib/format"
import { useChannels, useFinance } from "@/lib/queries"
import type { FinanceEntry, FinanceEntryKind, FinancePaymentMethod } from "@/lib/api-types"

const KIND_LABEL: Record<FinanceEntryKind, string> = {
  recharge: "平台充值",
  income: "收入",
  expense: "其它支出",
  refund: "退款",
}

const KIND_TONE: Record<FinanceEntryKind, string> = {
  recharge: "bg-brand/10 text-brand",
  income: "bg-success/10 text-success",
  expense: "bg-danger/10 text-danger",
  refund: "bg-warning/10 text-warning",
}

const PAYMENT_LABEL: Record<FinancePaymentMethod, string> = {
  wechat: "微信",
  alipay: "支付宝",
  bank: "银行卡",
  cash: "现金",
  other: "其它",
}

type Draft = {
  channel_id: string
  kind: FinanceEntryKind
  amount: string
  currency: string
  payment_method: FinancePaymentMethod
  note: string
  occurred_at: string
}

function localInputTime(value?: string) {
  const date = value ? new Date(value) : new Date()
  const offset = date.getTimezoneOffset() * 60_000
  return new Date(date.getTime() - offset).toISOString().slice(0, 16)
}

function entryDraft(entry?: FinanceEntry): Draft {
  return {
    channel_id: entry?.channel_id ? String(entry.channel_id) : "none",
    kind: entry?.kind ?? "recharge",
    amount: entry ? String(entry.amount) : "",
    currency: entry?.currency ?? "CNY",
    payment_method: entry?.payment_method ?? "wechat",
    note: entry?.note ?? "",
    occurred_at: localInputTime(entry?.occurred_at),
  }
}

function SummaryCard({ label, value, tone = "text-foreground" }: { label: string; value: number; tone?: string }) {
  return (
    <Card className="gap-0 rounded-lg border-border shadow-none">
      <CardContent className="p-3 sm:p-4">
        <p className="text-xs text-muted-foreground">{label}</p>
        <p className={`mt-1 text-xl font-semibold tabular-nums sm:text-2xl ${tone}`}>{ledgerMoney(value)}</p>
      </CardContent>
    </Card>
  )
}

function ledgerMoney(value: number, currency = "CNY") {
  return new Intl.NumberFormat("zh-CN", { style: "currency", currency, minimumFractionDigits: 2 }).format(value)
}

export default function FinancePage() {
  const [channelID, setChannelID] = useState<string>("all")
  const [dialogOpen, setDialogOpen] = useState(false)
  const [editing, setEditing] = useState<FinanceEntry | null>(null)
  const [draft, setDraft] = useState<Draft>(entryDraft())
  const [saving, setSaving] = useState(false)
  const finance = useFinance(channelID === "all" ? undefined : Number(channelID))
  const channels = useChannels()
  const overview = finance.data

  const channelNames = useMemo(
    () => new Map((channels.data ?? []).map((channel) => [channel.id, channel.name])),
    [channels.data],
  )

  function openCreate() {
    setEditing(null)
    setDraft(entryDraft())
    setDialogOpen(true)
  }

  function openEdit(entry: FinanceEntry) {
    setEditing(entry)
    setDraft(entryDraft(entry))
    setDialogOpen(true)
  }

  async function saveEntry() {
    const amount = Number(draft.amount)
    if (!Number.isFinite(amount) || amount <= 0) {
      toast.error("金额必须大于 0")
      return
    }
    setSaving(true)
    try {
      const payload = {
        channel_id: draft.channel_id === "none" ? null : Number(draft.channel_id),
        kind: draft.kind,
        amount,
        currency: draft.currency.trim() || "USD",
        payment_method: draft.payment_method,
        note: draft.note.trim(),
        occurred_at: new Date(draft.occurred_at).toISOString(),
      }
      await apiFetch(editing ? `/finance/${editing.id}` : "/finance", {
        method: editing ? "PUT" : "POST",
        body: JSON.stringify(payload),
      })
      toast.success(editing ? "流水已更新" : "流水已记录")
      setDialogOpen(false)
      finance.refetch()
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "保存失败")
    } finally {
      setSaving(false)
    }
  }

  async function removeEntry(entry: FinanceEntry) {
    if (!window.confirm(`删除 ${KIND_LABEL[entry.kind]} ${money(entry.amount)}？`)) return
    try {
      await apiFetch(`/finance/${entry.id}`, { method: "DELETE" })
      toast.success("流水已删除")
      finance.refetch()
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "删除失败")
    }
  }

  const summary = overview?.summary

  return (
    <section className="space-y-4">
      <header className="flex flex-col gap-3 sm:flex-row sm:items-end sm:justify-between">
        <div className="space-y-1">
          <h1 className="text-lg font-semibold text-foreground">收支账本</h1>
          <p className="text-xs text-muted-foreground">按平台记录实际付款、收入与退款；账本按人民币记账，上游累计消耗独立显示。</p>
        </div>
        <Button size="sm" onClick={openCreate}><Plus />记录流水</Button>
      </header>

      <div className="flex flex-col gap-2 sm:flex-row sm:items-center sm:justify-between">
        <Select value={channelID} onValueChange={setChannelID}>
          <SelectTrigger className="w-full sm:w-60"><SelectValue placeholder="全部平台" /></SelectTrigger>
          <SelectContent>
            <SelectItem value="all">全部平台</SelectItem>
            {(channels.data ?? []).map((channel) => <SelectItem key={channel.id} value={String(channel.id)}>{channel.name}</SelectItem>)}
          </SelectContent>
        </Select>
        <span className="text-xs text-muted-foreground tabular-nums">{overview?.entries.length ?? 0} 条现金流水</span>
      </div>

      <div className="grid grid-cols-2 gap-2.5 lg:grid-cols-3 xl:grid-cols-6">
        <SummaryCard label="平台充值" value={summary?.recharge ?? 0} tone="text-brand" />
        <SummaryCard label="收入" value={summary?.income ?? 0} tone="text-success" />
        <SummaryCard label="其它支出" value={summary?.expense ?? 0} tone="text-danger" />
        <SummaryCard label="退款" value={summary?.refund ?? 0} tone="text-warning" />
        <SummaryCard label="净现金流" value={summary?.net_cash_flow ?? 0} tone={(summary?.net_cash_flow ?? 0) >= 0 ? "text-success" : "text-danger"} />
        <SummaryCard label="上游累计消耗" value={summary?.total_cost ?? 0} tone="text-muted-foreground" />
      </div>

      <div className="grid gap-4 xl:grid-cols-[minmax(0,1fr)_22rem]">
        <div className="overflow-hidden rounded-lg border border-border bg-background">
          <div className="flex items-center gap-2 border-b px-3 py-2.5">
            <WalletCards className="size-4 text-muted-foreground" />
            <h2 className="text-sm font-semibold">流水明细</h2>
          </div>
          <div className="overflow-x-auto">
            <Table className="min-w-[760px] text-xs">
              <TableHeader><TableRow>
                <TableHead className="h-9">时间</TableHead><TableHead className="h-9">平台</TableHead><TableHead className="h-9">类型</TableHead><TableHead className="h-9">收支方式</TableHead><TableHead className="h-9 text-right">金额</TableHead><TableHead className="h-9">备注</TableHead><TableHead className="h-9 text-right">操作</TableHead>
              </TableRow></TableHeader>
              <TableBody>
                {finance.loading ? <TableStateRow colSpan={7} variant="loading" /> : finance.error ? <TableStateRow colSpan={7} variant="error">{finance.error}</TableStateRow> : !overview?.entries.length ? <TableStateRow colSpan={7} variant="empty">暂无现金流水，先补录历史充值或记录下一笔付款。</TableStateRow> : overview.entries.map((entry) => (
                  <TableRow key={entry.id}>
                    <TableCell className="whitespace-nowrap text-muted-foreground">{dateTime(entry.occurred_at)}</TableCell>
                    <TableCell className="font-medium">{entry.channel_id ? channelNames.get(entry.channel_id) ?? overview.channel_names[String(entry.channel_id)] ?? "已删除平台" : "未归属平台"}</TableCell>
                    <TableCell><span className={`inline-flex rounded-md px-2 py-0.5 font-medium ${KIND_TONE[entry.kind]}`}>{KIND_LABEL[entry.kind]}</span></TableCell>
                    <TableCell>{PAYMENT_LABEL[entry.payment_method] ?? "其它"}</TableCell>
                    <TableCell className="text-right font-medium tabular-nums">{ledgerMoney(entry.amount, entry.currency)}</TableCell>
                    <TableCell className="max-w-64 truncate text-muted-foreground" title={entry.note}>{entry.note || "—"}</TableCell>
                    <TableCell className="text-right"><div className="inline-flex gap-1"><Button variant="ghost" size="icon-sm" title="编辑流水" aria-label="编辑流水" onClick={() => openEdit(entry)}><Pencil /></Button><Button variant="ghost" size="icon-sm" title="删除流水" aria-label="删除流水" className="text-danger hover:text-danger" onClick={() => removeEntry(entry)}><Trash2 /></Button></div></TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </div>
        </div>

        <div className="overflow-hidden rounded-lg border border-border bg-background">
          <div className="flex items-center gap-2 border-b px-3 py-2.5"><CircleDollarSign className="size-4 text-muted-foreground" /><h2 className="text-sm font-semibold">平台汇总</h2></div>
          <div className="divide-y">
            {(overview?.channels ?? []).length === 0 ? <p className="px-3 py-8 text-center text-xs text-muted-foreground">暂无汇总数据</p> : overview?.channels.map((item) => (
              <div className="space-y-2 px-3 py-3" key={item.channel_id ?? "unassigned"}>
                <div className="flex items-center justify-between gap-3"><span className="min-w-0 truncate text-sm font-medium">{item.channel_name}</span><span className={(item.net_cash_flow >= 0 ? "text-success" : "text-danger") + " shrink-0 text-sm font-semibold tabular-nums"}>{ledgerMoney(item.net_cash_flow)}</span></div>
                <div className="grid grid-cols-2 gap-x-3 gap-y-1 text-[11px] text-muted-foreground"><span>充值 {ledgerMoney(item.recharge)}</span><span>收入 {ledgerMoney(item.income)}</span><span>支出 {ledgerMoney(item.expense)}</span><span>消耗 {money(item.total_cost)}</span></div>
              </div>
            ))}
          </div>
        </div>
      </div>

      <Dialog open={dialogOpen} onOpenChange={setDialogOpen}>
        <DialogContent>
          <DialogHeader><DialogTitle>{editing ? "编辑流水" : "记录流水"}</DialogTitle><DialogDescription>账本统一按人民币记录；充值是现金流出，收入、退款是现金流入。</DialogDescription></DialogHeader>
          <div className="grid gap-4">
            <div className="grid gap-2"><Label>平台</Label><Select value={draft.channel_id} onValueChange={(value) => setDraft((current) => ({ ...current, channel_id: value }))}><SelectTrigger><SelectValue /></SelectTrigger><SelectContent><SelectItem value="none">未归属平台</SelectItem>{(channels.data ?? []).map((channel) => <SelectItem key={channel.id} value={String(channel.id)}>{channel.name}</SelectItem>)}</SelectContent></Select></div>
            <div className="grid grid-cols-2 gap-3"><div className="grid gap-2"><Label>类型</Label><Select value={draft.kind} onValueChange={(value) => setDraft((current) => ({ ...current, kind: value as FinanceEntryKind }))}><SelectTrigger><SelectValue /></SelectTrigger><SelectContent>{(Object.keys(KIND_LABEL) as FinanceEntryKind[]).map((kind) => <SelectItem key={kind} value={kind}>{KIND_LABEL[kind]}</SelectItem>)}</SelectContent></Select></div><div className="grid gap-2"><Label htmlFor="finance-amount">金额</Label><Input id="finance-amount" type="number" min="0" step="0.01" value={draft.amount} onChange={(event) => setDraft((current) => ({ ...current, amount: event.target.value }))} /></div></div>
            <div className="grid gap-2"><Label>收支方式</Label><Select value={draft.payment_method} onValueChange={(value) => setDraft((current) => ({ ...current, payment_method: value as FinancePaymentMethod }))}><SelectTrigger><SelectValue /></SelectTrigger><SelectContent>{(Object.keys(PAYMENT_LABEL) as FinancePaymentMethod[]).map((method) => <SelectItem key={method} value={method}>{PAYMENT_LABEL[method]}</SelectItem>)}</SelectContent></Select></div>
            <div className="grid gap-2"><Label htmlFor="finance-occurred-at">发生时间</Label><Input id="finance-occurred-at" type="datetime-local" value={draft.occurred_at} onChange={(event) => setDraft((current) => ({ ...current, occurred_at: event.target.value }))} /></div>
            <div className="grid gap-2"><Label htmlFor="finance-note">备注</Label><Textarea id="finance-note" maxLength={1024} value={draft.note} onChange={(event) => setDraft((current) => ({ ...current, note: event.target.value }))} placeholder="支付方式、订单号或说明" /></div>
          </div>
          <DialogFooter><Button variant="outline" onClick={() => setDialogOpen(false)}>取消</Button><Button disabled={saving} onClick={saveEntry}>{saving ? "保存中..." : "保存"}</Button></DialogFooter>
        </DialogContent>
      </Dialog>
    </section>
  )
}
