// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/ent"
	"github.com/is7qin/c3api/internal/ent/account"
	"github.com/is7qin/c3api/internal/ent/accountext"
	"github.com/is7qin/c3api/internal/storeerr"
)

// AccountExtRepo 账号类型化鉴权扩展（account_ext 1:1 边缘表；Codex/BPS
// provider-specific validation and shared identity envelope；Codex 列组：codex_identity
// （持久身份 jsonb，含 installation_id/BPS profile）+
// codex_oauth_* 组 + codex_pat_key 组；列组类型约束由 service 校验）。未来
// claude oauth 等新类型 → 新增 ext_claude_repo.go 同构。
type AccountExtRepo struct {
	client *ent.Client
	// driver 为原始 dialect.Driver：TryInsert 的 owner 锁账号（SELECT ... FOR UPDATE）
	// 走 raw SQL（ent 生成器无 FOR UPDATE 入口）；WithTx/tx 面事务驱动保证 raw SQL
	// 与 ent 构建器同连接。
	driver dialect.Driver
}

// extIdentityField 标识 ext 凭据面里参与"是否改身份"判定的字段。凭据面整体是
// 身份类（spec §5.5 的 ext 行）：管理面换凭据即换账号身份 ⇒ 推进 K ⇒ 在途判定
// （失效判决 / latch / 健康记录 / continuation）作废。
//
// 凭据值（token / refresh / expires）也在列，因为管理面写入是**凭据替换**：
// 持久身份与 digest 之外的凭据材料同样只由这次写入决定。SDK 自动刷新走
// WriteOAuthRotationCAS（只锁不改 accounts 行）——它天然 K 中性，"刷新同一账号的
// 令牌"不是身份写入。
type extIdentityField uint8

const (
	extCredentialType extIdentityField = iota
	extOAuthToken
	extOAuthRefresh
	extOAuthExpires
	extPATKey
	extEmail
	extCodexAccountID
)

// extIdentityChanged 报告 next 相对既有行 cur 在**指定字段**上是否按值变更。
// 判定统一为"归一后按值"：指针 nil 与空值等价（该写面的 nil = 清空）。
// cur == nil（无既有行 = 首次创建）视为变更。
//
// 这是 ext 侧唯一的身份变更判据：全量 PUT 和同键重导都调用它，不得各自重写
// 一份字段清单。幂等重写（值未变）返回 false ⇒ 只推进 C、不推进 K（spec §3.5）。
func extIdentityChanged(cur, next *domain.AccountExt, fields ...extIdentityField) bool {
	if cur == nil {
		return true
	}
	if next == nil {
		return false
	}
	for _, f := range fields {
		switch f {
		case extCredentialType:
			if next.CredentialType != cur.CredentialType {
				return true
			}

		case extOAuthToken:
			if derefString(next.CodexOAuthToken) != derefString(cur.CodexOAuthToken) {
				return true
			}
		case extOAuthRefresh:
			if derefString(next.CodexOAuthRefreshToken) != derefString(cur.CodexOAuthRefreshToken) {
				return true
			}
		case extOAuthExpires:
			if !sameTimePtr(next.CodexOAuthExpiresAt, cur.CodexOAuthExpiresAt) {
				return true
			}
		case extPATKey:
			if derefString(next.CodexPATKey) != derefString(cur.CodexPATKey) {
				return true
			}
		case extEmail:
			if derefString(next.CodexEmail) != derefString(cur.CodexEmail) {
				return true
			}
		case extCodexAccountID:
			if derefString(next.CodexAccountID) != derefString(cur.CodexAccountID) {
				return true
			}
		}
	}
	return false
}

