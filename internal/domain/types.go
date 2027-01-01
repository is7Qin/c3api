// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// Package domain 定义网关的核心领域类型；业务层（scheduler/proxy/service）只依赖本包。
package domain

import (
	"encoding/json"
	"slices"
	"time"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/modelmap"
	"github.com/is7qin/c3api/internal/statusenum"
)

type RequestFormat string

const (
	FormatOpenAIChat        RequestFormat = "openai-chat"
	FormatOpenAIResponses   RequestFormat = "openai-responses"
	FormatOpenAIResponsesWS RequestFormat = "openai-responses-ws" // Responses WS（Codex 客户端形态）
	FormatAnthropic         RequestFormat = "anthropic"
	// FormatOpenAIImages 图片生成（/v1/images/generations|edits，spec §4.3）：
	// JSON + multipart 双协议；预检查统一价格快照 image 分量（跳过 chat
	// 价预检——预检按格式切换）。落库 format = openai-images——usage_logs.format
	// 无 DB enum（varchar），ent 生成 FormatValidator 客户端面校验（COPY 逐行
	// 校验前置——不扩展则图片行 COPY 恒失败回灌）。
	FormatOpenAIImages RequestFormat = "openai-images"
	// FormatOpenAISearch codex search 端点格式（usage_logs 统一计费模型 spec
	// 2026-08-13）：为 search 按次计费铺路——search = 1 次功能调用（call_count=1）
	// + price_per_call_millis 按次价快照。**本 task 只扩枚举**（Valid/ent 枚举/
	// COPY FormatValidator——不扩展则 search 行 COPY 恒失败回灌，对齐 openai-
	// images 先例）；search 端点接入为独立 task，消费本枚举与 call_count 落账。
	FormatOpenAISearch RequestFormat = "openai-search"
	// FormatGemini Gemini 原生协议客户端（`/v1beta/models/{model}:generateContent` /
	// `:streamGenerateContent`，spec gemini-client-chat §4.1）：落库 format =
	// gemini（usage_logs.format 无 DB enum，ent 生成 FormatValidator 客户端面
	// 校验——不扩展则 COPY 逐行校验恒失败回灌，同 openai-images/openai-search
	// 先例）。本格式**只做客户端面**：模板 supported_formats 不含它（上游
	// gemini 模板是 T3 范围）。
	FormatGemini RequestFormat = "gemini"
)

func (f RequestFormat) Valid() bool {
	switch f {
	case FormatOpenAIChat, FormatOpenAIResponses, FormatOpenAIResponsesWS, FormatAnthropic, FormatOpenAIImages, FormatOpenAISearch, FormatGemini:
		return true
	}
	return false
}

// AccountStatus 账号运行时状态（纯内存调度视图——持久 status 列已随
// intelligent-routing cutover 删除；生命周期 = enabled/failed_at fenced 面，
// 临时健康 = typed throttle/RuntimeHealth）。
type AccountStatus string

const (
	StatusActive    AccountStatus = "active"
	StatusUnhealthy AccountStatus = "unhealthy"
	Status429       AccountStatus = "429"
	StatusDisabled  AccountStatus = "disabled"
)

// Role 用户角色（三级：platform_admin | supplier | user）。spec 2026-10-09：
// supplier 是消费能力的超集（/v1/* 鉴权走 key 快照，与 role 无关）；供应商面
// 可达集 = {supplier, platform_admin}（见 SupplierSurfaceRoles）。
type Role string

const (
	RolePlatformAdmin Role = "platform_admin"
	RoleSupplier      Role = "supplier"
	RoleUser          Role = "user"
)

func (r Role) Valid() bool {
	switch r {
	case RolePlatformAdmin, RoleSupplier, RoleUser:
		return true
	}
	return false
}

// SupplierSurfaceRoles 供应商面可达角色集（**单一事实源**，spec 2026-10-09
// §2.6）：门控（RequireRole）与账号归属值域校验（§2.5）共用同一导出值/函数——
// **不得**在任一处重抄角色名（否则「管理員也可以是供應商」会造成静默囚笼，
// 且新增可达角色时会漂移）。含 platform_admin：管理员要能进入供应商面查看/
// 管理**自己名下**的账号与收益（作用域仍以 JWT 自身 user_id 为准，不互放大）。
func SupplierSurfaceRoles() []Role {
	return []Role{RoleSupplier, RolePlatformAdmin}
}

// CanAccessSupplierSurface 报告角色是否可访问供应商面（= 可达集成员）。
// 门控与归属值域校验的能力谓词。
func CanAccessSupplierSurface(r Role) bool {
	return slices.Contains(SupplierSurfaceRoles(), r)
}

// CanOwnSupplierAccount 登录预检和写入事务内的锁后复核共用同一份资格判据。
func CanOwnSupplierAccount(role Role, status UserStatus) bool {
	return CanAccessSupplierSurface(role) && status == UserStatusActive
}

// UserStatus 用户状态。canonical 定义在 internal/statusenum（Ent schema 与领域层
// 都必须能引用，而 schema 不能依赖本包——见该包的包文档）。别名而非新类型：
// 全部既有调用点与 Valid() 方法保持不变。
type UserStatus = statusenum.UserStatus

const (
	UserStatusActive   = statusenum.UserStatusActive
	UserStatusDisabled = statusenum.UserStatusDisabled
)

// UserSnapshot 用户快照条目（Auth 内存表元素：RequireJWT/adminAuth 共用，
// 单次查找同时取 status+role+token_version——降权即时生效的 role 数据源，
// adminAuth 不再单独信任 claims.Role；token_version 为 JWT 撤销比对源，
// spec 2026-08-25-jwt-password-revocation）。
type UserSnapshot struct {
	Status       UserStatus
	Role         Role
	TokenVersion int64 // 签发时 Claims.Ver 与此不等 → 401（改密撤销）
}

// KeyStatus 客户端 key 状态。canonical 定义在 internal/statusenum（同 UserStatus）。
type KeyStatus = statusenum.KeyStatus

const (
	KeyStatusActive   = statusenum.KeyStatusActive
	KeyStatusDisabled = statusenum.KeyStatusDisabled
)

// ManagementKeyStatus 管理 key（mk-）状态。active = 可用；disabled = 软禁用
// （快照即时 401，可再启用），区别于删除（软删，不可逆撤销）。
// canonical 定义在 internal/statusenum（同 UserStatus）。
type ManagementKeyStatus = statusenum.ManagementKeyStatus

const (
	ManagementKeyStatusActive   = statusenum.ManagementKeyStatusActive
	ManagementKeyStatusDisabled = statusenum.ManagementKeyStatusDisabled
)

// GroupVisibility 组可见性：public 全部用户可选；private 仅授予用户。
type GroupVisibility string

const (
	GroupVisibilityPublic  GroupVisibility = "public"
	GroupVisibilityPrivate GroupVisibility = "private"
)

func (v GroupVisibility) Valid() bool {
	switch v {
	case GroupVisibilityPublic, GroupVisibilityPrivate:
		return true
	}
	return false
}

// SettingType settings 值类型。
type SettingType string

const (
	SettingTypeSwitch SettingType = "switch"
	SettingTypeNumber SettingType = "number"
	SettingTypeString SettingType = "string"
)

func (t SettingType) Valid() bool {
	switch t {
	case SettingTypeSwitch, SettingTypeNumber, SettingTypeString:
		return true
	}
	return false
}

type ErrorType string

const (
	ErrNone      ErrorType = "none"
	Err429       ErrorType = "429"
	Err4xx       ErrorType = "4xx"
	Err5xx       ErrorType = "5xx"
	ErrNetwork   ErrorType = "network"
	ErrAuth      ErrorType = "auth"
	ErrNoAccount ErrorType = "no_account"
	ErrAbort     ErrorType = "abort"
	// ErrTimeout 网关等不到上游产出（SDK WS 读空闲 / 网关 UpstreamStreamTimeout）。
	// 与 ErrNetwork（传输层断开）、ErrAbort（客户端侧结束）分开：前者是「连接
	// 还活着但上游不产出」，冷却策略不同（§5：仅零业务帧时惩罚上游）。
	ErrTimeout ErrorType = "timeout"
	ErrBilling ErrorType = "billing" // 计费拒绝（缺价/余额不足 402）
)

// ErrMsgMaxLen 错误文本域内截断上限（usagelog.error_message varchar(500)
// 与 accounts.last_error 共用；部署故障修复：错误文本留痕但列长度有界）。
const ErrMsgMaxLen = 500

// TruncateErrMsg 把错误文本截断到 ErrMsgMaxLen 字符（按 rune 截断，不拆断
// 多字节 UTF-8）。仅错误分支调用（成功路径不经过），热路径零成本——短文本
// （≤500 字符，含全部 ASCII 错误文案）直接返回不分配。
func TruncateErrMsg(s string) string {
	if len(s) <= ErrMsgMaxLen {
		return s
	}
	r := []rune(s)
	if len(r) <= ErrMsgMaxLen {
		return s
	}
	return string(r[:ErrMsgMaxLen])
}

// ModelMapping 系列是**同名类型别名**，不是新类型：canonical 定义住在中立叶子包
// internal/modelmap（ent 生成代码必须能引用它，而 ent 不许反向依赖本包）。
// 别名保证 Template.ModelMapping 字段的类型、方法集与跨包赋值全部逐字节不变。
type (
	ModelMappingMode  = modelmap.ModelMappingMode
	ModelMappingEntry = modelmap.ModelMappingEntry
	ModelMapping      = modelmap.ModelMapping
)

