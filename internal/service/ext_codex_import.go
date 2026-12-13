// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/identityenv"
	"github.com/is7qin/c3api/internal/notify"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/pkg/logx"
)

// —— codex 凭据批量导入（batch-import-codex-oauth / batch-import-codex-pat
// 共享 upsert 核心） ——
//
// 解耦的是 API/校验面（oauth/pat 各端点类型特定校验），底层单实现
// importCodexAccounts：逐行 键查重（组合键 codex_email + codex_account_id）→
//   - 不存在 → imported：**单行事务**（txRepo.CreateAccount + txRepo.
//     UpsertAccountExt（NewCodexIdentity 生成 installation_id）+ txRepo.
//     SetAccountGroups 可选——任一步失败整体回滚，无孤儿）；
//   - 存在且类型匹配 → updated：**只更新凭据列**（oauth 三列 / pat 单列——
//     identity/并发/权重/归属零触碰；全量 UpsertAccountExt 的 ClearX 清 NULL
//     面禁用）；命中**已软删**账号时先换凭据、再复活它（清 deleted_at，见
//     undeleteCodexAccount）——重新导入就是重新接管的意图，不再是行级 failed；
//   - 存在但类型不匹配 → 行级 failed（不跨类型混写；软删行同样不复活——凭据
//     组都不同，复活一个装不上本次凭据的账号没有意义）。
//
// 不调 service.CreateAccount（带 invalidate/publish 副作用面——事务回滚时副作用
// 已发）——直调 tx 版 repo 原始方法；invalidate/publish 事务提交后批末一次。
// 批内同键重复行逐行顺序应用后者胜；跨请求并发同键 → (codex_email,
// codex_account_id) 唯一索引兜底（后到者行级 failed）。

// codexImportRow 共享核心行形态（oauth/pat 两端点归一——类型特定校验后仅凭据
// 字段差异；index = items 原始下标——行级 failed 定位契约）。
type codexImportRow struct {
	index        int
	email        string
	accountID    string
	oauthToken   string
	oauthRT      string
	oauthExpires *time.Time
	patKey       string
	bpsProfile   []byte // complete opaque profile, only used when creating BPS rows
	siwcProfile  []byte // `codex_identity.siwc` 子树（登录材料），仅 SIWC 行使用
	maxConc      int    // 显式归一（缺省 25——导入面裁决覆盖账号表默认 8）
}

// ImportCodexOAuthAccounts 批量导入 codex-oauth 凭据（ServerInterface 依赖面）：
// 模板顶层校验（缺/不存在 → 400/404；**credential_type 必须 == codex-oauth——
// 错配 → 400 整批拒绝**，防违反 ext 类型 == 模板类型的硬不变量 ext_codex.go:238）；
// 逐行类型特定校验（必填/成对/expires RFC3339/email 格式——失败 → 行级 failed
// 收集继续）；共享核心落库。
func (s *Service) ImportCodexOAuthAccounts(ctx context.Context, items []domain.CodexOAuthImportItem, tplID, groupID *int64, cfg domain.CodexImportConfig) (*domain.ImportResult, error) {
	return importCodexBatch(s, ctx, items, codexOAuthRow, tplID, groupID, credential.TypeCodexOAuth, cfg)
}

// ImportCodexPATAccounts 批量导入 codex-pat 凭据（结构同 oauth 端点；模板
// credential_type 必须 == codex-pat）。
func (s *Service) ImportCodexPATAccounts(ctx context.Context, items []domain.CodexPATImportItem, tplID, groupID *int64, cfg domain.CodexImportConfig) (*domain.ImportResult, error) {
	return importCodexBatch(s, ctx, items, codexPATRow, tplID, groupID, credential.TypeCodexPAT, cfg)
}

