// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pashagolub/pgxmock/v5"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/ent/group"
	"github.com/is7qin/c3api/internal/ent/usagelog"
	"github.com/is7qin/c3api/internal/repository"
)

// ---------------------------------------------------------------------------
// ent dialect.Driver 桥接：把 pgxmock 池包装成 ent v0.14 的 dialect.Driver
// （Exec/Query 由 driver 侧把结果写入 v；Rows 通过 ColumnScanner 适配）。
// ---------------------------------------------------------------------------

type execQuerier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

type mockDriver struct {
	pool pgxmock.PgxPoolIface
}

func (d *mockDriver) Dialect() string { return dialect.Postgres }
func (d *mockDriver) Close() error    { return nil }

func (d *mockDriver) Exec(ctx context.Context, query string, args, v any) error {
	return mockExec(d.pool, ctx, query, args, v)
}

func (d *mockDriver) Query(ctx context.Context, query string, args, v any) error {
	return mockQuery(d.pool, ctx, query, args, v)
}

func (d *mockDriver) Tx(ctx context.Context) (dialect.Tx, error) {
	tx, err := d.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return &mockTx{tx: tx, ctx: ctx}, nil
}

type mockTx struct {
	tx  pgx.Tx
	ctx context.Context
}

func (t *mockTx) Exec(ctx context.Context, query string, args, v any) error {
	return mockExec(t.tx, ctx, query, args, v)
}

func (t *mockTx) Query(ctx context.Context, query string, args, v any) error {
	return mockQuery(t.tx, ctx, query, args, v)
}

func (t *mockTx) Commit() error   { return t.tx.Commit(t.ctx) }
func (t *mockTx) Rollback() error { return t.tx.Rollback(t.ctx) }

func mockExec(ex execQuerier, ctx context.Context, query string, args, v any) error {
	argv, ok := args.([]any)
	if !ok {
		return fmt.Errorf("mock driver: invalid args type %T", args)
	}
	tag, err := ex.Exec(ctx, query, argv...)
	if err != nil {
		return err
	}
	if v != nil {
		res, ok := v.(*sql.Result)
		if !ok {
			return fmt.Errorf("mock driver: unexpected Exec target %T", v)
		}
		*res = commandTagResult{tag: tag}
	}
	return nil
}

func mockQuery(ex execQuerier, ctx context.Context, query string, args, v any) error {
	argv, ok := args.([]any)
	if !ok {
		return fmt.Errorf("mock driver: invalid args type %T", args)
	}
	rows, err := ex.Query(ctx, query, argv...)
	if err != nil {
		return err
	}
	vr, ok := v.(*entsql.Rows)
	if !ok {
		return fmt.Errorf("mock driver: unexpected Query target %T", v)
	}
	*vr = entsql.Rows{ColumnScanner: &pgxRowsScanner{rows: rows}}
	return nil
}

// pgxRowsScanner 把 pgx.Rows 适配成 ent 的 ColumnScanner（pgx 没有 Columns()，
// 列名取自 FieldDescriptions）。
type pgxRowsScanner struct {
	rows pgx.Rows
	cols []string
}

func (s *pgxRowsScanner) Columns() ([]string, error) {
	if s.cols == nil {
		for _, fd := range s.rows.FieldDescriptions() {
			s.cols = append(s.cols, fd.Name)
		}
	}
	return s.cols, nil
}

func (s *pgxRowsScanner) ColumnTypes() ([]*sql.ColumnType, error) { return nil, nil }
func (s *pgxRowsScanner) NextResultSet() bool                     { return false }
func (s *pgxRowsScanner) Next() bool                              { return s.rows.Next() }
func (s *pgxRowsScanner) Scan(dest ...any) error                  { return s.rows.Scan(dest...) }
func (s *pgxRowsScanner) Err() error                              { return s.rows.Err() }
func (s *pgxRowsScanner) Close() error {
	s.rows.Close()
	return nil
}

// commandTagResult 把 pgconn.CommandTag 包装成 database/sql.Result。
type commandTagResult struct{ tag pgconn.CommandTag }

func (r commandTagResult) LastInsertId() (int64, error) {
	return 0, errors.New("mock driver: LastInsertId is not supported")
}

func (r commandTagResult) RowsAffected() (int64, error) { return r.tag.RowsAffected(), nil }

// ---------------------------------------------------------------------------
// 测试基座
// ---------------------------------------------------------------------------

type testRepos struct {
	repos *repository.Repository
	pool  pgxmock.PgxPoolIface
}

func newRepos(t *testing.T) *testRepos {
	t.Helper()
	pool, err := pgxmock.NewPool()
	require.NoError(t, err)
	repos, err := repository.New(&mockDriver{pool: pool}, false)
	require.NoError(t, err)
	return &testRepos{repos: repos, pool: pool}
}

func ctx() context.Context { return context.Background() }

// q 构建一个宽松的 SQL 匹配正则（pgxmock 默认按正则匹配）。
func q(sqlFragment string) string {
	return "(?i)" + regexp.QuoteMeta(sqlFragment)
}

// anyArgs 生成 n 个占位实参。pgxmock 的 WithArgs 按**个数**精确匹配，故
// 参数个数本身就是一条断言：多一个绑定（例如意外推进 K）即失败。
func anyArgs(n int) []any {
	out := make([]any, n)
	for i := range out {
		out[i] = pgxmock.AnyArg()
	}
	return out
}

func (tr *testRepos) expectDone(t *testing.T) {
	t.Helper()
	require.NoError(t, tr.pool.ExpectationsWereMet())
}