const (
	ModelMappingModeInvalid  = modelmap.ModelMappingModeInvalid
	ModelMappingModeExplicit = modelmap.ModelMappingModeExplicit
	ModelMappingModeImplicit = modelmap.ModelMappingModeImplicit
)

// ValidateModelMapping 是本包对 modelmap.ValidateModelMapping 的同值别名：
// 包装函数会造出第二份实现，而这里的契约恰好是"同一份校验"。
var ValidateModelMapping = modelmap.ValidateModelMapping

type Template struct {
	ID               int64
	Name             string
	BaseURL          string
	CredentialType   credential.Type            // 模板级：默认 api_key（DB 默认；号池生态类型后续）
	SupportedFormats []RequestFormat            // 模板支持的格式（非空、去重）
	Models           []string                   // 可服务模型集合
	FormatModels     map[RequestFormat][]string // 格式 → 该格式支持的模型列表；未配置 = 全部 Models
	ModelMapping     ModelMapping
	// StripImageTools 模板级图像 tool 剥离开关（template_ext.strip_image_tools
	// 快照合并 消费；所有带 ext 行的类型公共能力）：true = response.create 帧出口
	// 剥离图像工具（tools 数组 + tool_choice 悬挂；input 内嵌 v1 图像内容不做）。
	// 热路径快照布尔读 + 分支零开销；false = 未配置/关闭（nil 与 false 同语义，
	// 快照收敛为 bool）。
	StripImageTools bool
	// Upstream custom 的出站上游修饰（路径 + request_patch，**同一结构体指针**，
	// spec custom-request-patch §5.1/§5.3）：custom 门内一次构造，非 custom 或
	// 无 ext 行 ⇒ nil（陈旧 ext 行的 Paths/Patch 都不生效）。map 8B → 指针 8B：
	// Selection 尺寸不变（264B），快照/磁盘布局零新增字段。
	Upstream *TemplateUpstream
	// CodexResponsesTransport Responses 出站传输（Codex 直连与转换、BPS 直连；
	// template_ext.codex_responses_transport 快照合并值，热路径只读它）。
	// 零值 = 默认 http。**不进 CandidateFingerprint**：指纹变化会击穿在途
	// continuation 的候选缓存，而传输不影响候选集。
	CodexResponsesTransport CodexResponsesTransport
	CreatedAt               time.Time
	UpdatedAt               time.Time
	DeletedAt               *time.Time // 软删除时间戳；nil = 存活（列表/消费路径过滤；GET 单个可查已删）
}

// FormatsFor 模板支持的格式列表。
func (t *Template) FormatsFor() []RequestFormat { return t.SupportedFormats }

// FormatSupports 格式 f 是否支持模型 m。
//
// 判据顺序：① 逐 Type 格式政策行（FormatAllowedFor —— BPS 只允许 resp/resp-ws 等，
// 表外类型放行，语义见该函数注释）；② f ∈ SupportedFormats；③ FormatModels[f]
// 配置了 → m ∈ 列表，未配置 → true。
//
// ① 必须在 ② 之前且**独立于** ②：format_models 的键可以指向一个该类型并不允许的
// 格式（历史行/DB 直改造成），此前的 `IsBPS() && !BPSFormatsOnly` 写法在
// scheduler 的 blanket（model-less）分支上被绕过去了（那条分支只调 tplSupportsFormat），
// 于是 responses-special 的 5 格式行在"无 model"桶上不生效。现在两条路径共用一个判据。
func (t *Template) FormatSupports(f RequestFormat, m string) bool {
	if !FormatAllowedFor(t.CredentialType, f) {
		return false
	}
	if !slices.Contains(t.SupportedFormats, f) {
		return false
	}
	if list, ok := t.FormatModels[f]; ok {
		return slices.Contains(list, m)
	}
	return true
}

// Serves 模型是否在可服务集合（models ∪ format_models 全部列表 ∪ mapping keys）内。
func (t *Template) Serves(m string) bool {
	if slices.Contains(t.Models, m) {
		return true
	}
	for _, list := range t.FormatModels {
		if slices.Contains(list, m) {
			return true
		}
	}
	if _, ok := t.ModelMapping[m]; ok {
		return true
	}
	return false
}

// HasModelSpace 模型空间是否已配置（Models/FormatModels/ModelMapping 任一非空）。
// 空 = 未配置 = 全模型支持（硬白名单语义下归 tier2 兜底桶）。
func (t *Template) HasModelSpace() bool {
	return len(t.Models) > 0 || len(t.FormatModels) > 0 || len(t.ModelMapping) > 0
}

// 账号失效来源（account.failure_source 列）：SDK 运行时判死（凭据经 SDK 权威
// 分类为 fatal）vs 规则引擎判死（依据流量/错误率等，凭据本身未必失效）。usage
// 查询面对失效账号的 upstream_error 标记按来源区分（Q2：sdk → auth_expired；
// rule 非凭据失效 → 不标）。
//
// 第三值 `ineligible` 把「账号不满足资格」从「凭据失效」里分出来：两者的运维动作
// **相反**——`sdk`/`auth_expired` 的正确反应是重新登录/换 key，而资格不足重登
// 不会恢复（恢复路径是换号、调计划或人工 `/recover`），报成 `auth_expired` 会让
// 操作者反复重登一个本来就不该重登的账号。取值沿用 SDK 的类别名
// （`AccountTerminalKind.String()` 的 `ineligible`），与既有短值 sdk/rule 同风格；
// 列无 CHECK 约束（`ent/schema/account.go` 裸 `field.String`）⇒ 无迁移。
const (
	FailureSourceSDK        = "sdk"
	FailureSourceRule       = "rule"
	FailureSourceIneligible = "ineligible"
)

type Account struct {
	ID         int64
	Name       string
	TemplateID int64
	Template   *Template
	// BaseURL 账号级 base_url 覆盖（路由属性，列位于 upstream_key 前——用户
	// 裁决 2026-08-14）：nil = 继承模板 base_url；非空 = 覆盖模板值（api_key/
	// responses-special 静态透传的兜底——模板留空则账号级可补）。DB 恒
	// nil|非空两种形态（create 路径空串归一 nil、批量 "" 落 NULL）。
	BaseURL        *string
	UpstreamKey    string
	MaxConcurrency int
	LastError      *string
	LastUsedAt     *time.Time
	// FailedAt SDK 上报的运行时失效时刻（account.failed_at 列，SDK 接入——
	// 仅此一列；失效原因复用既有 LastError，两原因字段
	// 并存会漂移）：nil = 未失效；非 nil = 账号级终止（凭据永久失效/上游封禁/
	// 判死）的上报时刻。与 Enabled=false 语义分离：disabled = 管理面手动禁用；
	// failed_at = 运行时失效，两者可并存（失效后管理员仍可手动处理；恢复 =
	// 经 /accounts/{id}/recover fenced 端点清 failed_at + last_error）。调度器
	// 快照装载以 failed_at 置运行时 disabled（持久 status 列已删除，摘除的
	// 持久化事实 = failed_at 本身）。
	FailedAt      *time.Time
	FailureSource *string
	Enabled       bool
	FailureEpoch  int64
	// LifecycleRevision 账号生命周期代际（CAS fencing：每次生命周期变化及管理员
	// 凭据替换必须 CAS expectedRevision 并 +1；SDK 内部 OAuth 刷新不增）。
	LifecycleRevision int64
	// IdentityRevision 身份纪元（K）：仅管理面身份类字段写入（spec §2.1 身份类，
	// 含可轮换凭据：上游 key / base_url / template_id / account_ext 凭据面）使
	// 其 +1；SDK 自动 token 刷新（OAuth access token）**不**推进。与
	// LifecycleRevision（C：每次成功写入无条件 +1）职责分离——在途工件
	// （失效持久化/latch/健康门槛/continuation）以 (指纹, K) 判定，纯配置写入
	// 只动 C，不得作废在途判断。
	IdentityRevision int64
	// BPSAuthEpoch 只用于 BPS 持久凭据的 Owner 版本；0 = SQL NULL，沿用 K。
	BPSAuthEpoch int64 `json:"-"`
	// UpstreamCostMultiplierBp 采购成本倍率（basis points：10000 = 1.0x；0 = 免费）。
	// 指针即**写入意图**（与 AccountPatch 同款存在性语义）：nil = 未显式提供 →
	// 落存储默认 ×1（10000）；非 nil = 精确落值——含 0（免费），0 与"未提供"必须
	// 可区分。从存储读回的账号恒非 nil（列为 NOT NULL + 默认），读取走 MultBp。
	UpstreamCostMultiplierBp *int
	CacheDomain              *string
	// SupplierUserID 供应商归属（账号写面 spec 2026-10-09 §2.5）：
	// 0 = 平台自有；非 0 = 归属该 supplier uid。**非身份类**（不推进
	// IdentityRevision）——归属是账务属性，不是路由目标身份（§2.5）。但它是
	// **供给准入门**（§4.6）的静态判据：带归属账号在财务快照未就绪时不得入选
	// 调度 ⇒ 落在静态键（planKey.supplierUserID）内，归属变更即换新叶子。
	SupplierUserID int64
	// ProxyID 沿用单出口列存首项，AdditionalProxyIDs 只存有序尾项；无首项则必须无尾项。
	ProxyID            *int64
	AdditionalProxyIDs []int64 `json:"-"`
	// 代理展开与绑定 ID 同序，缺失/不可见的成员留 nil，不据此判定直连。
	Proxy             *Proxy
	AdditionalProxies []*Proxy `json:"-"`
	CreatedAt         time.Time
	UpdatedAt         time.Time
	DeletedAt         *time.Time // 软删除时间戳；nil = 存活（列表/消费路径过滤；GET 单个可查已删）
	// GroupIDs 写路径（创建/更新）专用：nil = 不设置/不变；非 nil = 替换账号
	// 全部分组（含空数组 = 清空）。读路径忽略——编辑回显走 GetAccountGroups
	// 独立查询（toDomainAccount 不填充该字段）。
	GroupIDs *[]int64
	// Ext 账号类型化鉴权扩展（account_ext 1:1 边；调度器快照加载
	// LoadGroupsAccounts/LoadGroupAccounts 合并——与 Template.StripImageTools
	// 同款快照合并先例，sdk-wiring 定死路线；此后 codex 路由按 Ext
	// 派生 AccountCredential）。其余路径（管理面账号 CRUD 等）无 ext 边 → nil。
	Ext *AccountExt
}

