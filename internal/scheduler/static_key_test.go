// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package scheduler

import (
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
)

// flattenKeyFields 把键 struct 的字段展平为叶子字段：内嵌 struct
// （planKey/payloadKey）下钻，对叶子字段施加原判据。内嵌是值语义组合——
// staticKey 由两枚子键拼成，判据作用在叶子上才有意义。
func flattenKeyFields(t reflect.Type) []reflect.StructField {
	var out []reflect.StructField
	var walk func(rt reflect.Type)
	walk = func(rt reflect.Type) {
		for fl := range rt.Fields() {
			if fl.Anonymous && fl.Type.Kind() == reflect.Struct {
				walk(fl.Type)
				continue
			}
			out = append(out, fl)
		}
	}
	walk(t)
	return out
}

// flattenKeyFieldNames 返回展平后的叶子字段名（顺序即声明序）。
func flattenKeyFieldNames(t reflect.Type) []string {
	fields := flattenKeyFields(t)
	names := make([]string, 0, len(fields))
	for _, fl := range fields {
		names = append(names, fl.Name)
	}
	return names
}

// TestStaticKeyHasNoPointerSliceOrMapFields 是 spec §5.5b「结构保证」的守卫：
// staticKey 的每个叶子字段必须是**值类型**（内嵌的 planKey/
// payloadKey 下钻后判定）。
//
// 为什么这是承重断言而不是风格洁癖：含指针的 struct 依然「可比较」，`==` 也
// 依然合法，但它对指针只比**地址**。键是每次重载重建的——buildSnapshots 每轮
// 都 new 一个 snapshotStatic，其 acc.Ext 与 tpl 指向本轮新建对象。只要键里混进
// 一个这样的指针，键就在两次「事实完全相同」的重载之间**恒不等**，复用分支
// 永不命中，键退化为惰性装饰——正是本 spec 要消灭的那个缺陷（scheduler.go:431
// 的旧手写链即因 oldAv.tpl == av.tpl / oldAv.acc.Ext == av.Ext 两处指针比较而
// 恒假）。Slice/Map 更直接：它们根本不可比较，一旦进键 struct 就失去 `==`。
//
// 因此：[32]byte（reflect.Array，值语义）是唯一允许的复合事实载体。
func TestStaticKeyHasNoPointerSliceOrMapFields(t *testing.T) {
	kt := reflect.TypeFor[staticKey]()
	require.Greater(t, len(flattenKeyFields(kt)), 0, "staticKey must not be empty")

	names := flattenKeyFieldNames(kt)
	for _, fl := range flattenKeyFields(kt) {
		switch fl.Type.Kind() {
		case reflect.Int, reflect.Int64, reflect.Int32, reflect.Uint8,
			reflect.String, reflect.Bool, reflect.Array:
			// 值语义，可比较。
		case reflect.Pointer, reflect.Slice, reflect.Map, reflect.Func, reflect.Chan:
			t.Fatalf("staticKey.%s has non-value kind %s: the key must stay comparable by == over VALUES; "+
				"a pointer here compares addresses (rebuilt every reload => key never equal), and slice/map/func "+
				"are not comparable at all, which would make the struct uncompilable or the reuse branch inert", fl.Name, fl.Type.Kind())
		default:
			t.Fatalf("staticKey.%s has unclassified kind %s; classify it explicitly (value semantics required)", fl.Name, fl.Type.Kind())
		}
	}
	// 声明集 tripwire：planKey / payloadKey 的字段集各恰等于显式声明的包级常量
	// 列表，staticKey 展平后 = 二者之并（无遗漏、无重复）。"字段集"与"归属"钉在
	// 同一处：字段挪错组、增删字段，都必须有意为之。
	var (
		// 22 项 = 26 − 5（codexAccountID / codexInstallation / codexEmail /
		// bpsProfileDigest / credentialPairDigest）+ 1（factsDigest）。U40 之后
		// **没有**按 provider 命名的字段：加 provider 只改 ProviderFacts 的槽位与
		// 编码段（static_facts.go），这张表不动。
		declaredPlanKeyFields = []string{
			// 本表是**语义**表：它是"哪些事实使计划不同"，不是内存摆放。
			// 三枚决策布尔（enabled / routable / stripImageTools）打包成一个
			// 一字节的位集合，故只占一项——占用是类型的事，见 planKeyFlags。
			"accountID", "name", "templateID", "baseURL",
			"maxConcurrency", "cacheDomain", "upstreamCostMultiplierBp",
			// K 与 E 相邻：两枚都是判决环境的代际，且都必须进键。E 的理由见
			// static_key.go 的字段注释（不进键 ⇒ 只改 E 的重载复用旧叶 ⇒ 快照
			// 生产陈旧判决）与 static_read_closure_test.go 的读点登记。
			"identityRevision", "failureEpoch",
			"supplierUserID", "proxyDigest",
			// flags 承载账号侧两枚布尔（enabled / routable）与模板侧那一枚
			// （stripImageTools）的位。分组按**语义**排，摆在哪里不影响占用。
			"flags",
			"credentialType", "modelsDigest", "formatModelsKey",
			"supportedFormats", "modelMappingKey",
			"upstreamPathsKey", // custom 路径进 planKey：改路径必须换新计划
			// codex responses 出站传输进 planKey：改模板开关必须换新叶子，否则
			// 复用分支让 reserveOnView 读到旧 tpl，开关永远不生效（spec §5）。
			"codexResponsesTransport",
			"groupIDsDigest",
			// factsDigest 声明在**末尾**：比较顺序优化（32 字节数组是这里最贵的
			// 单字段比较，放末位让"其它维不同"的分支永不付这笔钱），不是归属变更。
			// 它承载 provider 身份事实 + 凭据原文（static_facts.go 的六段编码）。
			"factsDigest",
		}
		// 1 项 = 3 枚明文字段（codexOAuthToken / codexOAuthRefresh /
		// codexOAuthExpires）折叠而成的一枚 32 字节摘要（P3a）。形状另有两条断言：
		// payload_key_test.go 的 H6（恰好 1 字段、类型 [32]byte）与 payload 读者
		// 集合（static_read_closure_test.go 的 payloadProjectionFuncs 双向相等）。
		declaredPayloadKeyFields = []string{"payloadDigest"}
	)

	require.Equal(t, append(append([]string{}, declaredPlanKeyFields...), declaredPayloadKeyFields...), names, "staticKey field set changed: this assertion is the review tripwire for the §5.5b field list; "+
		"update it deliberately together with spec §5.5/§5.5b, not incidentally")
	// 归属 tripwire：同一处同时钉住"字段集"与"字段归属"——载荷摘要必须在
	// payloadKey，其余必须在 planKey。字段挪错组即改判据语义。
	require.Equal(t, declaredPlanKeyFields, flattenKeyFieldNames(reflect.TypeFor[planKey]()), "planKey must carry exactly the decision inputs")
	require.Equal(t, declaredPayloadKeyFields, flattenKeyFieldNames(reflect.TypeFor[payloadKey]()), "payloadKey must carry exactly the folded OAuth credential digest (P3a)")
}

