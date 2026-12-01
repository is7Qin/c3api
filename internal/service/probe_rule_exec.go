// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// probe_rule_exec.go 是规则路径的探测入口：Service.ProbeAccountForRule。
//
// 它与 Service.ProbeAccount（人工测试）**共用同一份前处理**（probeAccountWith），
// 只多两道前置准入（字节预算 → 账号单飞）。这是「两条入口两套准入」的实现形态：
// 前处理只有一份（否则会像 spec §2.1b 记录的那样，一次「排队失败」落成
// fail + reason="probe busy" 并把健康账号三轮刷成降智），而准入各自成立
// （人工测试要看 probe busy，规则巡检要 skip）。
//
// ⚠ worker 不得知道凭据类型（§3.9）：本文件与 probe_rule_worker.go 里**不得**
// 出现 IsCodex / IsBPS / IsResponsesProvider 或 CredentialType 比较。lane 分派在
// probeAccountWith 里已经完成一次，worker 再分派一次是重复实现且没有 gate 覆盖。
// 机械保证见 probe_rule_worker_gate_test.go。

import (
	"context"
	"errors"
	"fmt"

	"github.com/is7qin/c3api/internal/domain"
)

// ProbeAccountForRule 为一条规则探测一个账号，返回**白名单**结论。
//
// 与 ProbeAccount 的差别只有两道前置准入：
//
//  1. byteBudget：本进程内存预算（C2）。抢不到 ⇒ errProbeSkipBudget。
//  2. accountFlight：同账号单飞（C1）。抢不到 ⇒ errProbeSkipFlight。
//
// 任一失败都返回对应的 skip 哨兵，**不产生 ProbeResult、不写状态行**——「忙」是 skip
// 不是 fail。调用方（worker）据此只推进 next_due_at，不落判定。
//
// 注意：**不**经过 probeGate（人工测试的 4 槽 + 16 等待位）。那套准入的语义是
// 「排队等一会儿，等不到就 probe busy」；规则巡检是后台任务，等一轮 = 30 秒，
// 而阻塞会让 worker goroutine 无界堆积（那才是真正的问题）。
func (s *Service) ProbeAccountForRule(ctx context.Context, rule domain.ProbeRule, accountID int64) (*domain.ProbeResult, error) {
	// ① C2：字节预算。不是并发上限，是字节计量。
	need := probeByteCost(rule)
	releaseBudget, ok := s.probeBytes.tryAcquire(need)
	if !ok {
		return nil, errProbeSkipBudget
	}
	defer releaseBudget()

	// ② C1：账号单飞。上游按账号限流，同一账号不并发。
	if !s.probeFlight.tryAcquire(accountID) {
		return nil, errProbeSkipFlight
	}
	defer s.probeFlight.release(accountID)

	// 其余与 ProbeAccount 完全相同（同一个 probeAccountWith）。
	//
	// 规则的 prompt 作为探测输入；model/format 是规则字段。format 由规则显式
	// 携带（四值文本格式，§5.2 透传）：一条 reachability 规则可以只说 responses
	// 形态——「用哪个通道问」与「断言什么」是两个正交维度。
	res, _, _, err := s.probeAccountWith(ctx, accountID, AccountProbeRequest{
		Model:  rule.Model,
		Format: probeRuleFormat(rule),
		Input:  &rule.Prompt,
	}, func(ctx context.Context, spec domain.ProbeSpec) (domain.ProbeResult, domain.ProbeRawBody) {
		// 规则路径**只用** ProbeResult 通道（不携带 2/8 MiB 原文）。
		return s.prober.Probe(ctx, spec), domain.ProbeRawBody{}
	})
	if err != nil {
		// 本地失败（账号不存在/模型不适用/凭据缺失/装配错误）：这不是探测结论，
		// 而是规则与账号的组合不可用。worker 会把它当作真错（推进 next_due_at、
		// 不写判定列），因此不会污染降智计数。
		//
		// 「本地不可用」单独打标（§5.2/§5.4）：模型不适用于模板 / 凭据缺失 /
		// 账号已删都是**确定性**事实（重试不会变），与 DB 抖动/装配错误（可能下一
		// tick 就好）在运维面必须分得清。判据只认两个哨兵，不判字符串。
		if errors.Is(err, ErrInvalidInput) || errors.Is(err, ErrNotFound) {
			return nil, fmt.Errorf("%w: %w", errProbeLocalUnusable, err)
		}
		return nil, err
	}
	return res, nil
}

// probeRuleSkipError 报告 err 是否是「本轮跳过」（而不是真错）。
//
// 两个 skip 哨兵是**资源**原因（预算/单飞），语义与既有口径完全一致（跳过 ⇒ 推进
// 到期、不写判定列）。errProbeLocalUnusable **不是** skip：它有自己的计数
// （Stats().local_unusable），worker 分类时必须先判它。
func probeRuleSkipError(err error) bool {
	return errors.Is(err, errProbeSkipBudget) || errors.Is(err, errProbeSkipFlight)
}