// importCodexBatch oauth/pat 两导入端点的共享核心——唯一差异即入参 credType
// （模板类型校验用）与 rowFn（行解析器：类型特定校验 → 共享行形态）。模板顶层
// 校验 → 配置校验 → 逐行解析（行级失败收集继续）→ 共享落库核心
// importCodexAccounts。泛型 T = 端点 item 类型（CodexOAuthImportItem /
// CodexPATImportItem）；Go 不允许方法带类型参数，故为包级函数（首参 *Service）。
func importCodexBatch[T any](s *Service, ctx context.Context, items []T, rowFn func(int, T) (codexImportRow, error), tplID, groupID *int64, credType credential.Type, cfg domain.CodexImportConfig) (*domain.ImportResult, error) {
	if err := s.checkCodexImportTemplate(ctx, tplID, credType); err != nil {
		return nil, err
	}
	if err := validateCodexImportConfig(cfg); err != nil {
		return nil, err
	}
	// 出口代理绑定（仅新建行生效）：谓词与创建/补丁面是**同一实现**
	// （resolveBindableProxy，spec-proxy-pool §3.6）。整批语义：不可绑 → 404，
	// 且本检查先于任何写入（逐行解析与落库都在后面）⇒ 一行都不会落库。
	if err := s.resolveBindableProxy(ctx, cfg.ProxyID, scopeSupplierUID(ctx)); err != nil {
		return nil, err
	}
	res := &domain.ImportResult{}
	rows := make([]codexImportRow, 0, len(items))
	for i, it := range items {
		row, err := rowFn(i, it)
		if err != nil {
			res.Failed = append(res.Failed, domain.ImportFailedItem{Index: i, Error: err.Error()})
			continue
		}
		rows = append(rows, row)
	}
	// 落库核心只回逐行结果（账号定位等提交点事实）；导入契约（计数 + failed[]
	// 文案）在这一层组装——供应商视图换代等发布屏障在核心内，入口不重复调用。
	for _, out := range s.importCodexAccounts(ctx, rows, *tplID, groupID, credType, cfg) {
		if out.Err != nil {
			res.Failed = append(res.Failed, domain.ImportFailedItem{Index: out.Index, Error: out.Err.Error()})
			continue
		}
		if out.Imported {
			res.Imported++
		} else {
			res.Updated++
		}
	}
	return res, nil
}

// checkCodexImportTemplate 导入模板顶层校验（task review Important 1）：
// 缺/非法 id → 400；不存在 → 404；**credential_type 必须 == 端点类型**
// （oauth 端点要求 codex-oauth 模板、pat 端点要求 codex-pat）——错配 → 400
// 整批拒绝（"模板类型不匹配"）——否则 ext 行类型与父模板类型不一致，违反
// service.UpsertAccountExt 的硬不变量（ext_codex.go:238 不一致 → 400）。
func (s *Service) checkCodexImportTemplate(ctx context.Context, tplID *int64, endpointType credential.Type) error {
	if tplID == nil || *tplID <= 0 {
		return ErrInvalidInput
	}
	tpl, err := s.store.GetTemplate(ctx, *tplID)
	if err != nil {
		return mapRepoErr(err) // 模板缺 id → 404
	}
	if tpl.CredentialType != endpointType {
		return fmt.Errorf("%w: 模板类型不匹配：%s 端点要求 %s 模板（实际 %s）", ErrInvalidInput, endpointType, endpointType, tpl.CredentialType)
	}
	return nil
}

// codexOAuthRow oauth 行类型特定校验 → 共享行形态（失败返回行级错误文案）。
// codex_account_id 必填（缺省补全由 handler 导入映射层先行；补全后仍空 → 行级
// failed——放宽 = 允许缺省提供，不等于允许空入库，幂等键 email+account_id 不变）。
func codexOAuthRow(index int, it domain.CodexOAuthImportItem) (codexImportRow, error) {
	var expires *time.Time
	if it.CodexOAuthExpiresAt != nil {
		t, err := time.Parse(time.RFC3339, *it.CodexOAuthExpiresAt)
		if err != nil {
			return codexImportRow{}, errors.New("codex_oauth_expires_at 必须为 RFC3339 格式")
		}
		expires = &t
	}
	row, err := newCodexOAuthRow(index, it.CodexEmail, it.CodexAccountID, it.CodexOAuthToken, it.CodexOAuthRefreshToken, expires)
	if err != nil {
		return codexImportRow{}, err
	}
	applyCodexImportConfig(&row, it.MaxConcurrency)
	return row, nil
}

