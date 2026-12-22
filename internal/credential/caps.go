// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package credential

// Channel 凭据的执行通道：回答「这个类型由谁鉴权」。
//
// 只有一个枚举（不设私有 channel + 导出 Channel 两套，避免来回转换）。
type Channel uint8

const (
	// ChannelStaticKey 静态 upstream_key 直取。**同时是零值**：表外（非法）类型
	// 也落在这里，但那不是 fallback——proxy 的 credentialFor 会先按 Valid() 拒绝
	// 并显式报错。
	ChannelStaticKey Channel = iota
	// ChannelCodex sdkbridge 的 Codex 入口（oauth / pat）。
	ChannelCodex
	// ChannelBPS sdkbridge 的 BPS 入口。
	ChannelBPS
)

// Face 凭据类型的**上游面**：回答「这个类型打哪个上游」，与 Channel 正交。
//
// 为什么需要第二条分发轴：Channel 回答「谁来鉴权」，而 SIWC 与 codex-oauth/codex-pat
// 共用 ChannelCodex（同一 ChatGPT 身份命名空间、同一 `account_ext` 列组），打的上游
// 面却不同——前两者是 codex 后端面，SIWC 是 OpenAI **平台面**（`api.openai.com/v1`，
// `store=false`）。于是「两个类型能不能互换」这个问题**不能**用通道回答：同通道跨面
// 就是 P6b 要收口的那类漏判。
//
// 消费形状只有 `Type.SameUpstreamFace` 一个：调用方**不得**再写
// `t.IsBPS() == o.IsBPS()` 这类**位比较**——位比较把「BPS 与非 BPS」当成唯一的分界，
// 于是 `bps ↔ siwc`（两个不同的面）与 `codex-oauth ↔ siwc`（同通道跨面）都被静默
// 放行。判据一旦落成「面」的相等，新增一个面只需要在 typeCapsTable 里声明，不需要
// 回头修改任何调用方。
type Face uint8

const (
	// FaceStaticKey 静态 upstream_key 直取（api_key / responses-special / custom）。
	// **同时是零值**：表外（非法）类型也落在这里，与 ChannelOf 的零值语义一致。
	// 但任何比较入口都**不**会因此把它当成一个真实面来放行——见 SameUpstreamFace
	// 的 `Valid()` 守卫：零值相同不等于「同一个面」。
	FaceStaticKey Face = iota
	// FaceCodexBackend codex 后端面（codex-oauth / codex-pat）：SDK 带 codex 后端
	// 端点上，支持服务端续接。
	FaceCodexBackend
	// FaceBPS BPS 自有端点（bps）：端点、profile、凭据全部归 bps-sdk。
	FaceBPS
	// FaceSIWCPlatform OpenAI 平台面（siwc）：与 codex 后端同通道、同身份命名空间、
	// 同 oauth 列组，但**不是**同一个上游面。它是「通道不能回答互换性」的现场反例。
	FaceSIWCPlatform
)

// FaceBoundaryHint 是「不可跨上游面」拒绝文案里的**面清单**（唯一一份）。
//
// 三处围栏（service 的单条 PATCH、repository 的批量换模板、repository 的模板改型）
// 共用它：文案若在三个包里各写一遍，「统一措辞」就会随下一次编辑漂移，而这段文字正是
// 运维区分「哪个面被越过」的唯一线索。面清单属于凭据词表，因此放在这里。
const FaceBoundaryHint = "static-key / codex backend / BPS / SIWC platform"