// MultBp 账号采购成本倍率的**读**形态（basis points）：nil（未显式提供）→ 存储
// 默认 ×1；从存储读回的账号恒非 nil，nil 只出现在尚未落库的构造值上。
//
// 刻意做成入参形态而非 *Account 方法：调度器的静态读闭包门按 AST 选择子枚举读路径
// （$S.acc.UpstreamCostMultiplierBp 必须落在 planKey 的字段上），方法调用会把该读
// 路径从门里抹掉，等于让键漏掉一个真实决策输入。
func MultBp(v *int) int {
	if v == nil {
		return 10000
	}
	return *v
}

// TemplateExt 模板类型化扩展配置（template_ext 子表，1:1）：credential_type
// ∈ {responses-special, codex-oauth, codex-pat, custom, bps} 的模板才有 ext 行
// （api_key 主列类型无 ext 行）。模板是共享配置面：只承载类型声明 +
// StripImageTools 公共能力开关（通用）+ custom 的逐格式路径——凭据列组
// （oauth/pat）一律在账号级 account_ext（账号私有）。nil = 未配置（NULL 落库）。
type TemplateExt struct {
	TemplateID      int64
	CredentialType  credential.Type
	StripImageTools *bool // 三类型公共能力开关：模板级图像 tool 剥离（消费）
	// UpstreamPaths 逐格式自定义上游路径（custom 专用）。nil = 未配置（NULL
	// 落库）；空 map 与 nil 等价。键集合与默认值见 spec §4.3。
	UpstreamPaths map[string]string
	// RequestPatch 出站请求修饰器（custom 专用；spec custom-request-patch
	// §2/§5.1）。nil = 未配置（NULL 落库）。ext 读模型是**配置面**的唯一事实；
	// 快照面由 repository.toDomainTemplate 的 custom 门把它与 UpstreamPaths
	// 一起装进 Template.Upstream（同一次构造，§5.3），数据面只读快照里的
	// TemplateUpstream.Patch（P3-P5 消费）。
	RequestPatch *RequestPatch
	// CodexResponsesTransport Responses 出站传输开关（Codex 通道与 BPS 可配置，
	// 其余只接受 ""）。非可空列："" = 未配置 = 默认 http。库里**能**区分
	// `""` 与 `"http"`（两个不同的落库值）；不能区分的是「从未配置」与「显式写入
	// `""`」——二者同形，故无法证明某模板曾设过 ws（spec §11.1 已登记）。
	CodexResponsesTransport CodexResponsesTransport
}

// CodexIdentity is the Codex-only installation projection of the shared
// account_ext.codex_identity envelope. It does not carry other providers' data.
type CodexIdentity struct {
	InstallationID string `json:"installation_id"`
}

// AccountExt 账号类型化鉴权扩展（account_ext 子表，1:1）：credential_type
// ∈ {codex-oauth, codex-pat, siwc, bps}。BPS 复用 OAuth 列组并携带 opaque profile
// projection；不使用 Codex installation。SIWC 同样复用 OAuth 列组，但它的协议材料
// （client_id / device_id / redirect_uri / scope / id_token / earliest_refresh_at）
// 落在 `codex_identity.siwc` 子树里（见下 Identity 段）。字段按作用分组：
// 标识 → 身份（codex_identity jsonb 单列）→ 凭据 → 管理标识。身份含安装级
// InstallationID（UUIDv4 安装级永久；导入时 service NewCodexIdentity() 自动
// 生成并持久化、账号存在期间稳定）与（仅 SIWC）`siwc` 子树；会话级
// session/thread/window 已退役为运行时槽状态（不再持久化）。nil = 未配置。
// 凭据列组按类型约束（service 校验）：oauth 只允许 CodexOAuth* 列组（codex-oauth /
// bps / siwc）；pat 只允许 CodexPATKey。CodexAccountID 为上游账号/空间标识（可留空：
// 导入/单账号保存时自动识别——OAuth token claims 离线解析 / PAT whoami；识别失败时
// 导入行拒绝、单账号保存留空并下次重试）；SIWC 的它就是 id_token 的 `sub`。
//
// SIWC 的两个身份槽不要混用：`installation_id` 是 **codex 通道**的安装身份（域不变量
// 要求非空，SIWC 请求从不发送它）；`siwc.device_id` 才是 SIWC 自己的 host 身份
// （= 上游 agent_host_id）。重登时 device_id 随新授权整体替换，installation_id 则由
// repository.mergeIdentityForWrite 的 SIWC 豁免保住不变。
type AccountExt struct {
	AccountID              int64
	CredentialType         credential.Type
	CodexIdentity          *CodexIdentity `json:"codex_identity"` // 身份四元组（jsonb；nil = 未配置/异常）
	CodexOAuthToken        *string        // 凭据：oauth 访问令牌
	CodexOAuthRefreshToken *string        // 凭据：oauth 刷新令牌
	CodexOAuthExpiresAt    *time.Time     // 凭据：oauth 访问令牌过期时间
	CodexPATKey            *string        // 凭据：pat
	CodexEmail             *string        // 管理标识：账号登录邮箱（导入时人工/上游提供，非自动生成，可空）
	CodexAccountID         *string        // 上游账号/空间标识（可留空——导入/保存时自动识别；识别失败：导入行拒绝、保存留空）
	// BPSProfile is the opaque bps-sdk DeviceProfile JSON stored in the identity
	// envelope. A nil write retains the stored profile; it is not an API response.
	BPSProfile json.RawMessage `json:"-"`
	// BPSAuthEpoch 是叶子构造时从账号行冻结的投影，不是 account_exts 列。
	BPSAuthEpoch int64 `json:"-"`
	// SIWCProfile is the opaque `codex_identity.siwc` subtree (client_id /
	// device_id / redirect_uri / scope / subject / id_token / earliest_refresh_at)
	// projected verbatim from the envelope. A nil write retains the stored
	// subtree (spec §4.3); 空树 = 没有 SIWC 登录材料 ⇒ CredentialFromExt 的
	// SIWC 投影为 nil。它不参与任何 API 响应（`json:"-"`）。
	SIWCProfile json.RawMessage `json:"-"`
	// SnapshotRowXID 只标识快照读到的 ext 行版本（0 未知），仅供诊断，不是凭据或代际围栏。
	SnapshotRowXID int64 `json:"-"`
	// BindingID 是调度快照中的 account_exts.id，转交时随行保留；其他读面为 0。
	BindingID int64 `json:"-"`
}

// CodexImportConfig 导入面 body 级账号配置（作用于本次**新建**账号——已存在
// 行的凭据更新不改配置，与 max_concurrency 同款"仅创建生效"语义）。
// 字段皆可选：nil = 取创建默认（启用 / 账号私有域 / ×1 / 直连 / 调用方默认归属）。
//
// ProxyID **不是三态**（与 accountPatch 的 proxy_id 不同）：导入/登录是创建语义，
// 没有「解绑」可表达。约定同创建面——nil 或 0 = 直连（不落列），>0 = 绑定，
// <0 → 400（validateCodexImportConfig）。绑定谓词与创建面同源（spec-proxy-pool §3.6）。
type CodexImportConfig struct {
	Enabled                  *bool
	CacheDomain              *string
	UpstreamCostMultiplierBp *int // 万分数（10000 = ×1）
	ProxyID                  *int64
	ProxyIDs                 *[]int64 // 与 ProxyID 互斥；nil = 未提供，显式空数组 = 直连
	SupplierUserID           *int64   // 管理面显式目标；重导时只校验匹配，不转属
}

// CodexOAuthImportItem 批量导入 codex-oauth 单行（组合幂等键
// codex_email + codex_account_id；token+refresh 成对必填；expires_at 可选
// 原始 RFC3339 字符串（service 逐行解析——格式错误 → 行级 failed 非整批
// 400；nil = 过期未知 → 401 自愈）；max_concurrency 配置面——nil =
// 缺省 25（导入面裁决覆盖账号表默认 8））。
type CodexOAuthImportItem struct {
	CodexEmail             string
	CodexAccountID         string
	CodexOAuthToken        string
	CodexOAuthRefreshToken string
	CodexOAuthExpiresAt    *string
	MaxConcurrency         *int
}

// CodexPATImportItem 批量导入 codex-pat 单行（组合键同上；pat_key 必填）。
type CodexPATImportItem struct {
	CodexEmail     string
	CodexAccountID string
	CodexPATKey    string
	MaxConcurrency *int
}

