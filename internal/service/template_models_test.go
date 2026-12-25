// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/pkg/logx"
)

// fakeUpstreamModelLister 是上游模型目录执行面的替身：记录收到的请求与 ctx，
// 可注入结论或错误。calls 用来钉「失败路径不得调用执行面」。
type fakeUpstreamModelLister struct {
	calls int
	last  domain.UpstreamModelsRequest
	ctx   context.Context
	out   domain.UpstreamModels
	err   error
}

func (f *fakeUpstreamModelLister) ListModels(ctx context.Context, req domain.UpstreamModelsRequest) (domain.UpstreamModels, error) {
	f.calls++
	f.last = req
	f.ctx = ctx
	if f.err != nil {
		return domain.UpstreamModels{}, f.err
	}
	return f.out, nil
}

// newTemplateModelsService 构造最小装配（只填被测路径需要的依赖）。
func newTemplateModelsService(t *testing.T, store Store, lister UpstreamModelLister, logger *logx.Logger) *Service {
	t.Helper()
	return New(Deps{
		Store:          store,
		Invalidate:     NopInvalidator{},
		EmailCodeStore: testEmailCodes,
		ModelLister:    lister,
		Log:            logger,
	})
}

// seedTemplateModelsTemplate 直接种模板行（不经过写面：本用例只测读路径）。
func seedTemplateModelsTemplate(store *fakeStore, id int64, name string, ct credential.Type, baseURL string) *domain.Template {
	tpl := &domain.Template{
		ID:               id,
		Name:             name,
		BaseURL:          baseURL,
		CredentialType:   ct,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIChat},
	}
	store.tpls[id] = tpl
	return tpl
}

// seedTemplateModelsAccount 直接种账号行（Enabled 必须显式 true：查询谓词是
// 三态过滤，零值 false 会被「仅启用」筛掉）。
func seedTemplateModelsAccount(store *fakeStore, id, templateID int64, key string, enabled bool) *domain.Account {
	acc := &domain.Account{ID: id, Name: "acc-" + string(rune('a'+id)), TemplateID: templateID, UpstreamKey: key, Enabled: enabled}
	store.accs[id] = acc
	return acc
}