// newCodexOAuthRow 是 codex-oauth 行的**唯一**校验/组装点：批量导入（expires 从
// 原始 RFC3339 字符串解析）与设备码登录（expires 已是 time.Time）共用同一组
// 必填/成对规则——否则第二条入口迟早漂移（设备码登录曾绕过此处，空 refresh
// token 会新建不可用账号、并把既有账号的有效 RT 覆盖为空）。
//
// token 与 refresh 成对必填：codex-oauth 账号的续期完全依赖 refresh_token，
// 只有 access token 的账号在首次过期后即失效。
func newBPSOAuthRow(index int, email, accountID, at, rt string, expires *time.Time, profile []byte) (codexImportRow, error) {
	if !validEmail(email) {
		return codexImportRow{}, errors.New("bps_email 必填且须为合法邮箱")
	}
	if accountID == "" {
		return codexImportRow{}, errors.New("bps_account_id 必填")
	}
	if at == "" || rt == "" {
		return codexImportRow{}, errors.New("bps_oauth_token 与 bps_oauth_refresh_token 必须成对提供")
	}
	if err := domain.ValidateBPSProfileJSON(profile); err != nil {
		return codexImportRow{}, errors.New("BPS profile 无效")
	}
	return codexImportRow{index: index, email: email, accountID: accountID,
		oauthToken: at, oauthRT: rt, oauthExpires: expires, bpsProfile: append([]byte(nil), profile...), maxConc: 25}, nil
}

func newCodexOAuthRow(index int, email, accountID, at, rt string, expires *time.Time) (codexImportRow, error) {
	if !validEmail(email) {
		return codexImportRow{}, errors.New("codex_email 必填且须为合法邮箱")
	}
	if accountID == "" {
		return codexImportRow{}, errors.New("codex_account_id 必填")
	}
	if at == "" || rt == "" {
		return codexImportRow{}, errors.New("codex_oauth_token 与 codex_oauth_refresh_token 必须成对提供（同空同非空）")
	}
	// 缺省并发由导入面裁决（25，覆盖账号表默认 8）；批量入口可再按行覆盖。
	return codexImportRow{
		index: index, email: email, accountID: accountID,
		oauthToken: at, oauthRT: rt, oauthExpires: expires,
		maxConc: 25,
	}, nil
}

// newSIWCOAuthRow 是 siwc 行的**唯一**校验/组装点（SIWC 登录落库的唯一入口；
// 与 newBPSOAuthRow 同形）。profile 是 `codex_identity.siwc` 子树，必须是 JSON
// 对象——规范化与对象判据的唯一实现在 identityenv，这里只做往返校验，不复制
// 第二份规则。
//
// 幂等键与 oauth 行相同（`(codex_email, codex_account_id)` + 凭据类型）：SIWC 的
// subject/email 来自 id_token claims，所以「同一 ChatGPT 账号再登录一次」命中的
// 就是同一行（spec §4.3 的重登语义）。
func newSIWCOAuthRow(index int, email, accountID, at, rt string, expires *time.Time, siwcProfile []byte) (codexImportRow, error) {
	if !validEmail(email) {
		return codexImportRow{}, errors.New("siwc_email 必填且须为合法邮箱")
	}
	if accountID == "" {
		return codexImportRow{}, errors.New("siwc_account_id 必填")
	}
	if at == "" || rt == "" {
		return codexImportRow{}, errors.New("siwc_oauth_token 与 siwc_oauth_refresh_token 必须成对提供（同空同非空）")
	}
	if err := validateSIWCProfileObject(siwcProfile); err != nil {
		return codexImportRow{}, errors.New("SIWC profile 无效")
	}
	return codexImportRow{index: index, email: email, accountID: accountID,
		oauthToken: at, oauthRT: rt, oauthExpires: expires,
		siwcProfile: append([]byte(nil), siwcProfile...), maxConc: 25}, nil
}

