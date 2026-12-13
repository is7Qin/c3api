// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

func TestPGCodexWritesRejectBaseURLAndRemainAtomic(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	codexTemplate := createPGWriteTemplate(t, repos, "codex", credential.TypeCodexOAuth)
	apiTemplate := createPGWriteTemplate(t, repos, "api", credential.TypeAPIKey)
	override := "https://override.example.com"

	_, err := repos.Accounts.CreateAccount(ctx, &domain.Account{
		Name: "rejected", TemplateID: codexTemplate.ID, BaseURL: &override, MaxConcurrency: 8, Enabled: true})
	require.ErrorIs(t, err, repository.ErrInvalidInput)
	t.Logf("codex account create rejected: %v", err)

	// 注：`api_key → codex-pat` 现在先被**上游面**围栏拒绝（P6b），而不再是靠
	// `validateCodexTemplateUpdate` 的 base_url 规则。断言不变（ErrInvalidInput +
	// 模板未改），但这条用例此后只证明**原子性**；codex 模板的 base_url 规则仍由
	// `TestPGCodexTemplateCreateRejectsBaseURLWithoutRow`（创建面）与
	// `TestPGTemplateSwitchAndAccountURLWriteCannotViolateCodexInvariant`（并发面）覆盖。
	account := createPGWriteAccount(t, repos, apiTemplate.ID, "account", &override)
	apiTemplate.CredentialType = credential.TypeCodexPAT
	apiTemplate.BaseURL = ""
	_, err = repos.Templates.UpdateTemplate(ctx, apiTemplate)
	require.ErrorIs(t, err, repository.ErrInvalidInput)
	storedTemplate, err := repos.Templates.GetTemplate(ctx, apiTemplate.ID)
	require.NoError(t, err)
	require.Equal(t, credential.TypeAPIKey, storedTemplate.CredentialType)
	t.Logf("failed template switch left credential_type=%s base_url=%q", storedTemplate.CredentialType, storedTemplate.BaseURL)

	_, err = repos.Accounts.UpdateAccountsBatch(ctx, []int64{account.ID}, repository.AccountPatch{TemplateID: &codexTemplate.ID})
	require.ErrorIs(t, err, repository.ErrInvalidInput)
	storedAccount, err := repos.Accounts.GetAccount(ctx, account.ID)
	require.NoError(t, err)
	require.Equal(t, apiTemplate.ID, storedAccount.TemplateID)
	require.NotNil(t, storedAccount.BaseURL)
	t.Logf("failed account batch left template_id=%d base_url=%q", storedAccount.TemplateID, *storedAccount.BaseURL)

	// 清空 base_url 也**不能**跨面：账号换模板（`batch.go`）与模板改型共用同一条
	// 判据 `SameUpstreamFace`，静态面 → codex 后端面永远不允许（P6b）。
	//
	// 这里历史上期望**成功**——「跨面切换只被 base_url 规则挡一下，清空即可放行」正是
	// 位比较（`LoginOnly`）留下的漏判，不是要保留的契约。于是上面那条 codex 的
	// 「batch 目标 base_url 必须为空」规则在换模板面上已不可达：合法的换模板只可能
	// 发生在同面内（codex-oauth ↔ codex-pat），而 codex 账号从创建起 base_url 恒空。
	empty := ""
	_, err = repos.Accounts.UpdateAccountsBatch(ctx, []int64{account.ID}, repository.AccountPatch{
		TemplateID: &codexTemplate.ID, BaseURL: &empty,
	})
	require.ErrorIs(t, err, repository.ErrInvalidInput)
	require.Contains(t, err.Error(), "across upstream faces")
	storedAccount, err = repos.Accounts.GetAccount(ctx, account.ID)
	require.NoError(t, err)
	require.Equal(t, apiTemplate.ID, storedAccount.TemplateID, "跨面失败必须原子：模板不变")
	require.NotNil(t, storedAccount.BaseURL, "跨面失败必须原子：base_url 未被清空")

	// 同面（codex-oauth → codex-pat）照旧放行——证明围栏不是「一律拒绝」，而且
	// 换完之后 codex 的 base_url 不变量仍然成立。
	patTemplate := createPGWriteTemplate(t, repos, "codex-pat", credential.TypeCodexPAT)
	codexAccount := createPGWriteAccount(t, repos, codexTemplate.ID, "codex-account", nil)
	_, err = repos.Accounts.UpdateAccountsBatch(ctx, []int64{codexAccount.ID}, repository.AccountPatch{TemplateID: &patTemplate.ID})
	require.NoError(t, err)
	requirePGCodexBaseURLInvariant(t, repos, codexAccount.ID)
}