func templateRow() *pgxmock.Rows {
	return pgxmock.NewRows([]string{"id", "name", "base_url", "credential_type", "supported_formats", "models",
		"format_models", "model_mapping", "updated_at", "deleted_at", "created_at"}).
		AddRow(int64(1), "openai-main", "https://api.openai.com/v1", "api_key",
			[]byte(`["openai-chat","openai-responses"]`), []byte(`["gpt-4o"]`),
			[]byte(`{"openai-responses":["o3"]}`),
			[]byte(`{"gpt-4o":{"mapped_model":"gpt-4o-2026-01-01","mode":"explicit"}}`), time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
			time.Time{}, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
}

func accountRow() *pgxmock.Rows {
	// NULL 列必须用类型化 sql.Null* 零值表达：pgxmock 的 Scan 对裸 nil 直接
	// 把 dest 槽位覆写成 nil，ent 生成码按 *sql.NullX 断言读取即炸
	// （"unexpected type <nil>"）。
	return pgxmock.NewRows([]string{"id", "name", "template_id", "base_url", "upstream_key",
		"max_concurrency", "last_error", "last_used_at", "failed_at", "failure_source",
		"failure_epoch", "enabled", "lifecycle_revision", "identity_revision", "upstream_cost_multiplier_bp", "cache_domain",
		"updated_at", "deleted_at", "created_at"}).
		AddRow(int64(2), "acc1", int64(1), sql.NullString{}, "sk-x",
			int64(4), sql.NullString{}, sql.NullTime{}, sql.NullTime{}, sql.NullString{},
			int64(1), true, int64(1), int64(1), int64(10000), sql.NullString{},
			time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), sql.NullTime{}, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
}

func TestTemplateCRUD(t *testing.T) {
	tr := newRepos(t)

	// Create -> INSERT ... RETURNING id（credential_type 全字段 Set：api_key）
	tr.pool.ExpectQuery(q(`INSERT INTO "templates"`)).
		WithArgs("openai-main", "https://api.openai.com/v1", "api_key",
			json.RawMessage(`["openai-chat","openai-responses"]`), json.RawMessage(`["gpt-4o"]`),
			json.RawMessage(`{"openai-responses":["o3"]}`),
			json.RawMessage(`{"gpt-4o":{"mapped_model":"gpt-4o-2026-01-01","mode":"explicit"}}`),
			pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(int64(1)))

	// Get
	tr.pool.ExpectQuery(q(`FROM "templates" WHERE`)).
		WithArgs(int64(1)).
		WillReturnRows(templateRow())

	// Update -> Tx: UPDATE + re-SELECT + Commit
	tr.pool.ExpectBegin()
	tr.pool.ExpectExec(q(`SELECT pg_advisory_xact_lock`)).WithArgs(pgxmock.AnyArg()).WillReturnResult(pgxmock.NewResult("SELECT", 1))
	tr.pool.ExpectQuery(q(`FROM "templates" WHERE`)).WithArgs(int64(1)).WillReturnRows(templateRow())
	tr.pool.ExpectExec(q(`UPDATE "templates" SET`)).
		WithArgs("renamed", "https://api.openai.com/v1", "api_key",
			json.RawMessage(`["openai-chat","openai-responses"]`), json.RawMessage(`["gpt-4o"]`),
			json.RawMessage(`{"openai-responses":["o3"]}`),
			json.RawMessage(`{"gpt-4o":{"mapped_model":"gpt-4o-2026-01-01","mode":"explicit"}}`),
			pgxmock.AnyArg(), int64(1)).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	tr.pool.ExpectQuery(q(`FROM "templates" WHERE`)).
		WithArgs(int64(1)).
		WillReturnRows(templateRow())
	tr.pool.ExpectCommit()

	// Delete（软删：UPDATE deleted_at/updated_at；GET 单个不过滤仍可查）
	tr.pool.ExpectExec(q(`UPDATE "templates" SET`)).
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg(), int64(1)).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))

	// Get after delete -> 已软删行仍返回（GET 单个不过滤——审计可见）
	tr.pool.ExpectQuery(q(`FROM "templates" WHERE`)).
		WithArgs(int64(1)).
		WillReturnRows(templateRow())

	tpl, err := tr.repos.Templates.CreateTemplate(ctx(), &domain.Template{
		Name:             "openai-main",
		BaseURL:          "https://api.openai.com/v1",
		CredentialType:   credential.TypeAPIKey,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIChat, domain.FormatOpenAIResponses},
		Models:           []string{"gpt-4o"},
		FormatModels:     map[domain.RequestFormat][]string{domain.FormatOpenAIResponses: {"o3"}},
		ModelMapping:     map[string]domain.ModelMappingEntry{"gpt-4o": {MappedModel: "gpt-4o-2026-01-01", Mode: domain.ModelMappingModeExplicit}},
	})
	require.NoError(t, err)
	got, err := tr.repos.Templates.GetTemplate(ctx(), tpl.ID)
	require.NoError(t, err)
	require.Equal(t, "openai-main", got.Name)
	require.Equal(t, credential.TypeAPIKey, got.CredentialType, "credential_type 模板级映射")
	require.ElementsMatch(t, []domain.RequestFormat{domain.FormatOpenAIChat, domain.FormatOpenAIResponses}, got.SupportedFormats)
	require.True(t, got.FormatSupports(domain.FormatOpenAIResponses, "o3"), "format_models roundtrip")
	require.False(t, got.FormatSupports(domain.FormatOpenAIResponses, "gpt-4o"), "responses 配置了 format_models → 仅列表内模型")
	require.True(t, got.FormatSupports(domain.FormatOpenAIChat, "gpt-4o"), "chat 未配置 format_models → 全部模型")
	got.Name = "renamed"
	_, err = tr.repos.Templates.UpdateTemplate(ctx(), got)
	require.NoError(t, err)
	require.NoError(t, tr.repos.Templates.DeleteTemplate(ctx(), tpl.ID))
	got2, err := tr.repos.Templates.GetTemplate(ctx(), tpl.ID)
	require.NoError(t, err, "软删后 GET 单个仍可查（审计可见）")
	require.NotNil(t, got2.DeletedAt, "软删行带 deleted_at")
	tr.expectDone(t)
}