// ImportFailedItem 行级失败条目（index = items 原始下标——行级定位契约；
// error 为该行失败原因文案）。
type ImportFailedItem struct {
	Index int
	Error string
}

// ImportResult 批量导入结果（imported 新建 / updated 键存在更新凭据 /
// failed 行级失败——单行失败不毁整批，整批不原子）。
type ImportResult struct {
	Imported int
	Updated  int
	Failed   []ImportFailedItem
}

// CodexUsageSnapshot 账号 codex 额度快照（白名单收敛契约——spec 2026-08-18
// SDK UsageStatus 五块砍四留四——RateLimitReachedType（与 allowed=false
// 重复的派生状态）与瞬时布尔（Allowed/LimitReached/HasCredits/Unlimited/
// OverageLimitReached——5min 缓存下已过时）与 ApproxLocalMessages/
// ApproxCloudMessages（[]any 未定型数组——不进契约）一律不出现）。每块 nil →
// omitempty（上游没返回就不出字段——个人订阅账号可能无 SpendControl、team
// 账号可能无 Credits.Balance；上游返回什么透什么，零填充）。金额字段为字符串
// 不解析（SDK 有意保精度）。快照为尽力视图（展示面参考，非计费依据——真实
// 账本 = usage_logs）。
type CodexUsageSnapshot struct {
	PlanType     string             `json:"plan_type,omitempty"`
	RateLimit    *CodexRateLimit    `json:"rate_limit,omitempty"`    // 窗口用量
	Credits      *CodexCredits      `json:"credits,omitempty"`       // 充值余额
	SpendControl *CodexSpendControl `json:"spend_control,omitempty"` // 消费限额（花了多少）
}

// CodexRateLimit 主窗口用量（ResetAt = SDK Unix 秒 → time.Time，JSON RFC3339；
// 指针 + omitempty——上游主窗口省略 reset_at（Unix 0）→ nil → 不出字段，零填充
// 语义：虚假 0001-01-01T00:00:00Z 不外泄）。
type CodexRateLimit struct {
	UsedPercent int        `json:"used_percent"`
	ResetAt     *time.Time `json:"reset_at,omitempty"`
}

// CodexCredits 充值余额（Balance 金额字符串——如 "12.50"，不解析；指针 +
// omitempty——上游空串 → nil → 不出字段，零填充语义）。
type CodexCredits struct {
	Balance *string `json:"balance,omitempty"`
}

// CodexSpendControl 消费控制额度（Limit/Used/Remaining 金额字符串）。
type CodexSpendControl struct {
	Limit            string `json:"limit"`
	Used             string `json:"used"`
	Remaining        string `json:"remaining"`
	UsedPercent      int    `json:"used_percent"`
	RemainingPercent int    `json:"remaining_percent"`
}

// UsageAgg 账号 usage_logs 区间聚合行（ScanUsageAgg 行形态——统一 usage API
// 查询面 spec 2026-08-18）：单位 int64 原样聚合（USD 换算在 handler 展示边界
// /1e9，temp-balances 先例），不做逐行事后计算。
type UsageAgg struct {
	AccountID   int64
	Requests    int64 // COUNT(*)
	Cost        int64 // SUM(cost)，单位（计费成本）
	RawCost     int64 // SUM(raw_cost)，单位（乘倍率前原始成本）
	TotalTokens int64 // SUM(total_tokens)
}

// AccountUsageUpstreamError 上游快照失败分类标记（upstream_error 枚举——
// sdkbridge 错误分类即映射输入：ErrAuthExpired → auth_expired、
// ErrUpstream → upstream_unavailable；api-key 无凭据/"缺失"恒 nil，不进
// auth_expired）。
//
// `unsupported` 走的是**另一条轴**（spec-siwc-quota-error-semantics D4）：它不来自
// 错误分类，而来自凭据类型本身——`credential.Type.HasUsageFace()` 为 false 的类型
// （平台面/静态面/BPS 面）根本没有上游额度端点，因此没有"快照失败"可报。⚠ 但它的
// **可达集**比"HasUsageFace()==false 的类型集"小得多：该分支在凭据组装与冻结判定
// **之后**，没有可用凭据的账号（api_key / custom / responses-special）在更早的
// `cred == nil` 分支就是双 null，已冻结的账号在冻结分支就返回了 —— 今天真正会看到
// `unsupported` 的是**未冻结**的 siwc 与 bps。
//
// **判定序**（唯一来源在 `handler.assembleUpstream`，别在别处重排）：
//  1. 没有可用凭据（`cred == nil`：api_key / custom / responses-special 等无非 codex
//     ext 行）或额度快照源未装配（`usageSnap == nil`）⇒ 双 null；
//  2. 已冻结（`failed_at` 置位）⇒ 按 `failure_source` 分叉：`ineligible` ⇒
//     "account_ineligible"（账号不满足资格：重登不会恢复，恢复路径是换号/调计划/
//     人工 `/recover`）；`sdk` ⇒ "auth_expired"；`rule` / 空（规则引擎判死，凭据未必
//     失效）⇒ **null**（不标——既有 Q2 行为，误标"凭据失效"会误导运维）；
//  3. 未冻结 + 无额度面（`HasUsageFace() == false`）+ 有凭据条目 ⇒ "unsupported"
//     （不打上游）；
//  4. 有额度面 ⇒ 调端点：成功 ⇒ null；凭据 fatal 类 ⇒ "auth_expired"；其余
//     网络/5xx 类 ⇒ "upstream_unavailable"。
//
// **不变量写成单向 + 反向排他，不是双向**（几种"空"各有来源，写 `⇔` 会假）：
//   - 有额度面的凭据类型**永不**出现 "unsupported"；
//   - 无额度面、**且有凭据条目**的凭据类型只在**未冻结**时恒 "unsupported"——一旦
//     冻结，标记由 `failure_source` 决定（ineligible ⇒ account_ineligible，
//     sdk ⇒ auth_expired，rule/空 ⇒ null）。
type AccountUsageUpstreamError string

const (
	UpstreamErrorAuthExpired         AccountUsageUpstreamError = "auth_expired"         // 凭据失效（sdkbridge fatal 类）
	UpstreamErrorUpstreamUnavailable AccountUsageUpstreamError = "upstream_unavailable" // 网络/5xx 等上游错误（ErrUpstream/其余）
	UpstreamErrorUnsupported         AccountUsageUpstreamError = "unsupported"          // 该凭据类型无上游额度面（Type.HasUsageFace() == false）
	// UpstreamErrorAccountIneligible 账号不满足资格（订阅共享等的计划约束）。
	//
	// **刻意不与 auth_expired 合并**：两者的处置动作相反——凭据失效要重登/换 key，
	// 资格不足重登也不会恢复（换号、调计划或人工 `/recover`）。合并会让操作者对着
	// 一个"重登就好"的提示反复重登。它是 `failure_source = ineligible` 的投影。
	UpstreamErrorAccountIneligible AccountUsageUpstreamError = "account_ineligible"
)

// AccountUsage 账号 usage 视图 item（/api/admin/accounts/usage 统一 usage API 查询
// 面）：Gateway 恒全量（无记录全 0——前端免补零）；Upstream 为 codex 额度快照
// （sdkbridge；无额度面的凭据类型恒 nil）；UpstreamError 为快照失败标记
// （**有额度面的类型**：成功/nil 上游恒 nil——"无上游能力"与"快照挂了"区分；无额度面
// **且有凭据条目**的类型在**未冻结**时恒 "unsupported"，冻结后按 failure_source 定
// （ineligible ⇒ account_ineligible，sdk ⇒ auth_expired，rule/空 ⇒ null），见
// AccountUsageUpstreamError 的判定序）。
type AccountUsage struct {
	AccountID     int64
	Gateway       UsageAgg
	Upstream      *CodexUsageSnapshot
	UpstreamError *AccountUsageUpstreamError
}

type Group struct {
	ID   int64
	Name string
	// Description 分组描述（自由文本，向用户说明该分组用途）。空串 = 无描述
	// （无三态；用户面空描述不渲染次行）。与 name 同口径不设长度上限。
	Description string
	Visibility  GroupVisibility
	// PriceMultiplier 万分数（价格倍率）：组默认 10000 = ×1；0 = 免费。
	// 写路径语义：Create 缺省（nil，service 归一为 10000）恒写入；Update 恒写入
	// （PUT 全量替换）。API 边界（handler/convert.go）与正常值 float64 换算
	// （1.5 ↔ 15000）。
	PriceMultiplier int
	// ProtocolConverts 分组级协议转换方向集合（只补差 消费；多方向并存按
	// 客户端格式命中——**同一客户端格式至多一个方向**，冲突在 service 层 400）：
	// chat 请求走 chat_to_*、anthropic 请求走 mess_to_*、resp 请求走 resp_to_*。
	// 空集合 = off = 不转换（off 不进数组）。
	// 写路径语义：Create 缺省（handler 归一为空数组）恒写入；Update 恒写入
	// （service 校验集合——非法方向/重复方向/同客户端格式多方向 400；显式
	// 空数组 = 清空）。
	ProtocolConverts []ProtocolConvert
	// ServiceTierForce 分组级 service_tier 强制覆盖配置（档位 → 精确模型名
	// allowlist）：nil = 无配置（不强制任何档位）；非 nil = 命中模型时上行
	// service_tier 改写为配置档位。校验/归一在 service 层（非法档位/重复模型
	// 等 400；空列表档位与全空配置归一为 nil）。
	// 写路径语义：Create 缺省（nil）= 不写入；Update 非空写入、nil 清空。
	ServiceTierForce ServiceTierForce
	CreatedAt        time.Time
	UpdatedAt        time.Time
	DeletedAt        *time.Time // 软删除时间戳；nil = 存活（列表/消费路径过滤；GET 单个可查已删）
}

