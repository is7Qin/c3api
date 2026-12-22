// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package credential

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// 本文件的两种锁，形状刻意不同（golden 只证明「表 == 手抄副本」，不是「表 == 现实」）：
//
//	4.1 TestTypeBehaviorFrozen —— 经**方法**读（调用方真正消费的面），期望值手抄
//	4.4 TestCredentialPkgOwnsNoTypePredicateHelper —— **结构**门禁（反向：不许在包内
//	    新开按类型判定的入口）
//
// credential_test.go 的 TestBPSProviderCapabilities / TestTypeValid 仍保留：它们钉的是
// 单类型方法与非法输入，与这里的全集合矩阵不重复。

type wantBehavior struct {
	valid, validTplExt, validAcctExt bool
	isCodex, isBPS, isRespProvider   bool
	usesStaticKey                    bool
	// supportsContinuation 是**能力**轴（能不能用 previous_response_id 续接），
	// 与上面的 isCodex/isBPS（通道轴）分开手抄：两列今天取值不再一致（TypeSIWC 是
	// codex 通道 + 不能续接），而 golden 必须能分开漂移，否则「能力 = 通道」这个
	// 错误假设没有任何一格钉得住。
	supportsContinuation bool
	// loginOnly 是**创建面**轴（只能由专属登录流程创建）：与通道轴同样必须能分开
	// 漂移——ChannelCodex 里 codex-oauth/codex-pat 可批量导入、siwc 只能登录创建。
	loginOnly bool
	// oauthColumns 是**凭据列组**轴（oauth 三列 vs `codex_pat_key`）：同样与通道轴
	// 分开手抄——ChannelCodex 的 codex-pat 是反例（同通道、pat 单列），ChannelBPS 的
	// bps 是另一个方向的反例（异通道、oauth 列组）。
	oauthColumns bool
	// face 是**上游面**轴（Type.SameUpstreamFace 的唯一数据源）。它必须与 ch 分开
	// 手抄：ChannelCodex 里就有两个面（codex-oauth/codex-pat → FaceCodexBackend，
	// siwc → FaceSIWCPlatform）。若某天有人把 UpstreamFace 写成 `ChannelOf` 的别名，
	// 这一列会在 TypeSIWC 那行当场红。
	face Face
	// hasUsageFace 是**上游额度面**（Type.HasUsageFace = face 的派生投影）：额度端点
	// `wham/usage` 只存在于 Codex 后端面。它与 face 分开手抄是刻意的——若有人把它写成
	// 「通道是 codex 就有额度面」或「有 oauth 列组就有额度面」，TypeSIWC 那行会红
	// （siwc 是 codex 通道 + oauth 列组 + 平台面 ⇒ 无额度面），而 face 列不会动。
	hasUsageFace bool
	group        []Type
}

// typeBehaviorGolden 是 7 个类型的 16 项行为 + 身份组的手抄矩阵，也是本包**唯一的
// 跨类型锁**：表里加/删行而漏改这里 → 红。它提升成包级变量（不是留在用例里）是为了
// 让 TestCapsTablesSplitByAxis 能拿它做**键集合**断言：拆表后的类型集合必须与这份
// golden 恰好相同，而不是「表自己和自己相等」。
var typeBehaviorGolden = map[Type]wantBehavior{
	TypeAPIKey: {
		valid: true, validTplExt: false, validAcctExt: false,
		isCodex: false, isBPS: false, isRespProvider: false,
		usesStaticKey: true, supportsContinuation: false, loginOnly: false, oauthColumns: false,
		hasUsageFace: false,
		face:         FaceStaticKey,
		group:        []Type{TypeAPIKey},
	},
	TypeResponsesSpecial: {
		valid: true, validTplExt: true, validAcctExt: false,
		isCodex: false, isBPS: false, isRespProvider: false,
		usesStaticKey: true, supportsContinuation: false, loginOnly: false, oauthColumns: false,
		hasUsageFace: false,
		face:         FaceStaticKey,
		group:        []Type{TypeResponsesSpecial},
	},
	TypeCustom: {
		valid: true, validTplExt: true, validAcctExt: false,
		isCodex: false, isBPS: false, isRespProvider: false,
		usesStaticKey: true, supportsContinuation: false, loginOnly: false, oauthColumns: false,
		hasUsageFace: false,
		face:         FaceStaticKey,
		group:        []Type{TypeCustom},
	},
	TypeCodexOAuth: {
		valid: true, validTplExt: true, validAcctExt: true,
		isCodex: true, isBPS: false, isRespProvider: true,
		usesStaticKey: false, supportsContinuation: true, loginOnly: false, oauthColumns: true,
		hasUsageFace: true,
		face:         FaceCodexBackend,
		group:        []Type{TypeCodexOAuth, TypeCodexPAT, TypeSIWC},
	},
	TypeCodexPAT: {
		valid: true, validTplExt: true, validAcctExt: true,
		isCodex: true, isBPS: false, isRespProvider: true,
		usesStaticKey: false, supportsContinuation: true, loginOnly: false, oauthColumns: false,
		hasUsageFace: true,
		face:         FaceCodexBackend,
		group:        []Type{TypeCodexOAuth, TypeCodexPAT, TypeSIWC},
	},
	// SIWC：codex 通道 + **不支持续接** + 登录专属。它与上面两行的差异是本 golden
	// 里唯一同时证明「能力 ≠ 通道」与「创建面 ≠ 通道」的一格。
	TypeSIWC: {
		valid: true, validTplExt: true, validAcctExt: true,
		isCodex: true, isBPS: false, isRespProvider: true,
		usesStaticKey: false, supportsContinuation: false, loginOnly: true, oauthColumns: true,
		hasUsageFace: false,
		face:         FaceSIWCPlatform,
		group:        []Type{TypeCodexOAuth, TypeCodexPAT, TypeSIWC},
	},
	TypeBPS: {
		valid: true, validTplExt: true, validAcctExt: true,
		isCodex: false, isBPS: true, isRespProvider: true,
		usesStaticKey: false, supportsContinuation: false, loginOnly: true, oauthColumns: true,
		hasUsageFace: false,
		face:         FaceBPS,
		group:        []Type{TypeBPS},
	},
}