// TestStaticKeyCoversEveryDeclaredAccountField 是字段声明表与静态键之间的机械
// 断言：声明表（domain.AccountFieldSpecs，唯一事实来源）的每一行都必须在静态键
// 里有承载字段。声明表就是"账号侧静态快照消费 = 是"的清单；漏一行即意味着该字段
// 改了而键仍判等 ⇒ 叶子被复用 ⇒ 叶子上的消费点读到陈旧值。
//
// 键侧另有 identity_revision（K）：它是生成只读字段、不在可写声明表内，故单独
// 断言，不由下面的映射覆盖。
func TestStaticKeyCoversEveryDeclaredAccountField(t *testing.T) {
	// 声明字段 → 静态键里承载它的字段名（值语义载体；集合类以规范序摘要承载）。
	//
	// proxy_id 的承载字段是 proxyDigest：单纯依赖「身份类 ⇒ 必推 K」不够——K 只
	// 证明「变过」，而计划需要「现在走哪条线」这一事实本身（egress 规格摘要）。
	// 摘要与 K 冗余是**有意**的：任一失效路径单独失守都不会让旧计划继续打旧出口。
	//
	// upstream_key 的承载字段是 factsDigest：它只以「凭据原文」的身份进键
	// （上游键轮转 ⇒ 换计划）。U39 把上游键与 pat 原文折叠成一枚摘要，U40 再把那枚
	// 摘要并入 factsDigest，故声明行落到同一枚字段上。
	carrier := map[domain.AccountField]string{
		domain.FieldName:           "name",
		domain.FieldTemplateID:     "templateID",
		domain.FieldBaseURL:        "baseURL",
		domain.FieldUpstreamKey:    "factsDigest",
		domain.FieldMaxConcurrency: "maxConcurrency",
		domain.FieldGroupIDs:       "groupIDsDigest",
		// enabled 的承载者是 planKey.flags 里的一位（planKeyFlags）。三枚布尔共用
		// 一字节，故"承载字段名"指向那个位集合，而不是某个 bool 字段。
		domain.FieldEnabled:                "flags",
		domain.FieldCacheDomain:            "cacheDomain",
		domain.FieldUpstreamCostMultiplier: "upstreamCostMultiplierBp",
		domain.FieldSupplierUserID:         "supplierUserID",
		domain.FieldProxyID:                "proxyDigest",
	}
	kt := reflect.TypeFor[staticKey]()
	keyFields := make(map[string]bool)
	for _, name := range flattenKeyFieldNames(kt) {
		keyFields[name] = true
	}

	declared := domain.AccountFieldSpecs()
	require.Len(t, carrier, len(declared), "every declared field needs a key carrier")
	for _, spec := range declared {
		name, ok := carrier[spec.Field]
		require.True(t, ok, "declared field %q has no staticKey carrier", spec.Name)
		require.True(t, keyFields[name], "declared field %q maps to missing staticKey.%s", spec.Name, name)
	}
	require.True(t, keyFields["identityRevision"], "K must be in the static key: a reused leaf carrying a stale K would make in-flight fences compare against an outdated generation")
}