// validateSIWCProfileObject 校验 siwc 子树是**非空 JSON 对象**（空/null ⇒ 「没有
// 登录材料」，与 BPS profile 同义无效）。判据委托 identityenv 的合并实现：对象
// 校验与规范化只有那一份，本函数不写第二套。
func validateSIWCProfileObject(raw []byte) error {
	env, err := identityenv.MergeIdentityEnvelope(nil, identityenv.IdentityPatch{SIWC: raw, SetSIWC: true})
	if err != nil {
		return err
	}
	if len(env.SIWC()) == 0 {
		return errors.New("identityenv: SIWC profile is required")
	}
	return nil
}

// codexPATRow pat 行类型特定校验 → 共享行形态（失败返回行级错误文案）。
// codex_account_id 必填（缺省补全由 handler 导入映射层先行；语义同 oauth 行）。
func codexPATRow(index int, it domain.CodexPATImportItem) (codexImportRow, error) {
	if !validEmail(it.CodexEmail) {
		return codexImportRow{}, errors.New("codex_email 必填且须为合法邮箱")
	}
	if it.CodexAccountID == "" {
		return codexImportRow{}, errors.New("codex_account_id 必填")
	}
	if it.CodexPATKey == "" {
		return codexImportRow{}, errors.New("codex_pat_key 必填")
	}
	row := codexImportRow{
		index: index, email: it.CodexEmail, accountID: it.CodexAccountID, patKey: it.CodexPATKey,
		maxConc: 25,
	}
	applyCodexImportConfig(&row, it.MaxConcurrency)
	return row, nil
}

// applyCodexImportConfig 配置面缺省/范围归一（对齐 validateAccountPatch 既有边界：
// max_concurrency < 1 → 归一缺省——导入面 25 覆盖账号表默认 8）。nil = 未提供 → 缺省。
func applyCodexImportConfig(row *codexImportRow, maxConc *int) {
	if maxConc != nil && *maxConc >= 1 {
		row.maxConc = *maxConc
	}
}

// validateCodexImportConfig 导入面 body 级配置校验（**整批**语义：非法 → 400
// 整批拒绝，与模板类型错配同级——配置对全批生效、无行级归属）。边界与
// validateAccountPatch 一致（倍率 0–100000 bp；缓存域复用 validateCacheDomain；
// proxy_id < 0 → 400——与 service.go 的 validateAccountPatch 同形，0 = 直连）。
func validateCodexImportConfig(cfg domain.CodexImportConfig) error {
	if cfg.UpstreamCostMultiplierBp != nil && (*cfg.UpstreamCostMultiplierBp < 0 || *cfg.UpstreamCostMultiplierBp > 100000) {
		return ErrInvalidInput
	}
	if cfg.CacheDomain != nil && *cfg.CacheDomain != "" {
		if err := validateCacheDomain(*cfg.CacheDomain); err != nil {
			return ErrInvalidInput
		}
	}
	if cfg.ProxyID != nil && *cfg.ProxyID < 0 {
		return ErrInvalidInput
	}
	return nil
}

// codexImportEnabled 新建账号启停：缺省 true（与创建面默认一致）。
func codexImportEnabled(cfg domain.CodexImportConfig) bool {
	if cfg.Enabled != nil {
		return *cfg.Enabled
	}
	return true
}