func TestAccountAndGroup(t *testing.T) {
	tr := newRepos(t)

	// Template create（repo 全字段 Set：credential_type 空串原样写入——默认值兜底在 service 层）
	tr.pool.ExpectQuery(q(`INSERT INTO "templates"`)).
		WithArgs("t", "https://u/v1", "", json.RawMessage(`["anthropic"]`),
			json.RawMessage(`null`), json.RawMessage(`{}`), json.RawMessage(`{}`),
			pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(int64(1)))

	// Account create（账号级无 credential_type 字段）
	tr.pool.ExpectBegin()
	tr.pool.ExpectExec(q(`SELECT pg_advisory_xact_lock`)).WithArgs(pgxmock.AnyArg()).WillReturnResult(pgxmock.NewResult("SELECT", 1))
	tr.pool.ExpectQuery(q(`FROM "templates" WHERE`)).WithArgs(int64(1)).WillReturnRows(templateRow())
	tr.pool.ExpectQuery(q(`INSERT INTO "accounts"`)).
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
			pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
			json.RawMessage(`[]`), false, pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(int64(2)))
	tr.pool.ExpectCommit()

	// Group create（无 key 字段，visibility 默认 public；
	// price_multiplier 恒写入：service 归一缺省为 10000，显式 0 = 免费组；
	// protocol_convert 恒写入——JSON 数组列：空数组 = off（service 归一缺省）；
	// description 恒写入（空串 = 无描述）
	tr.pool.ExpectQuery(q(`INSERT INTO "groups"`)).
		WithArgs("g1", "", group.VisibilityPublic, pgxmock.AnyArg(), json.RawMessage(`[]`), pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(int64(3)))

	// SetAccountGroups -> checkGroupExist 预校验（SELECT groups）+ 自动 Tx（M2M
	// 边变更）：update updated_at + clear M2M + add M2M + re-SELECT + Commit
	//（账号侧绑定，替代已删的 SetGroupAccounts）
	tr.pool.ExpectQuery(q(`SELECT "groups"."id" FROM "groups" WHERE`)).
		WithArgs(int64(3)).
		WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(int64(3)))
	tr.pool.ExpectBegin()
	tr.pool.ExpectExec(q(`UPDATE "accounts" SET`)).
		WithArgs(pgxmock.AnyArg(), int64(2)).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	tr.pool.ExpectExec(q(`DELETE FROM "account_groups"`)).
		WithArgs(int64(2)).
		WillReturnResult(pgxmock.NewResult("DELETE", 1))
	tr.pool.ExpectExec(q(`INSERT INTO "account_groups"`)).
		WithArgs(int64(2), int64(3)).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))
	tr.pool.ExpectQuery(q(`FROM "accounts" WHERE`)).
		WithArgs(int64(2)).
		WillReturnRows(accountRow())
	tr.pool.ExpectCommit()

	// GetAccountGroups -> JOIN (SELECT ... FROM "account_groups" ...) 读分组 id
	tr.pool.ExpectQuery(q(`FROM "account_groups"`)).
		WithArgs(int64(2)).
		WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(int64(3)))

	// LoadGroupsAccounts：账号、模板、凭据、代理、组与有效账号的边共享只读快照。
	tr.pool.ExpectBegin()
	tr.pool.ExpectExec(q(`SET TRANSACTION ISOLATION LEVEL REPEATABLE READ, READ ONLY`)).WillReturnResult(pgxmock.NewResult("SET", 0))
	tr.pool.ExpectQuery(q(`FROM "accounts"`)).
		WillReturnRows(accountRow())
	tr.pool.ExpectQuery(q(`FROM "templates"`)).
		WithArgs(int64(1)).
		WillReturnRows(templateRow())
	// 模板侧嵌套 WithExt（template_ext 1:1）——快照合并 StripImageTools；
	// 空结果 → Ext 边 nil → 快照 false（未配置 = 关闭）
	tr.pool.ExpectQuery(q(`FROM "template_exts"`)).
		WithArgs(int64(1)).
		WillReturnRows(pgxmock.NewRows([]string{"id", "template_id", "credential_type", "strip_image_tools"}))
	// 账号侧 ext 不 eager-load（FK=account_id 的 IN 参数数受账号规模驱动——
	// >65,535 触顶）→ 全表扫描 + 父行 (K, E) 的**同一次**读 + 内存 join（零参数，与
	// 成员关系扫描同构）；api_key 账号无 ext 行 → 空结果 → Ext 保持 nil（语义与真实
	// 导入路径一致）
	tr.pool.ExpectQuery(q(`FROM account_exts e JOIN accounts a`)).
		WillReturnRows(pgxmock.NewRows([]string{"account_id", "credential_type", "codex_identity",
			"codex_oauth_token", "codex_oauth_refresh_token", "codex_oauth_expires_at",
			"codex_pat_key", "codex_email", "codex_account_id", "identity_revision", "failure_epoch", "bps_auth_epoch", "lifecycle_revision", "proxy_id", "additional_proxy_ids", "xmin", "id"}))
	// 出口代理全表扫描（spec-proxy-pool §4.1：`Account.ProxyID` → `Account.Proxy`
	// 展开）。代理是小表，零参数全扫描；空结果 ⇒ 全部直连（Proxy 留 nil）。
	tr.pool.ExpectQuery(q(`FROM "proxies"`)).
		WillReturnRows(pgxmock.NewRows([]string{"id", "name", "scheme", "host", "port",
			"username", "password", "enabled", "remark", "last_probe_at", "last_probe_ok",
			"last_probe_error"}))
	tr.pool.ExpectQuery(q(`FROM "groups"`)).
		WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(int64(3)))
	tr.pool.ExpectQuery(q(`SELECT ag.account_id, ag.group_id FROM account_groups ag JOIN accounts a`)).
		WillReturnRows(pgxmock.NewRows([]string{"account_id", "group_id"}).
			AddRow(int64(2), int64(3)))
	tr.pool.ExpectCommit()

	// Account Get -> round-trip
	tr.pool.ExpectQuery(q(`FROM "accounts" WHERE`)).
		WithArgs(int64(2)).
		WillReturnRows(accountRow())

	tpl, err := tr.repos.Templates.CreateTemplate(ctx(), &domain.Template{
		Name: "t", BaseURL: "https://u/v1", SupportedFormats: []domain.RequestFormat{domain.FormatAnthropic}, ModelMapping: domain.ModelMapping{},
	})
	require.NoError(t, err)
	acc, err := tr.repos.Accounts.CreateAccount(ctx(), &domain.Account{
		Name: "acc1", TemplateID: tpl.ID, UpstreamKey: "sk-x", MaxConcurrency: 4, Enabled: true,
	})
	require.NoError(t, err)
	g, err := tr.repos.Groups.CreateGroup(ctx(), &domain.Group{Name: "g1", Visibility: domain.GroupVisibilityPublic})
	require.NoError(t, err)
	require.NoError(t, tr.repos.Accounts.SetAccountGroups(ctx(), acc.ID, []int64{g.ID}))
	gIDs, err := tr.repos.Accounts.GetAccountGroups(ctx(), acc.ID)
	require.NoError(t, err)
	require.Equal(t, []int64{g.ID}, gIDs, "GetAccountGroups round-trip")
	m, err := tr.repos.Groups.LoadGroupsAccounts(ctx())
	require.NoError(t, err)
	got := m[g.ID]
	require.Len(t, got, 1)
	require.Equal(t, acc.ID, got[0].ID)
	require.NotNil(t, got[0].Template)
	a2, err := tr.repos.Accounts.GetAccount(ctx(), acc.ID)
	require.NoError(t, err)
	require.Equal(t, acc.ID, a2.ID, "account round-trip")
	tr.expectDone(t)
}

// accountExtRowFixture 与首次扫描的配置代际 C=1 一致，K/E 取凭据扫描时的值。
// revision / epoch 刻意与 accounts 行的 identity_revision / failure_epoch 取不同值：
// 快照里"凭据 + (K, E)"必须成对来自同一条语句。
func accountExtRowFixture(accountID, revision, epoch int64) *pgxmock.Rows {
	return pgxmock.NewRows([]string{"account_id", "credential_type", "codex_identity",
		"codex_oauth_token", "codex_oauth_refresh_token", "codex_oauth_expires_at",
		"codex_pat_key", "codex_email", "codex_account_id", "identity_revision", "failure_epoch", "bps_auth_epoch", "lifecycle_revision", "proxy_id", "additional_proxy_ids", "xmin", "id"}).
		AddRow(accountID, "codex-oauth", []byte(`{"installation_id":"inst-1"}`),
			"at-1", "rt-1", sql.NullTime{}, sql.NullString{}, sql.NullString{}, "codex-up-1", revision, epoch, nil, int64(1), nil, []byte(`[]`), int64(47), int64(91))
}

