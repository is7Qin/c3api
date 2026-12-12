// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/usage"
)

// gemini 发现面（spec gemini-native-passthrough §5.4/§5.6 S2，验收 A8 / A9 / A10）：
// `GET /v1beta/models`（models.list）与 `GET /v1beta/models/{model}`（models.get）。
//
// 三条纪律：① 数据源与 `/v1/models` **同一份**（A8：集合相同）；② 形状是 google 的
// `models[]`（不是 OpenAI 的 `data[]`）；③ **零上游、零 DB**（端点冷面，只读调度器
// 内存快照）。

// modelsUpstream 发现面用的上游桩：**任何一次调用都是缺陷**（记录次数供断言）。
type modelsUpstream struct {
	mu    sync.Mutex
	calls int
}

func (m *modelsUpstream) srv(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		m.mu.Lock()
		m.calls++
		m.mu.Unlock()
		w.WriteHeader(http.StatusInternalServerError)
	}))
}

func (m *modelsUpstream) callCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls
}

// geminiModelsProxy 组里两个 gemini 模型（模板声明 Models ⇒ 调度器快照的
// route 键带模型名，`GroupModels` 非空）。
func geminiModelsProxy(t *testing.T, upstream string) *Proxy {
	t.Helper()
	return geminiModelsProxyLogs(t, upstream, noopLogStore{})
}

// geminiModelsProxyLogs 同 geminiModelsProxy，但注入 LogInserter（B-M3）：
// 「发现面零 usage 行」要断言在**真实接上的落库面**上——配一个没接进 proxy 的
// `captureLogStore` 再断言它为空，是同义反复（空的水桶当然是空的）。
func geminiModelsProxyLogs(t *testing.T, upstream string, logs usage.LogInserter) *Proxy {
	t.Helper()
	tpl := &domain.Template{
		ID: 1, Name: "t", BaseURL: upstream,
		CredentialType:   credential.TypeAPIKey,
		SupportedFormats: []domain.RequestFormat{domain.FormatGemini},
		Models:           []string{"gemini-2.5-pro", "gemini-2.5-flash"},
	}
	accs := map[int64][]*domain.Account{10: {{
		ID: 1, TemplateID: 1, Template: tpl, UpstreamKey: "sk-upstream",
		Enabled: true, LifecycleRevision: 1, IdentityRevision: 1, FailureEpoch: 1, MaxConcurrency: 4,
	}}}
	return newConvertedTestProxyAccsLogs(t, accs, nil, logs, 30*time.Second)
}

// geminiModelsRequest GET 请求（auth: goog / query / bearer / none）。
func geminiModelsRequest(t *testing.T, path, auth string) *http.Request {
	t.Helper()
	if auth == "query" {
		path += "?key=ck-1"
	}
	req := httptest.NewRequest(http.MethodGet, path, nil)
	switch auth {
	case "goog":
		req.Header.Set("X-Goog-Api-Key", "ck-1")
	case "bearer":
		req.Header.Set("Authorization", "Bearer ck-1")
	case "query", "none":
	}
	return req
}