// TestTypeBehaviorFrozen 冻结 7 个类型的 16 项行为 + 身份组。
//
// 为什么断言方法而不是表本身：今天比较表，明天表和 golden 一起改就全绿——
// 而且那样锁的是实现面，不是调用方消费面。改表若不同步改这里，diff 会落在两种形状上
// （表 vs 方法期望），review 才看得见。
func TestTypeBehaviorFrozen(t *testing.T) {
	want := typeBehaviorGolden
	// 表键集合与 golden 类型集合绑定（拆表后仍绑 typeCapsTable：类型集合只在那张表里）：
	// 加/删表行而漏改这里 → 红（漏掉一行不再等于静默走零值）。
	require.Len(t, typeCapsTable, len(want), "typeCapsTable 与 golden 的类型集合必须一致")

	for typ, w := range want {
		require.Equal(t, w.valid, typ.Valid(), "%q.Valid", typ)
		require.Equal(t, w.validTplExt, typ.ValidTemplateExt(), "%q.ValidTemplateExt", typ)
		require.Equal(t, w.validAcctExt, typ.ValidAccountExt(), "%q.ValidAccountExt", typ)
		require.Equal(t, w.isCodex, typ.IsCodex(), "%q.IsCodex", typ)
		require.Equal(t, w.isBPS, typ.IsBPS(), "%q.IsBPS", typ)
		require.Equal(t, w.isRespProvider, typ.IsResponsesProvider(), "%q.IsResponsesProvider", typ)
		require.Equal(t, w.usesStaticKey, typ.UsesStaticKey(), "%q.UsesStaticKey", typ)
		require.Equal(t, w.supportsContinuation, typ.SupportsContinuation(), "%q.SupportsContinuation", typ)
		require.Equal(t, w.loginOnly, typ.LoginOnly(), "%q.LoginOnly", typ)
		require.Equal(t, w.oauthColumns, typ.UsesOAuthColumns(), "%q.UsesOAuthColumns", typ)
		require.Equal(t, w.face, typ.UpstreamFace(), "%q.UpstreamFace：面是互换性判定的唯一轴，不是通道投影", typ)
		require.Equal(t, w.hasUsageFace, typ.HasUsageFace(), "%q.HasUsageFace：额度面是面列的投影，不是通道/列组投影", typ)
		require.Equal(t, w.group, typ.IdentityGroup(), "%q.IdentityGroup：身份组决定账号查重作用域，不能按名称猜", typ)
	}
}

// TestContinuationCapabilityIsNotChannel 钉住「能力 ≠ 通道」：表内一个**未来类型**
// 的替身——通道是 codex、但 supportsContinuation=false。
//
// 为什么需要它：替身证明「codex 通道 + 不支持续接」在**表结构上**可表达；真实类型
// TypeSIWC 是同一个分叉的现场证据（平台面 store=false ⇒ 读不回 response id）。任何把
// 这一位写成 `ChannelOf(t)==ChannelCodex` 通道投影的实现都会在这两处红——调度层的
// 计划判定依赖的正是这个分叉（它读能力位，不读通道）。
//
// 注册方式：typeCapsTable 是包私有的，所以替身只能在这里临时插入并在 Cleanup 里删除；
// 表键集合的相等断言（TestTypeBehaviorFrozen / TestChannelFrozen）在删除后照旧成立
// （本包不并行跑用例，见 AGENTS.md）。
//
// 替身按拆分后的形状构造：通道（身份）在 typeCapsTable 的 ch 列，能力位单独给 false——
// 这正是「能力位留在 typeCapsTable」的现场证明：若把它挪进 channelCapsTable，本夹具
// 的 codex 通道将无法与「不支持续接」共存，测试当场写不出来。
func TestContinuationCapabilityIsNotChannel(t *testing.T) {
	const future Type = "codex-future-no-continuation"
	typeCapsTable[future] = typeCaps{ch: ChannelCodex, validTplExt: true, supportsContinuation: false}
	t.Cleanup(func() { delete(typeCapsTable, future) })

	require.Equal(t, ChannelCodex, ChannelOf(future),
		"夹具的通道必须是 codex——否则这条测试证明不了两条轴能分开")
	require.True(t, future.Valid())
	require.True(t, future.IsCodex(), "通道是 codex ⇒ 通道投影 IsCodex 必须为真")
	require.True(t, future.IsResponsesProvider())
	require.False(t, future.SupportsContinuation(),
		"codex 通道 + supportsContinuation=false 必须共存：能力位不是通道投影")

	// 反向对照：真实 codex 类型的能力位为真——上面那条 false 不是「表外零值兜底」。
	require.True(t, TypeCodexOAuth.SupportsContinuation())
	require.True(t, TypeCodexPAT.SupportsContinuation())
	// TypeSIWC 是真实类型里的第二个反例：同一通道（codex）、能力为 false。
	require.Equal(t, ChannelCodex, ChannelOf(TypeSIWC))
	require.False(t, TypeSIWC.SupportsContinuation(),
		"codex 通道 + 不支持续接的真实反例：能力位不是通道投影")
	for _, typ := range []Type{TypeAPIKey, TypeResponsesSpecial, TypeCustom, TypeBPS} {
		require.False(t, typ.SupportsContinuation(), "%q：codex 通道内只有 oauth/pat 支持续接", typ)
	}
}