// TestUpstreamModelsEndpoint 钉住 endpoint 构造与 base_url 判据（唯一实现
// validateBaseURL 的复用）：尾斜杠归一、协议前缀保留、/v1 结尾拒绝、超长拒绝。
func TestUpstreamModelsEndpoint(t *testing.T) {
	cases := []struct {
		name    string
		base    string
		want    string
		wantErr bool
	}{
		{name: "bare_host", base: "https://h", want: "https://h/v1/models"},
		{name: "trailing_slash", base: "https://h/", want: "https://h/v1/models"},
		{name: "protocol_prefix", base: "https://h/zen", want: "https://h/zen/v1/models"},
		{name: "protocol_prefix_trailing_slash", base: "https://h/zen/", want: "https://h/zen/v1/models"},
		{name: "rejects_v1_suffix", base: "https://h/v1", wantErr: true},
		{name: "rejects_v1_suffix_with_slash", base: "https://h/v1/", wantErr: true},
		{name: "rejects_unparsable", base: "not-a-url", wantErr: true},
		{name: "rejects_no_scheme", base: "//h", wantErr: true},
		{name: "rejects_empty", base: "", wantErr: true},
		{name: "rejects_blank", base: "   ", wantErr: true},
		// 非 http(s) 协议**通过**校验（收紧 validateBaseURL 属另一个任务），
		// 在传输层以固定 502 显式失败。
		{name: "non_http_scheme_passes", base: "ftp://h", want: "ftp://h/v1/models"},
		{name: "rejects_too_long", base: "https://h/" + strings.Repeat("a", domain.UpstreamModelsMaxBaseURLLen), wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := upstreamModelsEndpoint(tc.base)
			if tc.wantErr {
				require.ErrorIs(t, err, ErrInvalidInput)
				require.Empty(t, got)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestProbeFirstEnabledEgressTemplateModels(t *testing.T) {
	store := newFakeStore()
	seedTemplateModelsTemplate(store, 7, "tpl", credential.TypeAPIKey, "https://upstream.example")
	a := seedTemplateModelsAccount(store, 1, 7, "sk-models", true)
	require.NoError(t, a.SetProxyIDs([]int64{7, 8, 9}))
	tail := domain.Proxy{ID: 9, Scheme: domain.ProxySchemeHTTP, Host: "p9.example", Port: 3128, Enabled: true}
	store.proxies[9] = &fakeProxyRow{p: tail}
	a.AdditionalProxies = []*domain.Proxy{nil, &tail}
	lister := &fakeUpstreamModelLister{}
	svc := newTemplateModelsService(t, store, lister, nil)
	_, err := svc.FetchTemplateUpstreamModels(context.Background(), 7)
	require.NoError(t, err)
	require.Equal(t, "p9.example", lister.last.Egress.Host)
	store.proxies[7] = &fakeProxyRow{p: domain.Proxy{ID: 7, Enabled: true}}
	_, err = svc.FetchTemplateUpstreamModels(context.Background(), 7)
	require.NoError(t, err)
	require.Equal(t, "p9.example", lister.last.Egress.Host)
	delete(store.proxies, 7)
	delete(store.proxies, 9)
	a.AdditionalProxies[1] = nil
	_, err = svc.FetchTemplateUpstreamModels(context.Background(), 7)
	require.ErrorIs(t, err, ErrInvalidInput)
	require.Equal(t, 2, lister.calls, "缺失或不可见的绑定不得退直连")
}

// TestFetchTemplateUpstreamModelsStored 钉住已存模板路径的判定顺序与全部失败面：
// 类型资格 → 选账号 → 生效 base_url → 出口 fail-closed → 执行面。
func TestFetchTemplateUpstreamModelsStored(t *testing.T) {
	t.Run("uses_template_base_url_and_first_keyed_account", func(t *testing.T) {
		store := newFakeStore()
		seedTemplateModelsTemplate(store, 7, "tpl", credential.TypeAPIKey, "https://upstream.example")
		seedTemplateModelsAccount(store, 1, 7, "", true) // 空密钥：必须被跳过
		seedTemplateModelsAccount(store, 2, 7, "sk-second", true)
		seedTemplateModelsAccount(store, 3, 7, "sk-third", true)
		lister := &fakeUpstreamModelLister{out: domain.UpstreamModels{
			Models: []string{"gpt-4o"}, Endpoint: "https://upstream.example/v1/models",
		}}
		svc := newTemplateModelsService(t, store, lister, nil)

		out, err := svc.FetchTemplateUpstreamModels(context.Background(), 7)
		require.NoError(t, err)
		require.Equal(t, 1, lister.calls)
		require.Equal(t, "https://upstream.example/v1/models", lister.last.Endpoint)
		require.Equal(t, "sk-second", lister.last.APIKey, "按 id 升序取第一个有密钥者（确定性）")
		require.Equal(t, []string{"gpt-4o"}, out.Models)
		require.True(t, lister.ctx != nil, "执行面必须收到 ctx")
		_, hasDeadline := lister.ctx.Deadline()
		require.True(t, hasDeadline, "执行面 ctx 必须带唯一总期限")
	})

	t.Run("account_base_url_overrides_template", func(t *testing.T) {
		store := newFakeStore()
		seedTemplateModelsTemplate(store, 7, "tpl", credential.TypeAPIKey, "https://template.example")
		acc := seedTemplateModelsAccount(store, 1, 7, "sk-1", true)
		override := "https://account.example/zen"
		acc.BaseURL = &override
		lister := &fakeUpstreamModelLister{}
		svc := newTemplateModelsService(t, store, lister, nil)

		_, err := svc.FetchTemplateUpstreamModels(context.Background(), 7)
		require.NoError(t, err)
		require.Equal(t, "https://account.example/zen/v1/models", lister.last.Endpoint,
			"生效 base_url 只能来自 domain.EffectiveBaseURL（账号覆盖模板）")
	})

	t.Run("template_missing_is_404", func(t *testing.T) {
		store := newFakeStore()
		lister := &fakeUpstreamModelLister{}
		svc := newTemplateModelsService(t, store, lister, nil)

		_, err := svc.FetchTemplateUpstreamModels(context.Background(), 999)
		require.ErrorIs(t, err, ErrNotFound)
		require.Zero(t, lister.calls)
	})

	t.Run("unsupported_credential_type_is_400", func(t *testing.T) {
		for _, ct := range []credential.Type{credential.TypeCodexPAT, credential.TypeCodexOAuth, credential.TypeBPS} {
			t.Run(string(ct), func(t *testing.T) {
				store := newFakeStore()
				seedTemplateModelsTemplate(store, 7, "tpl", ct, "https://upstream.example")
				seedTemplateModelsAccount(store, 1, 7, "sk-1", true)
				lister := &fakeUpstreamModelLister{}
				svc := newTemplateModelsService(t, store, lister, nil)

				_, err := svc.FetchTemplateUpstreamModels(context.Background(), 7)
				require.ErrorIs(t, err, ErrInvalidInput)
				require.Zero(t, lister.calls, "非静态通道类型不得触达执行面")
			})
		}
	})

	t.Run("static_channel_check_precedes_account_reads", func(t *testing.T) {
		// 判据顺序钉子：模板是 BPS（非静态通道）且 base_url 不可解析，模板下**只有
		// 一个空密钥账号**。把 UsesStaticKey 判据挪到取账号之后（或挪到 base_url
		// 解析之后）时，这个模板会先撞上「没有已保存密钥的账号」/「base_url 非法」，
		// 两种都仍是 ErrInvalidInput —— 只有文案能区分，所以必须断言文案。
		store := newFakeStore()
		seedTemplateModelsTemplate(store, 7, "tpl", credential.TypeBPS, "not-a-url")
		seedTemplateModelsAccount(store, 1, 7, "", true) // 有账号但无密钥
		lister := &fakeUpstreamModelLister{}
		svc := newTemplateModelsService(t, store, lister, nil)

		_, err := svc.FetchTemplateUpstreamModels(context.Background(), 7)
		require.ErrorIs(t, err, ErrInvalidInput)
		require.Contains(t, err.Error(), "不走静态密钥",
			"静态通道判据必须早于账号读取（反序会让 BPS 模板先拿到固定端点/空密钥账号结论）")
		require.Zero(t, lister.calls)
	})

	t.Run("static_key_types_pass_the_gate", func(t *testing.T) {
		for _, ct := range []credential.Type{credential.TypeAPIKey, credential.TypeResponsesSpecial, credential.TypeCustom} {
			t.Run(string(ct), func(t *testing.T) {
				store := newFakeStore()
				seedTemplateModelsTemplate(store, 7, "tpl", ct, "https://upstream.example")
				seedTemplateModelsAccount(store, 1, 7, "sk-1", true)
				lister := &fakeUpstreamModelLister{}
				svc := newTemplateModelsService(t, store, lister, nil)

				_, err := svc.FetchTemplateUpstreamModels(context.Background(), 7)
				require.NoError(t, err)
				require.Equal(t, 1, lister.calls, "静态通道类型必须放行（判据是 UsesStaticKey）")
			})
		}
	})

	t.Run("no_account_with_key_is_400", func(t *testing.T) {
		store := newFakeStore()
		seedTemplateModelsTemplate(store, 7, "tpl", credential.TypeAPIKey, "https://upstream.example")
		seedTemplateModelsAccount(store, 1, 7, "", true)
		seedTemplateModelsAccount(store, 2, 7, "sk-disabled", false) // 禁用账号不参与
		lister := &fakeUpstreamModelLister{}
		svc := newTemplateModelsService(t, store, lister, nil)

		_, err := svc.FetchTemplateUpstreamModels(context.Background(), 7)
		require.ErrorIs(t, err, ErrInvalidInput)
		require.Zero(t, lister.calls)
	})

	t.Run("other_template_accounts_do_not_leak_in", func(t *testing.T) {
		store := newFakeStore()
		seedTemplateModelsTemplate(store, 7, "tpl", credential.TypeAPIKey, "https://upstream.example")
		seedTemplateModelsTemplate(store, 8, "other", credential.TypeAPIKey, "https://other.example")
		seedTemplateModelsAccount(store, 1, 8, "sk-other", true)
		lister := &fakeUpstreamModelLister{}
		svc := newTemplateModelsService(t, store, lister, nil)

		_, err := svc.FetchTemplateUpstreamModels(context.Background(), 7)
		require.ErrorIs(t, err, ErrInvalidInput, "查询必须带 TemplateID（别的模板的账号不算）")
		require.Zero(t, lister.calls)
	})

	t.Run("empty_effective_base_url_is_400", func(t *testing.T) {
		store := newFakeStore()
		seedTemplateModelsTemplate(store, 7, "tpl", credential.TypeAPIKey, "")
		seedTemplateModelsAccount(store, 1, 7, "sk-1", true)
		lister := &fakeUpstreamModelLister{}
		svc := newTemplateModelsService(t, store, lister, nil)

		_, err := svc.FetchTemplateUpstreamModels(context.Background(), 7)
		require.ErrorIs(t, err, ErrInvalidInput)
		require.Zero(t, lister.calls)
	})

	t.Run("unusable_egress_binding_is_400_and_never_calls_upstream", func(t *testing.T) {
		cases := []struct {
			name   string
			bind   func(store *fakeStore, acc *domain.Account)
			reason string
		}{
			{
				name:   "proxy_row_missing",
				bind:   func(_ *fakeStore, acc *domain.Account) { acc.ProxyID = ptrInt64(404) },
				reason: "行缺失 ⇒ Proxy == nil",
			},
			{
				name: "proxy_row_disabled",
				bind: func(store *fakeStore, acc *domain.Account) {
					store.proxies[5] = &fakeProxyRow{p: domain.Proxy{ID: 5, Enabled: false}}
					acc.ProxyID = ptrInt64(5)
				},
				reason: "禁用 ⇒ 出站不可用",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				store := newFakeStore()
				seedTemplateModelsTemplate(store, 7, "tpl", credential.TypeAPIKey, "https://upstream.example")
				acc := seedTemplateModelsAccount(store, 1, 7, "sk-1", true)
				tc.bind(store, acc)
				lister := &fakeUpstreamModelLister{}
				svc := newTemplateModelsService(t, store, lister, nil)

				_, err := svc.FetchTemplateUpstreamModels(context.Background(), 7)
				require.ErrorIs(t, err, ErrInvalidInput, tc.reason)
				require.Contains(t, err.Error(), "账号出口绑定不可用")
				require.Zero(t, lister.calls, "出口不可用时不得发起任何上游请求（fail-closed）")
			})
		}
	})

	t.Run("usable_egress_binding_is_passed_through", func(t *testing.T) {
		store := newFakeStore()
		seedTemplateModelsTemplate(store, 7, "tpl", credential.TypeAPIKey, "https://upstream.example")
		acc := seedTemplateModelsAccount(store, 1, 7, "sk-1", true)
		store.proxies[5] = &fakeProxyRow{p: domain.Proxy{ID: 5, Scheme: domain.ProxySchemeHTTPS, Host: "proxy.example", Port: 8443, Enabled: true}}
		acc.ProxyID = ptrInt64(5)
		lister := &fakeUpstreamModelLister{}
		svc := newTemplateModelsService(t, store, lister, nil)

		_, err := svc.FetchTemplateUpstreamModels(context.Background(), 7)
		require.NoError(t, err)
		require.NotEqual(t, domain.UpstreamModelsRequest{}.Egress, lister.last.Egress,
			"绑定可用时出口规格必须来自账号出口（不得静默回落直连）")
	})

	t.Run("upstream_status_error_maps_to_502", func(t *testing.T) {
		store := newFakeStore()
		seedTemplateModelsTemplate(store, 7, "tpl", credential.TypeAPIKey, "https://upstream.example")
		seedTemplateModelsAccount(store, 1, 7, "sk-1", true)
		lister := &fakeUpstreamModelLister{err: &domain.UpstreamModelsStatusError{Status: 404}}
		svc := newTemplateModelsService(t, store, lister, nil)

		_, err := svc.FetchTemplateUpstreamModels(context.Background(), 7)
		require.ErrorIs(t, err, ErrUpstream)
		require.NotErrorIs(t, err, ErrInvalidInput)
		require.Equal(t, domain.UpstreamModelsFetchFailed+" (status 404)", strings.TrimPrefix(err.Error(), ErrUpstream.Error()+": "))
	})

	t.Run("unknown_upstream_error_does_not_leak_text", func(t *testing.T) {
		store := newFakeStore()
		seedTemplateModelsTemplate(store, 7, "tpl", credential.TypeAPIKey, "https://upstream.example")
		seedTemplateModelsAccount(store, 1, 7, "sk-1", true)
		lister := &fakeUpstreamModelLister{err: errors.New("dial tcp: sk-secret-value at internal.example")}
		svc := newTemplateModelsService(t, store, lister, nil)

		_, err := svc.FetchTemplateUpstreamModels(context.Background(), 7)
		require.ErrorIs(t, err, ErrUpstream)
		require.Contains(t, err.Error(), domain.UpstreamModelsFetchFailed)
		require.NotContains(t, err.Error(), "sk-secret-value")
		require.NotContains(t, err.Error(), "internal.example")
	})

	t.Run("canceled_passes_through", func(t *testing.T) {
		store := newFakeStore()
		seedTemplateModelsTemplate(store, 7, "tpl", credential.TypeAPIKey, "https://upstream.example")
		seedTemplateModelsAccount(store, 1, 7, "sk-1", true)
		lister := &fakeUpstreamModelLister{err: context.Canceled}
		svc := newTemplateModelsService(t, store, lister, nil)

		_, err := svc.FetchTemplateUpstreamModels(context.Background(), 7)
		require.ErrorIs(t, err, context.Canceled)
		require.NotErrorIs(t, err, ErrUpstream)
	})

	t.Run("missing_lister_is_an_assembly_error", func(t *testing.T) {
		store := newFakeStore()
		seedTemplateModelsTemplate(store, 7, "tpl", credential.TypeAPIKey, "https://upstream.example")
		seedTemplateModelsAccount(store, 1, 7, "sk-1", true)
		svc := newTemplateModelsService(t, store, nil, nil)

		_, err := svc.FetchTemplateUpstreamModels(context.Background(), 7)
		require.Error(t, err)
		require.NotErrorIs(t, err, ErrUpstream, "装配缺失不是上游故障（handler 必须走默认 500，不是 502）")
		require.NotErrorIs(t, err, ErrUnavailable, "装配错误不降级为 503")
		require.Contains(t, err.Error(), "not configured")
	})
}

// TestFetchUpstreamModelsPreview 钉住预览路径：现填 base_url + key、
// 出口零值（直连）、输入校验先于执行面、上游错误 → ErrUpstream。
func TestFetchUpstreamModelsPreview(t *testing.T) {
	t.Run("happy_path_uses_zero_egress", func(t *testing.T) {
		lister := &fakeUpstreamModelLister{out: domain.UpstreamModels{
			Models: []string{"a", "b"}, Endpoint: "https://preview.example/v1/models", Truncated: true,
		}}
		svc := newTemplateModelsService(t, newFakeStore(), lister, nil)

		out, err := svc.FetchUpstreamModelsPreview(context.Background(), UpstreamModelsPreviewInput{
			BaseURL: "https://preview.example/",
			APIKey:  "sk-preview",
		})
		require.NoError(t, err)
		require.Equal(t, "https://preview.example/v1/models", lister.last.Endpoint)
		require.Equal(t, "sk-preview", lister.last.APIKey)
		require.Equal(t, domain.UpstreamModelsRequest{Endpoint: "https://preview.example/v1/models", APIKey: "sk-preview"}.Egress,
			lister.last.Egress, "预览路径没有账号，出口必须是零值（直连）")
		require.Equal(t, []string{"a", "b"}, out.Models)
		require.True(t, out.Truncated)
	})

	t.Run("validation_runs_before_the_execution_face", func(t *testing.T) {
		cases := []struct {
			name string
			in   UpstreamModelsPreviewInput
		}{
			{name: "blank_base_url", in: UpstreamModelsPreviewInput{BaseURL: "   ", APIKey: "sk-x"}},
			{name: "blank_key", in: UpstreamModelsPreviewInput{BaseURL: "https://h", APIKey: ""}},
			{name: "key_too_long", in: UpstreamModelsPreviewInput{BaseURL: "https://h", APIKey: strings.Repeat("k", domain.UpstreamModelsMaxKeyLen+1)}},
			{name: "base_url_v1_suffix", in: UpstreamModelsPreviewInput{BaseURL: "https://h/v1", APIKey: "sk-x"}},
			{name: "base_url_unparsable", in: UpstreamModelsPreviewInput{BaseURL: "not-a-url", APIKey: "sk-x"}},
			{name: "base_url_too_long", in: UpstreamModelsPreviewInput{
				BaseURL: "https://h/" + strings.Repeat("a", domain.UpstreamModelsMaxBaseURLLen), APIKey: "sk-x",
			}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				lister := &fakeUpstreamModelLister{}
				svc := newTemplateModelsService(t, newFakeStore(), lister, nil)

				_, err := svc.FetchUpstreamModelsPreview(context.Background(), tc.in)
				require.ErrorIs(t, err, ErrInvalidInput)
				require.Zero(t, lister.calls, "非法输入不得占槽位、不得发起上游请求")
				if tc.in.APIKey != "" {
					require.NotContains(t, err.Error(), tc.in.APIKey, "错误文本不得回显 key")
				}
			})
		}
	})

	t.Run("upstream_errors_map_to_502", func(t *testing.T) {
		cases := []struct {
			name   string
			err    error
			expect string
		}{
			{
				name:   "status_404",
				err:    &domain.UpstreamModelsStatusError{Status: 404},
				expect: domain.UpstreamModelsFetchFailed + " (status 404)",
			},
			{
				name:   "not_model_list",
				err:    &domain.UpstreamModelsStatusError{Status: 200, Reason: domain.UpstreamModelsReasonNotModelList},
				expect: domain.UpstreamModelsFetchFailed + ": " + domain.UpstreamModelsReasonNotModelList + " (status 200)",
			},
			{
				name:   "transport_failure",
				err:    &domain.UpstreamModelsStatusError{},
				expect: domain.UpstreamModelsFetchFailed,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				lister := &fakeUpstreamModelLister{err: tc.err}
				svc := newTemplateModelsService(t, newFakeStore(), lister, nil)

				_, err := svc.FetchUpstreamModelsPreview(context.Background(), UpstreamModelsPreviewInput{
					BaseURL: "https://h", APIKey: "sk-x",
				})
				require.ErrorIs(t, err, ErrUpstream)
				require.Equal(t, ErrUpstream.Error()+": "+tc.expect, err.Error())
			})
		}
	})

	t.Run("canceled_passes_through", func(t *testing.T) {
		lister := &fakeUpstreamModelLister{err: context.Canceled}
		svc := newTemplateModelsService(t, newFakeStore(), lister, nil)

		_, err := svc.FetchUpstreamModelsPreview(context.Background(), UpstreamModelsPreviewInput{
			BaseURL: "https://h", APIKey: "sk-x",
		})
		require.ErrorIs(t, err, context.Canceled)
		require.NotErrorIs(t, err, ErrUpstream)
	})

	t.Run("missing_lister_is_an_assembly_error", func(t *testing.T) {
		svc := newTemplateModelsService(t, newFakeStore(), nil, nil)
		_, err := svc.FetchUpstreamModelsPreview(context.Background(), UpstreamModelsPreviewInput{
			BaseURL: "https://h", APIKey: "sk-x",
		})
		require.Error(t, err)
		require.NotErrorIs(t, err, ErrUnavailable)
		require.Contains(t, err.Error(), "not configured")
	})
}

// panicReadStore 在任何存储读取上 panic：用来证明准入（并发闸）先于存储读取。
type panicReadStore struct{ Store }

func (panicReadStore) GetAllSettings(context.Context) ([]*domain.Setting, error) {
	// New 的 settings 首载走这里（装配期，不是被测路径）。
	return nil, nil
}

func (panicReadStore) GetTemplate(context.Context, int64) (*domain.Template, error) {
	panic("storage read before admission")
}

func (panicReadStore) ListAccounts(context.Context, repository.ListQuery) ([]*domain.Account, int64, error) {
	panic("storage read before admission")
}

// TestFetchUpstreamModelsAdmission 钉住并发闸：容量 2 执行 + 8 等待，
// 占满后两个入口都返回 429 固定文案，且**任何存储读取之前**就返回。
func TestFetchUpstreamModelsAdmission(t *testing.T) {
	t.Run("busy_returns_429_before_storage", func(t *testing.T) {
		lister := &fakeUpstreamModelLister{}
		svc := newTemplateModelsService(t, panicReadStore{}, lister, nil)
		require.Equal(t, 2, cap(svc.modelsLimiter.slots), "模型目录执行槽 = 2（domain 常量）")
		require.Equal(t, 8, cap(svc.modelsLimiter.waiters), "模型目录等待位 = 8（domain 常量）")
		for range cap(svc.modelsLimiter.slots) {
			svc.modelsLimiter.slots <- struct{}{}
		}
		for range cap(svc.modelsLimiter.waiters) {
			svc.modelsLimiter.waiters <- struct{}{}
		}

		_, err := svc.FetchTemplateUpstreamModels(context.Background(), 7)
		require.ErrorIs(t, err, ErrTooManyRequests)
		require.Contains(t, err.Error(), "upstream models fetch busy")
		require.NotErrorIs(t, err, ErrInvalidInput)
		require.NotErrorIs(t, err, ErrUnavailable, "瞬时排队满不是「能力未装配」")

		_, err = svc.FetchUpstreamModelsPreview(context.Background(), UpstreamModelsPreviewInput{
			BaseURL: "https://h", APIKey: "sk-x",
		})
		require.ErrorIs(t, err, ErrTooManyRequests)
		require.Contains(t, err.Error(), "upstream models fetch busy")
		require.Zero(t, lister.calls, "排队满时不得触达执行面")
	})

	t.Run("probe_and_models_admission_are_independent", func(t *testing.T) {
		lister := &fakeUpstreamModelLister{}
		svc := newTemplateModelsService(t, newFakeStore(), lister, nil)
		for range cap(svc.modelsLimiter.slots) {
			svc.modelsLimiter.slots <- struct{}{}
		}
		for range cap(svc.modelsLimiter.waiters) {
			svc.modelsLimiter.waiters <- struct{}{}
		}
		// 探测闸不受模型目录闸影响（两套独立容量）。
		release, err := svc.probeGate.acquire(context.Background())
		require.NoError(t, err, "模型目录闸满不得挤占探测槽")
		release()
		// 排空模型目录闸，反向再验一次：探测闸满不得影响模型目录。
		for range cap(svc.modelsLimiter.slots) {
			<-svc.modelsLimiter.slots
		}
		for range cap(svc.modelsLimiter.waiters) {
			<-svc.modelsLimiter.waiters
		}
		for range cap(svc.probeGate.slots) {
			svc.probeGate.slots <- struct{}{}
		}
		for range cap(svc.probeGate.waiters) {
			svc.probeGate.waiters <- struct{}{}
		}
		releaseModels, aerr := svc.modelsLimiter.acquire(context.Background())
		require.NoError(t, aerr, "探测闸满不得挤占模型目录槽")
		releaseModels()
	})
}

// TestFetchUpstreamModelsLogs 钉住日志边界（§4.4/§7）：每次调用恰好一条，
// 成功 info、失败 warn；字段只有 template_id/count/truncated/duration_ms
// （失败加 status/reason）；base_url / api_key / 响应体绝不出现。
func TestFetchUpstreamModelsLogs(t *testing.T) {
	t.Run("success_is_one_info_line_without_secrets", func(t *testing.T) {
		logger, path := newProbeLogger(t)
		store := newFakeStore()
		seedTemplateModelsTemplate(store, 7, "tpl", credential.TypeAPIKey, "https://upstream.example")
		seedTemplateModelsAccount(store, 1, 7, "sk-secret-value", true)
		lister := &fakeUpstreamModelLister{out: domain.UpstreamModels{Models: []string{"a", "b"}, Truncated: true}}
		svc := newTemplateModelsService(t, store, lister, logger)

		_, err := svc.FetchTemplateUpstreamModels(context.Background(), 7)
		require.NoError(t, err)

		raw := readUpstreamModelsLog(t, logger, path)
		require.Equal(t, 1, strings.Count(raw, `"msg":"upstream_models"`), "成功路径恰好一条日志")
		require.Contains(t, raw, `"level":"info"`)
		require.Contains(t, raw, `"template_id":7`)
		require.Contains(t, raw, `"count":2`)
		require.Contains(t, raw, `"truncated":true`)
		require.Contains(t, raw, `"duration_ms"`)
		require.NotContains(t, raw, "upstream.example", "base_url 不进日志")
		require.NotContains(t, raw, "sk-secret-value", "api_key 不进日志")
	})

	t.Run("failure_is_one_warn_line_with_status_and_reason", func(t *testing.T) {
		logger, path := newProbeLogger(t)
		store := newFakeStore()
		seedTemplateModelsTemplate(store, 7, "tpl", credential.TypeAPIKey, "https://upstream.example")
		seedTemplateModelsAccount(store, 1, 7, "sk-secret-value", true)
		lister := &fakeUpstreamModelLister{err: &domain.UpstreamModelsStatusError{
			Status: 200, Reason: domain.UpstreamModelsReasonNotJSON,
		}}
		svc := newTemplateModelsService(t, store, lister, logger)

		_, err := svc.FetchTemplateUpstreamModels(context.Background(), 7)
		require.ErrorIs(t, err, ErrUpstream)

		raw := readUpstreamModelsLog(t, logger, path)
		require.Equal(t, 1, strings.Count(raw, `"msg":"upstream_models"`), "失败路径也恰好一条日志")
		require.Contains(t, raw, `"level":"warn"`)
		require.Contains(t, raw, `"template_id":7`)
		require.Contains(t, raw, `"status":200`)
		require.Contains(t, raw, `"reason":`)
		require.NotContains(t, raw, "upstream.example")
		require.NotContains(t, raw, "sk-secret-value")
	})

	t.Run("preview_logs_template_id_zero", func(t *testing.T) {
		logger, path := newProbeLogger(t)
		lister := &fakeUpstreamModelLister{out: domain.UpstreamModels{Models: []string{"a"}}}
		svc := newTemplateModelsService(t, newFakeStore(), lister, logger)

		_, err := svc.FetchUpstreamModelsPreview(context.Background(), UpstreamModelsPreviewInput{
			BaseURL: "https://preview.example", APIKey: "sk-secret-value",
		})
		require.NoError(t, err)

		raw := readUpstreamModelsLog(t, logger, path)
		require.Equal(t, 1, strings.Count(raw, `"msg":"upstream_models"`))
		require.Contains(t, raw, `"template_id":0`, "预览没有模板")
		require.NotContains(t, raw, "preview.example")
		require.NotContains(t, raw, "sk-secret-value")
	})

	t.Run("nil_logger_is_silent_not_a_panic", func(t *testing.T) {
		lister := &fakeUpstreamModelLister{err: &domain.UpstreamModelsStatusError{Status: 500}}
		svc := newTemplateModelsService(t, newFakeStore(), lister, nil)
		_, err := svc.FetchUpstreamModelsPreview(context.Background(), UpstreamModelsPreviewInput{
			BaseURL: "https://h", APIKey: "sk-x",
		})
		require.ErrorIs(t, err, ErrUpstream)
	})
}

// readUpstreamModelsLog 读日志文件全文（Sync 后）。
func readUpstreamModelsLog(t *testing.T, logger *logx.Logger, path string) string {
	t.Helper()
	require.NoError(t, logger.Sync())
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(raw)
}