func TestPGCodexTemplateCreateRejectsBaseURLWithoutRow(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()

	for _, typ := range []credential.Type{credential.TypeCodexOAuth, credential.TypeCodexPAT} {
		for index, baseURL := range []string{"https://override.example.com", "   "} {
			name := fmt.Sprintf("rejected-%s-%d", typ, index)
			_, err := repos.Templates.CreateTemplate(ctx, &domain.Template{
				Name: name, BaseURL: baseURL, CredentialType: typ,
				SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses},
				ModelMapping:     domain.ModelMapping{},
			})
			require.ErrorIs(t, err, repository.ErrInvalidInput)
			rows, total, listErr := repos.Templates.ListTemplates(ctx, repository.ListQuery{Name: name})
			require.NoError(t, listErr)
			require.Zero(t, total)
			require.Empty(t, rows)
		}
	}
}

// TestPGTemplateSwitchAndAccountURLWriteCannotViolateCodexInvariant 两路并发写
// （模板改型 vs 账号 base_url）不能把 codex 的「base_url 恒空」不变量撕开。
//
// **P6b 之后这条 wave 已经是确定性的**：`api_key → codex-*` 被上游面围栏直接拒绝
// （不再取决于账号当时有没有 base_url），因此"恰好 1 个 ErrInvalidInput"每次都由
// 模板改型那一路贡献。断言仍然成立且仍有意义（围栏失败必须原子：模板未改、账号的
// base_url 写入照常生效、不变量成立），但它**不再**覆盖"改型成功与 URL 写入竞速"
// 那条路径——那条路径现在结构上不可达（跨面改型一律拒绝）。想恢复一个真正的竞速时，
// 请把改型换成**同面**（`codex-oauth ↔ codex-pat`）并让 URL 写入落在 codex 账号上。
func TestPGTemplateSwitchAndAccountURLWriteCannotViolateCodexInvariant(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()

	for iteration := range 20 {
		tpl := createPGWriteTemplate(t, repos, fmt.Sprintf("race-template-%d", iteration), credential.TypeAPIKey)
		account := createPGWriteAccount(t, repos, tpl.ID, fmt.Sprintf("race-account-%d", iteration), nil)
		override := "https://override.example.com"
		codexUpdate := *tpl
		codexUpdate.CredentialType = credential.TypeCodexOAuth
		codexUpdate.BaseURL = ""
		accountUpdate := *account
		accountUpdate.BaseURL = &override

		errorsSeen := runPGWriteWave(t,
			func() error {
				_, err := repos.Templates.UpdateTemplate(ctx, &codexUpdate)
				return err
			},
			func() error {
				_, err := repos.Accounts.UpdateAccountsBatch(ctx, []int64{accountUpdate.ID}, repository.AccountPatch{BaseURL: &override})
				return err
			},
		)
		require.Equal(t, 1, countInvalidInput(errorsSeen))
		requirePGCodexBaseURLInvariant(t, repos, account.ID)
	}
}

