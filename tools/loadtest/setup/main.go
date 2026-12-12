// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// setup 构造多租户压测数据（数据模型 + 计费字段 + intelligent
// routing 新契约）：模板（四格式 × 随机模型池 + loadtest 固定请求模型必含）→
// 公开组 → 账号（分散模板/组/上游，可选采购成本倍率 + 共享缓存域）→ 用户（可选
// 余额/并发区间）→ 逐个登录建 key（可选多 key/并发/额度区间），key 明文写文件
// （loadtest -keys 用）。
// -price-models 给随机 N 个模型 manual 定价（验证计费链路有价）；-billing-enabled
// 一步到位：默认余额区间 + 全部模型池定价；-routing-rules 播种 typed 路由规则
// （窗口 429 → throttle、窗口 5xx → fail_account，fatal 场景演练入口）。
//
//	用法: go run ./tools/loadtest/setup \
//	  -addr http://127.0.0.1:8080 -admin-jwt <platform_admin JWT> \
//	  -upstream http://127.0.0.1:9100 \
//	  -users 5000 -accounts 5000 -groups 20 -keys-out keys.txt \
//	  -cost-multiplier 0.5-4 -cache-domains 64 -routing-rules
//
// 说明：
//   - 模板 base_url = -upstream（裸根约定：不含 /v1，服务端校验会拒绝尾 /v1）；
//     -upstreams 逗号分隔多上游时轮流分配（压测机跑多个 fakeup 实例不同端口）
//   - 组全部 public（key 可选性无限制）；账号 upstream_key 统一 "sk-upstream"
//   - 用户密码统一 "loadtest-pass-1"（bcrypt 校验可验证）
//   - key 并发/额度随机区间内取值，随机值 0 = 该 key 不设限制（"随机挑选填充"）
//   - 账号只走 intelligent-routing 新契约（无 weight/status 旧字段）：成本倍率和
//     缓存域均经 fenced PUT 更新（创建代际恒 1 直接命中）；每第 4 个账号留私有
//     域做对照。
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	addr        = flag.String("addr", "http://127.0.0.1:8080", "gateway base url")
	adminJWT    = flag.String("admin-jwt", "", "raw platform_admin JWT (admin API auth; empty = register bootstrap user on fresh DB)")
	upstream    = flag.String("upstream", "http://127.0.0.1:9100", "fake upstream base url (bare root)")
	upstreams   = flag.String("upstreams", "", "comma-separated upstream base urls, templates round-robin (empty = single -upstream)")
	users       = flag.Int("users", 5000, "number of users")
	accounts    = flag.Int("accounts", 5000, "number of upstream accounts")
	groups      = flag.Int("groups", 20, "number of public groups")
	templates   = flag.Int("templates", 8, "number of templates (random 1-20 models + format required model, formats round-robin)")
	reuseTpls   = flag.String("reuse-template-ids", "", "comma-separated existing template ids; skip creation (multi-run setups on one DB avoid deterministic tpl-name 409)")
	runTag      = flag.String("run-tag", "", "unique suffix for group names + user emails (multi-run setups on one DB)")
	keysPerUser = flag.Int("keys-per-user", 1, "keys per user (each key independent name + random group)")
	keysOut     = flag.String("keys-out", "keys.txt", "output file with one key per line")
	workers     = flag.Int("workers", 64, "parallelism for user/key creation (bcrypt heavy)")
	userBalUsd  = flag.String("user-balance-usd", "0", "user balance USD random interval like 1-100 (0 = don't fill)")
	userMaxCC   = flag.String("user-max-concurrency", "0", "user max_concurrency random interval like 4-16 (0 = don't set)")
	keyMaxCC    = flag.String("key-max-concurrency", "0", "key max_concurrency random interval (0 = don't set)")
	keyQuota    = flag.String("key-quota", "0", "key quota random interval, accumulated billed cost in units (1 USD = 1e9 units); random 0 = that key unlimited")
	priceModels = flag.Int("price-models", 0, "random N models from the pool get manual pricing (0 = none)")
	billingOn   = flag.Bool("billing-enabled", false, "fill user balances (default 10-100 USD) + price the whole model pool (billing loadtest)")
	// intelligent-routing 新契约（无旧 weight/status）：账号采购成本倍率 + 共享
	// 缓存域 + typed 路由规则播种。
	costMult     = flag.String("cost-multiplier", "0", "account upstream procurement cost multiplier random interval like 0.5-4 (1 = x1, cap 10; 0 = leave all at x1); applied via PATCH /accounts/{id}")
	cacheDomains = flag.Int("cache-domains", 0, "spread accounts over N shared cache domains (cache-<i>.loadtest round-robin; every 4th account stays private); 0 = all account-private")
	routingRules = flag.Bool("routing-rules", false, "seed typed routing rules: window-429 account throttle (retry_after) + window-5xx fail_account (fatal drill)")
)