// TestKnownTypesMirrorsCapsTable KnownTypes 是"全类型枚举"的对外入口，跨包的跨表
// 完整性断言（domain.TestEveryKnownTypeHasFormatPolicyRow）靠它。它必须与 caps 表
// **恰好**同集合、规范序、且是副本（调用方改不动权威表）。
func TestKnownTypesMirrorsCapsTable(t *testing.T) {
	got := KnownTypes()
	require.Len(t, got, len(typeCapsTable), "KnownTypes 必须与 typeCapsTable 同大小")
	require.True(t, sort.SliceIsSorted(got, func(i, j int) bool { return got[i] < got[j] }),
		"KnownTypes 必须规范序（字典序）：%v", got)

	seen := make(map[Type]bool, len(got))
	for _, typ := range got {
		require.False(t, seen[typ], "KnownTypes 不得有重复项：%q", typ)
		seen[typ] = true
		require.True(t, typ.Valid(), "%q 来自表内 ⇒ Valid() 必真", typ)
	}
	for typ := range typeCapsTable {
		require.True(t, seen[typ], "typeCapsTable 里的 %q 必须出现在 KnownTypes", typ)
	}

	// 副本语义：改写返回切片不影响下一次调用。
	first := KnownTypes()
	require.NotEmpty(t, first)
	authoritative := first[0]
	first[0] = Type("tampered")
	second := KnownTypes()
	require.Equal(t, authoritative, second[0], "KnownTypes 必须返回副本")
}

// TestChannelFrozen 独立 golden：期望表是**字面量**，不许用 IsCodex/IsBPS 反推——
// 那会变成同源重言（表整体错时两边一起错，测试照绿）。
func TestChannelFrozen(t *testing.T) {
	want := map[Type]Channel{
		TypeAPIKey:           ChannelStaticKey,
		TypeResponsesSpecial: ChannelStaticKey,
		TypeCustom:           ChannelStaticKey,
		TypeCodexOAuth:       ChannelCodex,
		TypeCodexPAT:         ChannelCodex,
		TypeSIWC:             ChannelCodex,
		TypeBPS:              ChannelBPS,
	}
	require.Len(t, typeCapsTable, len(want), "typeCapsTable 与 Channel golden 的类型集合必须一致")
	for typ, ch := range want {
		require.Equal(t, ch, ChannelOf(typ), "%q 的执行通道漂移", typ)
	}
}

// TestFaceFrozen 面轴的独立 golden：期望表同样是**字面量**，不许由 ChannelOf 或
// IsBPS/IsCodex 反推。
//
// 为什么它必须与 TestChannelFrozen 分开存在：两者只在 TypeSIWC 那一格分叉
// （通道 codex、面是平台面）。把面写成 `ChannelOf` 的别名，或把面并回通道表，都会
// 让这一格红——而 `codex-oauth ↔ siwc` 的可切换性判据正是建立在这一格上。
func TestFaceFrozen(t *testing.T) {
	want := map[Type]Face{
		TypeAPIKey:           FaceStaticKey,
		TypeResponsesSpecial: FaceStaticKey,
		TypeCustom:           FaceStaticKey,
		TypeCodexOAuth:       FaceCodexBackend,
		TypeCodexPAT:         FaceCodexBackend,
		TypeSIWC:             FaceSIWCPlatform,
		TypeBPS:              FaceBPS,
	}
	require.Len(t, typeCapsTable, len(want), "typeCapsTable 与 Face golden 的类型集合必须一致")
	for typ, face := range want {
		require.Equal(t, face, typ.UpstreamFace(), "%q 的上游面漂移", typ)
	}

	// 面集合是通道集合的细分：面相同 ⇒ 通道必然相同（反过来不成立，见 SIWC）。
	// 这条不是「通道决定面」的重言——它只钉住「面不会把两个通道焊在一起」。
	for typ, face := range want {
		for other, otherFace := range want {
			if face != otherFace {
				continue
			}
			require.Equal(t, ChannelOf(typ), ChannelOf(other),
				"同面（%d）的 %q 与 %q 必须同通道：面是同通道内的细分，不是跨通道的聚合", face, typ, other)
		}
	}
}