// ProtocolConvert 分组级协议转换方向枚举（补差语义：模板已支持客户端协议 →
// 直接转发零转换；转换仅在协议不匹配时发生）。方向 = 客户端协议 → 模板协议；
// off（不转换）不在枚举内——空集合表达（数组元素 ∈ AllProtocolConverts()；
// 集合校验在 service 层——非法方向/重复/同客户端格式多方向/方向尚未 GA 均 400）。
type ProtocolConvert string

const (
	// ProtocolConvertOff 不转换（空数组语义；不进方向数组，service 归一剔除）。
	ProtocolConvertOff ProtocolConvert = "off"
	// ProtocolConvertChatToResp 客户端 chat → 模板 resp 协议。
	ProtocolConvertChatToResp ProtocolConvert = "chat_to_resp"
	// ProtocolConvertMessToResp 客户端 messages（anthropic）→ 模板 resp 协议。
	ProtocolConvertMessToResp ProtocolConvert = "mess_to_resp"
	// ProtocolConvertRespToMess 客户端 resp → 模板 messages（anthropic）协议。
	ProtocolConvertRespToMess ProtocolConvert = "resp_to_mess"
	// ProtocolConvertChatToMess 客户端 chat → 模板 messages（anthropic）协议。
	ProtocolConvertChatToMess ProtocolConvert = "chat_to_mess"
	// ProtocolConvertMessToChat 客户端 messages（anthropic）→ 模板 chat 协议。
	ProtocolConvertMessToChat ProtocolConvert = "mess_to_chat"
	// ProtocolConvertRespToChat 客户端 resp → 模板 chat 协议。
	ProtocolConvertRespToChat ProtocolConvert = "resp_to_chat"
	// ProtocolConvertGeminiToChat 客户端 Gemini 原生协议 → 模板 chat 协议
	// （spec gemini-client-chat；分期登记：T1 只加本方向，T2/T3 再加其余五个
	// ——契约面只暴露已 GA 的方向，见 matrix D8 评审修订）。
	ProtocolConvertGeminiToChat ProtocolConvert = "gemini_to_chat"
	// ProtocolConvertGeminiToResp 客户端 Gemini 原生协议 → 模板 resp 协议
	// （spec gemini-to-resp T2a：同一客户端格式的第二方向）。
	ProtocolConvertGeminiToResp ProtocolConvert = "gemini_to_resp"
	// ProtocolConvertGeminiToMess 客户端 Gemini 原生协议 → 模板 Messages
	// （anthropic）协议（spec gemini-to-mess T2b：gemini 客户端的第三个目标，
	// 也是全仓第 9 个方向）。
	ProtocolConvertGeminiToMess ProtocolConvert = "gemini_to_mess"
	// ProtocolConvertChatToGemini 客户端 chat → 模板 Gemini 原生协议
	// （spec chat-to-gemini：gemini 首次作为**上游**出现，也是全仓第 10 个方向）。
	// 反方向不在本切片（T3-1/T3-2 的 resp_to_gemini / mess_to_gemini 共用本
	// 切片的 gemini 发射基座 `gemini_req.go` + 响应源适配器 `gemini_source.go`）。
	ProtocolConvertChatToGemini ProtocolConvert = "chat_to_gemini"
	// ProtocolConvertRespToGemini 客户端 Responses → 模板 Gemini 原生协议
	// （spec resp-mess-to-gemini T3-1：与 chat_to_gemini 共用 gemini 上游基座）。
	ProtocolConvertRespToGemini ProtocolConvert = "resp_to_gemini"
	// ProtocolConvertMessToGemini 客户端 Anthropic Messages → 模板 Gemini 原生协议
	// （spec resp-mess-to-gemini T3-2：第三个 gemini 上游源，全仓第 12 个方向）。
	ProtocolConvertMessToGemini ProtocolConvert = "mess_to_gemini"
)

// AllProtocolConverts 全部非 off 方向（声明顺序：4 个既有 + 2 个新增 + gemini 3
// + gemini 作为上游的三个源：chat→gemini / resp→gemini / mess→gemini）。
// 供门禁做穷举断言（Valid/Client/Target/convCallers/Capability 都要覆盖全集），
// 避开"新增方向忘了在某张表里加一行"这类编译器看不见的漏洞。返回新切片，
// 调用方可随意修改。
func AllProtocolConverts() []ProtocolConvert {
	return []ProtocolConvert{
		ProtocolConvertChatToResp,
		ProtocolConvertMessToResp,
		ProtocolConvertRespToMess,
		ProtocolConvertChatToMess,
		ProtocolConvertMessToChat,
		ProtocolConvertRespToChat,
		ProtocolConvertGeminiToChat,
		ProtocolConvertGeminiToResp,
		ProtocolConvertGeminiToMess,
		ProtocolConvertChatToGemini,
		ProtocolConvertRespToGemini,
		ProtocolConvertMessToGemini,
	}
}

func (p ProtocolConvert) Valid() bool {
	switch p {
	case ProtocolConvertChatToResp, ProtocolConvertMessToResp,
		ProtocolConvertRespToMess, ProtocolConvertChatToMess,
		ProtocolConvertMessToChat, ProtocolConvertRespToChat,
		ProtocolConvertGeminiToChat, ProtocolConvertGeminiToResp,
		ProtocolConvertGeminiToMess, ProtocolConvertChatToGemini,
		ProtocolConvertRespToGemini, ProtocolConvertMessToGemini:
		return true
	}
	return false
}

// Client 方向的客户端协议格式（未知/off 方向 → 零值 ""，仅防御）。
func (p ProtocolConvert) Client() RequestFormat {
	switch p {
	case ProtocolConvertChatToResp, ProtocolConvertChatToMess, ProtocolConvertChatToGemini:
		return FormatOpenAIChat
	case ProtocolConvertMessToResp, ProtocolConvertMessToChat, ProtocolConvertMessToGemini:
		return FormatAnthropic
	case ProtocolConvertRespToMess, ProtocolConvertRespToChat, ProtocolConvertRespToGemini:
		return FormatOpenAIResponses
	case ProtocolConvertGeminiToChat, ProtocolConvertGeminiToResp, ProtocolConvertGeminiToMess:
		return FormatGemini
	}
	return ""
}

// Target 方向映射的模板（上游）协议格式（未知/off 方向 → 零值 ""，仅防御）。
func (p ProtocolConvert) Target() RequestFormat {
	switch p {
	case ProtocolConvertChatToResp, ProtocolConvertMessToResp, ProtocolConvertGeminiToResp:
		return FormatOpenAIResponses
	case ProtocolConvertRespToMess, ProtocolConvertChatToMess, ProtocolConvertGeminiToMess:
		return FormatAnthropic
	case ProtocolConvertMessToChat, ProtocolConvertRespToChat, ProtocolConvertGeminiToChat:
		return FormatOpenAIChat
	case ProtocolConvertChatToGemini, ProtocolConvertRespToGemini, ProtocolConvertMessToGemini:
		return FormatGemini
	}
	return ""
}

// User 用户（顶层实体，无租户）。标识 = 邮箱；PasswordHash 为 bcrypt
// DefaultCost(10)（与 sub2api 同参数，存量 hash 可迁移验证）。
// Balance 以**金额最小单位**存储（1 单位 = 1e-9 USD，见 domain.MoneyUnitsPerUSD；
// 管理面 API 展示/输入换算 USD）。
// 价格倍率按组：挂在 group_assignment 上（GroupAssignment.
// PriceMultiplier），用户不同组可有不同倍率——User 无倍率字段。
type User struct {
	ID           int64
	Email        string
	PasswordHash string
	Role         Role
	Status       UserStatus
	// TokenVersion JWT 撤销版本（users.token_version；改密/重置密码原子递增，
	// 登录时写入 Claims.Ver——spec 2026-08-25-jwt-password-revocation）。
	TokenVersion            int64
	MaxConcurrency          int
	Balance                 int64
	BalanceWarningThreshold int64
	CreatedAt               time.Time
	UpdatedAt               time.Time
}

// Key 客户端 API key（独立表，重建 group 内嵌 key 语义）。
type Key struct {
	ID      int64
	UserID  int64
	GroupID int64
	// GroupName 归属分组名（只读投影）：读路径经过滤式 eager-load 回填
	// （组存活时非空；组非存活/未预加载 → 空串，前端回退 `#<GroupID>`）。
	GroupName      string
	Name           string
	KeyRaw         string // 明文常驻（长期可查看/复制；DB 泄露即明文暴露——自托管权衡）
	Status         KeyStatus
	MaxConcurrency int
	Quota          int64 // 累计最终计费金额上限（单位，1 USD = 1e9 单位）；0 = 不限
	QuotaUsed      int64 // 已消耗计费金额（单位；后扣；无额度 key 恒 0）
	CreatedAt      time.Time
	UpdatedAt      time.Time
	DeletedAt      *time.Time // 软删除时间戳；nil = 存活（鉴权/列表过滤；GET 单个可查已删）
}

// HasQuota 是否有额度上限（quota > 0）。热路径门禁/扣减短路标志。
func (k *Key) HasQuota() bool { return k.Quota > 0 }