// TestStaticKeyIsComparable 用一次真实 `==` 证明该类型确实可用作比较算子
// （编译期即可比较；这里同时证明零值键的自反性）。
func TestStaticKeyIsComparable(t *testing.T) {
	var a, b staticKey
	require.True(t, a == b, "two zero keys must be equal")
	b.accountID = 1
	require.False(t, a == b, "differing accountID must make keys unequal")
}

// TestStaticKeyGuardDetectsPointerField 是守卫的**反向证明**（required demo i）：
// 把指针加进一个镜像 struct，守卫必须 FAIL。这条测试存在的意义是证明上面那个
// reflect 守卫真的能抓住缺陷，而不是恒真通过。
func TestStaticKeyGuardDetectsPointerField(t *testing.T) {
	// 与 staticKey 同构，但把一个值字段替换成指针——即守卫要拦的形态。
	type poisoned struct {
		accountID int64
		tpl       *domain.Template // ← 每次重载新建 => 地址恒不等
	}
	pt := reflect.TypeFor[poisoned]()
	var found bool
	for field := range pt.Fields() {
		if field.Type.Kind() == reflect.Pointer {
			found = true
		}
	}
	require.True(t, found, "the poisoned mirror must actually contain a pointer field, else this reverse-proof is vacuous")

	// 真正跑守卫逻辑（与 TestStaticKeyHasNoPointerSliceOrMapFields 同一判定，
	// 含内嵌展平）：若守卫对 poisoned 通过，说明守卫无效。
	guardPasses := func(tp reflect.Type) bool {
		for _, fl := range flattenKeyFields(tp) {
			switch fl.Type.Kind() {
			case reflect.Int, reflect.Int64, reflect.Int32, reflect.Uint8,
				reflect.String, reflect.Bool, reflect.Array:
			case reflect.Pointer, reflect.Slice, reflect.Map, reflect.Func, reflect.Chan:
				return false
			default:
				return false
			}
		}
		return true
	}
	require.False(t, guardPasses(pt), "guard must REJECT a struct carrying a pointer field")
	require.True(t, guardPasses(reflect.TypeFor[staticKey]()), "guard must ACCEPT the real staticKey")

	// 内嵌下钻的反向证明：指针藏在内嵌 struct 里时，展平后的守卫同样必须拦。
	// 若展平只是跳过内嵌结构而不下钻，这条即为空洞通过。
	type embeddedPoison struct {
		accountID int64
		tpl       *domain.Template
	}
	type outerPoison struct {
		embeddedPoison
		name string
	}
	require.False(t, guardPasses(reflect.TypeFor[outerPoison]()), "guard must REJECT a struct with a pointer field hidden inside an embedded struct")
}

