// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"net/http"
	"time"

	"github.com/is7qin/c3api/internal/admission"
	"github.com/is7qin/c3api/internal/billing"
	"github.com/is7qin/c3api/internal/domain"
)

// 只记录真正执行过的全局 tier 决议（强制覆盖/延迟判定不预读策略）。
type tierAction uint8

const (
	tierPassed tierAction = iota + 1
	tierStripped
)

func (p *Proxy) appliedTierPolicy(rm *reqMeta) billing.TierPolicyMode {
	mode := p.bill.TierPolicy(rm.tier)
	rm.tierAction = tierPassed
	if mode == billing.TierPolicyStrip {
		rm.tierAction = tierStripped
	}
	return mode
}

func (p *Proxy) policyChanged(rm *reqMeta, m *domain.KeyMeta, model string) bool {
	_, before, _ := convertedRoute(rm.meta.ProtocolConverts, rm.format)
	_, after, _ := convertedRoute(m.ProtocolConverts, rm.format)
	if before != after {
		return true
	}
	// Gemini、search 不处理客户端 service_tier，WS 始终直达 Responses。
	if rm.format == domain.FormatOpenAIResponsesWS || (rm.format != domain.FormatGemini && canReachResponses(rm.format, m.ProtocolConverts)) {
		_, wire, _ := resolveForcedTier(m.ServiceTierForce, model)
		if wire != rm.forceWire {
			return true
		}
	}
	if rm.tierAction != 0 {
		mode := p.bill.TierPolicy(rm.tier)
		return mode == billing.TierPolicyReject || (mode == billing.TierPolicyStrip) != (rm.tierAction == tierStripped)
	}
	return false
}

// 只重读本地授权；绝不重做额度认领、付款决议或钱包读取。model == nil 表示没有已解析的转换/档位决议。
func (p *Proxy) refreshGate(r *http.Request, rm *reqMeta, model *string) (*gateSnapshot, *formatError) {
	m, snap, ok := p.auth.authenticate(r, true)
	if !ok || m.KeyID != rm.meta.KeyID || m.UserID != rm.meta.UserID {
		return nil, errInvalidKey
	}
	if !m.GroupEntitled || m.GroupID != rm.meta.GroupID {
		return nil, errGroupNotEntitled
	}
	if p.cfg.BillingCapture && p.auth.gate.quotaEnabled && m.HasQuota {
		q := snap.quotas[m.KeyID]
		if q == nil || q.exhausted.Load() || q.consumed.Load() >= q.budget.Load() {
			return nil, errQuotaExhausted
		}
	}
	if model != nil && p.policyChanged(rm, &m, *model) {
		return nil, errAdmissionChanged
	}
	if rm.clamped {
		m.UserMaxConc = capLowBalanceUserConc(m.UserMaxConc, p.cfg.LowBalanceConcCap)
	}
	rm.meta = m
	return snap, nil
}

// resumeGate 是读体后从零持有恢复的入口。账号等待中的 deadline 和未消费的
// 账号唤醒仍由外层持有；若又卡在门禁，先传递唤醒，再注册新票。
func (p *Proxy) resumeGate(r *http.Request, rm *reqMeta, model string, size int, peer <-chan struct{}, requireGeminiAction bool) *formatError {
	parsed := &model
	if requireGeminiAction && rm.format == domain.FormatGemini {
		// 复用计划的 RequireGeminiAction：countTokens 只走原生车道，
		// 无转换/档位决议需要冻结，仍要重验授权、配额、并发上限。
		parsed = nil
	}
	return p.waitGate(r, rm, parsed, size, peer, nil, gateSlot{})
}

func (p *Proxy) waitGate(r *http.Request, rm *reqMeta, model *string, size int, peer <-chan struct{}, snap *gateSnapshot, blocked gateSlot) *formatError {
	var w *admissionWait
	var ownsWait, retriedPublication bool
	for {
		if e := p.admissionInterrupted(r.Context(), peer); e != nil {
			return e
		}
		if blocked.counter != nil {
			if p.waiting == nil {
				return errConcurrency
			}
			if w == nil {
				w = rm.wait
				if w == nil || w.deadline.IsZero() {
					w = p.startWait(rm)
					ownsWait = true
					defer w.finish()
				}
			}
			t := w.begin(rm, size)
			if t != nil {
				target := admission.Target{Signal: &blocked.counter.availability}
				if !blocked.key && rm.clamped {
					target.Clamp = p.cfg.LowBalanceConcCap
				}
				t.Watch(target)
			}
			// 订阅后只读复查堵住释放窗口。此时再试占 user 又回滚，可能
			// 唤醒自己或让同一批等候者互相反复唤醒。
			if snap.quotaRetiring.Load() || blocked.available(p.auth.gate, blocked.counter.Load(), p.auth.gate.instancesN()) {
				w.closeTicket()
				if _, e := w.check(r.Context(), peer, time.Time{}, errConcurrency); e != nil {
					return e
				}
			} else {
				episodes := &p.admission.user
				if blocked.key {
					episodes = &p.admission.key
				}
				if _, e := w.park(r.Context(), rm, peer, time.Time{}, errConcurrency, episodes); e != nil {
					return e
				}
			}
		}

		var e *formatError
		snap, e = p.refreshGate(r, rm, model)
		if e != nil {
			return e
		}
		prev := blocked
		rm.held, blocked = p.auth.gate.takeWithWait(snap, &rm.meta, true, w)
		if w != nil && w.grant != nil && prev.counter != nil {
			// 同一用户各 key 的上限和冻结钳制可能不同。仍卡在用户层时只转给
			// 当前能用这个槽的更宽松者；key 失败的回滚已自行通知。
			if !prev.key && blocked.counter == prev.counter {
				g := p.auth.gate
				var row concSnap
				if view := g.cluster.Load(); view != nil {
					row = view.users[blocked.id]
				}
				v := row.capacity(g.instancesN())
				v.Limit, v.UserLimit = blocked.limit, snap.userLimit
				w.grant.Handoff(blocked.counter.Load(), v)
				w.grant = nil
			} else if (!prev.key && prev.counter == snap.users[rm.meta.UserID]) ||
				(prev.key && prev.counter == snap.keys[rm.meta.KeyID] && (rm.held.key != nil || blocked.key)) {
				w.settle()
			}
		}
		if snap.quotaRetiring.Load() {
			// 发布与抢占重叠不代表策略改变。丢掉旧结果，用原始凭据重验一次；
			// 连续跨代则保守拒绝，不能在退役快照上放行或无界重试。
			rm.releaseGate()
			if retriedPublication {
				return errAdmissionChanged
			}
			retriedPublication = true
			blocked = gateSlot{}
			continue
		}
		retriedPublication = false
		if blocked.counter != nil {
			continue
		}
		if rm.held.user == nil {
			return errInvalidKey
		}
		if w != nil {
			_, e = w.check(r.Context(), peer, time.Time{}, errConcurrency)
		} else {
			e = p.admissionInterrupted(r.Context(), peer)
		}
		if e != nil {
			rm.releaseGate()
			return e
		}
		if ownsWait && w.parked {
			p.admission.admitted.Add(1) // 账号→门禁转移时仍由外层在最终获准后计。
		}
		return nil
	}
}
