// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package probe

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// modelsRoundTripper 是本文件的最小合成 transport（包内没有通用 roundTripperFunc：
// 其余用例走 httptest 或 contentRT，这里要的是「拿到请求、记录它、返回固定响应」）。
type modelsRoundTripper struct {
	calls atomic.Int64
	fn    func(*http.Request) (*http.Response, error)
}

func (rt *modelsRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	rt.calls.Add(1)
	return rt.fn(req)
}

// modelsResponse 构造一个可读响应（Body 已封口）。
func modelsResponse(status int, body []byte) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     make(http.Header),
		Body:       io.NopCloser(bytes.NewReader(body)),
	}
}

// modelsSpec 返回一条直连出口的模型目录请求。
func modelsSpec(endpoint, key string) domain.UpstreamModelsRequest {
	return domain.UpstreamModelsRequest{Endpoint: endpoint, APIKey: key}
}

// TestListModelsRequestShape 钉住 wire 形状：GET、路径就是拼好的 URL、头只有
// Authorization: Bearer 与 Accept，且回显的 Endpoint 与请求一致。
func TestListModelsRequestShape(t *testing.T) {
	var gotMethod, gotPath, gotAuth, gotAccept string
	var gotHeaders http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		gotAuth, gotAccept = r.Header.Get("Authorization"), r.Header.Get("Accept")
		gotHeaders = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"gpt-4o"},{"id":"claude-3"},{"id":"gpt-4o"}]}`))
	}))
	defer srv.Close()

	p := newTestProberWithOptions(t, nil)
	endpoint := srv.URL + domain.UpstreamModelsPathTail
	out, err := p.ListModels(context.Background(), modelsSpec(endpoint, "sk-secret-value"))
	require.NoError(t, err)
	require.Equal(t, http.MethodGet, gotMethod)
	require.Equal(t, domain.UpstreamModelsPathTail, gotPath)
	require.Equal(t, "Bearer sk-secret-value", gotAuth)
	require.Equal(t, "application/json", gotAccept)
	// 只允许我们设的两项 + 传输层自动补的两项（User-Agent/Accept-Encoding）；
	// 任何凭据/格式/入站足迹头都不得出现。
	allowed := map[string]bool{
		"Authorization": true, "Accept": true,
		"User-Agent": true, "Accept-Encoding": true,
	}
	for name := range gotHeaders {
		require.True(t, allowed[name], "模型目录 GET 不得携带额外头：%s", name)
	}
	require.Empty(t, gotHeaders.Get("X-Api-Key"))
	require.Empty(t, gotHeaders.Get("Cookie"))
	require.Equal(t, []string{"claude-3", "gpt-4o"}, out.Models)
	require.Equal(t, endpoint, out.Endpoint)
	require.False(t, out.Truncated)
}

// TestListModelsStatusErrorsAreFixedText 钉住非 2xx 的失败面：状态码保留、
// 响应体/密钥不外泄、文案逐字等于 domain 常量拼出的固定串。
func TestListModelsStatusErrorsAreFixedText(t *testing.T) {
	for _, status := range []int{400, 401, 404, 405, 500} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			const upstreamBody = `{"error":"invalid api key sk-secret-value at internal.example"}`
			rt := &modelsRoundTripper{fn: func(*http.Request) (*http.Response, error) {
				return modelsResponse(status, []byte(upstreamBody)), nil
			}}
			p := newTestProberWithOptions(t, rt)
			out, err := p.ListModels(context.Background(), modelsSpec("https://upstream.example/v1/models", "sk-secret-value"))
			require.Error(t, err)
			require.Empty(t, out.Models)

			var statusErr *domain.UpstreamModelsStatusError
			require.ErrorAs(t, err, &statusErr)
			require.Equal(t, status, statusErr.Status)
			require.Empty(t, statusErr.Reason, "非 2xx 只带状态码（Reason 留空，避免文案重复）")
			require.Equal(t, domain.UpstreamModelsFetchFailed+" (status "+strconv.Itoa(status)+")", err.Error())
			require.NotContains(t, err.Error(), "sk-secret-value", "密钥不得进错误文本")
			require.NotContains(t, err.Error(), "invalid api key", "上游响应体不得进错误文本")
			require.NotContains(t, err.Error(), "internal.example", "上游响应体不得进错误文本")
		})
	}
}

// TestListModelsNotJSONAndNotModelList 钉住两档解析失败：语法坏 ≠ 形状不对，
// 两者都必须带上游状态码（200 的真值）。**合法空目录不在本表**：它是 200 空列表。
func TestListModelsNotJSONAndNotModelList(t *testing.T) {
	cases := []struct {
		name   string
		body   string
		reason string
	}{
		{name: "html_error_page", body: `<html>proxy error</html>`, reason: domain.UpstreamModelsReasonNotJSON},
		{name: "truncated_json", body: `{"data":[{"id":"a"}`, reason: domain.UpstreamModelsReasonNotJSON},
		{name: "missing_data", body: `{"object":"list"}`, reason: domain.UpstreamModelsReasonNotModelList},
		{name: "data_not_array", body: `{"data":{"id":"a"}}`, reason: domain.UpstreamModelsReasonNotModelList},
		{name: "no_parsable_ids", body: `{"data":[{"id":""}]}`, reason: domain.UpstreamModelsReasonNotModelList},
		{name: "id_not_string", body: `{"data":[{"id":7}]}`, reason: domain.UpstreamModelsReasonNotModelList},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rt := &modelsRoundTripper{fn: func(*http.Request) (*http.Response, error) {
				return modelsResponse(http.StatusOK, []byte(tc.body)), nil
			}}
			p := newTestProberWithOptions(t, rt)
			out, err := p.ListModels(context.Background(), modelsSpec("https://upstream.example/v1/models", "sk-x"))
			require.Error(t, err)
			require.Empty(t, out.Models)
			var statusErr *domain.UpstreamModelsStatusError
			require.ErrorAs(t, err, &statusErr)
			require.Equal(t, http.StatusOK, statusErr.Status)
			require.Equal(t, tc.reason, statusErr.Reason)
			require.Contains(t, err.Error(), domain.UpstreamModelsFetchFailed)
			require.Contains(t, err.Error(), tc.reason)
			require.Contains(t, err.Error(), "(status 200)")
			require.NotContains(t, err.Error(), tc.body, "响应体不得进错误文本")
		})
	}
}

// TestListModelsEmptyCatalogIsSuccess 钉住「合法空目录 ≠ 形状不对」：`{"data":[]}`
// 是 200 + 空列表（上游确实可能没有模型），只有「data 非空却一条 id 都解不出」才是
// NotModelList。把这两件事混成一条会让管理面把一个合法的空目录报成上游 502。
func TestListModelsEmptyCatalogIsSuccess(t *testing.T) {
	t.Run("empty_data_array_is_200_with_empty_list", func(t *testing.T) {
		rt := &modelsRoundTripper{fn: func(*http.Request) (*http.Response, error) {
			return modelsResponse(http.StatusOK, []byte(`{"object":"list","data":[]}`)), nil
		}}
		p := newTestProberWithOptions(t, rt)
		endpoint := "https://upstream.example/v1/models"
		out, err := p.ListModels(context.Background(), modelsSpec(endpoint, "sk-x"))
		require.NoError(t, err, "空目录不是失败")
		require.Equal(t, []string{}, out.Models, "空列表必须是非 nil 空切片（JSON 是 [] 不是 null）")
		require.False(t, out.Truncated)
		require.Equal(t, endpoint, out.Endpoint)
	})

	t.Run("non_empty_data_with_no_ids_is_not_a_model_list", func(t *testing.T) {
		rt := &modelsRoundTripper{fn: func(*http.Request) (*http.Response, error) {
			return modelsResponse(http.StatusOK, []byte(`{"data":[{"id":""}]}`)), nil
		}}
		p := newTestProberWithOptions(t, rt)
		out, err := p.ListModels(context.Background(), modelsSpec("https://upstream.example/v1/models", "sk-x"))
		require.Error(t, err, "有响应但没模型 ≠ 空目录")
		require.Empty(t, out.Models)
		var statusErr *domain.UpstreamModelsStatusError
		require.ErrorAs(t, err, &statusErr)
		require.Equal(t, http.StatusOK, statusErr.Status)
		require.Equal(t, domain.UpstreamModelsReasonNotModelList, statusErr.Reason)
	})
}

// TestListModelsBodyTooLarge 钉住 ProbeMaxBodyBytes+1 的溢出判据：恰好 2 MiB+1
// 即判超限（Reason 是本地原因，Status 留 0——溢出不是上游状态码的事实）。
func TestListModelsBodyTooLarge(t *testing.T) {
	// 2 MiB+1 的合法 JSON：`{"data":[` + 填充 + `]}`。填充用重复的短 id 让解析
	// 不会先失败（本用例只关心溢出先于解析）。
	body := []byte(`{"data":[` + strings.Repeat(`{"id":"m"},`, 200000) + `{"id":"tail"}]}`)
	require.Greater(t, len(body), domain.ProbeMaxBodyBytes, "夹具必须真的超过上限")
	rt := &modelsRoundTripper{fn: func(*http.Request) (*http.Response, error) {
		return modelsResponse(http.StatusOK, body), nil
	}}
	p := newTestProberWithOptions(t, rt)
	out, err := p.ListModels(context.Background(), modelsSpec("https://upstream.example/v1/models", "sk-x"))
	require.Error(t, err)
	require.Empty(t, out.Models)
	var statusErr *domain.UpstreamModelsStatusError
	require.ErrorAs(t, err, &statusErr)
	require.Zero(t, statusErr.Status, "溢出是本地判据（没有可归因的上游状态）")
	require.Equal(t, domain.UpstreamModelsReasonBodyTooLarge, statusErr.Reason)
	require.Equal(t, domain.UpstreamModelsFetchFailed+": "+domain.UpstreamModelsReasonBodyTooLarge, err.Error())
}

// TestListModelsDoesNotFollowRedirect 钉住「不跟随重定向」：302 原样成为失败结论，
// 且只有一次出站调用（没有第二跳）。
func TestListModelsDoesNotFollowRedirect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			http.Redirect(w, r, "/v1/other-models", http.StatusFound)
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"leaked"}]}`))
	}))
	defer srv.Close()

	p := newTestProberWithOptions(t, nil)
	out, err := p.ListModels(context.Background(), modelsSpec(srv.URL+domain.UpstreamModelsPathTail, "sk-x"))
	require.Error(t, err)
	require.Empty(t, out.Models, "3xx 不得被跟随后当成 200 模型目录")
	var statusErr *domain.UpstreamModelsStatusError
	require.ErrorAs(t, err, &statusErr)
	require.Equal(t, http.StatusFound, statusErr.Status)
}