// 能力表拆成**两张**，按「这一列的事实属于哪条轴」切分：
//
//	channelCapsTable  键 = Channel ⇒ 通道级事实，「与通道矛盾的状态」在类型上不可表达
//	typeCapsTable     键 = Type    ⇒ 类型级事实（类型→通道的身份映射 + 与通道无函数关系的列）
//
// 为什么拆：这几位原先散落在 credential.go 的 11 个逐类型 switch 里，加一个类型时漏改
// 任何一处都**静默**落 default——编译器不报错，生产走错分支。收成一张表之后，「漏掉」
// 变成「表里没这一行」：caps_test.go 的 golden 会红。
//
// 为什么还要拆成两张：一张 `map[Type]caps` 允许每个类型各自声明一个「账号 ext 是否可用」
// 位，于是「通道是 static、却声称账号 ext 可用」这种自相矛盾的行在类型上是**可写**的，
// 只能靠逐行肉眼核对。把这一列搬到 `map[Channel]…` 之后，同一通道的全部类型共用一格，
// 矛盾状态不可表达；其余列（face / validTplExt / managedFiles / supportsContinuation /
// loginOnly / oauthColumns）与通道无函数关系，才是真正需要逐类型声明的东西。
//
// 加列前先回答：它是否由通道唯一决定？是 ⇒ 进 channelCapsTable；否 ⇒ 进 typeCapsTable。
//
// channelCaps 是**通道级**事实：键就是 Channel，每个通道恰好一格。
type channelCaps struct {
	// validAcctExt 该通道的账号 ext 子表可用——即非静态通道（今天：codex + bps）。
	// 它是通道属性：同一通道的所有类型对「账号记录能不能挂 ext」不可能有不同答案。
	validAcctExt bool
	// convertedResponses 由通道的 Responses 适配器决定，与服务端续接能力无关。
	convertedResponses bool
}

// channelCapsTable 是通道级事实的唯一真相。**每个合法 Channel 都必须有一行**：
// caps_test.go 的 TestChannelCapsTableCoversEveryChannel 断言键集合恰好是三个
// Channel，并额外断言 typeCapsTable 里出现的每个 ch 在这里都有行——漏一行的后果是
// ValidAccountExt 静默恒 false（零值），而不是报错。
var channelCapsTable = map[Channel]channelCaps{
	ChannelStaticKey: {validAcctExt: false, convertedResponses: true},
	ChannelCodex:     {validAcctExt: true, convertedResponses: true},
	ChannelBPS:       {validAcctExt: true, convertedResponses: false},
}

// SupportsConvertedResponses 仅已知且有转换适配器的通道接受转换后的 Responses。
func (t Type) SupportsConvertedResponses() bool {
	c, ok := typeCapsTable[t]
	return ok && channelCapsTable[c.ch].convertedResponses
}