const (
	pass = "loadtest-pass-1"
	user = "user%d@loadtest.test"
)

// modelPool 模板模型池（38 个常见模型名；fakeup 回显不做真实性校验，名字仅用于
// 模板 models 集合与 manual 定价键；不含 "/" 保证 URL 路径段安全）。
var modelPool = []string{
	"gpt-4o", "gpt-4o-mini", "gpt-4.1", "gpt-4.1-mini", "gpt-4.1-nano",
	"gpt-4-turbo", "gpt-3.5-turbo", "gpt-image-1", "gpt-5", "gpt-5-mini", "gpt-5.6-sol",
	"o1", "o1-mini", "o3", "o3-mini",
	"claude-3-5-sonnet-20241022", "claude-3-5-haiku-20241022",
	"claude-3-opus-20240229", "claude-3-7-sonnet-20250219",
	"claude-opus-4-1", "claude-sonnet-4-5", "claude-haiku-4-5",
	"claude-opus-4-6", "claude-sonnet-4-6", "claude-opus-4-7",
	"gemini-1.5-pro", "gemini-1.5-flash", "gemini-1.5-flash-8b",
	"gemini-2.0-flash", "gemini-2.0-pro", "gemini-2.5-pro", "gemini-2.5-flash",
	"llama-3.3-70b-instruct", "llama-3.1-8b-instruct", "llama-3.1-405b-instruct",
	"deepseek-chat", "deepseek-reasoner", "qwen-max", "qwen-plus",
	"mistral-large-latest", "mistral-medium", "mixtral-8x7b-instruct",
}

// tplFormats 模板格式轮流序：默认 8 个模板 = 每格式 ×2（-b 后缀配对）。
var tplFormats = []string{"openai-chat", "openai-responses", "anthropic", "openai-images"}

// tplRequiredModel 每格式 tools/loadtest 固定的请求模型（newLoadtestRequest）。
// 模板 models 必须包含它——否则固定模型压测只有随机命中该模型的少数账号可选。
var tplRequiredModel = map[string]string{
	"openai-chat":      "gpt-4o",
	"openai-responses": "gpt-4o",
	"anthropic":        "claude-3-5-sonnet-20241022",
	"openai-images":    "gpt-image-1",
}

// 响应解析用最小结构（JSON 字段名 = Go 字段名 / openapi tag，见 api.gen.go）。
type tpl struct{ ID int64 }
type grp struct{ ID int64 }
type acc struct {
	ID int64
	// 创建代际恒 1（ent default）；fenced 写端点 expected_revision 直接用。
	LifecycleRevision int64
}
type usr struct{ ID int64 }
type loginResp struct {
	Token string `json:"token"`
}
type keyResp struct {
	Key string `json:"key"`
}