// codexImportMultiplierBp 新建账号采购成本倍率（万分数）：缺省 ×1（10000）；
// 提供则精确落值——含 0（免费，与"未提供"可区分）。
func codexImportMultiplierBp(cfg domain.CodexImportConfig) *int {
	if cfg.UpstreamCostMultiplierBp != nil {
		return cfg.UpstreamCostMultiplierBp
	}
	v := 10000
	return &v
}

// codexImportCacheDomain 新建账号共享缓存域：缺省/空串 = 账号私有域（nil）。
func codexImportCacheDomain(cfg domain.CodexImportConfig) *string {
	if cfg.CacheDomain != nil && *cfg.CacheDomain != "" {
		v := *cfg.CacheDomain
		return &v
	}
	return nil
}

// codexImportProxyID 新建账号的出口代理绑定：nil / 0 = 直连（不落列），>0 = 绑定。
// 落列判据与 CreateAccount 同形（`> 0` 才写，service/account.go），负值已由
// validateCodexImportConfig 拒掉。
func codexImportProxyID(cfg domain.CodexImportConfig) *int64 {
	if cfg.ProxyID != nil && *cfg.ProxyID > 0 {
		v := *cfg.ProxyID
		return &v
	}
	return nil
}

// scopeSupplierUID 目标账号的**归属**（供应商面恒 JWT 本人；管理面 0 = 平台自有）。
// 提取成一处表达式：绑定谓词与落库必须用同一个归属值，抄第二遍就是两条真相。
func scopeSupplierUID(ctx context.Context) int64 {
	if sc := domain.AccountScopeFrom(ctx); sc.Set {
		return sc.OwnerUID
	}
	return 0
}

// codexImportOutcome 单行导入结果（**提交点事实**：账号 id/名称取自本次写事务，
// 调用方无需再回读账号表）。Err 非 nil = 行级失败，文案即既有 failed[] 的 error。
type codexImportOutcome struct {
	Index       int
	AccountID   int64
	AccountName string
	Imported    bool
	Err         error
}

// conflictErr 行级写入冲突：Error() 保持既有文案（批量 failed[] 契约不变），
// Unwrap 到 ErrConflict —— 单行消费方（设备码登录）据此把「键冲突/跨类型冲突」
// 与「存储故障」分开映射状态，而不是把所有行级失败折叠成 409。
type conflictErr string

func (e conflictErr) Error() string { return string(e) }
func (e conflictErr) Unwrap() error { return ErrConflict }

// importCodexAccounts 共享落库核心：逐行 查重 → imported（单行事务）/ updated
// （仅凭据列，命中软删行时再复活）/ 跨类型行级 failed；返回**逐行结果**（成功行
// 带账号定位）。批末一次 invalidate + publish；供应商面的财务视图换代（§4.6.3
// 发布屏障）同属写核心——放在这里，新增入口（设备码登录）不可能漏掉；放在某个
// 入口之后则必然漏。
func (s *Service) importCodexAccounts(ctx context.Context, rows []codexImportRow, tplID int64, groupID *int64, credType credential.Type, cfg domain.CodexImportConfig) []codexImportOutcome {
	outcomes := make([]codexImportOutcome, 0, len(rows))
	var gids []int64
	for _, row := range rows {
		out, err := s.importCodexRow(ctx, row, tplID, groupID, credType, cfg)
		out.Index = row.index
		if err != nil {
			out.Err = err
			outcomes = append(outcomes, out)
			continue
		}
		outcomes = append(outcomes, out)
		if out.Imported {
			if groupID != nil {
				gids = append(gids, *groupID)
			}
			continue
		}
		gs, gErr := s.store.GetAccountGroups(ctx, out.AccountID)
		if gErr != nil {
			s.log.Warn("codex import: account groups query failed", logx.Int64("account_id", out.AccountID), logx.Error(gErr))
			continue
		}
		gids = append(gids, gs...)
	}
	if len(gids) > 0 {
		s.inv.Accounts(gids, false)
		s.publish(ctx, notify.Change{Groups: gids})
	}
	// 供应商面新建/更新归属本人的账号 ⇒ 财务视图换代（发布屏障与写核心同源）。
	if sc := domain.AccountScopeFrom(ctx); sc.Set {
		s.reloadSupplierView(ctx)
	}
	return outcomes
}