// TestLoadGroupsAccountsPairsCredentialWithItsOwnRevision 快照装载的凭据内容与 K
// 必须来自**同一条**语句：凭据列（account_exts）与父行 identity_revision 在一条
// JOIN SQL 里读出。分两次读时，"先读 ext 再读 accounts"之间的管理面凭据替换会让
// 快照拿到"旧内容 + 新 K"，那条凭据的轮转/判死于是能通过新身份的围栏。
//
// 判据：accounts 行给 K=1，ext 行给 K=9 ⇒ 快照必须取 9（与凭据内容同源），且 ext
// 读只发生一次（多一次读就会撞上 pgxmock 的未预期查询）。
func TestLoadGroupsAccountsPairsCredentialWithItsOwnRevision(t *testing.T) {
	tr := newRepos(t)

	tr.pool.ExpectBegin()
	tr.pool.ExpectExec(q(`SET TRANSACTION ISOLATION LEVEL REPEATABLE READ, READ ONLY`)).WillReturnResult(pgxmock.NewResult("SET", 0))
	tr.pool.ExpectQuery(q(`FROM "accounts"`)).WillReturnRows(accountRow()) // identity_revision = 1
	tr.pool.ExpectQuery(q(`FROM "templates"`)).WithArgs(int64(1)).WillReturnRows(templateRow())
	tr.pool.ExpectQuery(q(`FROM "template_exts"`)).WithArgs(int64(1)).
		WillReturnRows(pgxmock.NewRows([]string{"id", "template_id", "credential_type", "strip_image_tools"}))
	tr.pool.ExpectQuery(q(`FROM account_exts e JOIN accounts a`)).
		WillReturnRows(accountExtRowFixture(2, 9, 11)) // 与 accounts 行的 K/E 不同 ⇒ 只有成对读才取到 9/11
	tr.pool.ExpectQuery(q(`FROM "proxies"`)).
		WillReturnRows(pgxmock.NewRows([]string{"id", "name", "scheme", "host", "port",
			"username", "password", "enabled", "remark", "last_probe_at", "last_probe_ok",
			"last_probe_error"}))
	tr.pool.ExpectQuery(q(`FROM "groups"`)).
		WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(int64(3)))
	tr.pool.ExpectQuery(q(`SELECT ag.account_id, ag.group_id FROM account_groups ag JOIN accounts a`)).
		WillReturnRows(pgxmock.NewRows([]string{"account_id", "group_id"}).AddRow(int64(2), int64(3)))
	tr.pool.ExpectCommit()

	m, err := tr.repos.Groups.LoadGroupsAccounts(ctx())
	require.NoError(t, err)
	got := m[3]
	require.Len(t, got, 1)
	require.NotNil(t, got[0].Ext, "ext 行合并进快照（凭据投影来源）")
	require.NotNil(t, got[0].Ext.CodexOAuthRefreshToken)
	require.Equal(t, "rt-1", *got[0].Ext.CodexOAuthRefreshToken, "凭据内容来自 ext 投影")
	require.Equal(t, int64(9), got[0].IdentityRevision,
		"K 必须与凭据内容同一次读出（分两次读会拿到 accounts 行的 1 = 旧内容+新 K 的反向错配）")
	require.Equal(t, int64(11), got[0].FailureEpoch,
		"E 与 K 同一处成对赋值：事件以 (K, E) 围栏，读出旧 E 会让 recover 作废的判决继续生效")
	tr.expectDone(t)
}

// TestGetXxxMissing 单资源 Get 缺 id：空结果集走真实 ent Only 路径 →
// *NotFoundError → errMissingID 映射为 repository.ErrNotFound（消息含缺失 id）。
// 注意刻意用空行（而非 WillReturnError）：生产驱动对无命中返回空集而非错误，
// 只有空集才能触发 ent 的 NotFoundError（驱动错误应原样透传、不伪装 404）。
func TestGetTemplateMissing(t *testing.T) {
	tr := newRepos(t)
	tr.pool.ExpectQuery(q(`FROM "templates" WHERE`)).
		WithArgs(int64(999)).
		WillReturnRows(pgxmock.NewRows([]string{"id"}))
	_, err := tr.repos.Templates.GetTemplate(ctx(), 999)
	require.ErrorIs(t, err, repository.ErrNotFound)
	require.Contains(t, err.Error(), "id=999 missing")
	tr.expectDone(t)
}

func TestGetAccountMissing(t *testing.T) {
	tr := newRepos(t)
	tr.pool.ExpectQuery(q(`FROM "accounts" WHERE`)).
		WithArgs(int64(999)).
		WillReturnRows(pgxmock.NewRows([]string{"id"}))
	_, err := tr.repos.Accounts.GetAccount(ctx(), 999)
	require.ErrorIs(t, err, repository.ErrNotFound)
	require.Contains(t, err.Error(), "id=999 missing")
	tr.expectDone(t)
}

func TestGetGroupMissing(t *testing.T) {
	tr := newRepos(t)
	tr.pool.ExpectQuery(q(`FROM "groups" WHERE`)).
		WithArgs(int64(999)).
		WillReturnRows(pgxmock.NewRows([]string{"id"}))
	_, err := tr.repos.Groups.GetGroup(ctx(), 999)
	require.ErrorIs(t, err, repository.ErrNotFound)
	require.Contains(t, err.Error(), "id=999 missing")
	tr.expectDone(t)
}

// TestDeleteXxxMissing 单资源 Delete 缺 id：软删 UpdateOneID.Exec 对 0 行更新返回
// *NotFoundError（ent 生成：n==0 → NotFoundError）→ errMissingID 映射为
// repository.ErrNotFound（消息含缺失 id，与批量/Get 路径同格式）。与
// TestGetXxxMissing 同基座（真实 ent client + pgxmock）。
func TestDeleteTemplateMissing(t *testing.T) {
	tr := newRepos(t)
	tr.pool.ExpectExec(q(`UPDATE "templates" SET`)).
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg(), int64(999)).
		WillReturnResult(pgxmock.NewResult("UPDATE", 0))
	err := tr.repos.Templates.DeleteTemplate(ctx(), 999)
	require.ErrorIs(t, err, repository.ErrNotFound)
	require.Contains(t, err.Error(), "id=999 missing")
	tr.expectDone(t)
}

func TestDeleteAccountMissing(t *testing.T) {
	tr := newRepos(t)
	tr.pool.ExpectExec(q(`UPDATE "accounts" SET`)).
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg(), int64(999)).
		WillReturnResult(pgxmock.NewResult("UPDATE", 0))
	err := tr.repos.Accounts.DeleteAccount(ctx(), 999)
	require.ErrorIs(t, err, repository.ErrNotFound)
	require.Contains(t, err.Error(), "id=999 missing")
	tr.expectDone(t)
}