// derefString nil 安全的字符串取值：凭据面比较里 nil 与空串同值（该写面 nil = 清空）。
func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// sameTimePtr 时刻指针按值相等（nil 与 nil 相等）。
func sameTimePtr(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

func accountExtRow(ctx context.Context, tx *ent.Client, accountID int64) (*ent.AccountExt, error) {
	row, err := tx.AccountExt.Query().Where(accountext.AccountIDEQ(accountID)).Only(ctx)
	if ent.IsNotFound(err) {
		return nil, nil
	}
	return row, err
}

// loadAccountExtInTx returns nil for a missing row and rejects corrupt projections.
//
// 分支取行自身类型：本函数只服务写面回读，而写面在同一事务里已经用
// validateAccountExtTemplate 断言过 ext 行的 BPS 位与模板一致（Responses provider
// 模板），故"行类型"与"模板类型"在该事务内是同一个分支答案——这里不是在没有
// 模板上下文时冒充模板类型。
func loadAccountExtInTx(ctx context.Context, tx *ent.Client, accountID int64) (*domain.AccountExt, error) {
	row, err := accountExtRow(ctx, tx, accountID)
	if err != nil || row == nil {
		return nil, err
	}
	return toDomainAccountExt(row, credential.Type(row.CredentialType))
}

// bumpAccountGeneration 在同一个 UPDATE 里推进 C（无条件）并按需推进 K：C 用
// **相对自增**（与 guard 解耦——把 expected 写进 C 会同时破坏客户端 CAS 令牌与
// 重编译水位），guard 仍是 C 前置条件。
//
// **作用域（§2.5）**：ctx 带作用域时 owner 谓词同样 AND 进本 UPDATE——越域账号
// 影响 0 行，调用方按「stale/越域」同一分支拒绝（不写他人行、不推进他人代际）。
func bumpAccountGeneration(ctx context.Context, u *ent.AccountUpdate, accountID, expectedRevision int64, advanceIdentity bool) (int, error) {
	u = u.Where(account.IDEQ(accountID), account.LifecycleRevisionEQ(expectedRevision)).
		AddLifecycleRevision(1)
	u = accountOwnerUpdate(ctx, u)
	if advanceIdentity {
		u = u.AddIdentityRevision(1).ClearBpsAuthEpoch()
	}
	return u.Save(ctx)
}

// UpsertAccountExt is the existing transaction import entry point. For BPS it
// is insert-only and inside WithTx; replacement requires a fenced write.
func (r *AccountExtRepo) UpsertAccountExt(ctx context.Context, e *domain.AccountExt) (*domain.AccountExt, error) {
	if e == nil {
		return nil, ErrInvalidInput
	}
	if e.CredentialType.IsBPS() {
		if _, inTx := r.driver.(*txDriver); !inTx {
			return nil, ErrProviderNotWired
		}
	}
	var saved *domain.AccountExt
	err := withWriteTx(ctx, r.driver, func(client *ent.Client, driver dialect.Driver) error {
		if err := lockOwnedAccountForUpdate(ctx, driver, e.AccountID); err != nil {
			return err
		}
		if err := validateAccountExtTemplate(ctx, client, e); err != nil {
			return err
		}
		cur, err := accountExtRow(ctx, client, e.AccountID)
		if err != nil {
			return err
		}
		if cur != nil && e.CredentialType.IsBPS() {
			return fmt.Errorf("%w: existing BPS credentials require a fenced write", ErrConflict)
		}
		identity, err := mergeIdentityForWrite(cur, e)
		if err != nil {
			return err
		}
		if err := upsertAccountExtRow(ctx, client, e, identity); err != nil {
			return err
		}
		saved, err = loadAccountExtInTx(ctx, client, e.AccountID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return saved, nil
}

func newAccountExtCreate(client *ent.Client, e *domain.AccountExt, identity *domain.IdentityEnvelope) *ent.AccountExtCreate {
	create := client.AccountExt.Create().
		SetAccountID(e.AccountID).
		SetCredentialType(string(e.CredentialType)).
		SetNillableCodexOauthToken(e.CodexOAuthToken).
		SetNillableCodexOauthRefreshToken(e.CodexOAuthRefreshToken).
		SetNillableCodexOauthExpiresAt(e.CodexOAuthExpiresAt).
		SetNillableCodexPatKey(e.CodexPATKey).
		SetNillableCodexEmail(e.CodexEmail).
		SetNillableCodexAccountID(e.CodexAccountID)
	if identity != nil {
		create.SetCodexIdentity(identity)
	}
	return create
}

func upsertAccountExtRow(ctx context.Context, client *ent.Client, e *domain.AccountExt, identity *domain.IdentityEnvelope) error {
	_, err := newAccountExtCreate(client, e, identity).
		OnConflictColumns(accountext.FieldAccountID).
		Update(func(u *ent.AccountExtUpsert) {
			u.SetCredentialType(string(e.CredentialType))
			if identity != nil {
				u.SetCodexIdentity(identity)
			} else {
				u.ClearCodexIdentity()
			}
			if e.CodexOAuthToken != nil {
				u.SetCodexOauthToken(*e.CodexOAuthToken)
			} else {
				u.ClearCodexOauthToken()
			}
			if e.CodexOAuthRefreshToken != nil {
				u.SetCodexOauthRefreshToken(*e.CodexOAuthRefreshToken)
			} else {
				u.ClearCodexOauthRefreshToken()
			}
			if e.CodexOAuthExpiresAt != nil {
				u.SetCodexOauthExpiresAt(*e.CodexOAuthExpiresAt)
			} else {
				u.ClearCodexOauthExpiresAt()
			}
			if e.CodexPATKey != nil {
				u.SetCodexPatKey(*e.CodexPATKey)
			} else {
				u.ClearCodexPatKey()
			}
			if e.CodexEmail != nil {
				u.SetCodexEmail(*e.CodexEmail)
			} else {
				u.ClearCodexEmail()
			}
			if e.CodexAccountID != nil {
				u.SetCodexAccountID(*e.CodexAccountID)
			} else {
				u.ClearCodexAccountID()
			}
		}).
		ID(ctx)
	return err
}

// TryInsertAccountExt 先写者胜的空插入（首写原子性——并发双导入同一账号时
// 保持先写身份：ON CONFLICT (account_id) DO NOTHING，冲突行跳过不覆盖不报错）。
// 返回是否实际插入：true = 本请求首写胜出（行已含本次全量字段）；
// false = 冲突（已有行），调用方应沿用存量身份后走 UpsertAccountExt 写令牌。
// 账号缺 id（FK）/ 越域 → error（越域 ⇒ ErrNotFound）。
//
// **作用域（§2.5）**：插入与「账号归属可见性」在同一事务与同一 owner 锁边界内完成
// ——写前以 owner 谓词 `SELECT ... FOR UPDATE` **锁账号行**（越域/缺失 ⇒ ErrNotFound，
// 不落 ext 行），再在同一事务内 INSERT。并发转属必须更新同一 accounts 行，故被本锁
// 挡住、直到本事务结束——不存在「先无锁 Exist 通过、另一连接转属并提交、随后 INSERT
// 不复核 owner」的窗口（spec S:139/S:826）。
func (r *AccountExtRepo) TryInsertAccountExt(ctx context.Context, e *domain.AccountExt) (bool, error) {
	if e == nil {
		return false, ErrInvalidInput
	}
	var inserted bool
	err := withWriteTx(ctx, r.driver, func(client *ent.Client, txDrv dialect.Driver) error {
		if err := lockOwnedAccountForUpdate(ctx, txDrv, e.AccountID); err != nil {
			return err
		}
		if err := validateAccountExtTemplate(ctx, client, e); err != nil {
			return err
		}
		identity, err := mergeIdentityForWrite(nil, e)
		if err != nil {
			return err
		}
		err = newAccountExtCreate(client, e, identity).
			OnConflictColumns(accountext.FieldAccountID).
			DoNothing().
			Exec(ctx)
		inserted = err == nil
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		return nil // err == sql.ErrNoRows：冲突，先写者已落行（不覆盖）
	})
	if err != nil {
		return false, err
	}
	return inserted, nil
}

// lockOwnedAccountForUpdate 在**写事务内**以 owner 谓词加 `FOR UPDATE` 锁账号行
// （spec §2.5）：越域/缺失 ⇒ ErrNotFound（行数 0）。作用域未注入（管理面）时仅锁
// 账号存在。持锁期间并发转属（UPDATE accounts ... supplier_user_id）会阻塞在行锁
// 上，直到本事务结束——故「owner 复核」与「ext 写/读」之间无转属窗口。
func lockOwnedAccountForUpdate(ctx context.Context, driver dialect.Driver, accountID int64) error {
	query := `SELECT id FROM accounts WHERE id = $1`
	args := []any{accountID}
	if s := domain.AccountScopeFrom(ctx); s.Set {
		args = append(args, s.OwnerUID)
		query += fmt.Sprintf(" AND supplier_user_id = $%d", len(args))
	}
	query += " FOR UPDATE"
	rows := &entsql.Rows{}
	if err := driver.Query(ctx, query, args, rows); err != nil {
		return err
	}
	defer rows.Close() // nolint:errcheck // Rows.Err reports iteration failures.
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return err
		}
		return fmt.Errorf("%w: account_id=%d missing or outside scope", ErrNotFound, accountID)
	}
	return nil
}

// ErrStaleCredential 是 storeerr.ErrStaleCredential 的**同值别名**（本包纪律：canonical
// 在 internal/storeerr，这里只做同值别名，登记在 storeerr_alias_gate_test.go）。
//
// 语义：轮转回写的 CAS 命中 0 行，且身份代际 K **没有**变——同一身份下这份凭据已经
// 被别的实例换掉了（spec credential-rotation-propagation §N3）。
var ErrStaleCredential = storeerr.ErrStaleCredential

// WriteOAuthRotationCAS 轮转回写（SDK 接入 §1——SDK OnTokenRotated 回调落库面；
// spec credential-rotation-propagation §N3）：account_ext
// **部分更新**（幂等收敛语义与 upsert 等价——重复回调重复 UPDATE 收敛）仅
// codex_oauth_token / codex_oauth_refresh_token / codex_oauth_expires_at 三列——
// 其余列不动（避免 UpsertAccountExt 全量 upsert 的 ClearX 清空：nil 字段会把
// codex_identity/pat/email 等列清 NULL，ext_codex_repo.go:43-85）。
//
// **唯一入口**：轮转回写只有这一个方法，且**恒带** K + 旧 AT 双围栏——没有"不带旧 AT
// 谓词"的变体（那条更宽的门在结构性收口里删除：它缺 AT 谓词，多实例并发轮转时后到者
// 会覆盖先到者刚落地的新 RT，正是 §N3 要堵的缺陷）。调用点拿不到更宽的写面，也就不
// 可能"顺手"绕过围栏。
//
// expiresAt 为调用方携带的旧过期时刻（SDK 回调无 expiry、refreshResponse 无
// expires_in——保旧语义：恒写携带值，不引入新值；nil = 写 NULL，与"未知过
// 期"语义一致）。at/rt 由 SDK 保证非空（响应缺 refresh_token 时 SDK 保留内
// 存旧 rt 后回调——盲写不落空）。
//
// **提交围栏（§3.3b-2 的"轮转回写"半边 + §N3）**：谓词
// `account_id = $id AND account.identity_revision = $K AND
// COALESCE(codex_oauth_token,”) = $oldAT` 与更新在**同一条** SQL 里提交：
//   - K：管理面换凭据（身份写入）后，旧 Auth 在途 refresh 迟到的结果必须落空；
//   - 旧 AT：同一身份下**别的实例**先轮转成功之后，后到者不得把先写者的新 RT 覆盖成
//     自己那一版。AT 是"这一版凭据是否已被换掉"的证据；RT 每轮都换，不能作谓词
//     （见下方"为什么围栏维度不是旧 RT"）。
//
// 命中 0 行 ⇒ **作用域内窄读** `readRotationState`（spec credential-rotation-propagation
// §D6：只取 `accounts.identity_revision`，**不 JOIN templates**）区分：
//   - 行缺失/越域 ⇒ ErrNotFound（配置损坏：codex 账号必有 ext 行，选号前提；
//     fail-closed——错误 → SDK 回调重试 → 连续达阈值 CallbackDeliveryError fatal，
//     管理员重新导入后恢复。不做 INSERT 路径：回调无身份/类型材料）；
//   - `identity_revision != ExpectedIdentityRevision` ⇒ ErrStaleIdentityRevision；
//   - 否则 ⇒ ErrStaleCredential（新的同族哨兵；K 没变，凭据被别的实例换代）。
//
// **为什么回读面必须窄**：`GetOwnedAccountCredential` 为投影凭据类型会 `LEFT JOIN
// templates`（模板行缺失即报错）。把它放在 0 行分支上，就把"模板配置损坏"翻译成
// "轮转回写失败" ——SDK 侧会 panic/重试并把账号判死，而真相只是"这次轮转已陈旧"。
// 轮转分类只依赖**身份代际 K**（CAS 谓词的另一半，与写面同源），所以窄读既够用也
// 免疫模板面（N4 的采纳读面另走 `GetOwnedAccountCredential`，两条读面刻意分开）。
//
// 两枚陈旧哨兵对调用方的行为一致（丢弃陈旧事件、不判死、不改账号状态），但语义
// 必须分开：一个说"身份被管理面替换"，另一个说"同一身份下凭据被别的实例换代"——
// 合并会让日志/审计把两类运维事实混成一条（§3 的两个哨兵裁决）。
//
// **COALESCE 与调度器 `derefString` 的 nil→"" 投影逐字对齐**：NULL 的 legacy 行
// （`codex_oauth_token IS NULL`）在 `ExpectedAccessToken == ""` 时也算命中——否则
// 老库存量账号的第一次 SDK 轮转会被误判成陈旧，永久停在 NULL 上。
//
// 为什么围栏维度不是"旧 RT"（沿用既有裁决）：RT 每轮都换。多实例下同一账号的两个
// Auth 各自轮转，DB 的 RT 由先到者写成新的——用旧 RT 作谓词会把**合法**轮转判成
// 陈旧，让 DB 永久停在已吊销的那一版。K 只由管理面身份写入推进、SDK 自刷新中性，
// 是身份维度的正确判据；AT 只承担"凭据内容是否已被换代"这一维。
//
// **RT 的换代不靠 CAS，靠采纳**（spec credential-rotation-propagation §N4）：后到者
// 的 RT 已经过期（先写者换掉了它），这件事在 SDK 侧由"刷新终态 + DB 凭据回读"判定
// ——`sdkbridge` 的每条目一次裁决比对 DB 的 (K, AT, RT)，任一异于本地就采纳 DB、
// 不判死。CAS 侧只保证"不会把新 RT 覆盖成旧 RT"，不负责让后到者发现自己落后。
func (r *AccountExtRepo) WriteOAuthRotationCAS(ctx context.Context, w domain.RotationWrite) error {
	// 与重导同序：只锁这个账号，等并发写提交后 PG 会在最新父行上复核 K，再写 ext。
	u := r.client.AccountExt.Update().
		Where(accountext.AccountIDEQ(w.AccountID), accountext.HasAccountWith(
			account.IDEQ(w.AccountID), account.IdentityRevisionEQ(w.ExpectedIdentityRevision),
			func(s *entsql.Selector) { s.ForUpdate() },
		)).
		SetCodexOauthToken(w.AccessToken).
		SetCodexOauthRefreshToken(w.RefreshToken)
	// COALESCE(codex_oauth_token,'') = $oldAT 的 ent 拼写：非空 ⇒ 等值；
	// 空 ⇒ "= '' 或 IS NULL"（SQL 里 col = '' 不匹配 NULL，必须显式 OR）。
	if w.ExpectedAccessToken == "" {
		u = u.Where(accountext.Or(accountext.CodexOauthTokenEQ(""), accountext.CodexOauthTokenIsNil()))
	} else {
		u = u.Where(accountext.CodexOauthTokenEQ(w.ExpectedAccessToken))
	}
	if w.ExpiresAt != nil {
		u = u.SetCodexOauthExpiresAt(*w.ExpiresAt)
	} else {
		u = u.ClearCodexOauthExpiresAt() // SetNillable(nil) 是 no-op——保旧 nil 需显式清
	}
	n, err := u.Save(ctx)
	if err != nil {
		return err
	}
	if n == 0 {
		// 0 行 ⇒ 单次**窄读**区分"身份被换"与"凭据被换"（§D6：只取
		// `identity_revision`，不 JOIN templates——模板行缺失不得把陈旧分类升级成
		// DB 故障）。缺行/越域 ⇒ ErrNotFound（**不是**任何一枚陈旧哨兵：作用域外
		// 的行对供应商面不可见）；其它读取错误原样返回（fail-closed，由调用方按
		// DB 故障处理）。
		st, rerr := r.readRotationState(ctx, w.AccountID)
		if rerr != nil {
			return rerr
		}
		if st.identityRevision != w.ExpectedIdentityRevision {
			return fmt.Errorf("%w: account_id=%d rotation from stale identity revision %d",
				ErrStaleIdentityRevision, w.AccountID, w.ExpectedIdentityRevision)
		}
		return fmt.Errorf("%w: account_id=%d identity_revision=%d rotation from superseded credential",
			ErrStaleCredential, w.AccountID, w.ExpectedIdentityRevision)
	}
	return nil
}

// rotationState 是轮转 CAS 命中 0 行时**唯一**需要的回读事实（spec
// credential-rotation-propagation §D6）：父行身份代际 K。
//
// 分类判据**只有 K**（`identity_revision`，与 CAS 谓词同源）。回读面刻意不取
// AT/RT（CAS 已经用旧 AT 作谓词，两列在分类上没有读者——取了也没人用，反而会被
// 后来者当成"可以据此判陈旧"的第二个真相来源），也不取模板/凭据类型的任何字段
// ——那条依赖会让"模板行缺失"变成"轮转回写失败"、从而把一次陈旧轮转升级成 SDK
// 侧的 panic/重试/判死链。
type rotationState struct {
	identityRevision int64
}

// readRotationState 读取轮转分类需要的最小事实（0 行回读；缺行/越域 ⇒ ErrNotFound）。
//
// 与 `GetOwnedAccountCredential`（N4 的采纳读面）**刻意分开**：那条读面为投影凭据
// 类型必须带模板，这条读面只回答"这一版凭据还在不在、K 有没有前进"。
//
// **窄读语句的字面量必须留在函数体内**（不得提到包级 const）：本包的作用域门禁
// （`pg_scope_fence_test.go` 的 rawSQL 站点判据）只扫 FuncDecl 体内的字符串字面量，
// 语句一旦外提，owner 谓词就脱离了门禁的见证面——站点登记会静默失明，删掉作用域
// 谓词也不会红。对应站点：`ext_codex_repo.readRotationState/sql`。
func (r *AccountExtRepo) readRotationState(ctx context.Context, accountID int64) (rotationState, error) {
	// 语句形状：`account_exts JOIN accounts`，**不 JOIN templates**。作用域（供应商面）
	// 与 `GetOwnedAccountCredential` 逐字同谓词（owner + 软删），所以越域/已删账号在
	// 这里同样落 ErrNotFound，分类语义与旧实现一致。
	query := `SELECT a.identity_revision
FROM account_exts e JOIN accounts a ON a.id = e.account_id
WHERE e.account_id = $1`
	args := []any{accountID}
	if s := domain.AccountScopeFrom(ctx); s.Set {
		args = append(args, s.OwnerUID)
		query += fmt.Sprintf(" AND a.supplier_user_id = $%d AND a.deleted_at IS NULL", len(args))
	}
	rows := &entsql.Rows{}
	if err := r.driver.Query(ctx, query, args, rows); err != nil {
		return rotationState{}, err
	}
	defer rows.Close() // nolint:errcheck // Rows.Err reports iteration failures.
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return rotationState{}, err
		}
		return rotationState{}, fmt.Errorf("%w: account_id=%d missing or outside scope", ErrNotFound, accountID)
	}
	var st rotationState
	if err := rows.Scan(&st.identityRevision); err != nil {
		return rotationState{}, err
	}
	return st, nil
}