// importCodexRow 单行导入（组合键查重 → imported/updated/跨类型行级 failed）。
// 成功时返回账号 id/名称（新建行 id 取自事务内 CreateAccount，updated 行复用
// 查重时读到的账号）——调用方不再需要额外回读。
func (s *Service) importCodexRow(ctx context.Context, row codexImportRow, tplID int64, groupID *int64, credType credential.Type, cfg domain.CodexImportConfig) (codexImportOutcome, error) {
	cur, err := s.store.FindAccountExtByCodexKey(ctx, row.email, row.accountID, credType)
	if err != nil && !errors.Is(err, repository.ErrNotFound) {
		return codexImportOutcome{}, err
	}
	if cur != nil {
		// 存在：类型匹配 → updated（只更新凭据列）；不匹配 → 行级 failed
		// （凭据列组不同，混写是脏——不跨类型 updated）
		if cur.CredentialType != credType {
			return codexImportOutcome{}, conflictErr(fmt.Sprintf("凭据类型不匹配：已存在 %s 账号（codex_email=%q codex_account_id=%q）", cur.CredentialType, row.email, row.accountID))
		}
		acc, err := s.store.GetAccount(ctx, cur.AccountID)
		if err != nil {
			return codexImportOutcome{}, err
		}
		if err := s.updateCodexCredentials(ctx, cur.AccountID, row, credType); err != nil {
			return codexImportOutcome{}, err
		}
		// 软删账号：重新导入 = 明确的「重新接管」意图（凭据刚刚换新），所以是
		// 更新 + 复活，不是整行 failed。顺序**先凭据、后复活**不是风格问题：
		// 复活让删除标记不再否决这个账号，而凭据写失败时账号必须仍处于软删
		// ——先复活后写就是"把一个还带着旧凭据的账号放回候选"。
		if acc.DeletedAt != nil {
			if err := s.undeleteCodexAccount(ctx, cur.AccountID); err != nil {
				return codexImportOutcome{}, err
			}
		}
		return codexImportOutcome{AccountID: cur.AccountID, AccountName: acc.Name}, nil
	}
	// 不存在 → imported：单行事务。直调 tx 版 repo 原始方法——不调
	// service.CreateAccount（invalidate/publish 副作用面在事务回滚时已发）；
	// 副作用批末一次（importCodexAccounts）。
	// 归属（§2.5）：供应商面导入恒写 JWT 本人（作用域注入）；管理面 = 平台自有。
	supplierUID := scopeSupplierUID(ctx)
	var identity *domain.CodexIdentity
	if credType != credential.TypeBPS {
		id := NewCodexIdentity()
		identity = &id
	}
	var created *domain.Account
	err = s.store.WithTx(ctx, func(tx repository.TxStore) error {
		acc, err := tx.CreateAccount(ctx, &domain.Account{
			Name: row.email, TemplateID: tplID, Enabled: codexImportEnabled(cfg),
			MaxConcurrency: row.maxConc, // 显式写缺省（25）——不依赖表默认 8
			// 配置面（body 级）只作用于新建行——updated 路径只更新凭据列。
			UpstreamCostMultiplierBp: codexImportMultiplierBp(cfg),
			CacheDomain:              codexImportCacheDomain(cfg),
			// 出口代理（同样仅新建行）：谓词已在批入口校验过（整批 404）。
			ProxyID:        codexImportProxyID(cfg),
			SupplierUserID: supplierUID,
		})
		if err != nil {
			return err
		}
		created = acc
		ext := &domain.AccountExt{
			AccountID: acc.ID, CredentialType: credType, CodexIdentity: identity,
			CodexEmail: &row.email, CodexAccountID: &row.accountID,
		}
		if credType == credential.TypeBPS {
			ext.BPSProfile = append([]byte(nil), row.bpsProfile...)
		}
		if credType == credential.TypeSIWC {
			// `codex_identity.siwc` 子树（client_id/device_id/scope/… ）与 oauth
			// 三列一起落库：两者必须同源（旧 client_id 配新 RT 刷新会 invalid_grant）。
			ext.SIWCProfile = append([]byte(nil), row.siwcProfile...)
		}
		if credType.UsesOAuthColumns() {
			ext.CodexOAuthToken = &row.oauthToken
			ext.CodexOAuthRefreshToken = &row.oauthRT
			ext.CodexOAuthExpiresAt = row.oauthExpires
		} else {
			ext.CodexPATKey = &row.patKey
		}
		if _, err := tx.UpsertAccountExt(ctx, ext); err != nil {
			return err
		}
		if groupID != nil {
			if err := tx.SetAccountGroups(ctx, acc.ID, []int64{*groupID}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		// 并发同键兜底（查重 check-then-act 窗口——跨请求并发导入同键）：事务内
		// UpsertAccountExt 撞 (codex_email, codex_account_id) 唯一索引 → 整体回滚
		// → 行级 failed（后到者失败，无孤儿）
		return codexImportOutcome{}, importKeyConflictErr(err)
	}
	return codexImportOutcome{AccountID: created.ID, AccountName: created.Name, Imported: true}, nil
}

// updateCodexCredentials updated 路径凭据列部分更新（oauth 三列 / pat 单列——
// identity/email/并发/权重/归属零触碰），管理员 fenced：CAS expectedRevision +1。
// SDK 内部刷新继续使用 WriteOAuthRotation（unfenced）。
//
// 三个写入口的选择是**列组 + 是否带 profile 子树**：
//
//   - codex-oauth → `AdminWriteOAuthRotationCAS`（只写三列，行为不变）；
//   - BPS / SIWC → **共用一条** `AdminUpsertAccountExtCAS`（oauth 三列 + 各自的
//     profile 子树，一次 CAS 整体替换）；
//   - codex-pat → `AdminWritePATKeyCAS`。
//
// 为什么 SIWC 必须带子树：`client_id` 与 refresh_token 必须同源整体替换，
// `AdminWriteOAuthRotationCAS` 只写三列、会把旧 client_id 留在 `siwc` 子树上
// （下次刷新 invalid_grant 判死）。**绝不**走 `AdminWritePATKeyCAS`——SIWC/BPS
// 都没有 pat 列语义。
func (s *Service) updateCodexCredentials(ctx context.Context, accountID int64, row codexImportRow, credType credential.Type) error {
	acc, err := s.store.GetAccount(ctx, accountID)
	if err != nil {
		return mapRepoErr(err)
	}
	expected := acc.LifecycleRevision
	if credType == credential.TypeBPS || credType == credential.TypeSIWC {
		// BPS 与 SIWC 共用一条 CAS 形状：oauth 三列 + **各自**的 profile 子树，一次
		// `AdminUpsertAccountExtCAS` 整体替换。差别只在填哪棵树——所以合成一处，
		// 避免两段近乎逐字相同的写面各自漂移（新增一个 oauth 列组类型时只有
		// profile 的选择需要分支）。
		//
		// 为什么 SIWC 不能走 `AdminWriteOAuthRotationCAS`：它只写三列，会把旧
		// `client_id` 留在 `codex_identity.siwc` 子树上 ⇒ 下次刷新 invalid_grant ⇒
		// 判死。client_id 与新 RT 必须同源替换（spec §4.3）。
		//
		// CodexIdentity 留 nil：安装位不在本次写入的语义里，repository 的
		// mergeIdentityForWrite 对 SIWC/BPS 免于「nil 即删除 installation_id」，
		// 因此重登不会静默丢掉安装位。
		ext := &domain.AccountExt{
			AccountID: accountID, CredentialType: credType,
			CodexEmail: &row.email, CodexAccountID: &row.accountID,
			CodexOAuthToken: &row.oauthToken, CodexOAuthRefreshToken: &row.oauthRT,
			CodexOAuthExpiresAt: row.oauthExpires,
		}
		if credType == credential.TypeBPS {
			// profile 子树是**逐类型**的列数据，不是能力位：BPS 与 SIWC 各有一棵树，
			// 这里只能按类型选。不要为这两行引入 `IsBPS()` 谓词调用——谓词预算只许
			// 收小，且「写哪棵树」本来就不是可复用的能力问题。
			ext.BPSProfile = append([]byte(nil), row.bpsProfile...)
		} else {
			ext.SIWCProfile = append([]byte(nil), row.siwcProfile...)
		}
		_, err := s.store.AdminUpsertAccountExtCAS(ctx, ext, expected)
		return mapRepoErr(err)
	}
	if credType == credential.TypeCodexOAuth {
		return mapRepoErr(s.store.AdminWriteOAuthRotationCAS(ctx, accountID, expected, row.oauthToken, row.oauthRT, row.oauthExpires))
	}
	return mapRepoErr(s.store.AdminWritePATKeyCAS(ctx, accountID, expected, row.patKey))
}

// undeleteCodexAccount updated 路径的复活步骤（命中**已软删**账号时）：清掉删除
// 标记，让刚换完凭据的账号重新成为存活账号（enabled/失效等其余门禁照旧）。软删
// 判据由调用方从行内 deleted_at 取（accountExtQuery 不额外过滤软删，正是为了让
// 这里能看见它）。
//
// 为什么先重读账号再 CAS：updateCodexCredentials 的三个分支都**无条件推进 C**
// （写面水位），拿进入本行时那次读到的旧 C 去 CAS 必然 stale。重读与 CAS 之间
// 夹进并发写（管理员改配置/另一行同键导入）时 CAS 失败 → 本行 failed、账号保持
// 软删：宁可让操作者重试，也不复活"自己没见过的那一版"。对方已经复活时
// deleted_at 为 nil ⇒ 幂等成功（不重复推进 C）。
//
// 只清删除标记：failed_at/last_error/failure_source 一律不动——失效恢复的唯一
// 入口仍是 /accounts/{id}/recover（复活与恢复是两条轴，见 repository.
// UndeleteAccountCAS 的注释）。
func (s *Service) undeleteCodexAccount(ctx context.Context, accountID int64) error {
	acc, err := s.store.GetAccount(ctx, accountID)
	if err != nil {
		return mapRepoErr(err)
	}
	if acc.DeletedAt == nil {
		return nil
	}
	return mapRepoErr(s.store.UndeleteAccountCAS(ctx, accountID, acc.LifecycleRevision))
}

// importKeyConflictErr 唯一索引冲突 → 行级 failed 文案（并发同键兜底面；
// 也覆盖**跨归属同组合键**：供应商面查重带作用域 ⇒ 他人归属的同键行查不到，
// 落到 INSERT 撞全局唯一索引 ⇒ 23505）。0002 把唯一性拆成两条部分索引：
// Codex（credential_type <> 'bps'）与 BPS 各自一条键，所以同一上游身份在
// Codex/BPS 各一行不会撞；只有同组内重复或并发才会。
// 文案**不得回显他人 id**：判据里只出现本次请求自带的 email/account_id（那是
// 调用方自己的输入），归属与行 id 一律不出现——越域探针拿不到任何他人信息。
func importKeyConflictErr(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return conflictErr("键冲突：同 (codex_email, codex_account_id) 的同组账号已存在或并发导入，本行未写入")
	}
	return err
}