func TestPGBatchAccountTemplateIDDriftCannotEscapeLockedTemplates(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()

	for iteration := range 20 {
		apiTemplate := createPGWriteTemplate(t, repos, fmt.Sprintf("drift-api-%d", iteration), credential.TypeAPIKey)
		codexTemplate := createPGWriteTemplate(t, repos, fmt.Sprintf("drift-codex-%d", iteration), credential.TypeCodexPAT)
		account := createPGWriteAccount(t, repos, apiTemplate.ID, fmt.Sprintf("drift-account-%d", iteration), nil)
		override := "https://override.example.com"
		fullUpdate := *account
		fullUpdate.TemplateID = codexTemplate.ID
		fullUpdate.BaseURL = nil

		runPGWriteWave(t,
			func() error {
				_, err := repos.Accounts.UpdateAccountsBatch(ctx, []int64{account.ID}, repository.AccountPatch{BaseURL: &override})
				return err
			},
			func() error {
				_, err := repos.Accounts.UpdateAccountsBatch(ctx, []int64{fullUpdate.ID}, repository.AccountPatch{TemplateID: &codexTemplate.ID, BaseURL: new("")})
				return err
			},
		)
		requirePGCodexBaseURLInvariant(t, repos, account.ID)
	}
}

func TestPGCancelledTemplateLockWaitRollsBackCleanly(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	tpl := createPGWriteTemplate(t, repos, "cancel-template", credential.TypeAPIKey)

	conn := pgSharedConn(t)
	tx, err := conn.Begin(ctx)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, int64(0x4333415049540000)^tpl.ID)
	require.NoError(t, err)

	blockedCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	_, err = repos.Accounts.CreateAccount(blockedCtx, &domain.Account{
		Name: "cancelled", TemplateID: tpl.ID, UpstreamKey: "sk-test", MaxConcurrency: 8, Enabled: true})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NoError(t, tx.Rollback(ctx))

	created := createPGWriteAccount(t, repos, tpl.ID, "after-cancel", nil)
	require.Positive(t, created.ID)
}

func runPGWriteWave(t *testing.T, writes ...func() error) []error {
	t.Helper()
	gate := make(chan struct{})
	ready := make(chan struct{}, len(writes))
	results := make(chan error, len(writes))
	for _, write := range writes {
		go func() {
			ready <- struct{}{}
			<-gate
			results <- write()
		}()
	}
	watchdog := time.NewTimer(5 * time.Second)
	defer watchdog.Stop()
	for range writes {
		select {
		case <-ready:
		case <-watchdog.C:
			t.Fatal("writers did not reach start barrier")
		}
	}
	close(gate)
	errorsSeen := make([]error, 0, len(writes))
	for range writes {
		select {
		case err := <-results:
			errorsSeen = append(errorsSeen, err)
		case <-watchdog.C:
			t.Fatal("writers did not complete before watchdog")
		}
	}
	return errorsSeen
}

func createPGWriteTemplate(t *testing.T, repos *repository.Repository, name string, typ credential.Type) *domain.Template {
	t.Helper()
	baseURL := "https://api.example.com"
	format := domain.FormatOpenAIChat
	if typ.IsCodex() {
		baseURL = ""
		format = domain.FormatOpenAIResponses
	}
	tpl, err := repos.Templates.CreateTemplate(context.Background(), &domain.Template{
		Name: name, BaseURL: baseURL, CredentialType: typ,
		SupportedFormats: []domain.RequestFormat{format},
		ModelMapping:     domain.ModelMapping{},
	})
	require.NoError(t, err)
	return tpl
}

func createPGWriteAccount(t *testing.T, repos *repository.Repository, templateID int64, name string, baseURL *string) *domain.Account {
	t.Helper()
	account, err := repos.Accounts.CreateAccount(context.Background(), &domain.Account{
		Name: name, TemplateID: templateID, BaseURL: baseURL,
		UpstreamKey: "sk-test", MaxConcurrency: 8, Enabled: true})
	require.NoError(t, err)
	return account
}

func requirePGCodexBaseURLInvariant(t *testing.T, repos *repository.Repository, accountID int64) {
	t.Helper()
	account, err := repos.Accounts.GetAccount(context.Background(), accountID)
	require.NoError(t, err)
	tpl, err := repos.Templates.GetTemplate(context.Background(), account.TemplateID)
	require.NoError(t, err)
	if tpl.CredentialType.IsCodex() {
		require.True(t, account.BaseURL == nil || *account.BaseURL == "")
	}
}

func countInvalidInput(values []error) int {
	count := 0
	for _, err := range values {
		if errors.Is(err, repository.ErrInvalidInput) {
			count++
		}
	}
	return count
}