// TestGeminiModelsList A8：`/v1beta/models` 的模型集合**等于** `/v1/models`（同一
// 数据源），形状是 google 的 `models[]`，每项 methods 恒三条，且零上游调用。
func TestGeminiModelsList(t *testing.T) {
	up := &modelsUpstream{}
	srv := up.srv(t)
	defer srv.Close()
	store := &captureLogStore{}
	p := geminiModelsProxyLogs(t, srv.URL, store)

	// 基线：既有 OpenAI 面的**字节**不变（抽出共享内核 `lookupGroupModels` 后必须
	// 逐字节相同——`owned_by` 仍是组 ID、字段序不变）。
	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiModelsRequest(t, "/v1/models", "bearer"))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	// writeJSON 用 json.Encoder：map 键字典序 + 结尾换行——逐字节断言（抽取共享
	// 内核不得改变既有 OpenAI 面的任何一个字节）。
	require.Equal(t,
		"{\"data\":[{\"id\":\"gemini-2.5-flash\",\"object\":\"model\",\"created\":0,\"owned_by\":\"10\"},"+
			"{\"id\":\"gemini-2.5-pro\",\"object\":\"model\",\"created\":0,\"owned_by\":\"10\"}],\"object\":\"list\"}\n",
		rec.Body.String(), "/v1/models 响应字节必须不变（共享内核抽取零行为变化）")

	rec = httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiModelsRequest(t, "/v1beta/models", "goog"))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t,
		"{\"models\":[{\"name\":\"models/gemini-2.5-flash\",\"displayName\":\"gemini-2.5-flash\","+
			"\"supportedGenerationMethods\":[\"generateContent\",\"streamGenerateContent\",\"countTokens\"]},"+
			"{\"name\":\"models/gemini-2.5-pro\",\"displayName\":\"gemini-2.5-pro\","+
			"\"supportedGenerationMethods\":[\"generateContent\",\"streamGenerateContent\",\"countTokens\"]}]}\n",
		rec.Body.String(), "google wire：models[] + name 带 models/ 前缀 + 三条方法（含 S2 的 countTokens）")
	require.Zero(t, up.callCount(), "发现面零上游调用")
	require.Zero(t, p.rec.Pending(), "发现面零 usage 行")

	// A8 的集合断言（不依赖上面的字面量）：两端的模型 id 集合逐项相同。
	got := map[string]bool{}
	for _, name := range gjson.Get(rec.Body.String(), "models.#.displayName").Array() {
		got[name.String()] = true
	}
	want := map[string]bool{}
	rec2 := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec2, geminiModelsRequest(t, "/v1/models", "bearer"))
	for _, id := range gjson.Get(rec2.Body.String(), "data.#.id").Array() {
		want[id.String()] = true
	}
	require.Equal(t, want, got, "/v1beta/models 与 /v1/models 必须是同一集合")

	// 落库面真的是空的（B-M3）：`store` 是**真实注入**的 LogInserter，flush 之后
	// 仍为空才叫"零 usage 行"；上面的 `Pending()` 只证明队列里没有待落行
	// （队列与 store 是两个面）。
	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Empty(t, store.logs, "两个发现端点都不写 usage_logs")
}

// TestGeminiModelsListEmptyGroup 空组（模板未声明 Models）⇒ 200 + **空数组**
// （不是 404、不是 null——google 的 ListModelsResponse.models 为空即合法）。
func TestGeminiModelsListEmptyGroup(t *testing.T) {
	up := &modelsUpstream{}
	srv := up.srv(t)
	defer srv.Close()
	p := geminiNativeProxy(t, srv.URL, nil) // 模板无 Models ⇒ 快照只有空 model 回退桶

	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiModelsRequest(t, "/v1beta/models", "goog"))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.JSONEq(t, `{"models":[]}`, rec.Body.String(), "空组是空数组，不是 null")
	require.Zero(t, up.callCount())
}

// TestGeminiModelGet A9（命中）：单对象（**不**包 `models` 键）、name 带前缀、
// methods 三条、零上游。
func TestGeminiModelGet(t *testing.T) {
	up := &modelsUpstream{}
	srv := up.srv(t)
	defer srv.Close()
	p := geminiModelsProxy(t, srv.URL)

	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiModelsRequest(t, "/v1beta/models/gemini-2.5-pro", "goog"))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t,
		"{\"name\":\"models/gemini-2.5-pro\",\"displayName\":\"gemini-2.5-pro\","+
			"\"supportedGenerationMethods\":[\"generateContent\",\"streamGenerateContent\",\"countTokens\"]}\n",
		rec.Body.String(), "models.get 返回 Model 单对象（不是 ListModelsResponse）")
	require.False(t, gjson.Get(rec.Body.String(), "models").Exists(), "单查不得包一层 models")
	require.Zero(t, up.callCount())
}