// TestListModelsTransportFailureIsFixedText 钉住传输失败/超时的失败面：状态 0、
// Reason 空、底层 err 文本（可能含 URL/host）不外泄。
func TestListModelsTransportFailureIsFixedText(t *testing.T) {
	rt := &modelsRoundTripper{fn: func(*http.Request) (*http.Response, error) {
		return nil, errors.New("dial tcp 10.0.0.1:443: connect: connection refused (sk-secret-value)")
	}}
	p := newTestProberWithOptions(t, rt)
	out, err := p.ListModels(context.Background(), modelsSpec("https://upstream.example/v1/models", "sk-secret-value"))
	require.Error(t, err)
	require.Empty(t, out.Models)
	var statusErr *domain.UpstreamModelsStatusError
	require.ErrorAs(t, err, &statusErr)
	require.Zero(t, statusErr.Status)
	require.Empty(t, statusErr.Reason)
	require.Equal(t, domain.UpstreamModelsFetchFailed, err.Error())
	require.NotContains(t, err.Error(), "10.0.0.1")
	require.NotContains(t, err.Error(), "sk-secret-value")
}

// TestListModelsContextCanceledPassesThrough 钉住 ctx 取消透传：管理面客户端断开
// 不能被记成上游 502。
func TestListModelsContextCanceledPassesThrough(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	p := newTestProberWithOptions(t, nil)
	_, err := p.ListModels(ctx, modelsSpec("https://upstream.example/v1/models", "sk-x"))
	require.Error(t, err)
	require.ErrorIs(t, err, context.Canceled)
	var statusErr *domain.UpstreamModelsStatusError
	require.NotErrorAs(t, err, &statusErr, "取消是客户端事实，不是上游失败类型")
}