// TestUpstreamFacePartition 钉住整张**面划分**：同面集合恰好是四组，且跨组一律 false。
//
// 它是「唯一消费形状」的语义锁：`SameUpstreamFace` 而不是任何位比较。历史缺口每一种
// 都在这里有一格——
//   - 比 BPS 位：`codex-oauth ↔ siwc` 与 `bps ↔ siwc` 会绿；
//   - 比 LoginOnly 位：`bps ↔ siwc` 会绿；
//   - 直接比 `UpstreamFace()` 的零值：非法类型会与静态面绿。
//
// 逐对全枚举（7×7）而不是只列被拒的几格：只列黑名单时，新增一个面/类型最容易漏的
// 恰恰是「它跟谁同面」这一侧。
func TestUpstreamFacePartition(t *testing.T) {
	// 手抄的同面分组（与 TestFaceFrozen 的逐类型字面量互为冗余：这里锁集合，那里
	// 锁单值；两边一起改错才会同时绿）。
	groups := map[Face][]Type{
		FaceStaticKey:    {TypeAPIKey, TypeResponsesSpecial, TypeCustom},
		FaceCodexBackend: {TypeCodexOAuth, TypeCodexPAT},
		FaceBPS:          {TypeBPS},
		FaceSIWCPlatform: {TypeSIWC},
	}

	// ① 分组必须覆盖全部已知类型，且每个类型恰好出现一次（漏登记 = 少锁一格）。
	seen := make(map[Type]Face, len(typeCapsTable))
	for face, types := range groups {
		for _, typ := range types {
			require.NotContains(t, seen, typ, "%q 同时出现在两个同面分组里", typ)
			seen[typ] = face
			require.Equal(t, face, typ.UpstreamFace(), "%q 的手抄分组与 UpstreamFace 不符", typ)
		}
	}
	require.Len(t, seen, len(typeCapsTable), "手抄分组必须覆盖全部已知类型（漏一个就少锁一格）")

	// ② 逐对全枚举：同组 ⇔ SameUpstreamFace 为真。
	for _, a := range KnownTypes() {
		for _, b := range KnownTypes() {
			same := seen[a] == seen[b]
			require.Equal(t, same, a.SameUpstreamFace(b),
				"%q ↔ %q：同面=%v（SameUpstreamFace 是唯一消费形状，不得退化成位比较）", a, b, same)
		}
	}

	// ③ 具体边界（spec 的放行/拒绝清单，逐条显式写出来——上面那条是全枚举的机器
	// 结论，这一组是人读的契约）。
	allowed := [][2]Type{
		{TypeCodexOAuth, TypeCodexPAT}, // 既有行为：同 codex 后端面
		{TypeCodexPAT, TypeCodexOAuth},
		{TypeAPIKey, TypeCustom}, // 既有行为：同静态面
		{TypeAPIKey, TypeResponsesSpecial},
		{TypeCustom, TypeResponsesSpecial},
		{TypeBPS, TypeBPS}, // 同一类型自身
		{TypeSIWC, TypeSIWC},
	}
	for _, pair := range allowed {
		require.True(t, pair[0].SameUpstreamFace(pair[1]), "%q ↔ %q 必须放行", pair[0], pair[1])
	}
	rejected := [][2]Type{
		{TypeCodexOAuth, TypeSIWC}, // 同通道跨面
		{TypeCodexPAT, TypeSIWC},
		{TypeSIWC, TypeCodexOAuth},
		{TypeSIWC, TypeCodexPAT},
		{TypeBPS, TypeSIWC}, // 两个不同的登录专属面
		{TypeSIWC, TypeBPS},
		{TypeBPS, TypeCodexOAuth},
		{TypeBPS, TypeCodexPAT},
		{TypeAPIKey, TypeCodexOAuth},
		{TypeCustom, TypeCodexPAT},
		{TypeResponsesSpecial, TypeBPS},
	}
	for _, pair := range rejected {
		require.False(t, pair[0].SameUpstreamFace(pair[1]), "%q ↔ %q 必须拒绝（跨上游面）", pair[0], pair[1])
	}

	// ④ 非法类型恒 false——**包括两侧相同**：零值 face 恰好是 FaceStaticKey，若
	// SameUpstreamFace 漏掉 Valid() 守卫，`bogus ↔ api_key` 与 `bogus ↔ bogus` 都会
	// 被判成同面，围栏在脏数据上静默失效。
	invalid := []Type{"", "bogus", "codex_oauth"}
	for _, a := range invalid {
		for _, b := range KnownTypes() {
			require.False(t, a.SameUpstreamFace(b), "非法类型 %q ↔ %q 必须 false", a, b)
			require.False(t, b.SameUpstreamFace(a), "%q ↔ 非法类型 %q 必须 false", b, a)
		}
		for _, b := range invalid {
			require.False(t, a.SameUpstreamFace(b),
				"非法类型 %q ↔ %q 必须 false：零值面相同不代表同面", a, b)
		}
	}
}