// FindAccountExtByCodexKey 组合幂等键查重（批量导入专用——(codex_email,
// codex_account_id) 双条件 + 凭据身份组定位；GetAccountExt 仅按 account_id，
// 查重面不存在）。命中返回行（含 credential_type——跨类型判定用）；缺行 →
// ErrNotFound。
//
// **身份组（§2.5）**：同一个 ChatGPT 账号可以在 Codex 与 BPS 两个独立 provider
// 下各存在一行（不同 endpoint / 配额 / profile），故查重必须按
// credential.IdentityGroup() 收窄：BPS 只与 BPS 去重，Codex 仍在 oauth/pat
// 之间互斥（0002 的两条部分唯一索引在同一层面兜底）。组内优先返回与本次凭据
// 同类型的行；否则返回组内最早行，由调用方按 `cur.CredentialType != credType`
// 判跨类型冲突。
//
// **作用域（§2.5）**：供应商面（ctx 带作用域）时 owner 谓词经子查询 AND 进**同
// 一条 SQL**——他人归属的同键行查不到，于是不会走「先全局命中、再应用层比归属」
// 的 TOCTOU 路径（那正是 spec 明令禁止的形状）。跨归属同键随后撞全局唯一索引
// （23505）⇒ 行级 failed，不改他人行（调用方把它翻成不透出他人 id 的文案）。
func (r *AccountExtRepo) FindAccountExtByCodexKey(ctx context.Context, codexEmail, codexAccountID string, credType credential.Type) (*domain.AccountExt, error) {
	group := credType.IdentityGroup()
	types := make([]string, 0, len(group))
	for _, t := range group {
		types = append(types, string(t))
	}
	rows, err := r.accountExtQuery(ctx).
		Where(
			accountext.CodexEmailEQ(codexEmail),
			accountext.CodexAccountIDEQ(codexAccountID),
			accountext.CredentialTypeIn(types...),
		).
		// 模板类型与 ext 行在同一次 Query 的一致性边界里带出（eager-load 的
		// 账号→模板边）：身份投影分支只许由模板决定（spec J4）。
		WithAccount(func(q *ent.AccountQuery) { q.WithTemplate() }).
		Order(ent.Asc(accountext.FieldID)).
		All(ctx)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("%w: codex key not found in scope", ErrNotFound)
	}
	for _, row := range rows {
		if credential.Type(row.CredentialType) == credType {
			return toDomainAccountExtWithTemplate(row)
		}
	}
	return toDomainAccountExtWithTemplate(rows[0])
}