// ManagementKey 管理 API key（前缀 mk-，独立表；spec 2026-10-09）：管理面
// （/api/user、/api/user/supplier、/api/admin）鉴权，等价于「以 owner 身份登录」——
// 可达 API = owner 角色闭包。明文常驻 key_raw（自托管权衡，与客户端 key 一致，
// 列表页可见）。与 ck- 客户端 key 并存、互不通用。
type ManagementKey struct {
	ID        int64
	UserID    int64 // owner（management_keys.user_id）
	Name      string
	KeyRaw    string // 明文，前缀 mk-
	Status    ManagementKeyStatus
	CreatedAt time.Time
	UpdatedAt time.Time
	DeletedAt *time.Time // 软删除时间戳；nil = 存活（鉴权/列表过滤；GET 单个可查已删）
}

// ManagementKeyMeta 管理 key 鉴权快照条目（Auth 内存表元素：热路径零 DB，
// 仅既有快照读锁；owner 状态由 UserSnapshot 统一校验，fail-closed）。
type ManagementKeyMeta struct {
	ID     int64
	UserID int64
	Status ManagementKeyStatus
}

// AssignmentKey 用户-组关联键（用户专属倍率按组挂载——用户在不同组可有
// 不同倍率；billing.EffectiveMultiplier 按 (userID, groupID) 查专属倍率）。
//
// 它住在值类型层而不是计费层：**存储层要按这个二元组聚合**
// （repository.LoadAssignmentMultipliers 返回 map[AssignmentKey]int），让
// repository 为了一个纯二元组反向依赖计费包是没有道理的。
//
// 字段顺序有语义：`map[AssignmentKey]int{{1, 2}: ...}` 这类**位置字面量**
// 在两个字段同为 int64 时不会因对调而编译报错，只会静默错位。不得重排。
type AssignmentKey struct {
	UserID  int64
	GroupID int64
}

// GroupAssignment private 组的授予记录（用户 ↔ 组多对多）。
// PriceMultiplier 该用户在该组的专属价格倍率（万分数 修正：按组——
// 用户在不同组可有不同倍率）；nil = 未设置 → 用组倍率；0 = 免费。
type GroupAssignment struct {
	ID              int64
	GroupID         int64
	UserID          int64
	PriceMultiplier *int
	CreatedAt       time.Time
}

// Setting 类型化配置（key/type/value；signup_enabled 注册开关等）。
// Min/Max 数值值域（含边界；nil = 无限制）、PolicyValues 字符串枚举值域
// （空 = 不限）——仅注册表条目携带（管理面 UpdateSetting 校验用，护栏
// 前置）；DB 行不落库（读路径由注册表默认兜底合并，见 SettingRepo.GetAll）。
type Setting struct {
	ID           int64
	Key          string
	Type         SettingType
	Value        string
	Min          *int64   // 数值最小值（含）；nil = 无下限
	Max          *int64   // 数值最大值（含）；nil = 无上限
	PolicyValues []string // 字符串枚举值域（如 service_tier 策略 key）；空 = 不限
	UpdatedAt    time.Time
}

// KeyMeta 鉴权快照条目：key + 归属用户的关键门禁字段（Auth 内存表元素，
// repository.LoadKeys 构建；热路径零 DB 读取）。
type KeyMeta struct {
	KeyID   int64
	UserID  int64
	GroupID int64
	// GroupEntitled 组资格（请求期硬生效；guardPipeline 鉴权后、quota 前的一个
	// 分支，/v1/models 与 gemini 发现面同判）：key 所属组此刻对该用户是否可用。
	// **四个来源的并集**（任一命中即 true）：公开（visibility=public） || 直接授予
	// （group_assignments 行存在） || active 组织授予（成员 active 且组织 active）
	// || **订阅授予**（订阅生效状态过 `SubscriptionGrantsEntitlement` 且
	// `subscriptions.group_id` 命中本组）。组软删 ⇒ false（即使已授予）。
	// **零值 = 拒绝（fail-closed）**：装载期由 repository.LoadKeys 算好（快照值），
	// 本实例写路径由 service 的 upsertKeyMetaInMemory 算好；热路径只读这一个 bool
	// （零 DB、零分配）。
	GroupEntitled bool
	KeyStatus     KeyStatus
	KeyMaxConc    int
	UserStatus    UserStatus
	// UserMaxConc 用户级并发上限快照值：**语义 max、0 = ∞**——`users.max_concurrency`
	// 为 0 表示不限（这时订阅 floor 不生效，**不是** max(0,floor)）；否则取
	// `max(users.max_concurrency, 订阅 concurrency_floor)`（只抬不压）。floor 受
	// 订阅状态门控：只有 `SubscriptionGrantsEntitlement` 为真的订阅才抬（pending /
	// expired / canceled 不抬）。本字段是**快照值**：请求期另有低余额钳制与多实例
	// 分摊，floor 不是硬保证。
	UserMaxConc int
	HasQuota    bool
	Quota       int64 // 累计最终计费金额上限（单位，1 USD = 1e9 单位）；0 = 不限
	QuotaUsed   int64 // 快照值（已消耗计费金额单位，reload 时从 DB 读）；在途扣减走内存计数
	// ProtocolConverts 组级协议转换方向集合快照值：空 = 不转换（热路径
	// 分支零开销）；元素 = 客户端协议 → 模板协议（补差语义，转换器
	// internal/protoconv；多方向按客户端格式命中，同客户端格式多方向已被
	// 创建/更新校验拒绝）。
	ProtocolConverts []ProtocolConvert
	// ServiceTierForce 组级 service_tier 强制覆盖的编译产物（只读共享，nil =
	// 该组无配置）；数据面按客户端请求模型精确匹配，命中时改写上行档位。
	ServiceTierForce *ServiceTierForceMatcher
}

// HostedToolItemTypes 宿主（hosted）工具 item 的类型字面量（Responses
// `output[].type` / `output_item.done.item.type`）——**跨包唯一来源**（spec
// 2026-11-29 hosted-tool-call-billing §4.8/R4.8）。
//
// 消费方两处、判据不同，但类型集合必须一致：
//   - `internal/proxy` 计费分类（classifyOutputItem：web/file 看 status、image 看
//     result）；
//   - `internal/protoconv` 转换丢弃归因（toolItemDropFields：chat/mess 目标无载体
//     ⇒ `tool_item_<type>` 响应面计数）。
//
// 两包各自保留**零分配 []byte 快路径常量**（热路径不能为此引入 string 转换），
// 一致性由两侧测试对本切片逐项钉住——新增第四类必须同时改两侧，漏改任一侧会红。
//
// 只读：调用方不得修改；顺序固定（web → file → image）。
var HostedToolItemTypes = []string{
	"web_search_call",
	"file_search_call",
	"image_generation_call",
}

// ToolCallCounts 宿主（hosted）工具调用拆分计数（spec 2026-11-29
// hosted-tool-call-billing §4.1）：三类按次计费工具的**单次尝试**调用次数。
//
// 只是计费中间态，纯值类型、零分配友好；**不加任何需要价格信息的 helper**
// （解析/钳制/计价全在消费侧，见 proxy.buildLog 的 clampToolCounts 与
// applyBilling 的 callComponent）。
type ToolCallCounts struct {
	WebSearch  int64 // Responses web_search_call / Anthropic server_tool_use.web_search_requests
	FileSearch int64 // Responses file_search_call
	WebFetch   int64 // Anthropic server_tool_use.web_fetch_requests（价 0，但仍计数）
}

// Total 三类合计（CallCount 的宿主工具分量）。
func (c ToolCallCounts) Total() int64 { return c.WebSearch + c.FileSearch + c.WebFetch }