// TestPlanKeyFlagsOpsAreSemanticNotPositional 是 N2 的核心断言：打包成位集合之后，
// 三枚布尔的**语义**（谁置位 ⇒ 键不等）与它们**摆在哪里**彻底无关。
//
// 为什么这条必须有：改前「三枚 bool 必须相邻」是编译器对齐规则的副产品——那条约束
// 写在声明表的摆放说明里，谁按语义去挪字段就会红。打包之后，正确性只依赖两件事：
// 读取该位置位、以及位集合进键。本条把两个方向都钉住：
//   - **置位**：三枚事实各自单独翻转都必须让 planKey 不等（合并成一位就会红）；
//   - **位不串**：`has` 对各枚位互不误判，两枚同时置位与各自独置位的结果不同。
func TestPlanKeyFlagsOpsAreSemanticNotPositional(t *testing.T) {
	// 位定义本身：三枚必须两两不等且非零，且合起来正好占低三位。
	// 用**字面量**比较而非 with/has 自比——否则 planKeyEnabled 若被写成 0，
	// 「两位合并 == routable」这类断言会在恒等关系上通过，写不出它想写的话。
	for _, c := range []struct {
		name string
		bit  planKeyFlags
	}{{"enabled", planKeyEnabled}, {"routable", planKeyRoutable}, {"stripImageTools", planKeyStripImageTools}} {
		require.NotZero(t, c.bit, "%s 必须是可置位的一位（0 会让它永远「未置位」）", c.name)
	}
	require.NotEqual(t, planKeyEnabled, planKeyRoutable, "三条事实必须各占一位，不得合并")
	require.NotEqual(t, planKeyEnabled, planKeyStripImageTools, "三条事实必须各占一位，不得合并")
	require.NotEqual(t, planKeyRoutable, planKeyStripImageTools, "三条事实必须各占一位，不得合并")
	require.Equal(t, planKeyFlags(0b111),
		planKeyEnabled|planKeyRoutable|planKeyStripImageTools,
		"三枚必须恰好占低三位、合起来 == 0b111")

	require.Equal(t, planKeyFlags(0b1000), planKeyManagedFiles, "Files 资格独占第四位")
	// 位运算本身：has 只认自己那一位，三位互不串。
	var f planKeyFlags
	require.False(t, f.has(planKeyEnabled))
	require.False(t, f.has(planKeyRoutable))
	require.False(t, f.has(planKeyStripImageTools))
	f = f.with(planKeyRoutable)
	require.False(t, f.has(planKeyEnabled), "置 routable 不得让 enabled 看起来置位")
	require.True(t, f.has(planKeyRoutable))
	require.False(t, f.has(planKeyStripImageTools), "置 routable 不得让 stripImageTools 看起来置位")
	// with 幂等：重复置同一位不改变值。RHS 用字面量 0b011（enabled|routable），
	// 这样 enabled 被误写成 0 时这里也会红。
	require.Equal(t, planKeyFlags(0b011), f.with(planKeyEnabled).with(planKeyEnabled),
		"with 必须幂等（同一位重复置位不改变值）")

	// 键侧：三枚事实**各自**翻转都必须让键不等。
	tp := tplWith(domain.FormatOpenAIChat, []string{"m-a"})
	a := *acc(7, tp, 4)
	a.Enabled = true
	base := planKeyOf(newSnapshotStatic(a, tp, nil, directEgress(), nil))
	require.True(t, base.flags.has(planKeyEnabled), "enabled=true 必须置位")
	require.True(t, base.flags.has(planKeyRoutable), "enabled ∧ 未绑定 ⇒ routable 必须置位")
	require.False(t, base.flags.has(planKeyStripImageTools))

	t.Run("enabled", func(t *testing.T) {
		off := a
		off.Enabled = false
		require.NotEqual(t, base, planKeyOf(newSnapshotStatic(off, tp, nil, directEgress(), nil)),
			"enabled 翻转必须换键")
	})
	t.Run("routable（代理禁用，enabled 不变）", func(t *testing.T) {
		// 绑定一个被禁用的代理：账号字段一个不动，只有 routable 位该翻。
		bound := a
		bound.ProxyID = new(int64(1))
		bound.Proxy = &domain.Proxy{ID: 1, Scheme: domain.ProxySchemeSOCKS5, Host: "127.0.0.1", Port: 1080, Enabled: false}
		got := planKeyOf(newSnapshotStatic(bound, tp, nil, fixtureEgress(t, newFakeEgressPool(), &bound), nil))
		require.True(t, got.flags.has(planKeyEnabled), "依据前提：enabled 仍然置位")
		require.False(t, got.flags.has(planKeyRoutable), "绑定不可用代理 ⇒ routable 位必须清")
		require.NotEqual(t, base, got, "只有 routable 位变化也必须换键")
	})
	t.Run("stripImageTools（模板侧，与账号侧两位互不干扰）", func(t *testing.T) {
		strip := *tp
		strip.StripImageTools = true
		got := planKeyOf(newSnapshotStatic(a, &strip, nil, directEgress(), nil))
		require.True(t, got.flags.has(planKeyStripImageTools), "模板开关必须置位")
		require.True(t, got.flags.has(planKeyEnabled), "模板开关不得清掉账号侧的位")
		require.True(t, got.flags.has(planKeyRoutable), "模板开关不得清掉账号侧的位")
		require.NotEqual(t, base, got, "stripImageTools 翻转必须换键")
	})
}

// TestStaticKeyEqualAcrossDistinctSnapshotsWithIdenticalFacts 是 required demo ii：
// 两个**不同对象**的快照（各自新分配的 acc.Ext / tpl），事实完全相同时键必须
// 相等。这正是旧手写布尔链做不到的事——它因指针比较而恒假。
//
// 同时也锁住「切片/映射事实按规范序比较」：groupIDs/Models 的顺序不同但集合
// 相同 ⇒ 键相等（规范序摘要）。
func TestStaticKeyBPSProfileDigestInvalidatesSemanticProfileChanges(t *testing.T) {
	profileA := []byte(`{"profile_id":"p","device_id":"d"}`)
	profileB := []byte(`{"device_id":"d","profile_id":"other"}`)
	makeSnapshot := func(profile []byte) *snapshotStatic {
		tpl := &domain.Template{
			ID:               3,
			CredentialType:   credential.TypeBPS,
			SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses},
		}
		acc := domain.Account{
			ID: 7, TemplateID: tpl.ID, Template: tpl, Enabled: true,
			MaxConcurrency: 1, IdentityRevision: 4,
			Ext: &domain.AccountExt{AccountID: 7, CredentialType: credential.TypeBPS, BPSProfile: profile},
		}
		return newSnapshotStatic(acc, tpl, nil, directEgress(), nil)
	}
	old := makeSnapshot(profileA)
	same := makeSnapshot([]byte(` { "device_id": "d", "profile_id": "p" } `))
	changed := makeSnapshot(profileB)
	// 叶标量：语义相同的 profile（仅空白/键序不同）必须同摘要。
	require.Equal(t, old.bpsProfileDigest, same.bpsProfileDigest)
	require.NotEqual(t, old.bpsProfileDigest, changed.bpsProfileDigest)
	// 键侧承载者是 factsDigest 的 bpsProfileDigest 段（U40 起不再有独立字段）。
	require.Equal(t, old.key.factsDigest, same.key.factsDigest)
	require.NotEqual(t, old.key.factsDigest, changed.key.factsDigest)
	require.NotEqual(t, old.key, changed.key)
}