var errInvalidBPSAccountExt = errors.New("repository: invalid stored BPS credentials")

// mergeIdentityForWrite mutates only the fields owned by this credential type.
// Read the original envelope under the account lock, not from caller projections.
//
// **四步独立应用**（spec §4.3；不是 else-if 链）：每个写入者的字段各自合并一次，
// 于是「BPS 写 profile」与「SIWC 写子树」都不会顺手吃掉别人的字段，任何一步都不
// 依赖另一部的分支结果：
//
//  1. BPS：合并 `bps` 子树（既有语义；nil profile = 沿用存量 profile，仍要过
//     validateBPSExt 的活性校验）；
//  2. SIWC：合并 `siwc` 子树（新；nil profile = 沿用存量子树，非 nil 才替换）；
//  3. installation_id：`next.CodexIdentity != nil` 时合并（既有语义）；
//  4. 否则（identity 为 nil）：**仅当类型既非 BPS 也非 SIWC** 才删除 installation_id。
//
// 第 4 步的 SIWC 豁免不是可选优化：SIWC 重登时调用方传的 CodexIdentity 可能为 nil
// （登录材料来自 siwc 子树，安装位不在本次写入的语义里），而 `validateAccountExtTemplate`
// **不拦** 空 installation_id——少了这条豁免，一次重登就会静默删掉安装位（域不变量
// 要求 codex 通道账号非空）。BPS 侧同理（既有 `else if` 顺序已经隐含了这一点，
// 这里显式写出来，避免"顺序依赖"再一次成为隐式契约）。
//
// 落盘判据是**合并后的 envelope**（返回值），不是 `next.CodexIdentity`：调用方
// （upsertAccountExtRow）据此决定 Set/Clear，见 UpsertAccountExt 的两个写入口。
func mergeIdentityForWrite(cur *ent.AccountExt, next *domain.AccountExt) (*domain.IdentityEnvelope, error) {
	var env domain.IdentityEnvelope
	if cur != nil && cur.CodexIdentity != nil {
		env = *cur.CodexIdentity
	}
	// isBPS 只求值一次：谓词预算门禁按**调用点**计数（ext_codex_repo.go 4 处），
	// 本函数里的两步共用同一个布尔值——多余的一次调用会让门禁红，而那正是"这个
	// 文件多了一处类型判断"的信号，不该靠调预算表糊过去。
	isBPS := next.CredentialType.IsBPS()
	// ① BPS 子树（独立应用）。
	if isBPS {
		profile := next.BPSProfile
		if profile == nil {
			profile = env.BPSProfile()
		}
		candidate := *next
		candidate.BPSProfile = profile
		if err := validateBPSExt(&candidate); err != nil {
			return nil, fmt.Errorf("%w: %s", ErrInvalidInput, err.Error())
		}
		if next.BPSProfile != nil {
			merged, err := env.ReplaceBPSProfile(profile)
			if err != nil {
				return nil, err
			}
			env = merged
		}
	}
	// ② SIWC 子树（独立应用，不与 installation 互斥）。nil profile = 保留存量子树
	// （spec §4.3："nil 写 = 保留"）；值的规范化/对象校验在 identityenv 的唯一实现里。
	if next.CredentialType == credential.TypeSIWC && next.SIWCProfile != nil {
		merged, err := env.ReplaceSIWCProfile(next.SIWCProfile)
		if err != nil {
			return nil, fmt.Errorf("%w: %s", ErrInvalidInput, err.Error())
		}
		env = merged
	}
	// ③ installation_id（独立应用）。
	if next.CodexIdentity != nil {
		merged, err := env.MergeCodexInstallation(next.CodexIdentity.InstallationID)
		if err != nil {
			return nil, err
		}
		env = merged
	} else if !isBPS && next.CredentialType != credential.TypeSIWC {
		// ④ 既有 nil-CodexIdentity 清空契约，但只清 **Codex 专有**字段，且 BPS/SIWC
		// 豁免：这两类的凭据材料不在 installation_id 里，传 nil 不代表"要清安装位"。
		if _, present := env["installation_id"]; present {
			env = env.Clone()
			delete(env, "installation_id")
		}
	}
	if len(env) == 0 {
		return nil, nil
	}
	return &env, nil
}