func main() {
	flag.Parse()
	// -billing-enabled：默认余额区间 + 全部模型池定价——用户有钱 + 模型有价是
	// 计费压测前提（缺价 402 全拒/免费用户是事故，不是被测行为）；显式传参覆盖。
	if *billingOn {
		if *userBalUsd == "0" {
			*userBalUsd = "10-100"
		}
		if *priceModels == 0 {
			*priceModels = len(modelPool)
		}
	}
	if *priceModels > len(modelPool) {
		fmt.Fprintf(os.Stderr, "-price-models %d > pool size %d\n", *priceModels, len(modelPool))
		os.Exit(2)
	}
	hc := &http.Client{Timeout: 30 * time.Second}
	// callNoExit 发请求：auth = 完整 "Authorization" 头值（"" = 不带头；登录公开）。
	// 非 200 返回 error（不退出）——调用方决定重试/上报；out 解析成功才返回 nil。
	callNoExit := func(method, path, auth string, body any, out any) error {
		var rd io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		}
		req, err := http.NewRequest(method, *addr+path, rd)
		if err != nil {
			return err
		}
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := hc.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("%s %s → %d: %s", method, path, resp.StatusCode, b)
		}
		if out != nil {
			return json.Unmarshal(b, out)
		}
		return nil
	}
	// call 发请求：失败即退出（既有调用点语义不变）。
	call := func(method, path, auth string, body any, out any) {
		if err := callNoExit(method, path, auth, body, out); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	admin := func(method, path string, body any, out any) {
		call(method, path, "Bearer "+*adminJWT, body, out)
	}
	// 无 -admin-jwt：注册 bootstrap 用户（fresh DB 首个注册即 platform_admin）→ 取 JWT。
	// 已 bootstrap 的库：该邮箱已存在（409）→ 探测 /api/admin/settings 确认；失败即退出。
	if *adminJWT == "" {
		const bootEmail = "loadtest-bootstrap@loadtest.test"
		var reg loginResp
		if err := callNoExit(http.MethodPost, "/api/user/auth/register", "",
			map[string]any{"email": bootEmail, "password": "loadtest-pass-1"}, &reg); err != nil || reg.Token == "" {
			// 注册失败（多半 409 已存在）：尝试登录现有 bootstrap 账号。
			var login loginResp
			if lerr := callNoExit(http.MethodPost, "/api/user/auth/login", "",
				map[string]any{"email": bootEmail, "password": "loadtest-pass-1"}, &login); lerr != nil || login.Token == "" {
				fmt.Fprintf(os.Stderr, "-admin-jwt 缺失且 bootstrap 失败: register=%v login=%v\n", err, lerr)
				os.Exit(2)
			}
			reg = login
		}
		*adminJWT = reg.Token
	}
	rng := rand.New(rand.NewPCG(uint64(time.Now().UnixNano()), 1))

	// 1) 模板（-templates 个；四格式轮流 ×2 配对，随机 1-20 模型 + 格式必含模型；多上游轮流 base_url）
	upURLs := []string{*upstream}
	if *upstreams != "" {
		upURLs = strings.Split(*upstreams, ",")
		for i := range upURLs {
			upURLs[i] = strings.TrimSpace(upURLs[i])
			if upURLs[i] == "" {
				fmt.Fprintln(os.Stderr, "-upstreams: empty entry")
				os.Exit(2)
			}
		}
	}
	tplStart := time.Now()
	var tplIDs []int64
	if *reuseTpls != "" {
		// 复用既有模板：模板名按格式确定性生成，同库多次 setup 二次创建必撞 409
		for s := range strings.SplitSeq(*reuseTpls, ",") {
			id, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
			if err != nil {
				fmt.Fprintf(os.Stderr, "-reuse-template-ids: bad id %q\n", s)
				os.Exit(2)
			}
			tplIDs = append(tplIDs, id)
		}
		fmt.Printf("templates: reuse %v (%s)\n", tplIDs, time.Since(tplStart).Round(time.Millisecond))
	} else {
		tplIDs = make([]int64, 0, *templates)
		for i := 0; i < *templates; i++ {
			f := tplFormats[(i/2)%len(tplFormats)]
			// 名字仅 8 个唯一（4 格式 ×2），-templates > 8 会撞唯一键 409；
			// 从第 7 个起追加序号保证唯一（名字仅装饰，压测用 ID 引用）。
			name := fmt.Sprintf("tpl-%s", f)
			if i%2 == 1 {
				name += "-b"
			}
			if i >= len(tplFormats)*2 {
				name += fmt.Sprintf("-%d", i)
			}
			var out tpl
			admin(http.MethodPost, "/api/admin/templates", map[string]any{
				"name": name, "base_url": upURLs[i%len(upURLs)],
				"supported_formats": []string{f}, "models": modelsForFormat(rng, f),
			}, &out)
			tplIDs = append(tplIDs, out.ID)
		}
	}
	fmt.Printf("templates: %d %v (%s)\n", len(tplIDs), tplIDs, time.Since(tplStart).Round(time.Millisecond))

	// 2) 公开组 ×N
	gStart := time.Now()
	groupIDs := make([]int64, 0, *groups)
	for i := 0; i < *groups; i++ {
		var out grp
		admin(http.MethodPost, "/api/admin/groups", map[string]any{
			"name": fmt.Sprintf("pool-%d%s", i, *runTag), "visibility": "public",
		}, &out)
		groupIDs = append(groupIDs, out.ID)
	}
	fmt.Printf("groups: %d (%s)\n", len(groupIDs), time.Since(gStart).Round(time.Millisecond))

	// 3) 账号 ×N：模板/组随机分配（必须解耦——若模板与组同用 i%N，组 g 只会
	// 绑到单个模板，三格式请求在非对应组 404 "no account supports this
	// request format"；随机化后每组含全格式模板账号，且每模板都分布到多组）。
	// intelligent-routing 新契约：无 weight/status 旧字段；-cache-domains 与
	// -cost-multiplier 都在创建后经账号配置唯一写面（PATCH /accounts/{id}）
	// 一次原子落地（每第 4 个账号留私有域作对照）。
	aStart := time.Now()
	costMin, costMax := parseFloatRange(*costMult)
	if *cacheDomains < 0 {
		fmt.Fprintln(os.Stderr, "-cache-domains must be >= 0")
		os.Exit(2)
	}
	for i := 0; i < *accounts; i++ {
		body := map[string]any{
			"name":         fmt.Sprintf("acc-%d", i),
			"template_id":  tplIDs[rng.IntN(len(tplIDs))],
			"upstream_key": "sk-upstream",
			"group_ids":    []int64{groupIDs[rng.IntN(len(groupIDs))]},
			// max_concurrency 显式 100000：service 校验把 0 兜底为 8，
			// 8 槽 × 1666 chat 账号 = 13k 槽 < 30k 并发 → 大量 429 选号失败
			// （压测目标 = 网关热路径，账号槽不设限，与 §7 SQL 直插同语义）
			"max_concurrency": 100000,
		}
		var out acc
		admin(http.MethodPost, "/api/admin/accounts", body, &out)
		// 缓存域与采购倍率都并入账号配置唯一写面：一次 PATCH 原子落地
		// （新写面没有独立的 cache-domain / cost-multiplier 端点）。
		patch := map[string]any{}
		if cacheDomain, ok := cacheDomainForAccount(i, *cacheDomains); ok {
			patch["cache_domain"] = cacheDomain
		}
		if costMax > 0 {
			m := costMin
			if costMax > costMin {
				m = costMin + rng.Float64()*(costMax-costMin)
			}
			patch["upstream_cost_multiplier"] = m
		}
		if len(patch) > 0 {
			var updated acc
			admin(http.MethodPatch, fmt.Sprintf("/api/admin/accounts/%d", out.ID), patch, &updated)
			out.LifecycleRevision = updated.LifecycleRevision
		}
	}
	fmt.Printf("accounts: %d cost=%s cache-domains=%d (%s)\n", *accounts, *costMult, *cacheDomains, time.Since(aStart).Round(time.Millisecond))

	// 3b) typed 路由规则（可选）：窗口 429 → account throttle（retry_after 优先
	// 上游 Reset）；窗口 5xx → fail_account 终态判死（fatal 场景演练）。规则
	// name 唯一约束，-run-tag 二次运行不撞。
	if *routingRules {
		rStart := time.Now()
		admin(http.MethodPost, "/api/admin/rules", map[string]any{
			"name": "lt-throttle-429" + *runTag, "priority": 100, "enabled": true,
			"when": map[string]any{"kind": "429", "count_429_ge": 20, "window_seconds": 60},
			"then": map[string]any{"throttle": map[string]any{"scope": "account", "mode": "retry_after", "use_reset": true}},
		}, nil)
		admin(http.MethodPost, "/api/admin/rules", map[string]any{
			"name": "lt-fail-5xx" + *runTag, "priority": 101, "enabled": true,
			"when": map[string]any{"kind": "5xx", "count_failure_ge": 50, "window_seconds": 60},
			"then": map[string]any{"fail_account": true},
		}, nil)
		fmt.Printf("routing rules: throttle-429 + fail-account-5xx (%s)\n", time.Since(rStart).Round(time.Millisecond))
	}

	// 4) manual 定价（可选）：模型池随机 N 个（billing-enabled = 全部）——
	// 基础价 + 随机 1-2 个矩阵字段（priority/fast 等），保证计费链路有价。
	pStart := time.Now()
	for _, model := range pickModels(rng, *priceModels) {
		admin(http.MethodPut, "/api/admin/prices/entry?model="+url.QueryEscape(model), pricingBodyForModel(rng, model), nil)
	}
	fmt.Printf("pricing: %d models (%s)\n", *priceModels, time.Since(pStart).Round(time.Millisecond))

	// 5) 用户 ×N（可选余额/并发区间）+ 6) 逐个登录建 key（可选多 key/并发/
	// 额度；bcrypt 重，并行 worker）
	keysFile, err := os.Create(*keysOut)
	must(err)
	defer keysFile.Close()
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, *workers)
	var created int64
	uStart := time.Now()
	for i := 0; i < *users; i++ {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, rng *rand.Rand) {
			defer wg.Done()
			defer func() { <-sem }()
			email := fmt.Sprintf(user, i)
			if *runTag != "" {
				// 多次 setup 同库：邮箱确定性生成 → 二次运行撞唯一键；tag 后缀隔离
				email = strings.TrimSuffix(email, "@loadtest.test") + *runTag + "@loadtest.test"
			}
			userBody := map[string]any{"email": email, "password": pass}
			if bal, ok := randUSD(rng, *userBalUsd); ok {
				userBody["balance"] = bal
			}
			if v, ok := randIntRange(rng, *userMaxCC); ok {
				userBody["max_concurrency"] = v
			}
			var u usr
			admin(http.MethodPost, "/api/admin/users", userBody, &u)
			var lr loginResp
			call(http.MethodPost, "/api/user/auth/login", "", map[string]any{
				"email": email, "password": pass,
			}, &lr)
			for k := 0; k < *keysPerUser; k++ {
				keyBody := map[string]any{
					"name":     fmt.Sprintf("load-%d-%d", i, k),
					"group_id": groupIDs[rng.IntN(len(groupIDs))], // 随机分配组
				}
				if v, ok := randIntRange(rng, *keyMaxCC); ok {
					keyBody["max_concurrency"] = v
				}
				if v, ok := randIntRange(rng, *keyQuota); ok {
					keyBody["quota"] = v
				}
				var kr keyResp
				// 新建用户快照 NOTIFY 传播窗口：admin 建用户后立即 keys 可能撞
				// 401（网关内存快照未刷新——RequireJWT 用户状态 fail-closed）。
				// 重试至多 3 次（间隔 300ms），窗口 ~1s 内必过；压测 fill 场景
				// 用户是预热建的（慢于快照周期），重试仅覆盖 setup 冷启动。
				keysCall := func() error {
					var e error
					for attempt := range 3 {
						if attempt > 0 {
							time.Sleep(300 * time.Millisecond)
						}
						if e = callNoExit(http.MethodPost, "/api/user/keys", "Bearer "+lr.Token, keyBody, &kr); e == nil {
							return nil
						}
					}
					return e
				}
				if err := keysCall(); err != nil {
					fmt.Fprintf(os.Stderr, "keys create failed after retries: %v\n", err)
					os.Exit(1)
				}
				mu.Lock()
				fmt.Fprintln(keysFile, kr.Key)
				created++
				if created%1000 == 0 {
					fmt.Printf("keys: %d\n", created)
				}
				mu.Unlock()
			}
		}(i, rand.New(rand.NewPCG(uint64(time.Now().UnixNano()), uint64(i+1))))
	}
	wg.Wait()
	fmt.Printf("users: %d (%s)\n", *users, time.Since(uStart).Round(time.Millisecond))
	fmt.Printf("done: users=%d keys=%d → %s\n", *users, created, *keysOut)
}