// TestUpstreamFaceOfInvalidType 表外类型落到零值面 FaceStaticKey——与 ChannelOf 的
// 零值语义一致，但**不**等于「被当成静态面」：比较入口对非法类型恒 false（见
// TestUpstreamFacePartition ④）。这里单独钉住投影本身，防止有人为了让比较更严格而
// 把 UpstreamFace 改成返回第五个「未知面」常量——那会让零值语义与通道分叉。
func TestUpstreamFaceOfInvalidType(t *testing.T) {
	for _, typ := range []Type{"", "bogus", "codex_oauth"} {
		require.Equal(t, FaceStaticKey, typ.UpstreamFace(), "%q 不在表内 → 零值面", typ)
	}
}

// TestChannelOfInvalidType 表外（非法）类型落到 ChannelStaticKey——与原先
// if/else-if/else 的 else 分支严格等价，而且**不是 fallback**：通道是零值，但
// Valid() 必须拒绝，credentialFor 会在取凭据前显式报错，不会拿静态 key 路径把非法
// 类型洗白。
func TestChannelOfInvalidType(t *testing.T) {
	for _, typ := range []Type{"", "bogus", "codex_oauth"} {
		require.Equal(t, ChannelStaticKey, ChannelOf(typ), "%q 不在表内 → 零值通道", typ)
		require.False(t, typ.Valid(), "%q 必须被 Valid() 拒绝", typ)
	}
}

// TestCapsTablesSplitByAxis 钉住「拆表」本身：哪一列属于哪条轴、两张表的键集合恰好是什么。
//
// 断言的**不是** AST 形状，而是类型系统 + 运行时集合：
//   - channelCapsTable 的键类型是 Channel ⇒ `map[Type]channelCaps` 根本编译不过，
//     「把类型塞进通道表」在编译期已被排除；
//   - 运行时键集合必须恰好是三个合法 Channel（空表或漏一行都红）；
//   - 每个类型的 ch 都必须在通道表里有行——这是拆表**新引入**的缺口：新通道只加常量、
//     不加通道行，ValidAccountExt 会静默恒 false（零值），而不是报错；
//   - typeCapsTable 的键集合必须恰好等于 golden 的类型集合（加/删类型漏改 golden 即红）。
func TestCapsTablesSplitByAxis(t *testing.T) {
	// ① 键类型（类型系统层面的事实，运行时再复述一次，防「顺手换成 map[string]」）。
	require.Equal(t, reflect.TypeOf(Channel(0)), reflect.TypeOf(channelCapsTable).Key(),
		"channelCapsTable 的键必须是 Channel：键就是通道，Type 不能进来")
	require.Equal(t, reflect.TypeOf(channelCaps{}), reflect.TypeOf(channelCapsTable).Elem())
	require.Equal(t, reflect.TypeOf(Type("")), reflect.TypeOf(typeCapsTable).Key(),
		"typeCapsTable 的键必须是 Type：逐类型声明的只有类型级列")

	// ② 通道表键集合 == 三个合法 Channel，且非空。
	wantChannels := []Channel{ChannelStaticKey, ChannelCodex, ChannelBPS}
	require.NotEmpty(t, channelCapsTable, "channelCapsTable 为空：ValidAccountExt 会对全类型恒 false")
	require.Len(t, channelCapsTable, len(wantChannels), "channelCapsTable 的键必须恰好是三个合法 Channel")
	for _, ch := range wantChannels {
		_, ok := channelCapsTable[ch]
		require.True(t, ok, "channelCapsTable 缺 %d 这一行", ch)
	}

	// ③ 每个类型的通道都有通道行（拆表后新增的静默缺口）。
	for typ, c := range typeCapsTable {
		_, ok := channelCapsTable[c.ch]
		require.True(t, ok,
			"%q 的通道 %d 在 channelCapsTable 里没有行：ValidAccountExt 会静默走零值 false", typ, c.ch)
	}

	// ④ 类型表键集合 == golden 类型集合（逐键双向断言，不是只比长度——长度相等的一对
	// 增删仍然会漏）。
	require.Len(t, typeCapsTable, len(typeBehaviorGolden), "typeCapsTable 与 golden 的类型集合必须一致")
	for typ := range typeBehaviorGolden {
		_, ok := typeCapsTable[typ]
		require.True(t, ok, "%q 在 golden 里但不在 typeCapsTable 里", typ)
	}
}

// 这里曾有一条 TestCapsColumnInvariants（对 capsTable 求「跨列不变量」）。caps 塌到
// 2 列（ch + validTplExt）后它不可重建：其余 4 个能力位已不存在，而剩下的两列之间
// **没有**函数关系——api_key（validTplExt=false）与 responses-special / custom
// （true）的 ch 同为 ChannelStaticKey。任何「ch ⇔ validTplExt」的断言都是错的，
// 所以不接受「保留仍成立的部分」这种空话，整条删除。
//
// S3b 拆两表后，这条的替代品**不是**又一条跨列不变量，而是结构：validAcctExt 已搬进
// `map[Channel]channelCaps`，「通道是 static、却声明账号 ext 可用」在类型上不可表达
// （见 TestCapsTablesSplitByAxis）；剩下的列（ch / face / validTplExt /
// supportsContinuation / loginOnly / oauthColumns）之间仍然没有函数关系，不复活那条
// 断言（例如 codex-pat 与 codex-oauth 同通道、同 validTplExt，却一个 pat 单列、一个
// oauth 三列）。
//
// 代价与接受理由：**golden 是唯一的跨类型锁**——表与 golden 被同步改错时不再有第二
// 把锁。补偿它的是 TestPredicatesOnUnknownType：那条锁的是表外语义（golden 不覆盖
// 的维度），恰是通道派生最容易翻车的地方。

