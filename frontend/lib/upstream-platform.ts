import antigravityIcon from "@lobehub/icons-static-svg/icons/antigravity-color.svg?url"
import claudeIcon from "@lobehub/icons-static-svg/icons/claude-color.svg?url"
import geminiIcon from "@lobehub/icons-static-svg/icons/gemini-color.svg?url"
import grokIcon from "@lobehub/icons-static-svg/icons/grok.svg?url"
import openAIIcon from "@lobehub/icons-static-svg/icons/openai.svg?url"

export const upstreamPlatformOptions = [
  { value: "anthropic", label: "Anthropic", iconSrc: claudeIcon, monochrome: false },
  { value: "openai", label: "OpenAI", iconSrc: openAIIcon, monochrome: true },
  { value: "gemini", label: "Gemini", iconSrc: geminiIcon, monochrome: false },
  { value: "grok", label: "Grok", iconSrc: grokIcon, monochrome: true },
  {
    value: "antigravity",
    label: "Antigravity",
    iconSrc: antigravityIcon,
    monochrome: false,
  },
] as const

export type UpstreamPlatform = (typeof upstreamPlatformOptions)[number]["value"]

/** 平台徽章配色，渠道分组等场景共用。 */
export const groupPlatformClassName: Record<UpstreamPlatform, string> = {
  openai: "bg-emerald-500/10 text-emerald-700 ring-emerald-500/25 dark:text-emerald-300",
  anthropic: "bg-orange-500/10 text-orange-700 ring-orange-500/25 dark:text-orange-300",
  gemini: "bg-blue-500/10 text-blue-700 ring-blue-500/25 dark:text-blue-300",
  grok: "bg-zinc-500/10 text-zinc-700 ring-zinc-500/25 dark:text-zinc-300",
  antigravity: "bg-violet-500/10 text-violet-700 ring-violet-500/25 dark:text-violet-300",
}

export function normalizeUpstreamPlatform(value?: string) {
  return (value ?? "").trim().toLowerCase()
}

export function isUpstreamPlatform(value?: string): value is UpstreamPlatform {
  const normalized = normalizeUpstreamPlatform(value)
  return upstreamPlatformOptions.some((item) => item.value === normalized)
}

export function upstreamPlatformIcon(value?: string) {
  const normalized = normalizeUpstreamPlatform(value)
  return upstreamPlatformOptions.find((item) => item.value === normalized)
}

export function upstreamPlatformLabel(value?: string) {
  const normalized = normalizeUpstreamPlatform(value)
  return (
    upstreamPlatformOptions.find((item) => item.value === normalized)?.label ??
    value ??
    "未分类"
  )
}

export function rateSnapshotPlatforms(rate: {
  model_name: string
  description?: string
  platforms?: string[]
}): UpstreamPlatform[] {
  const platforms = (rate.platforms ?? [])
    .map(normalizeUpstreamPlatform)
    .filter(isUpstreamPlatform)
  if (platforms.length > 0) return [...new Set(platforms)]

  const text = `${rate.model_name} ${rate.description ?? ""}`.toLowerCase()
  if (/(?:antigravity|反重力)/i.test(text)) return ["antigravity"]
  if (/(?:claude|anthropic|kiro)/i.test(text)) return ["anthropic"]
  if (/(?:gemini|google[ -]?ai|vertex[ -]?ai)/i.test(text)) return ["gemini"]
  if (/(?:grok|x\.ai|\bxai\b)/i.test(text)) return ["grok"]
  return ["openai"]
}