// typeCaps 是**类型级**事实：与通道无函数关系的列 + 类型→通道的身份映射。
type typeCaps struct {
	// ch 该类型走的执行通道。它在这里不是「通道派生的能力位」，而是**身份**：
	// 每个类型恰有一个通道，ChannelOf 是它的只读投影。通道自身的能力位在
	// channelCapsTable 里，按 ch 查表，不在这一行重复声明。
	ch Channel

	// face 该类型打的上游面（Type.SameUpstreamFace 的唯一数据源）。
	//
	// **加列前先回答「它是否由通道唯一决定？」——否，因此留在 typeCapsTable**：
	// ChannelCodex 里就有两个不同的面（codex-oauth/codex-pat → FaceCodexBackend，
	// siwc → FaceSIWCPlatform）。把它塞进 channelCapsTable 会让「同通道跨面」在类型
	// 上不可表达，而 P6b 要围的正是这一格。反过来说，同**面**的两个类型必然同通道
	// （面集合是通道集合的细分），但同通道不蕴含同面——多对一，所以键只能是 Type。
	//
	// 为什么它是独立的一列而不是从 ch 推导：推导只能得到「同通道」，而围栏问的是
	// 「能否互换」。拿通道当答案会把 `codex-oauth ↔ siwc` 放行（P6 的 F4 遗留缺口），
	// 也会把 `bps ↔ siwc` 放行（两者同为登录专属，但分属两个面）。
	face Face

	// validTplExt 模板 ext 子表可用（与 channel 无函数关系）。
	//
	// 必须独立成列：api_key / responses-special / custom 三者 ch 同为
	// ChannelStaticKey，但只有 api_key 没有模板 ext 子表。
	validTplExt bool

	// managedFiles is narrower than the static-key channel: custom and
	// special Responses providers do not share the Files contract.
	managedFiles bool

	// supportsContinuation 该类型能否用 previous_response_id 做**服务端**续接。
	//
	// 它是**逐 Type 能力位，不是通道投影**：通道回答「这个类型由谁鉴权」，能力回答
	// 「这个类型能不能续接」。今天 codex 通道里已经有一个反例——`TypeSIWC` 走 OpenAI
	// 平台面（`store=false`，无持久续接；SDK 原生 WS 的同连接临时前驱不属于此能力）
	// ⇒ false；其余 codex 类型为 true、
	// 其他通道为 false。这些是**当前取值**，不是不变量：未来的 codex 通道类型（换一种
	// 上游鉴权、却读不回 response id）同样必须能把这一列单独设成 false。调度层的计划
	// 判定读的正是这一列（见 scheduler.PlanContinuationIncompatible），任何把它写成
	// `ChannelOf(t) == ChannelCodex` 的「简化」都会把两条轴重新焊死。
	//
	// 迁到拆分后的表里时它**留在 typeCapsTable**：deliberate——放进 channelCapsTable
	// 就等于承认「能力 = 通道」，而 TestContinuationCapabilityIsNotChannel 用一个
	// codex 通道 + 不支持续接的替身把这条路堵死（TypeSIWC 是第二个真实反例）。
	supportsContinuation bool

	// loginOnly 该类型只能由**专属登录流程**创建（device code / SIWC），通用创建面
	// 必须拒绝：通用创建会建出一行没有任何可用凭据的账号（F18 的历史缺口）。
	//
	// 它同样与通道无函数关系：ChannelBPS 的 bps 与 ChannelCodex 的 siwc 都是登录专属，
	// 而同一通道内的 codex-oauth/codex-pat 可以用批量导入创建 ⇒ 只能逐类型声明。
	// 消费点（service 的 CreateAccount）读 `Type.LoginOnly()`，**不得**在调用方写
	// `t == TypeBPS || t == TypeSIWC` 的字面量分支。
	loginOnly bool

	// oauthColumns 该类型的账号凭据存在 **oauth 三列**（`codex_oauth_token` /
	// `codex_oauth_refresh_token` / `codex_oauth_expires_at`）里，而不是 `codex_pat_key`。
	//
	// 它与通道**几乎**相关但不是通道投影：ChannelCodex 的 codex-pat 就是反例（同通道、
	// 却是 pat 单列），ChannelBPS 的 bps 又是另一个通道里的 oauth 列组类型 ⇒ 只能逐
	// 类型声明。原先的写法是 `t == TypeCodexOAuth || t == TypeBPS || t == TypeSIWC`
	// 三元 OR 链（批量导入的凭据列分支），新增一个 oauth 列组类型时漏改会静默把 oauth
	// 材料写进 pat 列。消费点读 `Type.UsesOAuthColumns()`。
	//
	// 注意它不是「能不能刷新」：SDK 回写与管理员重导是两个入口。重导时 SIWC
	// 必须连 `codex_identity.siwc` 子树一起写（client_id 与 RT 同源）。
	oauthColumns bool
}

