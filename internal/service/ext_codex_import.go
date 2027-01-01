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
)

// —— codex 凭据批量导入（batch-import-codex-oauth / batch-import-codex-pat
// 共享逐行事务） ——
//
// 首次查询只取绑定与父行的命令前提。没有绑定、绑定指向已删账号均走
// 同一建号命令；存活账号仅更新凭据。只在确认提交后合并整批发布。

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
	bpsProfile   []byte // opaque profile, replaced together with the BPS OAuth columns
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
	cfg, err := s.prepareCodexImport(ctx, cfg)
	if err != nil {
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

// checkCodexImportTemplate 登录和批导共用预检。详情读取包含软删记录，先按
// 不存在处理（404），只对存活模板检查凭据类型是否与端点完全一致（错配 400）。
func (s *Service) checkCodexImportTemplate(ctx context.Context, tplID *int64, endpointType credential.Type) error {
	if tplID == nil || *tplID <= 0 {
		return ErrInvalidInput
	}
	tpl, err := s.store.GetTemplate(ctx, *tplID)
	if err != nil {
		return mapRepoErr(err) // 模板缺 id → 404
	}
	if tpl.DeletedAt != nil {
		return ErrNotFound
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
// 新旧代理键互斥、值域与 validateAccountPatch 一致）。
func validateCodexImportConfig(cfg domain.CodexImportConfig) error {
	if cfg.UpstreamCostMultiplierBp != nil && (*cfg.UpstreamCostMultiplierBp < 0 || *cfg.UpstreamCostMultiplierBp > 100000) {
		return ErrInvalidInput
	}
	if cfg.CacheDomain != nil && *cfg.CacheDomain != "" {
		if err := validateCacheDomain(*cfg.CacheDomain); err != nil {
			return ErrInvalidInput
		}
	}
	if _, err := domain.RequestedProxyIDs(cfg.ProxyID, cfg.ProxyIDs); err != nil {
		return ErrInvalidInput
	}
	return nil
}

func codexCreationEnabled(cfg domain.CodexImportConfig, previous *repository.AccountBinding) bool {
	if cfg.Enabled != nil && !*cfg.Enabled {
		return false
	}
	if previous == nil {
		return true
	}
	return domain.CanAutoEnable(previous.Enabled, previous.Failed, previous.FailureSource) &&
		(credential.ChannelOf(previous.CredentialType) == credential.ChannelBPS || previous.QuotaUnblockedAtDelete)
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

// 整批写入或登录授权前确定归属并校验代理绑定。平台缺省保留 nil，重导时不要求原账号归属为空。
func (s *Service) prepareCodexImport(ctx context.Context, cfg domain.CodexImportConfig) (domain.CodexImportConfig, error) {
	if err := validateCodexImportConfig(cfg); err != nil {
		return cfg, err
	}
	owner, err := s.resolveCreationOwner(ctx, cfg.SupplierUserID, cfg.ProxyID, cfg.ProxyIDs)
	if err != nil {
		return cfg, err
	}
	if owner > 0 {
		cfg.SupplierUserID = &owner
	}
	return cfg, nil
}

// codexImportOutcome 单行导入结果（**提交点事实**：账号 id/名称取自本次写事务，
// 调用方无需再回读账号表）。Err 非 nil = 行级失败，文案即既有 failed[] 的 error。
type codexImportOutcome struct {
	Index               int
	AccountID           int64
	AccountName         string
	Imported            bool
	transferred         bool // 已确认转交，原组已不可查
	supplierViewChanged bool
	Err                 error
}

// conflictErr 行级写入冲突：Error() 保持既有文案（批量 failed[] 契约不变），
// Unwrap 到 ErrConflict —— 单行消费方（设备码登录）据此把「键冲突/跨类型冲突」
// 与「存储故障」分开映射状态，而不是把所有行级失败折叠成 409。
type conflictErr string

func (e conflictErr) Error() string { return string(e) }
func (e conflictErr) Unwrap() error { return ErrConflict }

// Preserve original order and indices. Only an uncertain COMMIT poisons a key
// for this batch; confirmed failures may be retried by a subsequent row.
func (s *Service) importCodexAccounts(ctx context.Context, rows []codexImportRow, tplID int64, groupID *int64, credType credential.Type, cfg domain.CodexImportConfig) []codexImportOutcome {
	outcomes := make([]codexImportOutcome, len(rows))
	type key struct{ email, accountID string }
	var uncertain map[key]*repository.UnconfirmedAccountCommit
	var change notify.Change
	for i, row := range rows {
		k := key{row.email, row.accountID}
		if lost := uncertain[k]; lost != nil {
			outcomes[i] = codexImportOutcome{Index: row.index, Err: lost}
			continue
		}
		if ctx.Err() != nil {
			outcomes[i] = codexImportOutcome{Index: row.index, Err: errors.New("请求已取消，本行未写入")}
			continue
		}
		out, err := s.importCodexRow(ctx, row, tplID, groupID, credType, cfg)
		out.Index, out.Err = row.index, err
		outcomes[i] = out
		if err != nil {
			var lost *repository.UnconfirmedAccountCommit
			if errors.As(err, &lost) {
				if uncertain == nil {
					uncertain = make(map[key]*repository.UnconfirmedAccountCommit)
				}
				uncertain[k] = lost
				change.Templates, change.SupplierView = true, true
			}
			continue
		}
		change.SupplierView = change.SupplierView || out.supplierViewChanged
		if out.transferred {
			change.Templates = true
			continue
		}
		var groups []int64
		if out.Imported {
			if groupID != nil {
				groups = []int64{*groupID}
			}
		} else {
			groups, err = s.store.GetAccountGroups(ctx, out.AccountID)
			if err != nil {
				s.log.Warn("codex import: account groups query failed")
				change.Templates = true
				continue
			}
		}
		if credType == credential.TypeBPS && len(groups) == 0 {
			change.Templates = true
		}
		change.Groups = append(change.Groups, groups...)
	}
	if !change.IsEmpty() {
		s.publishAccountChange(ctx, change, false)
	}
	return outcomes
}

// Never follow a changed binding, and never expose an ID before the receipt.
func (s *Service) importCodexRow(ctx context.Context, row codexImportRow, tplID int64, groupID *int64, credType credential.Type, cfg domain.CodexImportConfig) (codexImportOutcome, error) {
	cur, err := s.store.FindAccountExtByCodexKey(ctx, row.email, row.accountID, credType)
	if err != nil && !errors.Is(err, repository.ErrNotFound) {
		return codexImportOutcome{}, errors.New("账号查询失败")
	}
	owner := derefInt64(cfg.SupplierUserID)
	if cur != nil {
		if cur.CredentialType != credType {
			return codexImportOutcome{}, conflictErr("凭据类型不匹配，本行未写入")
		}
		if cfg.SupplierUserID != nil && owner != cur.SupplierUserID {
			return codexImportOutcome{}, conflictErr("账号归属不匹配，本行未写入")
		}
		owner = cur.SupplierUserID
	}
	var out codexImportOutcome
	err = s.store.WithAccountTx(ctx, func(tx repository.TxStore) error {
		if cur != nil && cur.DeletedAt == nil {
			out.AccountID, out.AccountName = cur.AccountID, cur.Name
			return tx.AdminReimportAccountExtCAS(ctx, row.accountExt(cur.AccountID, credType), cur.BindingVersion)
		}
		initial := &domain.Account{Name: row.email, TemplateID: tplID, Enabled: codexCreationEnabled(cfg, cur), MaxConcurrency: row.maxConc,
			UpstreamCostMultiplierBp: codexImportMultiplierBp(cfg), CacheDomain: codexImportCacheDomain(cfg), SupplierUserID: owner}
		if err := setCreationProxies(initial, cfg.ProxyID, cfg.ProxyIDs); err != nil {
			return err
		}
		material := row.accountExt(0, credType)
		if cur == nil && credType != credential.TypeBPS {
			material.CodexIdentity = new(NewCodexIdentity())
		}
		created, err := tx.CreateBoundAccount(ctx, initial, material, groupID, cur)
		if err != nil {
			return err
		}
		out = codexImportOutcome{AccountID: created.ID, AccountName: created.Name, Imported: true, transferred: cur != nil, supplierViewChanged: created.SupplierUserID > 0}
		return nil
	})
	if err != nil {
		return codexImportOutcome{}, importKeyConflictErr(err)
	}
	return out, nil
}

// accountExt 统一新建与重导的凭据列及登录资料。安装位只在新建时另填。
func (row *codexImportRow) accountExt(accountID int64, credType credential.Type) *domain.AccountExt {
	ext := &domain.AccountExt{
		AccountID: accountID, CredentialType: credType,
		CodexEmail: &row.email, CodexAccountID: &row.accountID,
		BPSProfile: row.bpsProfile, SIWCProfile: row.siwcProfile,
	}
	if credType.UsesOAuthColumns() {
		ext.CodexOAuthToken = &row.oauthToken
		ext.CodexOAuthRefreshToken = &row.oauthRT
		ext.CodexOAuthExpiresAt = row.oauthExpires
	} else {
		ext.CodexPATKey = &row.patKey
	}
	return ext
}

// Only confirmed write preconditions are conflicts. The batch directly returns
// Error() to callers, so neither storage details nor the other owner may escape.
func importKeyConflictErr(err error) error {
	var lost *repository.UnconfirmedAccountCommit
	if errors.As(err, &lost) {
		return lost
	}
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "23505" && (pg.ConstraintName == "accountext_codex_email_codex_account_id" || pg.ConstraintName == "accountext_bps_email_account_id") {
		return conflictErr("键冲突：同组账号已存在或并发导入，本行未写入")
	}
	if errors.Is(err, repository.ErrConflict) {
		return conflictErr("账号或绑定条件已变化，本行未写入")
	}
	return errors.New("账号写入失败")
}