// pickModels 池内随机 N 个互不重复的模型（Perm 洗牌取前 N）。
func pickModels(rng *rand.Rand, n int) []string {
	out := make([]string, n)
	perm := rng.Perm(len(modelPool))
	for i := range n {
		out[i] = modelPool[perm[i]]
	}
	return out
}

// randomModels 每模板随机 1-20 个互不重复模型（fakeup 回显不校验模型真实性）。
func randomModels(rng *rand.Rand) []string {
	return pickModels(rng, 1+rng.IntN(20))
}

func cacheDomainForAccount(index, domains int) (string, bool) {
	if domains <= 0 || index%4 == 0 {
		return "", false
	}
	return fmt.Sprintf("cache-%03d.loadtest", index%domains), true
}

// modelsForFormat 模板模型集 = randomModels 随机覆盖 + 该格式 loadtest 固定请求
// 模型必含（随机集已含则不重复追加）。
func modelsForFormat(rng *rand.Rand, format string) []string {
	models := randomModels(rng)
	if req, ok := tplRequiredModel[format]; ok && !slices.Contains(models, req) {
		models = append(models, req)
	}
	return models
}

// randomPricingBody token 档基础价（input_per_m/output_per_m，USD/1M tokens——
// API 契约 float 直发，handler USDToUnits 落库单位）+ 随机 1-2 个可选
// 缓存字段（cache_read/cache_write，真实模型常见有价）。注意：主价单位 USD
// 非单位——旧 int 50000-500000 会被当 $50k-500k/1M，×1e9（USDToUnits）落库后单请求扣
// 巨款余额秒光（402），压测数据全废。
func randomPricingBody(rng *rand.Rand) map[string]any {
	prompt := 0.5 + rng.Float64()*4.5 // 0.5-5 USD/1M tokens
	completion := prompt * 4
	body := map[string]any{
		"mode":         "token",
		"input_per_m":  prompt,
		"output_per_m": completion,
	}
	extras := []func(){
		func() { body["cache_read_per_m"] = prompt / 10 },
		func() { body["cache_write_per_m"] = prompt / 4 },
		// 1h 缓存写价（spec 2026-12-01-cache-ttl-billing）：真实模型常见 1h = 2×基础
		// 输入价；随机 1-2 个可选缓存字段里可能带上它，压测路径覆盖新列。
		func() { body["cache_write_1h_per_m"] = prompt * 2 },
	}
	for _, idx := range rng.Perm(len(extras))[:1+rng.IntN(2)] {
		extras[idx]()
	}
	return body
}