// typeCapsTable 是类型级事实的唯一真相：类型集合与这些列只在这里声明一次，方法只做
// 只读投影。包级只读表 ⇒ 热路径纯查表，无构造、无新增分配。
//
// **unknown 语义**：表外类型（含空串）在两张表里都查不到 ⇒ `ok` 为 false ⇒ 全部布尔
// 谓词恒 false（含 UsesStaticKey：ChannelOf 的零值正是 ChannelStaticKey，少了那个
// `ok &&` 守卫，非法类型就会被当成「静态 Key」放行）。拆表不得放松这一点，见
// TestPredicatesOnUnknownType。
//
// 新增类型必须补一行并同步 caps_test.go 的 golden（golden 写死了全矩阵，漏改即红）；
// 新增 Channel 必须补一行 channelCapsTable（覆盖率由结构测试钉住）。
var typeCapsTable = map[Type]typeCaps{
	TypeAPIKey:           {ch: ChannelStaticKey, face: FaceStaticKey, managedFiles: true},
	TypeResponsesSpecial: {ch: ChannelStaticKey, face: FaceStaticKey, validTplExt: true},
	TypeCustom:           {ch: ChannelStaticKey, face: FaceStaticKey, validTplExt: true},
	TypeCodexOAuth:       {ch: ChannelCodex, face: FaceCodexBackend, validTplExt: true, supportsContinuation: true, oauthColumns: true},
	TypeCodexPAT:         {ch: ChannelCodex, face: FaceCodexBackend, validTplExt: true, supportsContinuation: true},
	// SIWC 是 codex 通道的**能力反例**：登录专属 + 不支持持久续接（平台面 store=false）。
	// 它同时是**面**的反例：与上面两行同通道，但 face 是平台面 ⇒ 通道与面必须分开声明。
	TypeSIWC: {ch: ChannelCodex, face: FaceSIWCPlatform, validTplExt: true, loginOnly: true, oauthColumns: true},
	TypeBPS:  {ch: ChannelBPS, face: FaceBPS, validTplExt: true, loginOnly: true, oauthColumns: true},
}

// ChannelOf 返回该类型走的执行通道。
//
// 这是「一个凭据类型怎么分发」的唯一答案：调用方按通道分支，不再按类型谓词分支
// （internal/proxy 里由 AST 门禁禁止直接调 IsCodex/IsBPS/IsResponsesProvider）。
//
// 未知/非法类型 → ChannelStaticKey（零值），与原先 if/else-if/else 的 else 分支严格
// 等价。这不是静默 fallback：credentialFor 对非法类型先按 Valid() 显式报错，不会拿
// 静态 key 路径把它洗白。
func ChannelOf(t Type) Channel { return typeCapsTable[t].ch }

// UpstreamFace 返回该类型打的**上游面**（`face` 列的只读投影）。
//
// 它与 ChannelOf 平级而不是替代它：通道回答「谁来鉴权」（分发用），面回答「打哪个
// 上游」（互换性判定用）。今天 `codex-oauth`/`codex-pat` 与 `siwc` 同通道不同面，所以
// 两个投影都必须能单独查。
//
// 未知/非法类型 → FaceStaticKey（零值），与 ChannelOf 的零值语义一致；这不是把它们
// 收编进静态面——**比较**入口（SameUpstreamFace）对非法类型恒 false，调用方也先按
// Valid() 显式拒绝。
func (t Type) UpstreamFace() Face { return typeCapsTable[t].face }

// HasUsageFace 报告该类型是否有上游额度面：额度端点（`wham/usage`）只存在于
// **Codex 后端面**，平台面/静态面/BPS 面都没有对应端点（实测见
// spec-siwc-quota-error-semantics F1：SIWC 的 AT 打 `/backend-api/wham/usage` 恒
// 401 `rejected_by_access_enforcement`）。
//
// 因此它是 `face` 列的**只读投影**，不是新的一位：控制台「上游额度假红灯」的根因
// 是"把没有额度面的类型也当有"，而不是"缺一个能力开关"——按面派生让新增类型的
// 缺省行为天然正确（表外类型 → 零值 FaceStaticKey ⇒ false，与包内"表外类型布尔
// 谓词恒 false"的既有约定一致，见 TestPredicatesOnUnknownType）。
//
// 消费点唯一的语义后果：`GET /api/admin/accounts/usage` 对无额度面的类型报
// `upstream_error = "unsupported"`（而不是误报 upstream_unavailable），且**不**打
// 上游端点。有额度面的类型永不会出现 unsupported。
//
// ⚠ 别把这句读成「所有 `HasUsageFace()==false` 的类型都会看到 unsupported」：该分支
// 排在 `assembleUpstream` 的凭据组装**之后**，没有 ext 行/没有 token 的账号
// （`api_key`/`custom`/`responses-special`）在更早的 `cred == nil` 分支就返回
// 双 null——`AccountUsageCredential` 对它们返回 `(nil,nil)`。今天的可达集是
// `siwc`（平台面）与 `bps`（BPS 面）：两者都有 ext 行（`validAcctExt` 对 codex/bps
// 通道为 true）且都走 oauth 三列，因此凭据条目存在、面却没有额度端点。
func (t Type) HasUsageFace() bool { return t.UpstreamFace() == FaceCodexBackend }