// TestListModelsAssemblyErrors 钉住出口未装配的装配错误文案（与探测面逐字节
// 相同）与 endpoint 防御分支：错误文本不带 URL/密钥。
func TestListModelsAssemblyErrors(t *testing.T) {
	t.Run("nil_pool", func(t *testing.T) {
		p := New(nil, nil)
		_, err := p.ListModels(context.Background(), modelsSpec("https://upstream.example/v1/models", "sk-x"))
		require.EqualError(t, err, "egress pool not configured")
	})

	t.Run("bad_endpoint", func(t *testing.T) {
		p := newTestProberWithOptions(t, nil)
		for _, endpoint := range []string{"", "not-a-url", "https://", "/v1/models"} {
			_, err := p.ListModels(context.Background(), modelsSpec(endpoint, "sk-secret-value"))
			require.Error(t, err, "endpoint 不可解析必须失败：%q", endpoint)
			// 纯防御分支：service 拼出来的 endpoint 必然可解析，这里走与传输失败
			// 同形的固定文案（状态 0 / 原因为空），不复用字面量、不带 URL。
			var statusErr *domain.UpstreamModelsStatusError
			require.ErrorAs(t, err, &statusErr)
			require.Zero(t, statusErr.Status)
			require.Empty(t, statusErr.Reason)
			require.Equal(t, domain.UpstreamModelsFetchFailed, err.Error())
			if endpoint != "" {
				require.NotContains(t, err.Error(), endpoint)
			}
			require.NotContains(t, err.Error(), "sk-secret-value")
		}
	})
}

