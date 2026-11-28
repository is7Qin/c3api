// SPDX-License-Identifier: AGPL-3.0-or-later
package rulepersist

import (
	"context"
	"errors"
	"time"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/identityfence"
	"github.com/is7qin/c3api/internal/latch"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/pkg/logx"
)

// persistClassified 把一次 persist 失败投影成 rule 侧可识别的分类
// （rule.PersistError）：包依赖方向 rulepersist → rule，分类枚举只能由
// 本包写入、rule 侧 errors.As 读取。原始错误保留（Unwrap）——
// identityfence.ErrMissingExpectedRevision / identityfence.ErrMissingCandidateFingerprint /
// identityfence.ErrCandidateFingerprintMismatch / repository.ErrStaleIdentityRevision 的
// errors.Is 语义与 wrap 前完全一致（测试与调用方均依赖）。
func persistClassified(kind rule.PersistErrorKind, err error) error {
	return &rule.PersistError{Kind: kind, Err: err}
}

type rulePersistStore interface {
	GetAccount(ctx context.Context, id int64) (*domain.Account, error)
	FailAccountCAS(ctx context.Context, id int64, expectedRevision, expectedFailureEpoch int64, source string, failedAt time.Time, reason string) error
	GetAccountGroups(ctx context.Context, accountID int64) ([]int64, error)
}

type rulePersistTemplateStore interface {
	GetAccountWithTemplate(ctx context.Context, id int64) (*domain.Account, error)
}

func NewRulePersistFunc(store rulePersistStore, latchStore *latch.LatchStore, pub interface {
	PublishGroups(ctx context.Context, gids []int64)
}, log *logx.Logger) rule.PersistFunc {
	return func(ctx context.Context, item rule.PersistItem) error {
		if !item.Then.FailAccount {
			return nil
		}
		// K 与 E 同级 fail-closed：缺 E 会让 CAS 的 E guard 恒假（该失效的账号永远
		// 失效不了），分类与缺 K 相同——都是"判决无法与判决环境绑定"。
		if item.Event.ExpectedIdentityRevision <= 0 || item.Event.ExpectedFailureEpoch <= 0 {
			return persistClassified(rule.PersistErrMissingRevision, identityfence.ErrMissingExpectedRevision)
		}
		acct, err := store.GetAccount(ctx, item.Event.AccountID)
		if err != nil {
			return err
		}
		if acct.Template == nil {
			if withTemplate, ok := store.(rulePersistTemplateStore); ok {
				acct, err = withTemplate.GetAccountWithTemplate(ctx, item.Event.AccountID)
				if err != nil {
					return err
				}
			}
		}
		fp, ferr := identityfence.CandidateFingerprint(acct)
		if ferr != nil {
			// identityfence.CandidateFingerprint 已 wrap identityfence.ErrMissingCandidateFingerprint（缺身份字段）——
			// 分类相同：身份不可计算 ⇒ 判决无法与身份绑定。
			return persistClassified(rule.PersistErrMissingFingerprint, ferr)
		}
		if item.Event.CandidateFingerprint == "" {
			return persistClassified(rule.PersistErrMissingFingerprint, identityfence.ErrMissingCandidateFingerprint)
		}
		if item.Event.CandidateFingerprint != fp {
			return persistClassified(rule.PersistErrFingerprintMismatch, identityfence.ErrCandidateFingerprintMismatch)
		}
		reason := domain.TruncateErrMsg(item.Event.ErrorMessage)
		if reason == "" {
			reason = "rule fail_account"
		}
		err = store.FailAccountCAS(ctx, item.Event.AccountID, item.Event.ExpectedIdentityRevision, item.Event.ExpectedFailureEpoch, domain.FailureSourceRule, time.Now(), reason)
		if err != nil {
			if errors.Is(err, repository.ErrStaleIdentityRevision) {
				if fresh, ferr := store.GetAccount(ctx, item.Event.AccountID); ferr == nil && fresh.IdentityRevision > item.Event.ExpectedIdentityRevision && latchStore != nil {
					latchStore.Clear(item.Event.AccountID)
				}
				return persistClassified(rule.PersistErrStaleRevision, err)
			}
			return err
		}
		if latchStore != nil {
			latchStore.Clear(item.Event.AccountID)
		}
		if pub != nil {
			gids, _ := store.GetAccountGroups(ctx, item.Event.AccountID)
			if len(gids) > 0 {
				pub.PublishGroups(context.WithoutCancel(ctx), gids)
			}
		}
		return nil
	}
}