// UsageLog 用量日志：user_id/key_id 为鉴权归属（context 传递，0 = 无）。
// 计费列：Cost 单位（1 USD = 1e9 单位）；BillingTier 请求
// service_tier 归一化值（priority/flex/fast/ultrafast/auto，空 = 未计费路径）；
// 计价失败时改记 no_price（缺价）或 price_overflow（金额超界）。AboveHit
// 任一分量超 above 阈值命中分段；Overdraft 本次扣费透支（负余额）。
// ErrorMessage 错误文本（部署故障修复）：连接级 err.Error() / 4xx+ 上游 body，
// 域内截断 500 字符（TruncateErrMsg）；nil = 无错误文本（成功路径恒空）。
// 时间/价格快照（字段序对齐 ent schema）：TTFTMS 首 token 时间毫秒（流式首
// chunk 采集；非流式/失败/无首 token 路径 = nil）；Price*Millis 每 M token 单位
// 单价快照（1 USD = 1e9 单位，pricing 同款单位；applyBilling 填充，零额外
// 查找）——nil = 未计费路径（no_price 防御）；缓存价 nil = 该请求无缓存读或
// 无缓存价。
// 统一计费模型（spec 2026-08-13）：功能调用分量 = CallCount（图片生成 = 张数
// data 长/completed 事件数、search = 1）+ PricePerCallMillis 按单元价快照
// （单位/单元——search 每次 / 图片每张）。**call_count 不入 TotalTokens**
// （功能调用非 token——对齐原 image_count 语义；离线聚合 sum(call_count) = 功能
// 调用量，进 StatBucket.CallCount——spec 2026-08-14 按次调用入桶与展示）。
// 扩义（spec 2026-11-29 hosted-tool-call-billing R6.1）：call_count = **图片张数
// + 宿主工具调用次数**；price_per_call_millis 相应改为「按单元生效均价」（图片/
// 多类工具混合时是加权均价，失真是有意的——Cost 才是权威，见 applyBilling）。
// 图片生成 image token 已并入 InputTokens/OutputTokens（原 image_input/output_tokens 六
// 列删除——image token 价快照列随之删除。ImageCost 分量互斥、按张优先：
// price_per_image 非 nil 时只按「张数 × 每张价」收，不再叠加 image token
// 价；按张列缺省（NULL）才走 img_in/out_tok_per_m。
type UsageLog struct {
	ID           int64
	RequestID    string
	ClientIP     string // 客户端 IP（供应商头按序识别 + RemoteAddr 兜底——proxy.behind_cdn 门控；审计/排障标识，非安全边界；空 = 理论无（提取恒有兜底））
	GroupID      int64  // 0 = 无
	AccountID    int64  // 0 = 无
	TemplateID   int64  // 0 = 无
	UserID       int64  // 0 = 无（鉴权失败/无 key）
	KeyID        int64  // 0 = 无
	Model        string
	MappedModel  string // 空 = 未映射
	Format       RequestFormat
	StatusCode   int
	ErrorType    ErrorType
	ErrorMessage *string // nil = 无错误文本（NULL 落库）
	// CommitState 交付事实（spec-stream-failure-truth §5.2，可空）。取值域 =
	// proxy.CommitState.String() 的四个值（domain 不 import proxy，字面量由
	// proxy 侧写入）：not_sent / sent_ambiguous / upstream_responded /
	// response_started。语义边界 = **网关下行写成功**，不是
	// 「客户端已实际收到」（TCP 缓冲下写成功不对端消费）——计费与统计一律按此
	// 表述。计费判据与 error_type 解耦：error_type == none **或** commit_state ∈
	// {sent_ambiguous, response_started} ⇒ 记 usage_logs。
	// NULL = **未知**（历史行/未接事实的路径）：不得解释为 not_sent 或
	// upstream_responded，不回填、不重判；只可用于「不计费」这一条保守判定。
	CommitState *string
	// AttemptOrdinal 本行所属**尝试序号**（err_logs 的 S3 去重锚；spec 2026-11-18
	// retry-observability §4）。取值 = scheduler.Attempt.Ordinal（恒 > 0）。
	//
	// nil = **未知**，而且这不是「缺失值」的委婉说法：本地拒绝（401/额度/402
	// 预检）、codex 本地拒绝、caller 侧 handled=true 终态都没有 attempt 语义，
	// S3 显示为 ordinal_unknown。只有 failover 循环内的四处产出点填值（首字节前
	// 客户端取消 / SDK fatal / 循环可见 4xx / 耗尽）。
	// **err_logs 专属**：usage_logs 没有这一列，字段只在 errlog_repo 的投影里被读。
	AttemptOrdinal           *int16
	Stream                   *StreamObservation `json:"-"` // err_logs only; immutable after dispatch
	LatencyMS                int64
	TTFTMS                   *int64 // 首 token 时间毫秒；非流式/失败/无首 token 路径 = nil
	InputTokens              int64  // 输入 token（图片生成含 image input tokens——已并入）
	PriceInputMillis         *int64 // 输入单价快照（每 M token 单位）
	OutputTokens             int64  // 输出 token（图片生成含 image output tokens——已并入）
	PriceOutputMillis        *int64 // 输出单价快照（每 M token 单位）
	TotalTokens              int64  // 含 image tokens、不含 call_count；口径见 proxy.buildLog（gross 输入 + 输出，缓存分量在解析处归一非负）
	CacheReadTokens          int64  // 缓存读取 token（跨协议归一化，sub2api 计费语义）
	PriceCacheReadMillis     *int64 // 缓存读单价快照；nil = 无缓存读或无缓存价
	CacheCreationTokens      int64  // 缓存写入 token（OpenAI ephemeral 5m/1h 聚合）
	PriceCacheCreationMillis *int64 // 缓存写单价快照；nil = 无缓存写或无缓存价
	// CacheCreation1hTokens 缓存写入 token 中 **1h TTL** 的子集（spec
	// 2026-12-01-cache-ttl-billing R1.7）：≤ CacheCreationTokens，NOT NULL DEFAULT 0；
	// 历史行为 0。采集唯一来源 = Anthropic usage.cache_creation.ephemeral_1h_input_tokens。
	CacheCreation1hTokens int64
	// PriceCacheCreation1hMillis 1h 缓存写单价快照（单位/1M，**未打折**的价表解析值）。
	// nil 语义 = 本行无 1h 用量 **或** 价表未发布 1h 价（成本已按 5m 价回退）；
	// 0 = 手工显式免费。混合 TTL 行的 PriceCacheCreationMillis 是**生效均价**，
	// 不能用两列逐分量复算 cost——Cost 权威（spec R3.5）。
	PriceCacheCreation1hMillis *int64
	CallCount                  int64  // 功能调用计数：图片张数 + 宿主工具调用次数（web_search/file_search/web_fetch）、search = 1；不入 TotalTokens（功能调用非 token）
	PricePerCallMillis         *int64 // 按单元价**生效均价**快照（**单位/单元**——例外单位，例外于上文"单位/1M"口径——per-call 计费不走 /1e6 除法）；nil = 无按单元分量（含多类工具全部无价）
	// ToolCalls 宿主工具调用拆分（计费中间态，**不落库**；先例 AttemptOrdinal——
	// usage_logs 没有对应列，只在 buildLog→applyBilling 的内存行上存在）。
	// 唯一的落值派生点 = buildLog（CallCount = ImageCalls + ToolCalls.Total()）。
	ToolCalls ToolCallCounts
	// ImageCalls 图片张数（计费中间态，**不落库**；= usageTuple.calls）。
	// 与 ToolCalls 一起把 CallCount 的组成拆成两个可独立计价的单元。
	ImageCalls int64
	Cost       int64 // 单位；错误请求（402/4xx）为 0
	// RawCost 乘倍率前的原始成本（单位；免费组 cost=0 但 raw 有值——"实际消耗"
	// 只有 raw 能看）。回显面投影（本字段无 json tag，对齐 domain 全
	// 结构惯例）。
	RawCost     int64  // 单位；bill 未装配/无价防御路径恒 0
	BillingTier string // priority/flex/fast/ultrafast/auto；空 = 未计费路径
	AboveHit    bool
	Overdraft   bool
	FreeOnly    bool `json:"-"` // 仅靠倍率 0 获准：保留 RawCost，Cost 恒为 0。计价中间态，不落库。
	// Billed 扣费收敛标记（ledger-cursor，spec 2026-08-23）：false=待对账
	// 消费者扣减；true=扣费事务已完成（或出生吸收态——计费关闭/匿名行）。
	// 出生标记由 proxy.routeLog 按 NOT BillingCapture OR UserID<=0 盖章；
	// 翻转为 true 只发生在对账事务内（与 FEFO 扣减同事务原子）。
	Billed bool
	// 供应商收益快照（spec 2026-10-09 §3.3，三列，**无 share_bp**）：
	//   - SupplierUserID：归属 uid 快照（请求选中账号时点捕获），NULL = 平台自有；
	//   - SupplierEarnMillis：收益额快照（单位），floor(cost × share_bp / 10000)；
	//   - SupplierCredited：记账游标出生定态——earn<=0 出生 true（不入消费游标），
	//     否则 false（唯一消费者在自己事务内翻 true）。
	// 归属随选中固定（"归属随选中固定"，非收尾重查）——转属/删除不改在途请求归属。
	SupplierUserID     int64
	SupplierEarnMillis int64
	SupplierCredited   bool
	// 付款主体出生快照（spec 2026-12-12-org-shared-balance §4.3/§5，K2）：
	// `usage_logs.payer_kind` / `payer_id` 的可空成对列。nil,nil = 个人付款
	// （P2 的全部行；组织付款在 P3 才存在）；非 nil = PayerKind 恒 "org"（唯一
	// 值域，0017 的 CHECK 承载）、PayerID = 组织 id（> 0）。
	//
	// **出生冻结**：唯一写点 = proxy 请求元数据盖章（logWithCtx 出生定态，
	// routeLog 之前的同一行构造面）；结算侧**永不重解析**（K2）——组织付款不是
	// 结算时从 membership/钱包倒推的事实，而是请求出生那一刻的决定。
	PayerKind *string
	PayerID   *int64
	CreatedAt time.Time
}

// LedgerRow 计费游标消费行（usage_logs 未扣子集的瘦身投影；spec-f2-ledger-cursor
// 冻结契约）：FetchUnbilledBatch 返回、结算语句按 UserID 聚合消费。
type LedgerRow struct {
	ID          int64
	UserID      int64
	Cost        int64
	Model       string
	BillingTier string // priority/flex/fast/ultrafast/auto；空 = 未计费路径
	CallCount   int64
	Format      string
}

// UserBalance 定向余额对（结算语句 debited/forced RETURNING (uid, balance_after)；
// spec-f2opt-settlement §一）：保住 Balances 定向 Set 的预检
// 新鲜度（10s Reload 间隙 fail-closed 预检依赖它）。
type UserBalance struct {
	UserID  int64
	Balance int64
}