func pricingBodyForModel(rng *rand.Rand, model string) map[string]any {
	if model == "gpt-image-1" {
		return map[string]any{
			"mode":            "image",
			"price_per_image": 0.01 + rng.Float64()*0.04,
		}
	}
	return randomPricingBody(rng)
}

// parseRange 解析 "min-max" / 单值 "v" → (min, max)；""/"0" = 不设置，
// 负数或 min > max → 启动即退出。
func parseRange(s string) (min, max int64, ok bool) {
	s = strings.TrimSpace(s)
	if s == "" || s == "0" {
		return 0, 0, false
	}
	parts := strings.SplitN(s, "-", 2)
	parse := func(t string) int64 {
		v, err := strconv.ParseInt(strings.TrimSpace(t), 10, 64)
		must(err)
		return v
	}
	min = parse(parts[0])
	max = min
	if len(parts) == 2 {
		max = parse(parts[1])
	}
	if min < 0 || max < min {
		fmt.Fprintf(os.Stderr, "invalid range %q: want min-max with 0 <= min <= max\n", s)
		os.Exit(2)
	}
	return min, max, true
}

// parseFloatRange 解析浮点区间 "min-max" / 单值 "v" → (min, max)；""/"0" =
// 不设置 (0,0)。负数、min > max 或超 API 上限 10 → 启动即退出（fenced 写端点
// 越界只会 400，压测数据全废——提前拦）。
func parseFloatRange(s string) (min, max float64) {
	s = strings.TrimSpace(s)
	if s == "" || s == "0" {
		return 0, 0
	}
	parts := strings.SplitN(s, "-", 2)
	parse := func(t string) float64 {
		v, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
		must(err)
		return v
	}
	min = parse(parts[0])
	max = min
	if len(parts) == 2 {
		max = parse(parts[1])
	}
	if min < 0 || max < min || max > 10 {
		fmt.Fprintf(os.Stderr, "invalid cost-multiplier range %q: want 0 <= min <= max <= 10\n", s)
		os.Exit(2)
	}
	return min, max
}

// randIntRange 解析区间并返回 [min,max] 内随机整数；""/"0" = 不设置。
// 随机值恰为 0 → 不设置（下限 0 的区间 = "随机挑选实体填充"语义）。
func randIntRange(rng *rand.Rand, s string) (int64, bool) {
	min, max, ok := parseRange(s)
	if !ok || max == 0 {
		return 0, false
	}
	v := min
	if max > min {
		v = min + rng.Int64N(max-min+1)
	}
	if v == 0 {
		return 0, false
	}
	return v, true
}

// randUSD 同 randIntRange，返回 2 位小数 USD（int 区间 ×100 后 /100，
// 如 "1-100" → $1.00-$100.00，单位换算无精度损失）。
func randUSD(rng *rand.Rand, s string) (float64, bool) {
	min, max, ok := parseRange(s)
	if !ok || max == 0 {
		return 0, false
	}
	v := min*100 + rng.Int64N((max-min)*100+1)
	return float64(v) / 100, true
}

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "setup:", err)
		os.Exit(1)
	}
}