func TestDeleteGroupMissing(t *testing.T) {
	tr := newRepos(t)
	tr.pool.ExpectExec(q(`UPDATE "groups" SET`)).
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg(), int64(999)).
		WillReturnResult(pgxmock.NewResult("UPDATE", 0))
	err := tr.repos.Groups.DeleteGroup(ctx(), 999)
	require.ErrorIs(t, err, repository.ErrNotFound)
	require.Contains(t, err.Error(), "id=999 missing")
	tr.expectDone(t)
}

// listSQL 匹配 List 查询的 SQL 片段（含 ORDER BY/LIMIT/OFFSET 断言）。
func listSQL(order string) string {
	return "(?i)FROM \"templates\".*ORDER BY \"templates\"\\." + order + "( LIMIT \\d+)?( OFFSET \\d+)?"
}

func TestListTemplatesQuery(t *testing.T) {
	// 1) name 模糊：Count 与 List 同条件（PG 下 NameContainsFold → ILIKE）。
	t.Run("filter name", func(t *testing.T) {
		tr := newRepos(t)
		tr.pool.ExpectQuery(q(`SELECT COUNT("templates"."id") FROM "templates"`)).
			WithArgs("%main%").
			WillReturnRows(pgxmock.NewRows([]string{"count"}).AddRow(int64(2)))
		tr.pool.ExpectQuery(listSQL(`"id" DESC LIMIT 20`)).
			WithArgs("%main%").
			WillReturnRows(pgxmock.NewRows([]string{"id", "name", "base_url", "supported_formats", "models",
				"format_models", "model_mapping", "updated_at", "deleted_at", "created_at"}).
				AddRow(int64(1), "openai-main", "https://api.openai.com/v1",
					[]byte(`["openai-chat","openai-responses"]`), []byte(`["gpt-4o"]`),
					[]byte(`{"openai-responses":["o3"]}`),
					[]byte(`{"gpt-4o":{"mapped_model":"gpt-4o-2026-01-01","mode":"explicit"}}`), time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
					time.Time{}, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)).
				AddRow(int64(2), "openai-alt", "https://api.openai.com/v1",
					[]byte(`["openai-chat"]`), []byte(`["gpt-4o-mini"]`), []byte(`{}`), []byte(`{}`),
					time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Time{}, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)))

		rows, total, err := tr.repos.Templates.ListTemplates(ctx(), repository.ListQuery{
			Name: "main",
		})
		require.NoError(t, err)
		require.Equal(t, int64(2), total, "Count 与 List 同条件")
		require.Len(t, rows, 2)
		require.Equal(t, "openai-main", rows[0].Name)
		tr.expectDone(t)
	})

	// 2) 分页 + 排序：Sort=name Order=asc → ORDER BY name ASC，Limit=50 Offset=20 内联。
	t.Run("pagination and sort", func(t *testing.T) {
		tr := newRepos(t)
		tr.pool.ExpectQuery(q(`SELECT COUNT("templates"."id") FROM "templates"`)).
			WillReturnRows(pgxmock.NewRows([]string{"count"}).AddRow(int64(2)))
		tr.pool.ExpectQuery(`(?i)FROM "templates".*ORDER BY "templates"\."name" ASC LIMIT 50 OFFSET 20`).
			WillReturnRows(pgxmock.NewRows([]string{"id", "name", "base_url", "supported_formats", "models",
				"format_models", "model_mapping", "updated_at", "deleted_at", "created_at"}).
				AddRow(int64(2), "openai-alt", "https://api.openai.com/v1",
					[]byte(`["openai-chat"]`), []byte(`["gpt-4o-mini"]`), []byte(`{}`), []byte(`{}`),
					time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Time{}, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)).
				AddRow(int64(1), "openai-main", "https://api.openai.com/v1",
					[]byte(`["openai-chat","openai-responses"]`), []byte(`["gpt-4o"]`),
					[]byte(`{"openai-responses":["o3"]}`),
					[]byte(`{"gpt-4o":{"mapped_model":"gpt-4o-2026-01-01","mode":"explicit"}}`), time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
					time.Time{}, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)))

		rows, total, err := tr.repos.Templates.ListTemplates(ctx(), repository.ListQuery{
			Sort: "name", Order: "asc", Offset: 20, Limit: 50,
		})
		require.NoError(t, err)
		require.Equal(t, int64(2), total)
		require.Len(t, rows, 2)
		require.Equal(t, "openai-alt", rows[0].Name, "mock 行序即返回序")
		tr.expectDone(t)
	})

	// 3) 非法 sort → ErrInvalidSort（Count 已执行，List 不执行）。
	t.Run("invalid sort rejected", func(t *testing.T) {
		tr := newRepos(t)
		tr.pool.ExpectQuery(q(`SELECT COUNT("templates"."id") FROM "templates"`)).
			WillReturnRows(pgxmock.NewRows([]string{"count"}).AddRow(int64(3)))
		_, _, err := tr.repos.Templates.ListTemplates(ctx(), repository.ListQuery{Sort: "bogus"})
		require.Error(t, err)
		require.Contains(t, err.Error(), "sort")
		tr.expectDone(t)
	})
}