// SettlementSummary 单车道结算语句结果（spec-f2opt-settlement 三车道拓扑；计数
// 守卫 + 定向余额对）。BatchRows/Marked 由仓库侧做 marked==batch 计数比对守卫
// （不齐 = 并发标记 → 整事务回滚重放）；Quarantined 为幽灵用户行数（跳扣仍标记
// ——不变量 尾语义）；Balances 为真实用户的 (uid, balance_after) 对。
type SettlementSummary struct {
	BatchRows       int64 // 批行数（usage_logs 取出）
	DebitedUsers    int64 // 条件扣命中用户数
	ForcedUsers     int64 // 透支补刀用户数
	Marked          int64 // 标记行数（守卫要求 == BatchRows）
	Quarantined     int64 // 幽灵/隔离行数（零扣费标记退出游标）
	Balances        []UserBalance
	BalanceWarnings []BalanceWarningEvent
}

// StatBucket 小时统计桶（usage_stats 行；离线聚合 worker 的 INSERT 行形态）。
// 请求路径零统计计算（spec 2026-08-14）：usage_stats 只由离线聚合 worker 写入
// （DELETE+INSERT 覆盖语义）——total_latency_ms 已删除（延迟列出局）；TTFT 由
// ttft_total_ms/ttft_count/ttft_max_ms/ttft_hist 四列承载（avg 在查询侧 Go 除；
// ttft_hist 10 档直方图见 stat_repo.go ttftHistBounds）。ttft_hist 为 PG bigint[]
// 数组列——ent 无数组类型（field.Ints 是 JSON 语义），不进 ent schema（carve-out，
// 统计读取面走 pgx 直查扫描）。v2 瘦身（spec 2026-08-23）：维度
// 7→3——account_id/template_id/user_id/is_error 四维删除（实体视角由
// EntityStatBucket/usage_entity_stats 承载；is_error 降为 error_count 测量列
// 语义），唯一键 = (bucket_time, group_id, model)。
type StatBucket struct {
	BucketTime          time.Time // 对齐到小时（UTC）
	GroupID             int64     // 0 = 无
	Model               string
	RequestCount        int64
	ErrorCount          int64
	InputTokens         int64
	OutputTokens        int64
	TotalTokens         int64
	CacheReadTokens     int64   // 缓存读取 token
	CacheCreationTokens int64   // 缓存写入 token
	Cost                int64   // 单位（计费预聚合，花费统计不扫明细）
	RawCost             int64   // 单位（乘倍率前原始成本——免费组 cost=0 但 raw 有值）
	CallCount           int64   // 按次调用：图片生成 = 张数、search = 1（离线聚合 sum(call_count) 直取）
	TTFTTotalMS         int64   // TTFT sum（avg = 查询侧 Go 除 TTFTCount）
	TTFTCount           int64   // TTFT 样本数（仅首 token 流式请求；abort 行含 TTFT 也计入其桶）
	TTFTMaxMS           int64   // TTFT max
	TTFTHist            []int64 // TTFT 直方图 10 档（len = 10；SQL 侧 count(*) FILTER 生成）
}

// EntityStatBucket 实体小时卷积桶（usage_entity_stats 行语义）。
type EntityStatBucket struct {
	BucketTime          time.Time
	EntityType          string // 'account' | 'user' | 'key'
	EntityID            int64
	Model               string
	RequestCount        int64
	ErrorCount          int64
	CallCount           int64
	InputTokens         int64
	OutputTokens        int64
	TotalTokens         int64
	CacheReadTokens     int64
	CacheCreationTokens int64
	Cost                int64
	RawCost             int64
	TTFTTotalMS         int64
	TTFTCount           int64
	TTFTMaxMS           int64
}

// OrgGroupHourlyBucket 组织×分组×UTC 小时卷积桶（`usage_org_group_hourly` 行语义，
// P5 spec §4.1 / §12-P5，K16-③「小时存、日读」）：维度恰两个（org × group）——
// `model` 不进本桶，`(org, model, group)` 三维交叉会爆炸（K16-①）；高基数轴
// （user/key）永不与本桶相交（K16-②）。**写小时桶**的理由：与既有
// usage_stats/usage_entity_stats 完全同形——DELETE+INSERT 范围 = 聚合窗口
// `[delFrom, delTo)`，增量可重算、崩溃重放幂等、每轮成本有界（默认 5m 周期只重算
// 1–2 小时窗口）。**日粒度只在读取面**由 ≤24 个小时桶求和合成：若写日桶，部分日
// 无法被 DELETE+INSERT 覆盖 ⇒ 每轮必须重算「今天 00:00 → now」（20:00 时每轮 20
// 小时，288 轮/天 ≈ 240× 当日数据重复扫描——round-1 评审否决的形态）。
// 行数上界 = **活跃 (org,group) 组合 × 24 × 保留天数**（小时桶；≤100 组来自
// PUT group-assignments 的结构性上限，K16-④ 的正确公式——旧文本「组织数 × 100 ×
// 天数」漏了小时粒度）。`BucketTime` 恒为 UTC 整点（与
// usage_stats/usage_entity_stats 的 bucket_time 同一套口径；浏览器时区只活在读取面）。
//
// 写入由 stats-agg worker 与 cube/entity 两桶**同事务**完成；桶是前向聚合
// （watermark 只推进），上线前无 `payer_kind='org'` 行 ⇒ 组织分组统计自上线起，
// **不回填**（K18：空数据按空数据渲染，UI 不出「自上线起」提示）。
type OrgGroupHourlyBucket struct {
	BucketTime   time.Time // 对齐到 UTC 整点
	OrgID        int64
	GroupID      int64
	RequestCount int64
	ErrorCount   int64
	InputTokens  int64
	OutputTokens int64
	TotalTokens  int64
	Cost         int64 // 单位（计费预聚合成本）
}

// TTFTSummary TTFT 卡片聚合（/stats/ttft 与 /api/user/stats/ttft 响应内核）。
// Source 恒标分支身份："exact"（usage_logs percentile_cont 精确）或 "sketch"
// （cube hist 服务端合并插值）；空窗 = 零值结构（Count:0），Source 仍标分支
// ——调用方以 Count 判空，不以 Source 判空。
type TTFTSummary struct {
	Count  int64
	AvgMS  int64
	P50MS  int64
	P95MS  int64
	P99MS  int64
	MaxMS  int64
	Source string
}

// ResponsesQuotaMessage is the only client-visible description of a confirmed quota rejection.
const ResponsesQuotaMessage = "Rate limit exceeded. Please try again later."

// —— 规则引擎（可编排状态管理） ——
type RuleWhen struct {
	Kind                   *string  `json:"kind,omitempty"`
	HTTPStatus             *int     `json:"http_status,omitempty"`
	ErrorMessageContains   *string  `json:"error_message_contains,omitempty"`
	AccountID              *int64   `json:"account_id,omitempty"`
	TemplateID             *int64   `json:"template_id,omitempty"`
	GroupID                *int64   `json:"group_id,omitempty"`
	Model                  *string  `json:"model,omitempty"`
	HTTPStatusIn           []int    `json:"http_status_in,omitempty"`            // 与 HTTPStatus 互斥，同字段 OR
	ModelIn                []string `json:"model_in,omitempty"`                  // 与 Model 互斥，同字段 OR，语义=最终请求模型 sel.Model/mapped
	ErrorMessageContainsIn []string `json:"error_message_contains_in,omitempty"` // 与 ErrorMessageContains 互斥，任一子串命中
	WindowSeconds          *int     `json:"window_seconds,omitempty"`
	Count429GE             *int     `json:"count_429_ge,omitempty"`
	// CountFailureGE 语义 = "失败事件桶"（非 ok 非 429 事件计数——5xx/network/4xx
	// 并入）。
	CountFailureGE *int     `json:"count_failure_ge,omitempty"`
	CountOKGE      *int     `json:"count_ok_ge,omitempty"`
	CountTotalGE   *int     `json:"count_total_ge,omitempty"`
	Ratio429GE     *float64 `json:"ratio_429_ge,omitempty"`
	// RatioFailureGE 同 CountFailureGE：分母为失败事件桶（5xx/network/4xx 并入）。
	RatioFailureGE *float64 `json:"ratio_failure_ge,omitempty"`
}

type ThrottleScope string

const (
	ThrottleScopeAccount      ThrottleScope = "account"
	ThrottleScopeAccountRoute ThrottleScope = "account_route"
)

type ThrottleMode string

const (
	ThrottleModeRetryAfter ThrottleMode = "retry_after"
	ThrottleModeOpen       ThrottleMode = "open"
)

type ThrottleAction struct {
	Scope      ThrottleScope `json:"scope"`
	Mode       ThrottleMode  `json:"mode"`
	DurationMs *int64        `json:"duration_ms,omitempty"`
	UseReset   bool          `json:"use_reset"`
}

type RuleThen struct {
	// ResponseCode nil=透传上游码，non-nil=覆写为指定码（400-599）；指针即意图（fresh setup，无旧 Transmit 兼容）。
	ResponseCode *int `json:"response_code,omitempty"`
	// CustomMessage nil=透传上游文，non-nil=覆写为固定文案（禁止空串）；指针即意图。
	CustomMessage *string         `json:"custom_message,omitempty"`
	Throttle      *ThrottleAction `json:"throttle,omitempty"`
	FailAccount   bool            `json:"fail_account,omitempty"`
}

type Rule struct {
	ID        int64
	Name      string
	Enabled   bool
	Priority  int
	When      RuleWhen
	Then      RuleThen
	CreatedAt time.Time
	UpdatedAt time.Time
	DeletedAt *time.Time // 软删除时间戳；nil = 存活（列表/规则引擎重载过滤）
}