// TestGeminiModelGetMiss A9（未命中 + 双段形态）：未命中 ⇒ 404 google 信封；
// `models/models/<id>` 双段形态 ⇒ 404（本仓不注册 4 段路径——google 的
// `/v1beta/{name=models/x}` 在这里等价于单段 id，另开一条入口只会产生歧义）。
func TestGeminiModelGetMiss(t *testing.T) {
	up := &modelsUpstream{}
	srv := up.srv(t)
	defer srv.Close()
	p := geminiModelsProxy(t, srv.URL)

	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiModelsRequest(t, "/v1beta/models/gpt-4o", "goog"))
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	require.JSONEq(t,
		`{"error":{"code":404,"message":"model not found","status":"NOT_FOUND"}}`,
		rec.Body.String(), "未命中是 google 信封（不是 OpenAI 信封）")

	// 双段（带 `models/` 前缀的路径形态）：路由层 404，不进 handler。
	rec = httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiModelsRequest(t, "/v1beta/models/models/gemini-2.5-pro", "goog"))
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	require.NotContains(t, rec.Body.String(), "gemini-2.5-pro", "双段形态不得被当作合法 id 命中")
	require.Zero(t, up.callCount(), "404 零上游")
}

// TestGeminiModelsGroupGone 组不存在/快照未加载（鉴权已过但组失效）⇒ 404 google
// 信封（对齐 `/v1/models` 的 errGroupNotFound 语义），不是空列表。
func TestGeminiModelsGroupGone(t *testing.T) {
	up := &modelsUpstream{}
	srv := up.srv(t)
	defer srv.Close()
	p := geminiModelsProxy(t, srv.URL)

	key := activeKey(1, 1, 99) // 组 99 不在快照里
	p.auth = NewAuth(noopKeyLoader{keys: map[string]domain.KeyMeta{"ck-1": key}}, noopUserLoader{}, nil, nil, true)
	require.NoError(t, p.auth.Reload(context.Background()))

	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiModelsRequest(t, "/v1beta/models", "goog"))
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	require.Equal(t, 404, int(gjson.Get(rec.Body.String(), "error.code").Int()))
	require.Equal(t, "NOT_FOUND", gjson.Get(rec.Body.String(), "error.status").String())
	require.Zero(t, up.callCount())
}

// TestGeminiModelsAuthSurfaces A10（两个发现端点）：`x-goog-api-key` 与 `?key=` 都
// 可用；都缺失 ⇒ 401 + google 信封（UNAUTHENTICATED），零上游。
func TestGeminiModelsAuthSurfaces(t *testing.T) {
	up := &modelsUpstream{}
	srv := up.srv(t)
	defer srv.Close()
	p := geminiModelsProxy(t, srv.URL)

	for _, path := range []string{"/v1beta/models", "/v1beta/models/gemini-2.5-pro"} {
		// `?key=`（gemini SDK 的另一种官方写法）。
		rec := httptest.NewRecorder()
		AIRouter(p).ServeHTTP(rec, geminiModelsRequest(t, path, "query"))
		require.Equal(t, http.StatusOK, rec.Code, "%s?key=: %s", path, rec.Body.String())

		// 无凭据 ⇒ 401 google 信封。
		rec = httptest.NewRecorder()
		AIRouter(p).ServeHTTP(rec, geminiModelsRequest(t, path, "none"))
		require.Equal(t, http.StatusUnauthorized, rec.Code, "%s 无凭据: %s", path, rec.Body.String())
		require.Equal(t, 401, int(gjson.Get(rec.Body.String(), "error.code").Int()))
		require.Equal(t, "UNAUTHENTICATED", gjson.Get(rec.Body.String(), "error.status").String())
	}
	require.Zero(t, up.callCount(), "鉴权面零上游调用")
}