func TestLogsAndStats(t *testing.T) {
	tr := newRepos(t)

	// InsertBatch -> 批量 INSERT ... RETURNING id（sqlgraph 批量创建列按名字母序：
	// above_hit, account_id, cache_creation_1h_tokens, cache_creation_tokens,
	// cache_read_tokens, call_count, cost, ..., format, group_id, input_tokens, ...,
	// output_tokens, overdraft, price_cache_creation_millis, price_cache_read_millis,
	// price_input_millis, price_output_millis, raw_cost, request_id, ..., total_tokens,
	// ttft_ms；billing_tier 未设置不落列保持 NULL；price_per_call_millis nil → 该行
	// 省略不落列（call_count 恒设 0 落列）。统一计费模型（spec 2026-08-13）：原图片
	// 6 列已删——image token 并入 input/output_tokens，per-image 价迁移为
	// price_per_call_millis）。raw_cost（spec 2026-08-18）：SetRawCost 恒落
	// （字母序在 price_output_millis 与 request_id 之间）。
	// cache_creation_1h_tokens（spec 2026-12-01-cache-ttl-billing）：ent 列带
	// Default(0) ⇒ **恒落列**（同 cache_creation_tokens），字母序在
	// cache_creation_tokens **之前**（"1h" 的 '1' < 't'）——写点未 Set 时 ent 用
	// 列默认 0 装配。price_cache_creation_1h_millis 是可空列，未设置不落列。
	// status_code 已从 usage_logs 移除（分表设计瘦身，错误审计列归 err_logs）
	// ——InsertBatch 不再携带该列）
	// 参数面钉死（52 参 = r1 段 29 + r2 段 23）：ent CreateBulk 按字段名字母序
	// 装配各元组占位符；billed（ledger-cursor）字母序落在 account_id 之后、
	// cache_creation_1h_tokens 之前——注意与 COPY/DDL 列序（overdraft 之后）不同，
	// 两套列序勿混。两行可选字段集合不同（r1 富：ttft/价格五族/raw_cost；
	// r2 疏：仅 raw_cost=0 恒落），逐段核对；billing_tier/mapped_model/
	// price_per_call_millis/supplier_user_id 未设置不落列。供应商收益两列
	// （supplier_credited/supplier_earn_millis）恒落（字母序在 request_id 与
	// template_id 之间；spec 2026-10-09）。r1 带 1h 明细/审计价：
	// price_cache_creation_1h_millis 字母序在 price_cache_creation_millis
	// **之前**（"creation_1h" < "creation_millis"），r2 未设置不落列。
	tr.pool.ExpectQuery(q(`INSERT INTO "usage_logs"`)).
		WithArgs(false, int64(2), false, int64(1), int64(2), int64(4), int64(0), int64(0), pgxmock.AnyArg(), "none",
			usagelog.Format("openai-chat"), int64(1), int64(0),
			int64(10), "m", int64(0), false,
			int64(4321), int64(5678), int64(1234), int64(1e7), int64(2e7), int64(7700), "r1",
			false, int64(0), // supplier_credited, supplier_earn_millis
			int64(3), int64(100), int64(88),
			false, int64(2), false, int64(0), int64(3), int64(5), int64(0), int64(0), pgxmock.AnyArg(), "5xx",
			usagelog.Format("openai-chat"), int64(1), int64(0),
			int64(20), "m", int64(0), false,
			int64(0), "r2",
			false, int64(0), // supplier_credited, supplier_earn_millis
			int64(3), int64(0)).
		WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(int64(1)).AddRow(int64(2)))

	// Log Query -> SELECT（keyset 游标：去 Count，LIMIT limit+1 探测——契约
	// 2026-08-11；TTFT 列按 schema 序在 latency_ms 后；价格四列各紧邻其
	// tokens 列；统一计费模型两列（call_count + price_per_call_millis）在
	// price_cache_creation_millis 与 cost 之间（schema 序——原图片 6 列已删）；
	// 计费四列 cost/billing_tier/above_hit/overdraft 在 price_per_call_millis
	// 与 created_at 之间；raw_cost（spec 2026-08-18）在 cost 与 billing_tier
	// 之间（schema 序））
	tr.pool.ExpectQuery(q(`FROM "usage_logs"`)).
		WithArgs(int64(1)).
		WillReturnRows(pgxmock.NewRows([]string{"id", "request_id", "group_id", "account_id", "template_id",
			"model", "mapped_model", "format", "error_type", "latency_ms",
			"ttft_ms", "input_tokens", "price_input_millis", "output_tokens", "price_output_millis",
			"total_tokens", "cache_read_tokens", "price_cache_read_millis",
			"cache_creation_1h_tokens", "cache_creation_tokens",
			"price_cache_creation_1h_millis", "price_cache_creation_millis",
			"call_count", "price_per_call_millis",
			"cost", "raw_cost", "billing_tier", "above_hit", "overdraft", "created_at"}).
			AddRow(int64(1), "r1", int64(1), int64(2), int64(3), "m", "", "openai-chat",
				"none", int64(10), int64(88), int64(0), int64(1e7), int64(0), int64(2e7),
				int64(100), int64(4), int64(1234), int64(1), int64(2),
				int64(4321), int64(5678),
				int64(0), sql.NullInt64{},
				int64(0), int64(7700), "", false, false,
				time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)).
			AddRow(int64(2), "r2", int64(1), int64(2), int64(3), "m", "", "openai-chat",
				"5xx", int64(20), sql.NullInt64{}, int64(0), sql.NullInt64{}, int64(0), sql.NullInt64{},
				int64(0), int64(5), sql.NullInt64{}, int64(0), int64(3),
				sql.NullInt64{}, sql.NullInt64{},
				int64(0), sql.NullInt64{},
				int64(0), int64(0), "", false, false,
				time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)))

	// Stats 离线聚合写入（AggregateRange）需要 pgx 原生连接池（NewWithPG 注入）：
	// pgxmock 的 Acquire 未实现（无法 mock 事务 SQL）→ New 未注入池时返回显式
	// 错误，不静默降级。离线聚合语义覆盖在真实 PG
	// （pg_stat_test.go cube/entity 等价套件 + 双表回滚/幂等用例）。
	bucket := time.Now().Truncate(time.Hour)
	require.Error(t, tr.repos.Stats.AggregateRange(ctx(), bucket, bucket.Add(time.Hour), bucket.Add(30*time.Minute), []*domain.StatBucket{
		{BucketTime: bucket, GroupID: 1, Model: "m", RequestCount: 2, ErrorCount: 1, TotalTokens: 100, CacheReadTokens: 4, CacheCreationTokens: 2},
	}, nil, nil),

		"未注入 pgx 池（New）→ 显式错误")

	logs := []*domain.UsageLog{
		{RequestID: "r1", GroupID: 1, AccountID: 2, TemplateID: 3, Model: "m", Format: domain.FormatOpenAIChat, StatusCode: 200, ErrorType: domain.ErrNone, LatencyMS: 10, TotalTokens: 100, CacheReadTokens: 4, CacheCreationTokens: 2, CacheCreation1hTokens: 1,
			TTFTMS:                     new(int64(88)),
			PriceInputMillis:           new(int64(1e7)),
			PriceOutputMillis:          new(int64(2e7)),
			PriceCacheReadMillis:       new(int64(1234)),
			PriceCacheCreationMillis:   new(int64(5678)),
			PriceCacheCreation1hMillis: new(int64(4321)),
			RawCost:                    7700},
		{RequestID: "r2", GroupID: 1, AccountID: 2, TemplateID: 3, Model: "m", Format: domain.FormatOpenAIChat, StatusCode: 500, ErrorType: domain.Err5xx, LatencyMS: 20, TotalTokens: 0, CacheReadTokens: 5, CacheCreationTokens: 3},
	}
	require.NoError(t, tr.repos.Usages.InsertBatch(ctx(), logs))
	rows, err := tr.repos.Usages.QueryUsages(ctx(), repository.UsageQuery{GroupID: 1, Limit: 10})
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.Equal(t, int64(4), rows[0].CacheReadTokens, "cache read round-trip")
	require.Equal(t, int64(2), rows[0].CacheCreationTokens, "cache creation round-trip")
	require.Equal(t, int64(1), rows[0].CacheCreation1hTokens, "cache creation 1h round-trip（读映射两字段之一）")
	require.Equal(t, int64(4321), *rows[0].PriceCacheCreation1hMillis, "1h 审计价 round-trip")
	require.Equal(t, int64(5), rows[1].CacheReadTokens)
	require.Equal(t, int64(3), rows[1].CacheCreationTokens)
	require.Zero(t, rows[1].CacheCreation1hTokens, "无 1h 行 → token 0（NOT NULL DEFAULT 0）")
	require.Nil(t, rows[1].PriceCacheCreation1hMillis, "无 1h 行 → 审计价 NULL")
	require.Equal(t, int64(0), rows[0].Cost, "cost round-trip")
	require.Equal(t, int64(7700), rows[0].RawCost, "raw_cost round-trip（spec 2026-08-18 有值）")
	require.Zero(t, rows[1].RawCost, "raw_cost 未设置 → 0 落库")
	require.Equal(t, "", rows[0].BillingTier, "billing_tier round-trip（空 = 未计费）")
	require.False(t, rows[0].AboveHit, "above_hit round-trip")
	require.False(t, rows[0].Overdraft, "overdraft round-trip")
	// 时间/价格快照五列 round-trip：l1 有值读回；l2 未设置 → NULL（nil）
	require.Equal(t, int64(88), *rows[0].TTFTMS, "ttft_ms round-trip")
	require.Equal(t, int64(1e7), *rows[0].PriceInputMillis, "price_input_millis round-trip")
	require.Equal(t, int64(2e7), *rows[0].PriceOutputMillis, "price_output_millis round-trip")
	require.Equal(t, int64(1234), *rows[0].PriceCacheReadMillis, "price_cache_read_millis round-trip")
	require.Equal(t, int64(5678), *rows[0].PriceCacheCreationMillis, "price_cache_creation_millis round-trip")
	require.Zero(t, rows[0].CallCount, "call_count round-trip（chat 无功能调用）")
	require.Nil(t, rows[0].PricePerCallMillis, "price_per_call_millis round-trip（未设置 → NULL）")
	require.Nil(t, rows[1].TTFTMS, "未设置 ttft_ms → NULL")
	require.Nil(t, rows[1].PriceInputMillis, "未设置 price_input_millis → NULL")
	require.Nil(t, rows[1].PriceOutputMillis, "未设置 price_output_millis → NULL")
	require.Nil(t, rows[1].PriceCacheReadMillis, "未设置 price_cache_read_millis → NULL")
	require.Nil(t, rows[1].PriceCacheCreationMillis, "未设置 price_cache_creation_millis → NULL")
	// Stats 读取面走 pgx 直查（ent carve-out——ttft_hist 数组列 ent 无类型）：
	// pgxmock 的 Acquire 未实现 → New 未注入池时返回显式错误，不静默降级。
	// 真实查询语义在 PG 套件（pg_stat_query_test.go 下推金标准对照）。
	_, _, _, _, err = tr.repos.Stats.LoadAggRange(ctx(), bucket, bucket.Add(time.Hour))
	require.Error(t, err, "未注入 pgx 池（New）→ 显式错误")
	tr.expectDone(t)
}

