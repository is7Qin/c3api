// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 邀请提示条（spec org-member-selfservice S4 / A10 / U2）：顶部胶囊下方**一条**（单个 Alert），
// 只在 `/user` 面（`/user` 精确或 `/user/` 前缀）+ 已登录时渲染；没有可操作的 pending 邀请
// ⇒ 返回 `null`（不占位）。
//
// 形态约束（web/AGENTS.md / recon C8）：复用既有 `components/ui/alert.tsx`（`Alert` +
// `AlertAction`），**不**新建 Banner/Notice 层、不改 `ui/**`。
//
// 数据：`GET /api/user/me/invitations`（列表只含 pending）。`id` 仅用于会话面定位——
// 授权仍由服务端事务闭包按登录邮箱判定（歧义 409），前端不复制任何收件人判据。
//   - 接受成功 ⇒ 失效 `['user','me','org']`/`['user','me','invitations']`/`['user','org']`
//     三个前缀键（`INVITATION_ACCEPT_INVALIDATE_KEYS`）+ toast；
//   - 失败 ⇒ 行内展示（`actionMut.isError`），不弹 toast、不清条目；
//   - 拒绝 ⇒ 本地移除（`resolved`）+ 失效本人邀请列表。
// 纯逻辑（路径判据 / pending 过滤 / 过期判断 / ≤3 截断 / 请求体 / 失效键清单）在
// `lib/invitations.ts`（`node --test` 覆盖，见 `invitations.test.ts`）。

import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { useLocation } from 'react-router-dom'
import { Mail } from 'lucide-react'
import { useTranslation } from 'react-i18next'

import { userApi } from '@/lib/api/client'
import { userAuth } from '@/lib/auth'
import {
  INVITATION_ACCEPT_INVALIDATE_KEYS,
  MY_INVITATIONS_QUERY_KEY,
  inviteBannerView,
  invitationActionBody,
  isInviteBannerPath,
} from '@/lib/invitations'
import { Alert, AlertAction, AlertDescription, AlertTitle } from '@/components/ui/alert'
import { Button } from '@/components/ui/button'
import { toast } from '@/components/ui/toast'
import { formatDateTime } from '@/components/fmt'

// errMsg 失败行内展示的统一文本（与页面的 errMsg 同形）。
const errMsg = (err: unknown): string => (err instanceof Error ? err.message : String(err))

// InviteBanner 会话面邀请提示条。`AppShell` 在 `</header>` 之后、内容区之前挂一次。
export function InviteBanner() {
  const { t } = useTranslation()
  const location = useLocation()
  const qc = useQueryClient()

  // 渲染面判据：仅 /user 面 + 已登录（无 token 不发请求，避免登出竞态打 401）。
  const onUserPath = isInviteBannerPath(location.pathname)
  const loggedIn = Boolean(userAuth.getToken())
  const invitesQ = useQuery({
    queryKey: MY_INVITATIONS_QUERY_KEY,
    queryFn: () => userApi.listMyInvitations(),
    enabled: onUserPath && loggedIn,
    staleTime: 60_000,
  })

  // 已在本会话处理成功的邀请（接受/拒绝）先本地移除，再由失效后的重取收敛——拒绝成功
  // 只需要「不再显示」，无需等列表重新拉回。
  const [resolved, setResolved] = useState<ReadonlySet<number>>(() => new Set())
  // 过期判断用的时间在挂载时固定一次（渲染期不读时钟——与统计页 `mountedMs` 同纪律）。
  const [nowMs] = useState(() => Date.now())
  const items = (invitesQ.data?.invitations ?? []).filter(inv => !resolved.has(inv.id))
  const { shown, more } = inviteBannerView(items, nowMs)

  const actionMut = useMutation({
    // body 只发 `{id}`（id 与 token 恰一；token 只属于邮件链接/外部脚本）。
    mutationFn: (input: { id: number; action: 'accept' | 'decline' }) =>
      input.action === 'accept'
        ? userApi.acceptInvitation(invitationActionBody(input.id))
        : userApi.declineInvitation(invitationActionBody(input.id)),
    onSuccess: (_result, input) => {
      setResolved(prev => new Set(prev).add(input.id))
      if (input.action === 'accept') {
        toast.add({ title: t('inviteBanner.accepted'), type: 'success' })
        // 成员资格 / 本人邀请 / owner 面三块前缀键一起失效（不升级成 ['user'] 整前缀）。
        for (const queryKey of INVITATION_ACCEPT_INVALIDATE_KEYS) {
          void qc.invalidateQueries({ queryKey })
        }
      } else {
        toast.add({ title: t('inviteBanner.declined'), type: 'success' })
        void qc.invalidateQueries({ queryKey: MY_INVITATIONS_QUERY_KEY })
      }
    },
    // 失败**不**在 toast 里说：错误由 `actionMut.isError`/`actionMut.error` 行内渲染；
    // 下一次 `mutate` 会进入 pending 并清掉旧错误。
  })

  if (!onUserPath || !loggedIn) return null
  if (shown.length === 0) return null

  return (
    <Alert
      data-od-id="invite-banner"
      className="mx-3 mt-3 border-[rgba(19,45,83,0.26)] bg-[color:var(--glass-card-light)] shadow-[inset_0_1px_0_rgba(255,255,255,0.5),0_10px_36px_rgba(19,45,83,0.16)] backdrop-blur-[var(--glass-blur)] dark:border-[rgba(148,180,220,0.32)] dark:bg-[color:var(--glass-card-dark)] dark:shadow-[inset_0_1px_0_rgba(255,255,255,0.07),0_10px_36px_rgba(2,6,14,0.5)] lg:mx-5"
    >
      <Mail />
      <AlertTitle>{t('inviteBanner.title')}</AlertTitle>
      <AlertDescription>
        <ul className="mt-1 space-y-1.5">
          {shown.map(inv => (
            <li key={inv.id} className="flex flex-wrap items-center gap-x-2 gap-y-1">
              <span className="min-w-0 max-w-56 truncate font-medium text-foreground" title={inv.org_name}>
                {inv.org_name}
              </span>
              <span className="text-xs text-muted-foreground">
                {t('inviteBanner.expiresAt', { time: formatDateTime(inv.expires_at) })}
              </span>
              <span className="ml-auto flex shrink-0 gap-1">
                <Button
                  size="sm"
                  data-od-id="invite-accept"
                  disabled={actionMut.isPending}
                  onClick={() => actionMut.mutate({ id: inv.id, action: 'accept' })}
                >
                  {t('inviteBanner.accept')}
                </Button>
                <Button
                  size="sm"
                  variant="outline"
                  data-od-id="invite-decline"
                  disabled={actionMut.isPending}
                  onClick={() => actionMut.mutate({ id: inv.id, action: 'decline' })}
                >
                  {t('inviteBanner.decline')}
                </Button>
              </span>
            </li>
          ))}
        </ul>
        {actionMut.isError && (
          <p className="mt-1 text-xs text-destructive" role="alert">
            {t('inviteBanner.actionFailed', { message: errMsg(actionMut.error) })}
          </p>
        )}
      </AlertDescription>
      {more > 0 && (
        <AlertAction>
          <span className="text-xs text-muted-foreground">{t('inviteBanner.more', { count: more })}</span>
        </AlertAction>
      )}
    </Alert>
  )
}