func validateBPSExt(ext *domain.AccountExt) error {
	if err := domain.ValidateBPSProfileJSON(ext.BPSProfile); err != nil {
		return errors.New("BPS profile must be a non-null JSON object")
	}
	if strings.TrimSpace(derefString(ext.CodexOAuthToken)) == "" ||
		strings.TrimSpace(derefString(ext.CodexOAuthRefreshToken)) == "" ||
		strings.TrimSpace(derefString(ext.CodexAccountID)) == "" || ext.CodexPATKey != nil {
		return errors.New("BPS requires OAuth credentials and upstream account ID, without a PAT")
	}
	return nil
}

func identityEnvelopeChanged(cur *ent.AccountExt, next *domain.IdentityEnvelope) (bool, error) {
	var old *domain.IdentityEnvelope
	if cur != nil {
		old = cur.CodexIdentity
	}
	before, err := json.Marshal(old)
	if err != nil {
		return false, err
	}
	after, err := json.Marshal(next)
	if err != nil {
		return false, err
	}
	return !domain.IdentityJSONEqual(before, after), nil
}

func validateAccountExtTemplate(ctx context.Context, client *ent.Client, ext *domain.AccountExt) error {
	tpl, err := client.Account.Query().Where(account.IDEQ(ext.AccountID)).QueryTemplate().Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return fmt.Errorf("%w: account %d has no template", ErrNotFound, ext.AccountID)
		}
		return err
	}
	ct := credential.Type(tpl.CredentialType)
	// Legacy Codex ext rows predate template credential typing and are allowed
	// to retain their existing method contract. BPS is strict: never write BPS
	// credentials through a non-BPS template (or a non-BPS ext through BPS).
	//
	// 判定与读面共用 assertExtCredentialType（门禁 G-B 的唯一注册行）；错误
	// **双包**：写面调用方按 ErrInvalidInput 分流，读面/运维按
	// ErrCredentialTypeMismatch 识别同一事实（spec J2）。
	if err := assertExtCredentialType(ct, ext.CredentialType); err != nil {
		return fmt.Errorf("%w: account_id=%d: %w", ErrInvalidInput, ext.AccountID, err)
	}
	return nil
}

