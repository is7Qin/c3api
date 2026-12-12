// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

import { Progress as ProgressPrimitive } from "@base-ui/react/progress"

import { cn } from "@/lib/utils"

// shadcn 风格 Progress（@base-ui/react/progress，与项目其他基元同底座）。
//
// 为什么新增这个基元（P5 用户裁决）：成员额度要「已用 / 上限」的**进度条**，而
// keys.tsx 的 quota 是纯文本形态（用户明确不要复用它）。本项目 UI 基座是
// @base-ui/react 且已装（package.json "^1.9.0"）⇒ 用它的 Progress，不新造抽象、
// 也不引第三方进度条库。base-ui 只在 `components/ui/**` 层 import（web/AGENTS.md
// 的组件层边界），页面只消费本封装。
//
// 语义：`value`/`max` 受控；Indicator 的宽度由 base-ui 依据百分比自动内联设置
// （不用手写 style.width）。`value=null` = indeterminate（本仓额度场景不用，
// 但保留底座语义）。
function Progress({
  className,
  indicatorClassName,
  ...props
}: ProgressPrimitive.Root.Props & { indicatorClassName?: string }) {
  return (
    <ProgressPrimitive.Root
      data-slot="progress"
      className={cn("flex w-full flex-col gap-1", className)}
      {...props}
    >
      <ProgressPrimitive.Track
        data-slot="progress-track"
        className="relative h-2 w-full overflow-hidden rounded-full bg-muted"
      >
        <ProgressPrimitive.Indicator
          data-slot="progress-indicator"
          className={cn("block h-full rounded-full bg-primary transition-all", indicatorClassName)}
        />
      </ProgressPrimitive.Track>
    </ProgressPrimitive.Root>
  )
}

export { Progress }