// SupportsConversationBook 报告该类型能否参与 Codex **会话簿**（`codex:conv:*` /
// `codex:turn:*` 的跨轮次状态）。
//
// 它是 `face` 列的**只读投影**（与 HasUsageFace 同源、同一个表达式），不是新的一位：
// 会话簿只服务 **Codex 后端面**——那里上游真的读写 `previous_response_id` 与
// turn-state。平台面（SIWC）是 `store=false`，不跨连接续接，SDK 对「平台面 +
// WithConversation」是**显式拒绝**（`ErrSIWCProfileUnsupported`）；静态面/BPS 面根本
// 不走 SDK 会话簿。
//
// 为什么由面派生而不是另起一列：新增类型的缺省行为天然正确（表外类型 → 零值
// FaceStaticKey ⇒ false），而"漏声明一位"会让新类型静默获得/失去会话簿语义——
// 那正是调度层 `Selection.Conversation` 的取值来源，错了就是带对话标识的请求
// 要么整条 5xx（SIWC 走会话路径），要么放弃跨轮次状态（codex 面不走）。
//
// 消费点只有一个：调度层的 `bookable`（`attempt_plan_reservation.go`）。
// `internal/proxy` **不得**按凭据类型分支（AST 门禁），也不得复制这条判据——适配层
// 的同款豁免（删除的 `Prepared.IgnoresConversationBook`）就是"第二处判据"的反例。
func (t Type) SupportsConversationBook() bool { return t.UpstreamFace() == FaceCodexBackend }

// SupportsConversationBook 是上面那条**方法**的函数形转发（同一个判据、同一个函数
// 体——不是第二份实现）。
//
// 为什么两种拼写都在：调度层的装配点手里是一枚 `Type` 值（`tpl.CredentialType`），
// 写成 `credential.SupportsConversationBook(tpl.CredentialType)` 才能一眼看出"这里问
// 的是能力位、不是通道位"（同一行的另一半是 `credential.ChannelOf(...)`）。包级函数
// 与 `HasUsageFace` 之类的逐类型谓词共享同一个面判据，因此两条拼写永远不会分叉。
func SupportsConversationBook(t Type) bool { return t.SupportsConversationBook() }

// SameUpstreamFace 报告两个类型是否打**同一个上游面**——「这两个凭据类型能不能互换
// （切模板）/能不能共处（ext 行 vs 模板）」的**唯一消费形状**。
//
// 调用方**不得**再写位比较（`a.IsBPS() == b.IsBPS()`、`a.LoginOnly() != b.LoginOnly()`）：
// 位比较只能表达一条布尔分界，而面至少有四种。历史缺口正是这么来的——
//   - 比 BPS 位 ⇒ `codex-oauth ↔ siwc`（同通道跨面）与 `bps ↔ siwc`（异通道跨面）
//     都被放行；
//   - 比 LoginOnly 位 ⇒ 关掉了前者，却把 `bps ↔ siwc` 放行（两者都登录专属）。
//
// 表外类型（非法/空串）恒 false，**无论两侧是否相同**：零值 face 恰好等于
// FaceStaticKey，若直接比 face 就会让 `bogus ↔ api_key`、甚至 `bogus ↔ bogus` 被判成
// 「同面」。非法类型不出现在任何真实数据里，把它判成「可以互换」只会让围栏在脏数据上
// 静默失效；判成 false 则让它显式失败（与 Valid() 的 fail-closed 同一方向）。
func (t Type) SameUpstreamFace(o Type) bool {
	if !t.Valid() || !o.Valid() {
		return false
	}
	return t.UpstreamFace() == o.UpstreamFace()
}