// accountExtQuery ext 查询基座：作用域未注入（管理面全量）⇒ 不附加谓词；供应商面
// ⇒ 限定在「本归属账号」内——owner 谓词经**关联子查询（EXISTS）AND 进同一条 SQL**，
// 在 ext 查询**执行时**参与 WHERE。**不得**先执行 `accounts.IDs(ctx)` 再以物化旧
// id 集独立查 ext（那会把 service 的 TOCTOU 搬到 repository：两条语句之间转属即读
// 到他人 ext，违反 spec S:139/S:826）。
//
// **与账号单读同谓词**：不额外过滤软删——软删判据由调用方按行内 `deleted_at` 自行
// 决定（导入路径据 hit 行决定「换凭据 + 复活」，而不是把已删行伪装成键冲突）。
func (r *AccountExtRepo) accountExtQuery(ctx context.Context) *ent.AccountExtQuery {
	q := r.client.AccountExt.Query()
	s := domain.AccountScopeFrom(ctx)
	if !s.Set {
		return q
	}
	// 归属集由子查询判定：命中 0 行（无归属账号）自然看不到任何 ext（fail-closed，
	// 与旧「空 id 集」同义，但不再有两次查询之间的转属窗口）。
	return q.Where(accountext.HasAccountWith(accountOwnerPred(s)...))
}

// accountOwnerFilter 把归属谓词 AND 进 accounts 上的 UPDATE（`WHERE id = $1 AND
// supplier_user_id = $2`）：影响行数 0 即代表「账号越域或 revision 陈旧」，两种
// 情形在调用方同一错误分支（不区分，避免泄漏他人行状态）。
func accountOwnerUpdate(ctx context.Context, u *ent.AccountUpdate) *ent.AccountUpdate {
	s := domain.AccountScopeFrom(ctx)
	if !s.Set {
		return u
	}
	return u.Where(account.SupplierUserID(s.OwnerUID))
}

// GetAccountExt 按账号取类型化鉴权扩展；缺行 → ErrNotFound。
//
// 模板类型与 ext 行在同一次 Query 的 eager-load 里带出（同一一致性边界）：
// 投影分支只许由模板决定（spec J4）。
func (r *AccountExtRepo) GetAccountExt(ctx context.Context, accountID int64) (*domain.AccountExt, error) {
	row, err := r.client.AccountExt.Query().
		Where(accountext.AccountIDEQ(accountID)).
		WithAccount(func(q *ent.AccountQuery) { q.WithTemplate() }).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, fmt.Errorf("%w: account_id=%d missing", ErrNotFound, accountID)
		}
		return nil, err
	}
	return toDomainAccountExtWithTemplate(row)
}

// GetOwnedAccountExt 作用域内的 ext 单读（§2.5）：owner 谓词经**关联子查询
// （EXISTS）AND 进同一条 SQL**，在 ext 查询**执行时**参与 WHERE——越域 ⇒ 零行 ⇒
// ErrNotFound。不存在「先执行 accounts.IDs 取 owner 集合、再以物化旧 id 集独立查
// ext」的两查询窗口（第二条 WHERE 不含 owner 时，两条语句之间转属即读到他人凭据，
// 违反 spec S:139/S:826）。
// 无 ext 行（api-key）同样 ErrNotFound（调用方按「无上游能力」处理，与
// GetAccountExt 同族错误，不区分缺失原因以免泄漏归属）。
//
// 子查询带 `deleted_at IS NULL`：软删账号不可见（与账号读面同谓词）。
func (r *AccountExtRepo) GetOwnedAccountExt(ctx context.Context, accountID int64) (*domain.AccountExt, error) {
	q := r.client.AccountExt.Query().Where(accountext.AccountIDEQ(accountID))
	if s := domain.AccountScopeFrom(ctx); s.Set {
		q = q.Where(accountext.HasAccountWith(
			account.ID(accountID),
			account.SupplierUserID(s.OwnerUID),
			account.DeletedAtIsNil(),
		))
	}
	row, err := q.WithAccount(func(q *ent.AccountQuery) { q.WithTemplate() }).Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, fmt.Errorf("%w: account_id=%d missing", ErrNotFound, accountID)
		}
		return nil, err
	}
	return toDomainAccountExtWithTemplate(row)
}

// accountExtTemplateType 取 ext 行的模板类型（eager-load 的 账号→模板 边）。
// 缺边 ⇒ 显式错误：account_ext 的父账号必有模板（template_id NOT NULL），静默退回
// ext 列就是在没有模板上下文时冒充模板类型（spec J4 禁止）。
func accountExtTemplateType(e *ent.AccountExt) (credential.Type, error) {
	if e.Edges.Account == nil || e.Edges.Account.Edges.Template == nil {
		return "", fmt.Errorf("account_id=%d: account_ext has no template context", e.AccountID)
	}
	return credential.Type(e.Edges.Account.Edges.Template.CredentialType), nil
}

// toDomainAccountExtWithTemplate 单读 ext 行的唯一投影口：模板类型来自同一次
// Query 的 eager-load（同一一致性边界），再按 projectExtIdentity 断言 + 选分支。
func toDomainAccountExtWithTemplate(e *ent.AccountExt) (*domain.AccountExt, error) {
	tplType, err := accountExtTemplateType(e)
	if err != nil {
		return nil, err
	}
	ext := accountExtColumns(e)
	if err := projectExtIdentity(ext, e.CodexIdentity, &tplType); err != nil {
		return nil, err
	}
	return ext, nil
}

// accountExtProjectionColumns ext 投影的列清单：额度面凭据投影与调度器快照共用
// 一份（表别名固定为 `e`，顺序即扫描顺序——改动必须同步 scanAccountExt）。
const accountExtProjectionColumns = `e.account_id, e.credential_type, e.codex_identity,
       e.codex_oauth_token, e.codex_oauth_refresh_token, e.codex_oauth_expires_at,
       e.codex_pat_key, e.codex_email, e.codex_account_id`

// nullStrPtr 可空文本列 → 指针（NULL 与空串在领域模型里都是"未提供"）。
func nullStrPtr(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	raw := v.String
	return &raw
}