func TestSupportsManagedFiles(t *testing.T) {
	for typ := range typeBehaviorGolden {
		require.Equal(t, typ == TypeAPIKey, SupportsManagedFiles(typ), "%q", typ)
	}
	require.False(t, SupportsManagedFiles(""))
	require.False(t, SupportsManagedFiles("unknown"))
}

// TestHasUsageFace 上游额度面（`HasUsageFace` = `face` 列的投影）逐类型：**只有**
// Codex 后端面有额度端点（`wham/usage`），平台面/静态面/BPS 面都没有。
//
// 为什么单独立一条（golden 已经覆盖同一格）：golden 是"表 == 手抄副本"，而这条钉的是
// **消费语义**——siwc 是唯一的反例格（codex 通道 + oauth 列组 + 平台面 ⇒ false），
// 两种最自然的错法（"通道是 codex 就算有额度面"、"有 oauth 列组就算有额度面"）都只在
// 这一格显形，而它们会让控制台对 SIWC 账号继续显示"上游不可用"（spec F4 的生产症状）。
func TestHasUsageFace(t *testing.T) {
	for _, tc := range []struct {
		typ  Type
		want bool
		why  string
	}{
		{TypeCodexOAuth, true, "codex 后端面：额度端点在此"},
		{TypeCodexPAT, true, "同上：pat 与 oauth 同面，额度端点可用"},
		{TypeSIWC, false, "平台面：wham/usage 恒 401（spec F1 实测）⇒ 无额度面"},
		{TypeBPS, false, "BPS 面：没有该端点"},
		{TypeAPIKey, false, "静态 key 面：没有该端点"},
		{TypeCustom, false, "静态 key 面：没有该端点"},
		{TypeResponsesSpecial, false, "静态 key 面：没有该端点"},
		{Type(""), false, "非法/空类型：零值面不是 Codex 后端面（谓词恒 false）"},
		{Type("bogus"), false, "未注册类型：同上"},
		{Type("codex_oauth"), false, "历史拼写（连字符变下划线）不在表里：同上"},
	} {
		require.Equal(t, tc.want, tc.typ.HasUsageFace(), "%q.HasUsageFace：%s", tc.typ, tc.why)
	}

	// 与面轴的等价关系必须逐类型成立（不是只对上面几个样本成立）：额度面是面列的
	// 投影，任何"另起一位"的实现都会在这里与原列漂移。
	for typ := range typeCapsTable {
		require.Equal(t, typ.UpstreamFace() == FaceCodexBackend, typ.HasUsageFace(),
			"%q：HasUsageFace 必须恒等于 face == FaceCodexBackend", typ)
	}
}

func TestSupportsMedia(t *testing.T) {
	const all = MediaAudio | MediaVideo | MediaEnvelope
	for _, tc := range []struct {
		typ  Type
		pass Media
	}{
		{TypeAPIKey, all}, {TypeResponsesSpecial, all}, {TypeCustom, all},
		{TypeCodexOAuth, all}, {TypeCodexPAT, all}, {TypeSIWC, MediaAudio},
		{TypeBPS, 0}, {"", 0}, {"unknown", 0},
	} {
		require.Equal(t, tc.pass, tc.typ.MediaCapabilities(), "type %q", tc.typ)
		for needs := Media(0); needs <= all; needs++ {
			require.Equal(t, needs&^tc.pass == 0, SupportsMedia(tc.typ, needs), "type %q, needs %d", tc.typ, needs)
		}
		require.False(t, SupportsMedia(tc.typ, all+1), "unknown features are never proven")
	}
}