func TestStaticKeyEqualAcrossDistinctSnapshotsWithIdenticalFacts(t *testing.T) {
	// inputs 每次调用都分配全新对象（tpl + Ext 都是新指针），模拟 buildSnapshots
	// 每轮重载的行为。构造统一走 newSnapshotStatic（唯一构造函数）——**先变更输入
	// 再构造**：key 在构造期一次派生并缓存，若沿用旧的"构造后突变源字段"闭包，
	// 敏感性断言会在缓存下恒假通过（或变红）。
	inputs := func() (domain.Account, *domain.Template, []int64) {
		tp := &domain.Template{
			BaseURL:          "https://tpl.example/v1",
			CredentialType:   "api_key",
			StripImageTools:  true,
			Models:           []string{"m-b", "m-a"},
			SupportedFormats: []domain.RequestFormat{"anthropic", "openai_chat"},
			FormatModels:     map[domain.RequestFormat][]string{"openai_chat": {"m-b", "m-a"}},
			ModelMapping: domain.ModelMapping{
				"alias": {MappedModel: "up", Mode: domain.ModelMappingModeExplicit},
			},
		}
		pat := "pat-x"
		a := domain.Account{
			ID: 7, Name: "acct-7", TemplateID: 3,
			UpstreamKey: "sk", MaxConcurrency: 4, Enabled: true,
			CacheDomain: new("cache.example"), UpstreamCostMultiplierBp: new(12000),
			IdentityRevision: 5,
			Template:         tp,
			Ext: &domain.AccountExt{
				CodexAccountID: new("acct-up"),
				// 凭据原文**进键**——但只以 factsDigest（长度前缀 + sha256 的六段摘要）
				// 形式：U39 把原文从键里去掉，U40 把它并入 provider 事实摘要，键仍必须
				// 对 pat 轮转敏感（否则复用旧叶 ⇒ 上游拿旧凭据）。
				CodexPATKey: &pat,
				CodexIdentity: &domain.CodexIdentity{
					InstallationID: "inst",
				},
			},
		}
		return a, tp, []int64{3, 9}
	}
	build := func() *snapshotStatic {
		a, tp, gids := inputs()
		return newSnapshotStatic(a, tp, gids, directEgress(), nil)
	}

	oldAv, newAv := build(), build()

	// 前提：这确实是「不同对象」——否则本证明是空洞的。
	require.NotSame(t, oldAv, newAv)
	require.NotSame(t, oldAv.tpl, newAv.tpl, "tpl must be a distinct object per reload (this is why pointer comparison failed)")
	require.NotSame(t, oldAv.acc.Ext, newAv.acc.Ext, "Ext must be a distinct object per reload (this is why pointer comparison failed)")

	require.True(t, staticKeyOf(oldAv) == staticKeyOf(newAv),
		"identical facts in distinct objects must yield equal keys — otherwise the reuse branch is inert again")

	// 顺序无关：groupIDs 排列不同、集合相同 ⇒ 键相等（规范序）。
	a2, tp2, _ := inputs()
	reordered := newSnapshotStatic(a2, tp2, []int64{9, 3}, directEgress(), nil)
	require.True(t, staticKeyOf(oldAv) == staticKeyOf(reordered), "groupIDs order must not affect the key")

	// 但**真的**变了就要不等。逐项验证键对这些事实是敏感的——每例**先变更输入
	// 再构造**新叶。
	for _, tc := range []struct {
		name   string
		mutate func(a *domain.Account, tp *domain.Template, gids *[]int64)
	}{
		{"identityRevision (K)", func(a *domain.Account, _ *domain.Template, _ *[]int64) { a.IdentityRevision = 6 }},
		{"name", func(a *domain.Account, _ *domain.Template, _ *[]int64) { a.Name = "other" }},
		{"templateID", func(a *domain.Account, _ *domain.Template, _ *[]int64) { a.TemplateID = 4 }},
		{"effective baseURL (account override)", func(a *domain.Account, _ *domain.Template, _ *[]int64) { a.BaseURL = new("https://override/v1") }},
		{"template baseURL", func(_ *domain.Account, tp *domain.Template, _ *[]int64) { tp.BaseURL = "https://tpl2.example/v1" }},
		{"upstreamKey", func(a *domain.Account, _ *domain.Template, _ *[]int64) { a.UpstreamKey = "sk2" }},
		{"maxConcurrency", func(a *domain.Account, _ *domain.Template, _ *[]int64) { a.MaxConcurrency = 8 }},
		{"enabled", func(a *domain.Account, _ *domain.Template, _ *[]int64) { a.Enabled = false }},
		{"cacheDomain", func(a *domain.Account, _ *domain.Template, _ *[]int64) { a.CacheDomain = nil }},
		{"upstreamCostMultiplierBp", func(a *domain.Account, _ *domain.Template, _ *[]int64) { a.UpstreamCostMultiplierBp = new(9000) }},
		{"groupIDs set", func(_ *domain.Account, _ *domain.Template, gids *[]int64) { *gids = []int64{3} }},
		{"codexAccountID", func(a *domain.Account, _ *domain.Template, _ *[]int64) { a.Ext.CodexAccountID = new("other") }},
		{"credentialType", func(_ *domain.Account, tp *domain.Template, _ *[]int64) { tp.CredentialType = "codex_oauth" }},
		{"stripImageTools", func(_ *domain.Account, tp *domain.Template, _ *[]int64) { tp.StripImageTools = false }},
		{"models set", func(_ *domain.Account, tp *domain.Template, _ *[]int64) { tp.Models = []string{"m-a"} }},
		{"supportedFormats set", func(_ *domain.Account, tp *domain.Template, _ *[]int64) {
			tp.SupportedFormats = []domain.RequestFormat{"openai_chat"}
		}},
		{"formatModels", func(_ *domain.Account, tp *domain.Template, _ *[]int64) {
			tp.FormatModels = map[domain.RequestFormat][]string{"openai_chat": {"m-a"}}
		}},
		{"modelMapping", func(_ *domain.Account, tp *domain.Template, _ *[]int64) {
			tp.ModelMapping = domain.ModelMapping{"alias": {MappedModel: "up2", Mode: domain.ModelMappingModeExplicit}}
		}},
		{"modelMapping mode only", func(_ *domain.Account, tp *domain.Template, _ *[]int64) {
			tp.ModelMapping = domain.ModelMapping{"alias": {MappedModel: "up", Mode: domain.ModelMappingModeImplicit}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, tp, gids := inputs()
			tc.mutate(&a, tp, &gids)
			m := newSnapshotStatic(a, tp, gids, directEgress(), nil)
			require.False(t, staticKeyOf(oldAv) == staticKeyOf(m), "key must be sensitive to %s", tc.name)
		})
	}

	// 凭据面：OAuth token 三元组走 payloadKey（只换新叶，不作废在途计划），
	// 其余凭据/身份事实走 planKey。两者都进 staticKey——凭据值是**从叶消费**的
	// 事实（上游鉴权用），不改键则轮转后键判等 ⇒ 复用旧叶 ⇒ 上游拿旧令牌 401
	// （实测 TestInvalidateAccountReloadsExt）。
	// 注意「token 刷新不作废在途计划」由 planKey 承担，与本键的叶子复用判据
	// 是两个比较——这正是两枚子键必须分开的原因。
	t.Run("codexPATKey rotation MUST change the key", func(t *testing.T) {
		a, tp, gids := inputs()
		other := "pat-rotated"
		a.Ext.CodexPATKey = &other
		m := newSnapshotStatic(a, tp, gids, directEgress(), nil)
		require.False(t, staticKeyOf(oldAv) == staticKeyOf(m), "rotated credential must change the key (it is consumed from the leaf)")
		require.False(t, planKeyOf(oldAv) == planKeyOf(m), "pat rotation changes the candidate fingerprint, so it must invalidate in-flight plans")
	})
	t.Run("codexOAuthToken rotation MUST change the key", func(t *testing.T) {
		a, tp, gids := inputs()
		tok := "at-rotated"
		a.Ext.CodexOAuthToken = &tok
		m := newSnapshotStatic(a, tp, gids, directEgress(), nil)
		require.False(t, staticKeyOf(oldAv) == staticKeyOf(m), "rotated OAuth token must change the key (upstream auth consumes it)")
		require.True(t, planKeyOf(oldAv) == planKeyOf(m), "rotated OAuth token must NOT invalidate in-flight plans (payload only)")
	})
	t.Run("codexOAuthRefreshToken rotation MUST change the key", func(t *testing.T) {
		a, tp, gids := inputs()
		rt := "rt-rotated"
		a.Ext.CodexOAuthRefreshToken = &rt
		m := newSnapshotStatic(a, tp, gids, directEgress(), nil)
		require.False(t, staticKeyOf(oldAv) == staticKeyOf(m), "rotated refresh token must change the key")
		require.True(t, planKeyOf(oldAv) == planKeyOf(m), "rotated refresh token must NOT invalidate in-flight plans (payload only)")
	})
	t.Run("codexOAuthExpires rotation MUST change the key", func(t *testing.T) {
		// 三枚明文字段里最容易被漏掉的一枚：改前它只出现在声明表里，全仓零条敏感度
		// 断言（"摘要漏掉 expires"的机械抓点是 KAT 向量 ④；这条是它在**真键**上的
		// 对应物——KAT 钉编码，这里钉"摘要真的进了键"）。
		a, tp, gids := inputs()
		exp := time.Unix(0, 1893456000000000001)
		a.Ext.CodexOAuthExpiresAt = &exp
		m := newSnapshotStatic(a, tp, gids, directEgress(), nil)
		require.False(t, staticKeyOf(oldAv) == staticKeyOf(m), "rotated OAuth expiry must change the key")
		require.True(t, planKeyOf(oldAv) == planKeyOf(m), "rotated OAuth expiry must NOT invalidate in-flight plans (payload only)")
	})
	t.Run("codexEmail edit MUST NOT change the key", func(t *testing.T) {
		// U40 删掉了 codexEmail：它不是决策输入（domain.CandidateFingerprint 的
		// hashFields 实参清单里从来没有它），改前它的唯一作用是「改 email 白重建
		// 叶子」。改回来后键必须判等——这是**语义反转**，写在这里是为了别让下一个人
		// 把它当回归"修"回去。
		//
		// 代价写在明处：叶子复用后 Selection.Ext 指向旧快照，数据面若去读 email 会
		// 拿到陈旧值。这一类读取由 static_plan_facts_gate_test.go 的 CodexEmail
		// 读点注册表（今天为空）永久拦住。
		a, tp, gids := inputs()
		a.Ext.CodexEmail = new("e@example.com")
		m := newSnapshotStatic(a, tp, gids, directEgress(), nil)
		require.True(t, staticKeyOf(oldAv) == staticKeyOf(m),
			"email 不是决策输入 ⇒ 改 email 不得换叶子（U40）")
		require.True(t, planKeyOf(oldAv) == planKeyOf(m),
			"email 不进 planKey ⇒ 改 email 不得作废在途计划（U40）")
	})
	t.Run("codexInstallation is sensitive on the codex channel only", func(t *testing.T) {
		// factsDigest 的 installation 段取 $S.installationID，而该叶标量**仅 codex
		// 通道**定型 ⇒ 静态/BPS 通道对 installation 不敏感（键里的事实不比叶子带着
		// 的事实更细）。上面 inputs() 的模板是 api_key，故它已不在敏感度表里；这里
		// 显式钉住两侧：codex 敏感、api_key 不敏感。
		codexTpl := func() *domain.Template {
			tp := &domain.Template{BaseURL: "https://tpl.example/v1", CredentialType: credential.TypeCodexOAuth}
			return tp
		}
		withInstall := func(inst string) planKey {
			tp := codexTpl()
			a := domain.Account{
				ID: 7, TemplateID: 3, UpstreamKey: "sk", Enabled: true, MaxConcurrency: 4,
				IdentityRevision: 5, Template: tp,
				Ext: &domain.AccountExt{
					CodexAccountID: new("acct-up"),
					CodexIdentity:  &domain.CodexIdentity{InstallationID: inst},
				},
			}
			return planKeyOf(newSnapshotStatic(a, tp, nil, directEgress(), nil))
		}
		require.NotEqual(t, withInstall("inst"), withInstall("inst2"),
			"codex 通道：installation 进 factsDigest")

		apiTpl := &domain.Template{BaseURL: "https://tpl.example/v1", CredentialType: credential.TypeAPIKey}
		ifTpl := func(inst string) planKey {
			a := domain.Account{
				ID: 7, TemplateID: 3, UpstreamKey: "sk", Enabled: true, MaxConcurrency: 4,
				IdentityRevision: 5, Template: apiTpl,
				Ext: &domain.AccountExt{
					CodexAccountID: new("acct-up"),
					CodexIdentity:  &domain.CodexIdentity{InstallationID: inst},
				},
			}
			return planKeyOf(newSnapshotStatic(a, apiTpl, nil, directEgress(), nil))
		}
		require.Equal(t, ifTpl("inst"), ifTpl("inst2"),
			"api_key 通道：installation 不在 $S.installationID 里 ⇒ 不得进 factsDigest")
	})
}

// TestStaticKeyNilSnapshotIsZeroKey 锁住首轮语义：无旧快照（oldByID 空）时
// staticKeyOf(nil) 返回零值键，且只在两侧都为空时相等。
func TestStaticKeyNilSnapshotIsZeroKey(t *testing.T) {
	var zero staticKey
	require.True(t, staticKeyOf(nil) == zero)
	require.False(t, staticKeyOf(nil) == staticKeyOf(newSnapshotStatic(domain.Account{ID: 1}, nil, nil, directEgress(), nil)))
}

// TestMinGIDIsDeterministic 锁住 gid 的确定性派生：多组账号取最小组 ID，
// 与 map 迭代序无关。此前取「首个出现组」（map 迭代序首元素），同一份 DB
// 数据在不同进程/不同重载下可得不同 gid，而 gid 随事件投递归组
// （scheduler.go groupIDPtr(av.gid)）——组归属是静态事实，不得有这种自由度。
func TestMinGIDIsDeterministic(t *testing.T) {
	require.Equal(t, int64(3), minGID([]int64{3, 9, 5}))
	require.Equal(t, int64(3), minGID([]int64{9, 5, 3}))
	require.Equal(t, int64(3), minGID([]int64{9, 3, 5}))
	require.Equal(t, int64(-4), minGID([]int64{7, -4, 2}))
	require.Equal(t, int64(0), minGID(nil), "empty set yields the 0 sentinel (group IDs are positive autoincrement)")
}

// TestBuildSnapshotsGIDIsMinOfGroupIDs 在真实 buildSnapshots 上端到端验证：
// 多组账号的 gid 必须等于其 groupIDs 的最小值，且与 map 迭代序无关。
func TestBuildSnapshotsGIDIsMinOfGroupIDs(t *testing.T) {
	tp := tpl(1, domain.FormatOpenAIChat, []string{"gpt-4o"})
	// 同一账号出现在 3 个组里，其 gid 必须是 2（最小值），而非碰巧首个被遍历到的组。
	a := acc(1, tp, 100000)
	m := map[int64][]*domain.Account{
		9: {a},
		2: {a},
		5: {a},
	}
	_, byID, err := buildSnapshots(m, nil, testEgressPool, nil)
	require.NoError(t, err)
	leaf, ok := byID[1]
	require.True(t, ok)
	st := leaf.static.Load()
	require.Equal(t, int64(2), st.eventGID(), "eventGID must be min(groupIDs)")
	require.ElementsMatch(t, []int64{2, 5, 9}, st.groupIDs)
	// 不变量：gid 必须始终是成员之一。
	require.Contains(t, st.groupIDs, st.eventGID(), "eventGID must be a member of groupIDs")
}

// TestPlanKeyCarriesEgressSpec 钉住出口摘要的判据语义（spec proxy-pool §9.1
// 「Identity 语义」的键侧半边）：绑定的代理规格一变，planKey 必须变。这里**刻意
// 把 K 钉成同值**——证明 proxyDigest 独立承载"现在走哪条线"这一事实，而不是蹭
// identityRevision（K 只证明变过，不描述变成什么）。
func TestPlanKeyCarriesEgressSpec(t *testing.T) {
	tpl := tplWith(domain.FormatOpenAIChat, []string{"m-a"})
	base := *acc(7, tpl, 4)
	withProxy := func(p *domain.Proxy) planKey {
		a := base
		a.Proxy = p
		a.IdentityRevision = 5 // 同值：K 不得成为唯一承载
		return planKeyOf(newSnapshotStatic(a, tpl, nil, directEgress(), nil))
	}

	direct := withProxy(nil)
	socks := withProxy(&domain.Proxy{ID: 1, Scheme: domain.ProxySchemeSOCKS5, Host: "127.0.0.1", Port: 1080})
	otherPort := withProxy(&domain.Proxy{ID: 1, Scheme: domain.ProxySchemeSOCKS5, Host: "127.0.0.1", Port: 1081})
	withAuth := withProxy(&domain.Proxy{ID: 1, Scheme: domain.ProxySchemeSOCKS5, Host: "127.0.0.1", Port: 1080, Username: "u", Password: "p"})
	httpScheme := withProxy(&domain.Proxy{ID: 2, Scheme: domain.ProxySchemeHTTP, Host: "127.0.0.1", Port: 1080})
	sameSpecNewPointer := withProxy(&domain.Proxy{ID: 1, Scheme: domain.ProxySchemeSOCKS5, Host: "127.0.0.1", Port: 1080})

	require.True(t, direct == withProxy(nil), "同一事实必须同键：nil 代理每次构造都同键")
	require.True(t, socks == sameSpecNewPointer, "键是值语义：同规格的不同 *domain.Proxy 必须同键（否则每次重载换新叶）")
	require.False(t, direct == socks, "直连 ≠ 走代理")
	require.False(t, socks == otherPort, "换端口 = 换出口线")
	require.False(t, socks == withAuth, "同 host:port 不同认证 = 不同出口线")
	require.False(t, socks == httpScheme, "换 scheme = 换出口线")
}