// scanAccountExtRevision 按 accountExtProjectionColumns 的列序读一行 ext 投影，
// 两个使用方都在同一行带出父行的 K、E、BPS 持久凭据代际；仅快照还读 C 和完整出口集合。
// codex_identity 是 jsonb：NULL → nil，坏 json → 报错原样上抛（与 ent 生成层扫描器
// 同语义）。
//
// **不做身份投影**：投影分支要模板类型（spec J1），扫描器手上只有 ext 列值；投影
// 统一由 projectExtIdentity 在拿到模板上下文后完成。
//
// extra 是投影列与父行 (K, E, bps_auth_epoch) 之后的额外扫描目标（额度面同源读
// 模板类型）。快照路径不传 extra，改读 C、完整出口集合与 ext 行 xmin、id，不另建 dest 切片。
func scanAccountExtRevision(rows *entsql.Rows, extra ...any) (*accountExtSnapshotRow, error) {
	var (
		ext                domain.AccountExt
		credentialType     string
		identity           []byte
		oauthToken         sql.NullString
		oauthRefresh       sql.NullString
		oauthExpires       sql.NullTime
		patKey             sql.NullString
		email              sql.NullString
		codexAccountID     sql.NullString
		identityRevision   int64
		failureEpoch       int64
		authEpoch          sql.NullInt64
		lifecycleRevision  int64
		proxyID            *int64
		additionalProxyIDs []int64
	)
	if len(extra) == 0 {
		var tail []byte
		if err := rows.Scan(&ext.AccountID, &credentialType, &identity, &oauthToken, &oauthRefresh,
			&oauthExpires, &patKey, &email, &codexAccountID, &identityRevision, &failureEpoch, &authEpoch,
			&lifecycleRevision, &proxyID, &tail, &ext.SnapshotRowXID, &ext.BindingID); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(tail, &additionalProxyIDs); err != nil {
			return nil, fmt.Errorf("read account proxy bindings: %w", err)
		}
	} else {
		dest := make([]any, 0, 12+len(extra))
		dest = append(dest, &ext.AccountID, &credentialType, &identity, &oauthToken, &oauthRefresh,
			&oauthExpires, &patKey, &email, &codexAccountID, &identityRevision, &failureEpoch, &authEpoch)
		dest = append(dest, extra...)
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
	}
	if authEpoch.Valid && (authEpoch.Int64 <= 0 || authEpoch.Int64 > identityRevision) {
		return nil, fmt.Errorf("invalid BPS auth epoch")
	}
	ext.CredentialType = credential.Type(credentialType)
	ext.CodexOAuthToken = nullStrPtr(oauthToken)
	ext.CodexOAuthRefreshToken = nullStrPtr(oauthRefresh)
	ext.CodexPATKey = nullStrPtr(patKey)
	ext.CodexEmail = nullStrPtr(email)
	ext.CodexAccountID = nullStrPtr(codexAccountID)
	if oauthExpires.Valid {
		t := oauthExpires.Time
		ext.CodexOAuthExpiresAt = &t
	}
	var env *domain.IdentityEnvelope
	if raw := bytes.TrimSpace(identity); len(raw) != 0 {
		if err := json.Unmarshal(raw, &env); err != nil {
			// 坏 jsonb 仍让装载失败（既有语义）。分类只看**被读的这一行**的类型：
			// 扫描器没有模板上下文，这不是投影分支的选择。
			if credential.Type(credentialType).IsBPS() {
				return nil, fmt.Errorf("%w: account_id=%d: invalid identity envelope", errInvalidBPSAccountExt, ext.AccountID)
			}
			return nil, fmt.Errorf("account_id=%d codex_identity decode: %w", ext.AccountID, err)
		}
	}
	return &accountExtSnapshotRow{
		ext:                &ext,
		extCredentialType:  credential.Type(credentialType),
		env:                env,
		identityRevision:   identityRevision,
		failureEpoch:       failureEpoch,
		bpsAuthEpoch:       authEpoch.Int64,
		lifecycleRevision:  lifecycleRevision,
		proxyID:            proxyID,
		additionalProxyIDs: additionalProxyIDs,
	}, nil
}

// GetOwnedAccountCredential 额度面（无 Selection）的凭据投影（§2.5）：**一条
// SQL** 同时读出凭据列与父账号行的 `identity_revision`——`account_exts` JOIN
// `accounts`，owner 谓词 AND 在同一语句的 WHERE 里。
//
// 为什么必须一条语句：分两次读（先 ext 取凭据内容、再 accounts 取 K）时，两条
// 语句之间可能夹进一次管理面凭据替换 ⇒ 读出"旧内容 + 新 K"，这份凭据建出的条目
// 上的轮转/判死就能通过新身份的围栏（覆盖管理员刚换上的凭据、或让旧判决禁用新
// 身份）。JOIN 读出的两半来自同一快照，结构上没有这个窗口。
//
// 越域 / 账号缺失 / 无 ext 行 ⇒ ErrNotFound（调用方按"无上游能力"处理，不区分
// 缺失原因以免泄漏归属）。
//
// 模板类型由 **PK LEFT JOIN** 在同一语句里带出（spec J4）：投影分支只许由模板
// 决定，不许拿 ext 列冒充。模板行缺失（外键保证不会发生）⇒ 显式错误，不用
// INNER JOIN 把它静默变成 ErrNotFound。
func (r *AccountExtRepo) GetOwnedAccountCredential(ctx context.Context, accountID int64) (*domain.AccountCredential, error) {
	query := `SELECT ` + accountExtProjectionColumns + `, a.identity_revision, a.failure_epoch, a.bps_auth_epoch, t.credential_type
FROM account_exts e JOIN accounts a ON a.id = e.account_id
LEFT JOIN templates t ON t.id = a.template_id
WHERE e.account_id = $1`
	args := []any{accountID}
	if s := domain.AccountScopeFrom(ctx); s.Set {
		args = append(args, s.OwnerUID)
		query += fmt.Sprintf(" AND a.supplier_user_id = $%d AND a.deleted_at IS NULL", len(args))
	}
	rows := &entsql.Rows{}
	if err := r.driver.Query(ctx, query, args, rows); err != nil {
		return nil, err
	}
	defer rows.Close() // nolint:errcheck // Rows.Err reports iteration failures.
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: account_id=%d missing or outside scope", ErrNotFound, accountID)
	}
	var templateType sql.NullString
	row, err := scanAccountExtRevision(rows, &templateType)
	if err != nil {
		return nil, err
	}
	if !templateType.Valid {
		return nil, fmt.Errorf("account_id=%d: account_ext has no template", accountID)
	}
	tplType := credential.Type(templateType.String)
	if err := projectExtIdentity(row.ext, row.env, &tplType); err != nil {
		return nil, err
	}
	// 凭据组装与类型分发只有一处（CredentialFromExt）；这里补上同一次读出的 (K, E)。
	cred := domain.CredentialFromExt(row.ext)
	cred.IdentityRevision = row.identityRevision
	cred.FailureEpoch = row.failureEpoch
	cred.BPSAuthEpoch = row.bpsAuthEpoch
	return &cred, nil
}