// TestSupportsConversationBook 会话簿能力位逐类型：**只有** Codex 后端面能参与
// 会话簿（`codex:conv:*` / `codex:turn:*`）。
//
// 为什么单独立一条（golden 不覆盖这一位）：它是 `face` 列的派生投影，而"派生"最容易
// 被写成"通道投影"——`ChannelOf(t)==ChannelCodex` 会把 siwc 也算进来，于是带对话标识
// 的平台面请求走上会话路径，SDK 以 `ErrSIWCProfileUnsupported` 拒绝整条连接（客户端
// 5xx）。siwc 是唯一同时满足「codex 通道」与「无会话簿」的格子，本用例把它钉成真值表。
func TestSupportsConversationBook(t *testing.T) {
	for _, tc := range []struct {
		typ  Type
		want bool
		why  string
	}{
		{TypeCodexOAuth, true, "codex 后端面：会话簿与 turn-state 都在这条面"},
		{TypeCodexPAT, true, "同上：pat 与 oauth 同面"},
		{TypeSIWC, false, "OpenAI 平台面（store=false）：SDK 显式拒绝平台面 + WithConversation"},
		{TypeBPS, false, "BPS 面：端点/会话全归 bps-sdk，不走 codex 会话簿"},
		{TypeAPIKey, false, "静态 key 面：没有会话概念"},
		{TypeCustom, false, "静态 key 面：同上"},
		{TypeResponsesSpecial, false, "静态 key 面：同上"},
		{Type(""), false, "非法/空类型：零值面不是 Codex 后端面（谓词恒 false）"},
		{Type("bogus"), false, "未注册类型：同上"},
		{Type("codex_oauth"), false, "历史拼写（连字符变下划线）不在表里：同上"},
	} {
		require.Equal(t, tc.want, tc.typ.SupportsConversationBook(), "%q.SupportsConversationBook：%s", tc.typ, tc.why)
		// 函数形转发与方法形必须逐类型一致（同一判据的两种拼写）。
		require.Equal(t, tc.want, SupportsConversationBook(tc.typ), "%q：包级转发与方法形必须一致", tc.typ)
	}

	// 与 HasUsageFace 同源（都投影 face 列）：逐类型一致，任何"另起一位"的实现都会漂移。
	for typ := range typeCapsTable {
		require.Equal(t, typ.HasUsageFace(), typ.SupportsConversationBook(),
			"%q：会话簿能力位必须恒等于 face == FaceCodexBackend（与 HasUsageFace 同源）", typ)
	}
}

// TestConversationBookCapabilityIsNotContinuation 钉住「会话簿 ≠ 续接」：两个能力位
// 各自独立，替身类型证明它们在**表结构上**可以取任意组合（照
// TestContinuationCapabilityIsNotChannel 的替身手法）。
//
// 为什么要这条：两个位今天对所有真实类型同值（codex 后端面两真、其余两假），所以
// 任何"用其中一位推导另一位"的实现都会全绿——直到出现第一个只满足一半的类型
// （例如"能续接但平台面不写会话簿"或反之）。替身把这个组合变成可执行的判据。
func TestConversationBookCapabilityIsNotContinuation(t *testing.T) {
	// ① codex 后端面但**不支持续接**：会话簿可用、续接不可用。
	const bookOnly Type = "codex-future-book-no-continuation"
	typeCapsTable[bookOnly] = typeCaps{ch: ChannelCodex, face: FaceCodexBackend, validTplExt: true, supportsContinuation: false}
	t.Cleanup(func() { delete(typeCapsTable, bookOnly) })
	require.True(t, bookOnly.SupportsConversationBook(), "面是 codex 后端面 ⇒ 会话簿可用")
	require.False(t, bookOnly.SupportsContinuation(), "替身的能力位是 false —— 两位必须独立")

	// ② 静态面但**声明支持续接**：续接可用、会话簿不可用（反方向的同一证明）。
	const contOnly Type = "static-future-continuation-no-book"
	typeCapsTable[contOnly] = typeCaps{ch: ChannelStaticKey, face: FaceStaticKey, validTplExt: true, supportsContinuation: true}
	t.Cleanup(func() { delete(typeCapsTable, contOnly) })
	require.False(t, contOnly.SupportsConversationBook(), "面不是 codex 后端面 ⇒ 会话簿不可用")
	require.True(t, contOnly.SupportsContinuation(), "替身的能力位是 true —— 两位必须独立")
}

func TestConvertedResponsesTransport(t *testing.T) {
	want := map[Type]bool{
		TypeAPIKey: true, TypeResponsesSpecial: true, TypeCustom: true,
		TypeCodexOAuth: true, TypeCodexPAT: true, TypeSIWC: true, TypeBPS: false,
	}
	require.Len(t, want, len(typeCapsTable))
	for typ, supported := range want {
		require.Equal(t, supported, typ.SupportsConvertedResponses(), "%s", typ)
	}
}

// TestPredicatesOnUnknownType 表外类型（非法/未注册）上，**13 个布尔谓词全部必须
// false**——逐谓词显式枚举，不写「全部谓词」的模糊断言。
//
// 为什么单独锁：拆表后通道轴谓词仍全部由 typeCapsTable 的 ch 派生，而 ChannelOf 的零值
// 正是 ChannelStaticKey（它在 channelCapsTable 里有一行真实记录，不是「查不到」）。
// 最容易的错法是把 ok 守卫丢掉、写成 ChannelOf(t) == ChannelStaticKey——那会让
// UsesStaticKey() 对非法类型从 false 翻成 true；而 service/account.go:45,221 拿它决定
// upstream_key 是否必填，**没有** Valid() 前置守卫，是真实的行为变化。LoginOnly 同一条
// 契约：表外类型一旦被判成「登录专属」，通用创建面会对未知类型给出错误的 400 文案。
// UsesOAuthColumns 同理：表外类型一旦被判成「oauth 列组」，批量导入会把 oauth 材料写进
// `codex_pat_key`（或反过来把 pat 写进 oauth 三列），而两侧都不报错。
// golden 只覆盖表内 7 个类型，抓不到这一类。
func TestPredicatesOnUnknownType(t *testing.T) {
	predicates := []struct {
		name string
		fn   func(Type) bool
	}{
		{"Valid", Type.Valid},
		{"ValidTemplateExt", Type.ValidTemplateExt},
		{"ValidAccountExt", Type.ValidAccountExt},
		{"IsCodex", Type.IsCodex},
		{"IsBPS", Type.IsBPS},
		{"IsResponsesProvider", Type.IsResponsesProvider},
		{"UsesStaticKey", Type.UsesStaticKey},
		{"SupportsContinuation", Type.SupportsContinuation},
		{"LoginOnly", Type.LoginOnly},
		{"UsesOAuthColumns", Type.UsesOAuthColumns},
		{"HasUsageFace", Type.HasUsageFace},
		{"SupportsConversationBook", Type.SupportsConversationBook},
		{"SupportsConvertedResponses", Type.SupportsConvertedResponses},
	}
	for _, unknown := range []Type{"", "bogus", "codex_oauth"} {
		for _, p := range predicates {
			require.False(t, p.fn(unknown), "%q.%s：表外类型必须 false（ok 守卫）", unknown, p.name)
		}
	}
}