// ---------------------------------------------------------------------------
// 批量删除/更新（ent.Tx 事务，全成或全败）
// ---------------------------------------------------------------------------

func TestDeleteTemplatesBatchRollback(t *testing.T) {
	// 场景 1：存在性检查缺失 id → ErrNotFound（含缺失 id），且无任何 UPDATE 执行。
	t.Run("missing id returns ErrNotFound without UPDATE", func(t *testing.T) {
		tr := newRepos(t)
		tr.pool.ExpectBegin()
		// 存在性检查：SELECT id WHERE id IN (1,2,3) 只返回 2 行（id=3 缺失）
		tr.pool.ExpectQuery(q(`SELECT "templates"."id" FROM "templates" WHERE`)).
			WithArgs(int64(1), int64(2), int64(3)).
			WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(int64(1)).AddRow(int64(2)))
		tr.pool.ExpectRollback()

		err := tr.repos.Templates.DeleteTemplatesBatch(ctx(), []int64{1, 2, 3})
		require.ErrorIs(t, err, repository.ErrNotFound)
		require.Contains(t, err.Error(), "id=3 missing")
		tr.expectDone(t)
	})

	// 场景 2：存在性通过 → 逐个软删 UPDATE → 中途 DB 错误 → 整体回滚（无 Commit）。
	t.Run("midway db error rolls back without commit", func(t *testing.T) {
		tr := newRepos(t)
		tr.pool.ExpectBegin()
		tr.pool.ExpectQuery(q(`SELECT "templates"."id" FROM "templates" WHERE`)).
			WithArgs(int64(1), int64(2)).
			WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(int64(1)).AddRow(int64(2)))
		tr.pool.ExpectExec(q(`UPDATE "templates" SET`)).
			WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg(), int64(1)).
			WillReturnResult(pgxmock.NewResult("UPDATE", 1))
		tr.pool.ExpectExec(q(`UPDATE "templates" SET`)).
			WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg(), int64(2)).
			WillReturnError(errors.New("midway db error"))
		tr.pool.ExpectRollback()

		err := tr.repos.Templates.DeleteTemplatesBatch(ctx(), []int64{1, 2})
		require.Error(t, err)
		require.NotErrorIs(t, err, repository.ErrNotFound, "DB 错误不应伪装成 not found")
		tr.expectDone(t)
	})
}