// AdminReimportAccountExtCAS 只更新同键同类型的既有行。删除不推进 C，故同时
// 校验原 deleted_at（包括再次删除）；清标记不等于恢复失效，不触碰 E 或失效列。
func (r *AccountExtRepo) AdminReimportAccountExtCAS(ctx context.Context, e *domain.AccountExt, expectedRevision int64, deletedAt *time.Time) error {
	if e == nil || derefString(e.CodexEmail) == "" || derefString(e.CodexAccountID) == "" {
		return ErrInvalidInput
	}
	return withWriteTx(ctx, r.driver, func(client *ent.Client, driver dialect.Driver) error {
		if err := lockOwnedAccountForUpdate(ctx, driver, e.AccountID); err != nil {
			if errors.Is(err, ErrNotFound) {
				return ErrStaleRevision
			}
			return err
		}
		if err := validateAccountExtTemplate(ctx, client, e); err != nil {
			return err
		}
		// 与轮转同为先锁账号再锁 ext，按值判 K 与本次改写使用同一版 ext。
		cur, err := client.AccountExt.Query().Where(
			accountext.AccountIDEQ(e.AccountID), accountext.CredentialTypeEQ(string(e.CredentialType)),
			accountext.CodexEmailEQ(*e.CodexEmail), accountext.CodexAccountIDEQ(*e.CodexAccountID),
			func(s *entsql.Selector) { s.ForUpdate() },
		).Only(ctx)
		if ent.IsNotFound(err) {
			return ErrStaleRevision
		}
		if err != nil {
			return err
		}
		old := accountExtColumns(cur)
		next := *e
		update := client.AccountExt.Update().Where(accountext.IDEQ(cur.ID))
		var changed bool
		switch {
		case next.CredentialType.UsesOAuthColumns():
			if next.CodexOAuthToken == nil || next.CodexOAuthRefreshToken == nil {
				return ErrInvalidInput
			}
			update.SetCodexOauthToken(*next.CodexOAuthToken).SetCodexOauthRefreshToken(*next.CodexOAuthRefreshToken)
			if next.CodexOAuthExpiresAt != nil {
				// pgx 写 timestamptz 截至微秒；判 K 与写入用同一个可持久化值。
				next.CodexOAuthExpiresAt = new(next.CodexOAuthExpiresAt.Truncate(time.Microsecond))
				update.SetCodexOauthExpiresAt(*next.CodexOAuthExpiresAt)
			} else {
				update.ClearCodexOauthExpiresAt()
			}
			changed = extIdentityChanged(old, &next, extOAuthToken, extOAuthRefresh, extOAuthExpires)
		case next.CredentialType == credential.TypeCodexPAT && next.CodexPATKey != nil:
			changed = extIdentityChanged(old, &next, extPATKey)
			update.SetCodexPatKey(*next.CodexPATKey)
		default:
			return ErrInvalidInput
		}
		// 登录资料与新 RT 同源替换；安装位及其它子树从锁内读到的信封沿用。
		switch next.CredentialType {
		case credential.TypeBPS, credential.TypeSIWC:
			next.CodexIdentity = nil
			identity, err := mergeIdentityForWrite(cur, &next)
			if err != nil {
				return err
			}
			profileChanged, err := identityEnvelopeChanged(cur, identity)
			if err != nil {
				return err
			}
			changed = changed || profileChanged
			update.SetCodexIdentity(identity)
		}
		accountUpdate := client.Account.Update()
		if deletedAt == nil {
			accountUpdate.Where(account.DeletedAtIsNil())
		} else {
			accountUpdate.Where(account.DeletedAtEQ(*deletedAt)).ClearDeletedAt()
		}
		n, err := bumpAccountGeneration(ctx, accountUpdate, e.AccountID, expectedRevision, changed)
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrStaleRevision
		}
		n, err = update.Save(ctx)
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrNotFound
		}
		return nil
	})
}

// AdminUpsertAccountExtCAS 管理员 PUT /ext（fenced）：CAS revision，无条件推进 C，
// 并在凭据面**按值变更**时推进 K；插入/更新 ext 与计数器同事务。幂等 PUT（值未变）
// 只推进 C（spec §3.5：不做"端点调用即推进"）。
//
// **作用域边界（C1，spec §2.5）**：事务第一步即以 owner 谓词复核账号可见性——
// 越域/缺失 ⇒ ErrNotFound/404，且早于任何 ext 读取与写入。首写插入由本方法内
// 的 upsert（ON CONFLICT DO NOTHING 语义）完成，故「账号存在性 + CAS + ext 变更」
// 全在同一事务与同一 owner 谓词内（不再有服务面先 TryInsert 落引、后 CAS 拒绝的
// 转属窗口）。并发首写败者的 CAS 因 revision 不推进而失败并回滚，不会覆盖赢者身份。
func (r *AccountExtRepo) AdminUpsertAccountExtCAS(ctx context.Context, e *domain.AccountExt, expectedRevision int64) (*domain.AccountExt, error) {
	if e == nil {
		return nil, ErrInvalidInput
	}
	var saved *domain.AccountExt
	err := withWriteTx(ctx, r.driver, func(client *ent.Client, driver dialect.Driver) error {
		if err := lockOwnedAccountForUpdate(ctx, driver, e.AccountID); err != nil {
			return err
		}
		if err := validateAccountExtTemplate(ctx, client, e); err != nil {
			return err
		}
		cur, err := accountExtRow(ctx, client, e.AccountID)
		if err != nil {
			return err
		}
		identity, err := mergeIdentityForWrite(cur, e)
		if err != nil {
			return err
		}
		identityChanged, err := identityEnvelopeChanged(cur, identity)
		if err != nil {
			return err
		}
		advanceIdentity := identityChanged || extIdentityChanged(accountExtColumns(cur), e,
			extCredentialType, extOAuthToken, extOAuthRefresh, extOAuthExpires, extPATKey, extEmail, extCodexAccountID)
		n, err := bumpAccountGeneration(ctx, client.Account.Update(), e.AccountID, expectedRevision, advanceIdentity)
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("%w: account_id=%d expected revision %d stale", ErrStaleRevision, e.AccountID, expectedRevision)
		}
		if err := upsertAccountExtRow(ctx, client, e, identity); err != nil {
			return err
		}
		saved, err = loadAccountExtInTx(ctx, client, e.AccountID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return saved, nil
}
