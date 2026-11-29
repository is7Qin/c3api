// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

import { useQuery } from '@tanstack/react-query'
import { userApi } from '@/lib/api/client'
import type { components } from '@/lib/api/schema.d.ts'

// 公开配置查询键（GET /api/user/auth/captcha）：hook 与「设置页保存 captcha 后要重取」的
// 调用方共用这一处字面量（照 use-features.ts 的 FEATURES_QUERY_KEY）。
export const CAPTCHA_QUERY_KEY = ['user', 'captcha'] as const

export type CaptchaChallenge = components['schemas']['CaptchaChallenge']

// 人机验证公开配置的唯一读取入口：三个未登录页（登录 / 注册 / 忘记密码）共用同一 query key，
// 由 react-query 去重。staleTime 与 gcTime 都无限：成功值在一个页面生命周期内只取一次
// （刷新页面才重取）；设置页保存 `captcha` 后按 CAPTCHA_QUERY_KEY 定向失效，管理员当前
// 会话即时生效。失败沿用全局 retry: 0 与 401 拦截；失败不会被当作成功值缓存（新观察者
// 挂载时重新请求一次，自愈）。
//
// **没有 `enabled`**——这是照 use-features.ts 时唯一必须排除的一行（那里的
// `enabled: Boolean(userAuth.getToken())` 是给登录后控制台的）。captcha 配置的消费者恰恰是
// **未登录页**（R3）：带上那个门 ⇒ 查询永不发出 ⇒ widget 永不渲染 ⇒ 开了 captcha 的部署
// 全员 400。省略 = 默认 true。
export function useCaptchaConfig(): {
  challenge: CaptchaChallenge | undefined
  // 已确定失败（服务端不可达/5xx）：页面据此渲染「暂不可用 + 重试」，不得当成「该面关闭」。
  failed: boolean
  retry: () => void
} {
  const q = useQuery({
    queryKey: CAPTCHA_QUERY_KEY,
    queryFn: () => userApi.getCaptchaChallenge(),
    staleTime: Infinity,
    gcTime: Infinity,
  })
  return {
    challenge: q.data,
    failed: q.isError,
    retry: () => void q.refetch(),
  }
}