func TestUpdateAccountsBatch(t *testing.T) {
	tr := newRepos(t)
	name := "renamed-acc"
	mc := 6
	enabled := true

	tr.pool.ExpectBegin()
	// 锁集合决策读（无锁）：先看这批账号当前归属，决定要锁哪些 users 行——锁序
	// 是 users → accounts（§5.7），故它必须发生在行锁 SELECT 之前。两账号均平台
	// 自有（supplier_user_id = 0）⇒ 无 users 行需锁。
	tr.pool.ExpectQuery(q(`SELECT "accounts"."id", "accounts"."supplier_user_id" FROM "accounts" WHERE`)).
		WithArgs(int64(2), int64(5)).
		WillReturnRows(pgxmock.NewRows([]string{"id", "supplier_user_id"}).
			AddRow(int64(2), nil).
			AddRow(int64(5), nil))
	// 行锁 SELECT 取回按值比较所需的**全部**旧值（字段集见 domain 声明表）：
	// 身份类字段与配置类字段都从这一行读出，写入侧不再另行读旧值。
	tr.pool.ExpectQuery(q(`SELECT id, template_id, base_url, upstream_key, name, max_concurrency, enabled, cache_domain, upstream_cost_multiplier_bp, COALESCE(supplier_user_id, 0), proxy_id, additional_proxy_ids, lifecycle_revision, identity_revision, COALESCE(bps_auth_epoch, 0) FROM accounts WHERE`)).
		WithArgs(int64(2), int64(5)).
		WillReturnRows(pgxmock.NewRows([]string{"id", "template_id", "base_url", "upstream_key", "name", "max_concurrency", "enabled", "cache_domain", "upstream_cost_multiplier_bp", "supplier_user_id", "proxy_id", "additional_proxy_ids", "lifecycle_revision", "identity_revision", "bps_auth_epoch"}).
			AddRow(int64(2), int64(1), nil, "sk-a", "acc-a", 4, true, nil, 10000, 0, nil, []byte(`[]`), int64(1), int64(1), 0).
			AddRow(int64(5), int64(1), nil, "sk-b", "acc-b", 4, true, nil, 10000, 0, nil, []byte(`[]`), int64(1), int64(1), 0))
	tr.pool.ExpectExec(q(`SELECT pg_advisory_xact_lock`)).WithArgs(pgxmock.AnyArg()).WillReturnResult(pgxmock.NewResult("SELECT", 1))
	tr.pool.ExpectQuery(q(`FROM "templates" WHERE`)).WithArgs(int64(1)).WillReturnRows(templateRow())
	// 批量配置写入：每 id 一条 UPDATE_ONE（UpdateOneID + Save 回显新 C，共 6
	// 参：3 字段 + lifecycle 相对递增 + updated_at + 条件守卫），Save 后按主键
	// SELECT 回读新行（行已 FOR UPDATE 锁定，无需 re-SELECT 语义外的额外查询）。
	// pgxmock 对 Query/Exec 分开期望：UPDATE_ONE 的 Save = 1 Exec + 1 Query。
	tr.pool.ExpectExec(q(`UPDATE "accounts" SET`)).
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	tr.pool.ExpectQuery(q(`FROM "accounts" WHERE`)).
		WithArgs(pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(int64(2)))
	tr.pool.ExpectExec(q(`UPDATE "accounts" SET`)).
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	tr.pool.ExpectQuery(q(`FROM "accounts" WHERE`)).
		WithArgs(pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(int64(5)))
	tr.pool.ExpectCommit()

	results, err := tr.repos.Accounts.UpdateAccountsBatch(ctx(), []int64{2, 5}, repository.AccountPatch{
		Name: &name, MaxConcurrency: &mc, Enabled: &enabled,
	})
	require.NoError(t, err)
	require.Len(t, results, 2)
	for _, res := range results {
		// 真实变更集只含真的变了的字段：name 与 max_concurrency 变了，enabled
		// 传了同值（幂等重写）故不算变更。
		require.Equal(t, []domain.AccountField{domain.FieldName, domain.FieldMaxConcurrency}, res.ChangedFields.Fields())
		require.False(t, res.ChangedFields.IdentityChanged(), "config-only write must not change route identity")
	}
	tr.expectDone(t)
}

// TestUpdateAccountsBatchAdvancesIdentityRevisionOnlyOnValueChange 钉住 I1 的
// 非对称推进：身份类字段**按值**变更才推进 K，幂等重写只推进 C。UPDATE 的绑定
// 参数个数由 pgxmock 的 WithArgs 精确匹配——多一个 identity_revision 绑定即失败。
func TestUpdateAccountsBatchAdvancesIdentityRevisionOnlyOnValueChange(t *testing.T) {
	for _, tc := range []struct {
		name          string
		patch         func() repository.AccountPatch
		wantIdentityK bool
		wantFields    []domain.AccountField
	}{
		{
			name:          "identity value changed",
			patch:         func() repository.AccountPatch { k := "sk-rewritten"; return repository.AccountPatch{UpstreamKey: &k} },
			wantIdentityK: true,
			wantFields:    []domain.AccountField{domain.FieldUpstreamKey},
		},
		{
			name:          "identity rewritten with same value",
			patch:         func() repository.AccountPatch { k := "sk-a"; return repository.AccountPatch{UpstreamKey: &k} },
			wantIdentityK: false,
			wantFields:    []domain.AccountField{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := newRepos(t)
			tr.pool.ExpectBegin()
			// 锁集合决策读（无锁；平台自有 → 无 users 行需锁），见
			// TestUpdateAccountsBatch 的同款说明。
			tr.pool.ExpectQuery(q(`SELECT "accounts"."id", "accounts"."supplier_user_id" FROM "accounts" WHERE`)).
				WithArgs(int64(2)).
				WillReturnRows(pgxmock.NewRows([]string{"id", "supplier_user_id"}).AddRow(int64(2), nil))
			tr.pool.ExpectQuery(q(`SELECT id, template_id, base_url, upstream_key, name, max_concurrency, enabled, cache_domain, upstream_cost_multiplier_bp, COALESCE(supplier_user_id, 0), proxy_id, additional_proxy_ids, lifecycle_revision, identity_revision, COALESCE(bps_auth_epoch, 0) FROM accounts WHERE`)).
				WithArgs(int64(2)).
				WillReturnRows(pgxmock.NewRows([]string{"id", "template_id", "base_url", "upstream_key", "name", "max_concurrency", "enabled", "cache_domain", "upstream_cost_multiplier_bp", "supplier_user_id", "proxy_id", "additional_proxy_ids", "lifecycle_revision", "identity_revision", "bps_auth_epoch"}).
					AddRow(int64(2), int64(1), nil, "sk-a", "acc-a", 4, true, nil, 10000, 0, nil, []byte(`[]`), int64(1), int64(1), 0))
			tr.pool.ExpectExec(q(`SELECT pg_advisory_xact_lock`)).WithArgs(pgxmock.AnyArg()).WillReturnResult(pgxmock.NewResult("SELECT", 1))
			tr.pool.ExpectQuery(q(`FROM "templates" WHERE`)).WithArgs(int64(1)).WillReturnRows(templateRow())
			update := q(`UPDATE "accounts" SET`)
			if tc.wantIdentityK {
				// q() 会转义元字符，这里需要真正的正则分支。
				update = `(?i)UPDATE "accounts" SET .*identity_revision`
			}
			exec := tr.pool.ExpectExec(update)
			// 绑定个数 = SetX 字段数 + AddX 参数数 + 3（C 相对递增 / updated_at /
			// 守卫）。本补丁只 Set upstream_key：不推进 K 时 4 个绑定，推进 K 时
			// 5 个（多出的就是 identity_revision）——个数不符即失败。
			wantArgs := 4
			if tc.wantIdentityK {
				wantArgs = 5
			}
			exec.WithArgs(anyArgs(wantArgs)...).WillReturnResult(pgxmock.NewResult("UPDATE", 1))
			tr.pool.ExpectQuery(q(`FROM "accounts" WHERE`)).
				WithArgs(pgxmock.AnyArg()).
				WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(int64(2)))
			tr.pool.ExpectCommit()

			results, err := tr.repos.Accounts.UpdateAccountsBatch(ctx(), []int64{2}, tc.patch())
			require.NoError(t, err)
			require.Len(t, results, 1)
			require.Equal(t, tc.wantFields, results[0].ChangedFields.Fields())
			require.Equal(t, tc.wantIdentityK, results[0].ChangedFields.IdentityChanged())
			tr.expectDone(t)
		})
	}
}

//go:fix inline
func int64Ptr(v int64) *int64 { return new(v) }