// TestIdentityGroupOnUnknownType IdentityGroup**不是**布尔谓词，单独一档：表外类型
// 只与自己同组，不许被并进 Codex 组或 BPS 组（那会让非法类型的账号去重作用域命中
// 真实账号）。
func TestIdentityGroupOnUnknownType(t *testing.T) {
	require.Equal(t, []Type{Type("")}, Type("").IdentityGroup())
	require.Equal(t, []Type{Type("bogus")}, Type("bogus").IdentityGroup())
	require.Equal(t, []Type{Type("codex_oauth")}, Type("codex_oauth").IdentityGroup())
}

// typePredicateMethods 是本轮保留签名的三个谓词（84 处调用点零改动）。它们是**只读
// 投影**，不许成为新判定的样板。
var typePredicateMethods = map[string]bool{
	"IsCodex":             true,
	"IsBPS":               true,
	"IsResponsesProvider": true,
}

// typeNameFragments 出现在函数名里即视为「按类型判定的新入口」。
var typeNameFragments = []string{"Codex", "BPS", "ResponsesProvider"}

// TestCredentialPkgOwnsNoTypePredicateHelper 反向门禁：堵「在 credential 包加个
// helper，让 proxy 合法地按类型分支」这条路——那会让 proxy 的单通道收口形同虚设，
// 只是把散落的分支搬了个家。
//
// 规则：① 方法：除三个既有谓词外不得再有 Is* 形态的新谓词；② 方法名与包级导出函数名
// 都不得含 Codex / BPS / ResponsesProvider。
//
// 已知残余（名字型门禁的固有边界，靠 review 兜底，不假装已覆盖）：
//   - 换名：如 `NeedsSDKEntry`，既无 `Is` 前缀也不含三段名，本门禁放行；
//   - 挪包：把 helper 放到别的包（如 `internal/domain`），本门禁只扫本包，放行。
func TestCredentialPkgOwnsNoTypePredicateHelper(t *testing.T) {
	names := credentialSourceFiles(t)
	hit := func(name string) (string, bool) {
		for _, frag := range typeNameFragments {
			if strings.Contains(name, frag) {
				return frag, true
			}
		}
		return "", false
	}
	for _, name := range names {
		fset := token.NewFileSet()
		src, err := os.ReadFile(name)
		require.NoError(t, err)
		af, err := parser.ParseFile(fset, name, src, 0)
		require.NoError(t, err, "解析 %s", name)
		for _, decl := range af.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			if fn.Recv != nil {
				if typePredicateMethods[fn.Name.Name] {
					continue
				}
				require.False(t, strings.HasPrefix(fn.Name.Name, "Is"),
					"%s：新增谓词方法 %s——类型的形态只由 typeCapsTable/channelCapsTable 投影，不要在 credential 包再开按类型判定的入口",
					fset.Position(fn.Pos()), fn.Name.Name)
				frag, found := hit(fn.Name.Name)
				require.False(t, found, "%s：方法名 %s 含 %q——同上的「按类型分支」入口", fset.Position(fn.Pos()), fn.Name.Name, frag)
				continue
			}
			if !fn.Name.IsExported() {
				continue
			}
			frag, found := hit(fn.Name.Name)
			require.False(t, found, "%s：包级导出函数 %s 含 %q——proxy 会拿它绕过 ChannelOf，单通道收口即失效",
				fset.Position(fn.Pos()), fn.Name.Name, frag)
		}
	}
}

// credentialSourceFiles 列出 internal/credential 全部**非测试** `.go`（排序；扫面为空
// 即失败——空转的门禁比没有门禁更危险）。
func credentialSourceFiles(t *testing.T) []string {
	t.Helper()
	_, self, _, ok := runtime.Caller(0)
	require.True(t, ok)
	entries, err := os.ReadDir(filepath.Dir(self))
	require.NoError(t, err)
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		names = append(names, filepath.Join(filepath.Dir(self), name))
	}
	sort.Strings(names)
	require.NotEmpty(t, names, "internal/credential 非测试源文件为空：扫面在空转")
	return names
}