// TestListModelsUnsupportedSchemeFailsAtTransport 钉住「scheme 白名单不在本任务」的
// 后果形状：非 http(s) 的 base_url 通过 service 校验，但在传输层以固定文案失败
// （状态 0），绝不因为「不是 http」而在执行面之前被另一份判据拦成 400。
func TestListModelsUnsupportedSchemeFailsAtTransport(t *testing.T) {
	p := newTestProberWithOptions(t, nil)
	out, err := p.ListModels(context.Background(), modelsSpec("ftp://upstream.example/v1/models", "sk-x"))
	require.Error(t, err)
	require.Empty(t, out.Models)
	var statusErr *domain.UpstreamModelsStatusError
	require.ErrorAs(t, err, &statusErr)
	require.Zero(t, statusErr.Status, "协议不支持是本地传输失败，没有上游状态码")
	require.Empty(t, statusErr.Reason)
	require.Equal(t, domain.UpstreamModelsFetchFailed, err.Error())
	require.NotContains(t, err.Error(), "ftp://")
}

// TestListModelsTruncatesAtLimit 钉住执行面把 domain.UpstreamModelsMax 传给解析：
// 超过上限时结果截断并置位（而不是把整份目录塞回管理面）。
func TestListModelsTruncatesAtLimit(t *testing.T) {
	items := make([]map[string]string, 0, domain.UpstreamModelsMax+5)
	for i := 0; i < domain.UpstreamModelsMax+5; i++ {
		items = append(items, map[string]string{"id": "m-" + strconv.Itoa(i)})
	}
	body, err := json.Marshal(map[string]any{"data": items})
	require.NoError(t, err)
	rt := &modelsRoundTripper{fn: func(*http.Request) (*http.Response, error) {
		return modelsResponse(http.StatusOK, body), nil
	}}
	p := newTestProberWithOptions(t, rt)
	out, err := p.ListModels(context.Background(), modelsSpec("https://upstream.example/v1/models", "sk-x"))
	require.NoError(t, err)
	require.Len(t, out.Models, domain.UpstreamModelsMax)
	require.True(t, out.Truncated)
}
