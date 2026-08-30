import { CircleHelp } from "lucide-react"

import { upstreamPlatformIcon } from "@/lib/upstream-platform"
import { cn } from "@/lib/utils"

interface UpstreamPlatformIconProps {
  platform?: string
  className?: string
}

export function UpstreamPlatformIcon({
  platform,
  className,
}: UpstreamPlatformIconProps) {
  const icon = upstreamPlatformIcon(platform)

  if (!icon) {
    return (
      <CircleHelp
        className={cn("shrink-0 text-muted-foreground", className)}
        aria-hidden="true"
      />
    )
  }

  return (
    <img
      src={icon.iconSrc}
      alt=""
      className={cn(
        "shrink-0 object-contain",
        icon.monochrome && "dark:invert",
        className,
      )}
      aria-hidden="true"
    />
  )
}
