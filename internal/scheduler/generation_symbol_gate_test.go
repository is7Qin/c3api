// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package scheduler

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// 代际符号的机械枚举门禁。四个代际（C 客户端 CAS 令牌 / K 身份纪元 / I 候选指纹 /
// G 组发布代际）在源码里以**独立命名**出现，只搜 `lifecycle_revision` 与
// `LifecycleRevision` 两个拼写覆盖不到清单：`ExpectedRevision`、`MaxLifecycleRevision`、
// `AccountRevision`、三个键结构里的第三分量、`failureRetryTask.revision` 都是各自
// 独立的名字。本文件按 `go/ast` 枚举，用**显式声明的常量**承载允许集与词表——新增
// 一处 C 读取、或新起一个 revision 命名的标识符，都必须有意改这些常量。
//
// 为什么不用文本搜索：文本搜索无法区分"读到账号的 C 字段"（判据）与"标识符名字里
// 含 LifecycleRevision"（如哨兵名 `ErrMissingExpectedRevision`），也无法区分字段
// 声明与字段读取。AST 能把两者分开，故断言落在**选择器读取**上。

// scanDirs 是符号枚举面：承载代际语义（C / K / 失效 / 健康 / continuation / 尝试
// 身份 / 管理面写面）的全部手写包。生成代码（`internal/ent`、`*.gen.go`）不在内——
// 其符号形态由 ent 与 openapi 生成器持有，改它没有意义；文档与 web 也不在
// AST 面内（它们由文档评审覆盖）。
var scanDirs = []string{
	"internal/scheduler",
	"internal/latch",
	"internal/continuation",
	"internal/sdkbridge",
	"internal/proxy",
	"internal/rule",
	"internal/domain",
	"internal/repository",
	"internal/service",
	"internal/handler",
	// P5-1 新增：api 是数据面/控制面契约层（实测无 revision 标识符，进面是为了让
	// "契约层没有代际读取"成为机械事实而不是没扫到）；identitypool 是会话池（P5b
	// 下沉，同样无代际标识符）；rulepersist 是从 scheduler 迁出的规则落库（只引入
	// ExpectedIdentityRevision / IdentityRevision，均在词表）；identityfence 是候选
	// 指纹与三个哨兵的 canonical 所有者（哨兵名含 Revision，必须在枚举面内）。
	"internal/api",
	"internal/identitypool",
	"internal/rulepersist",
	"internal/identityfence",
	"cmd/server",
}

// inFlightDirs 是在途工件判定的归属包：失效持久化 / latch / 健康门槛 /
// continuation 绑定 / 尝试身份。这些包里的代码决定"在途工件是否仍然有效"，
// 故一律按 (I,K) 判定，不得以 C 作判据。
var inFlightDirs = []string{
	"internal/scheduler",
	"internal/latch",
	"internal/continuation",
	"internal/sdkbridge",
	"internal/proxy",
	// P5-1：失效判决的落库与身份围栏的 canonical 定义都决定"在途工件是否仍然有效"，
	// 故它们同样按 (I,K) 判定、不得以 C 作判据。
	"internal/rulepersist",
	"internal/identityfence",
	"cmd/server",
}

// cFieldSpellings 是 C 在 Go 源码里**作为字段/选择器**出现的全部拼写。
// 哨兵名（`ErrStaleRevision` 等）与类型名（`AccountRevision`）不在此列：它们不是
// 字段读取，出现在在途包里不构成"以 C 作判据"。
var cFieldSpellings = []string{
	"LifecycleRevision",         // 账号行与域模型的 C
	"lifecycleRevision",         // ext 快照同读的父行 C
	"ExpectedLifecycleRevision", // 单账号 PATCH 的 If-Match
	"ExpectedRevision",          // recover body 的客户端前置条件字段
	"MaxLifecycleRevision",      // 编译水位（DB 变更检测）
}

// cReadsAllowedInFlight 是在途包内**唯一**允许出现 C 字段读取的站点。编译水位不是
// fence：它是"DB 有没有变"的检测量，C 无条件 +1 正是它成立的前提。声明为常量，
// 故新增或移除该读取都必须显式改这里。
var cReadsAllowedInFlight = []string{
	"internal/scheduler/compile_backstop.go#snapshotToProbeCounts",
}

// cReadWhitelist 是 C 的客户端前置条件、回显、配置装载一致性与重编译水位站点全集
// （`dir/file#func`），值是该站点保留 C 的理由。断言是**相等**（双向）：新增一处
// C 读取 ⇒ 失败；把某处 C 读取修掉 ⇒ 该条目变陈旧 ⇒ 同样失败，强制显式收缩。
var cReadWhitelist = map[string]string{
	"internal/handler/account.go#PostAccountsBatchUpdate":             "回显：批量更新响应逐账号携带新 C，供客户端下次 CAS",
	"internal/handler/account.go#PostAccountsIdRecover":               "前置条件：recover body 的 expected_revision（对 C）",
	"internal/handler/convert.go#toAPIAccount":                        "回显：账号响应携带 C",
	"internal/handler/convert.go#toAPIAccountView":                    "回显：账号视图携带 C",
	"internal/repository/account_repo.go#createAccountLocked":         "写入：创建时把入参 C 投影到行",
	"internal/repository/account_snapshot.go#snapshotParents":         "装载一致性：扫描账号父行 C，供合并时与 ext 同读的 C 比对",
	"internal/repository/batch.go#updateAccountsBatch":                "前置条件与回显：锁内复核单账号 If-Match，写后回传新 C",
	"internal/repository/codex_write.go#lockAccountsForUpdate":        "前置条件：FOR UPDATE 同读账号 C，供写入前复核 If-Match",
	"internal/repository/ext_codex_repo.go#newAccountExtScanner":      "装载一致性：绑定快照 ext 同读的父行 C 扫描目标",
	"internal/repository/ext_codex_repo.go#scanAccountExtRevision":    "装载一致性：将 ext 同读的父行 C 按值交给合并校验",
	"internal/repository/group_repo.go#CompileStalenessSnapshot":      "水位：MAX(lifecycle_revision) 是重编译触发量",
	"internal/repository/group_repo.go#mergeExtSnapshotRow":           "装载一致性：比对账号与 ext 两次读取的父行 C，拒绝拼接旧归属与新出口",
	"internal/repository/mapping.go#toDomainAccountWithTemplateScope": "回显：行 → 域映射携带 C",
	"internal/scheduler/compile_backstop.go#snapshotToProbeCounts":    "水位：编译兜底探针的 C 上界",
	"internal/service/account.go#PatchAccount":                        "前置条件：预检 If-Match 并传入仓储锁内复核（陈旧 → 412）",
	"internal/service/account.go#UpdateAccountsBatch":                 "前置条件：批量写清空单账号 If-Match，不跨账号复用 C",
	"internal/service/ext_codex.go#UpsertAccountExt":                  "前置条件：凭据写乐观重试环以 C 作活性守卫（幂等 PUT 不推进 K，故守卫不能用 K）",

	"internal/repository/account_binding.go#FindAccountExtByCodexKey":    "前置条件：首次绑定查询读取 C",
	"internal/repository/account_binding.go#lockBindingAccount":          "前置条件：在同一作用域锁内比较首次观察的 C",
	"internal/repository/account_binding.go#CreateBoundAccount":          "前置条件：新账号不携带旧 C",
	"internal/repository/account_termination.go#ReadAccountTerminations": "前置条件：删除前后两次读取 C，以同一观察锁内复核",
	"internal/repository/account_termination.go#retireAccountLinks":      "前置条件：交出绑定前仍须命中原 C",
	"internal/repository/account_binding.go#AdminReimportAccountExtCAS":  "前置条件：存活重导使用首次绑定观察的 C",
}

// structFieldSpec 钉住承载身份/内容代际的结构体字段名：更名后的拼写必须在位，
// 被替换掉的拼写必须缺席。字段名就是判据的可读契约——`Revision` 这类泛化名会让
// 调用点把 C 静默传进来，故键结构一律显式带 Identity。
type structFieldSpec struct {
	dir        string
	typ        string
	wantFields []string
	noFields   []string
	wantTags   []string
	noTags     []string
}

var structFieldSpecs = []structFieldSpec{
	{"internal/latch", "LatchKey",
		[]string{"AccountID", "Fingerprint", "IdentityRevision"}, []string{"Revision"}, nil, nil},
	{"internal/latch", "latchKey",
		[]string{"AccountID", "Fingerprint", "IdentityRevision"}, []string{"Revision"}, nil, nil},
	{"internal/continuation", "Binding",
		[]string{"AccountID", "Fingerprint", "IdentityRevision"}, []string{"Revision"}, nil, nil},
	{"internal/continuation", "redisWire",
		[]string{"AccountID", "Fingerprint", "IdentityRevision"}, []string{"Revision"},
		[]string{`json:"identity_revision"`}, []string{`json:"revision"`}},
	{"internal/scheduler", "HealthKey",
		[]string{"AccountID", "Quality", "Identity", "IdentityRevision"}, []string{"Revision"}, nil, nil},
	{"internal/scheduler", "AdmissionPin",
		[]string{"AccountID", "Fingerprint", "IdentityRevision"}, []string{"Revision", "LifecycleRevision"}, nil, nil},
	// P3c II：Attempt 的 canonical 定义搬进 internal/api（scheduler 只剩
	// `type Attempt = api.Attempt` 别名）。dir 必须跟着类型走，且**不能**两边都登记：
	// gateStructShape 只认 *ast.StructType，别名是 SelectorExpr ⇒ 给 scheduler 也登
	// 一条会让本断言的 "结构体必须存在" 直接红。"只有一份定义"由
	// internal/api/type_uniqueness_gate_test.go 承担（本门禁只钉字段形状）。
	{"internal/api", "Attempt",
		[]string{"AccountID", "CandidateFingerprint", "IdentityRevision"}, []string{"LifecycleRevision"}, nil, nil},
	{"internal/rule", "Event",
		[]string{"AccountID", "CandidateFingerprint", "ExpectedIdentityRevision"},
		[]string{"ExpectedRevision", "LifecycleRevision"}, nil, nil},
	{"internal/sdkbridge", "failureRetryTask",
		[]string{"accountID", "fingerprint", "identityRevision"}, []string{"revision"}, nil, nil},
	// domain.Account 必须**同时**保留 C 与 K：C 是回显与客户端前置条件的载体，
	// K 是在途判据的载体。两者职责分离，不合并。
	{"internal/domain", "Account",
		[]string{"LifecycleRevision", "IdentityRevision"}, nil, nil, nil},
	// P5-2b：identitypool.Policy 是**部署策略**（每条线程活几个窗口），不是代际载体。
	// 它有两条断言而不是一条，因为它们防的是两个方向：
	//   - want Lo/Hi：策略的语义字段在位，且这两个名字（而不是斜借 SDK 窗口字段的
	//     拼写）被显式声明为"非代际"——identitypool 在在途扫描面内，`Lo`/`Hi` 这种
	//     短名若不被声明，任何一处 `.Lo`/`.Hi` 都会被当成"读账号的 C"命中，于是
	//     **改策略的人**被迫去读门禁；
	//   - noFields 是闭集的反方向：策略里不许出现任何代际名字。谁给策略加一个
	//     `LifecycleRevision` / `IdentityRevision` 字段，本表直接红——"策略携带代际"
	//     这个错误形状不靠评审发现。
	// 还有一条隐含断言：gateStructShape 只认 *ast.StructType，所以登记这一行同时
	// 钉住"Policy 是一个真的结构体"——给 identitypool 加 `type Policy = …` 别名会让
	// "结构体必须存在"当场失败（策略的所有权不能用一个别名假装搬完）。
	{"internal/identitypool", "Policy",
		[]string{"Lo", "Hi"},
		[]string{"LifecycleRevision", "lifecycleRevision", "ExpectedLifecycleRevision",
			"ExpectedRevision", "MaxLifecycleRevision", "IdentityRevision", "Revision"},
		nil, nil},
}

// revisionVocabulary 是本门禁的搜索词表：扫描面上出现的**全部**含 "revision"
// （不区分大小写）的标识符与结构体标签。断言是**相等**（双向）：新起一个 revision
// 命名的标识符就必须在此显式声明并写明它指哪个代际。
//
// 名字是可**重载**的：`expectedRevision` 在管理面前置条件里指 C，在运行时失效动词
// 里指 K。故此处只声明"该名字存在且已被审阅"，"哪里读 C"由 cReadWhitelist 与
// structFieldSpecs 按站点承担。
//
// 语义不同者应具名而非共用泛化名：结算单 CAS revision 用 `SettlementRevision` 显式
// 命名（见下），不与账号代际 C/K 共用 `Revision` 这条泛化目，避免一条词表承载两种含义。
var revisionVocabulary = map[string]string{
	"AccountRevision":            "C：批量更新响应条目（回显）",
	"AccountSetRevision":         "删除和转交的账号集合水位：编译探针采样，非单账号 C/K/E 或传输批次号",
	"ApprovedRevision":           "结算单审批的 CAS revision（风险评估核对绑定；非账号代际 C/K）",
	"approvedRevision":           "结算单审批的 CAS revision 的形参写法（与 ApprovedRevision 同义：BuildRiskReview/ValidateRiskReview 的入参；非账号代际 C/K）",
	"ConfigRevision":             "配置代际：payment_accounts.config_revision（spec 支付网关 v2 §3-1：每次 config 变更 +1，与 account_key 一起构成 service 配置缓存键；非账号代际 C/K）",
	"AddConfigRevision":          "配置代际：ent 相对自增（payment_accounts.config_revision 随 config 变更 +1 ⇒ 配置缓存键失效；spec 支付网关 v2 §3-1）",
	"AddIdentityRevision":        "K：ent 相对自增",
	"AddLifecycleRevision":       "C：ent 相对自增（水位必须无条件推进）",
	"ConfigRevisionEQ":           "配置代际：ent 相等谓词——payment_accounts.config_revision 的 CAS 条件（spec 支付网关 v2 §19-1：账户更新的比较并交换；非账号代际 C/K）",
	"ErrConfigRevisionMismatch":  "哨兵：payment_accounts.config_revision 与调用方带的值不符 ⇒ 409（spec 支付网关 v2 §19-1；非账号代际 C/K）",
	"ErrMissingExpectedRevision": "名字含 C、语义是 K：失效事件的 K 缺失校验",
	"ErrProbeStaleRevision":      "哨兵：探针与当前身份不符 ⇒ fail-closed（比的是 I 与 K）",
	"ErrStaleFailureRevision":    "哨兵（sdkbridge 自持）：失效写陈旧",
	"ErrStaleIdentityRevision":   "K：失效路径 CAS 陈旧（与 C 前置条件陈旧分离）",
	"ErrStaleRevision":           "C：客户端前置条件陈旧",
	"ExpectedConfigRevision":     "配置代际：PUT 账户的乐观并发闸门（客户端读到的 config_revision；spec 支付网关 v2 §19-1；非账号代际 C/K）",
	"ExpectedIdentityRevision":   "K：规则事件携带的身份纪元",
	"ExpectedLifecycleRevision":  "C：单账号 PATCH 传给仓储的 If-Match 前置条件",
	"ExpectedRevision":           "C：recover body 的客户端前置条件字段",
	"FieldIdentityRevision":      "K：解绑代理时自增的 ent 列名常量，非行值",
	"FieldLifecycleRevision":     "C：解绑代理时自增的 ent 列名常量，非行值",
	"IdentityRevision":           "K：身份纪元（域模型、键结构、尝试身份、观测面）",
	"IdentityRevisionEQ":         "K：ent 相等谓词",
	"LifecycleRevision":          "C：客户端 CAS 令牌（域模型、回显、前置条件）",
	"LifecycleRevisionEQ":        "C：ent 相等谓词（前置条件 WHERE）",
	"MaxLifecycleRevision":       "C：编译水位（DB 变更检测，非 fence）",
	// persist 失败分类（spec 2026-11-14 §2）：名字里的 Revision 全部指 K（身份代际），
	// 与 C（lifecycle_revision）无关——这里的「陈旧」是 K 被管理面推进，不是客户端 CAS。
	"PersistErrMissingRevision":      "K：persist 失败分类——事件缺期望身份代际 K（scheduler.ErrMissingExpectedRevision 的分类投影，非 C）",
	"PersistErrStaleRevision":        "K：persist 失败分类——落库 CAS 发现 K 已推进（repository.ErrStaleIdentityRevision 的分类投影，非 C）",
	"PersistFailuresMissingRevision": "K：观测字段 persist_failures_missing_revision（缺 K 的失败计数）",
	"PersistFailuresStaleRevision":   "K：观测字段 persist_failures_stale_revision（K 已陈旧的失败计数）",
	"Revision":                       "泛化名：healthEntry 存 K，BPS Redis Owner 存 ownerRevision；探测规则与结算单各有独立版本",
	// probe_rules.revision 是**第三类代际**（spec-probe-rules §1.1）：既不是 C（账号
	// 生命周期）也不是 K（账号身份），而是「探测规则的内容版本」——prompt/model/
	// expect_regex/interval 任一变更即 +1，用于作废绑定旧规则内容的状态格结论。
	// 它与 C/K 正交（改规则不影响账号，改账号不影响规则内容），因此必须具名而不是
	// 复用泛化的 `Revision`。
	"RuleRevision":             "R：探测规则的内容代际（spec-probe-rules；既非 C 也非 K）",
	"ruleRevision":             "R：参数/字段名（探测规则的当前内容代际；DueRow.RuleRevision 的扫描视图与 SQL 绑定值）",
	"ruleRevisions":            "R：数组名（AdvanceDueBulk 的逐行 revision 数组——B2 要求逐行而非单值）",
	"SetConfigRevision":        "配置代际：ent 写入（payment_accounts.config_revision 创建即落 1，配置缓存键起点；spec 支付网关 v2 §3-1）",
	"SetIdentityRevision":      "K：ent 写入",
	"SetLifecycleRevision":     "C：ent 写入",
	"SettlementRevision":       "结算单 CAS revision：认领命令 approved→paying 前置条件（非账号代际 C/K）",
	"SourceRevision":           "K：凭据事件的**来源**身份纪元（sdkbridge.CredentialFailure / RotationStore 围栏参数）",
	"expectedIdentityRevision": "K：参数名（失效路径）",
	"sourceRevision":           "K：字段/参数名（来源纪元；条目冻结的那一版）",
	"expectedRevision":         "可重载：管理面前置条件指 C，运行时失效动词指 K",
	"identityRevision":         "K：参数/字段名（latch、continuation、失效重试）",
	"identityRevisions":        "K：数组名（AdvanceDueBulk 的逐行 K 数组；与 ruleRevisions 同批等长）",
	"lifecycleRevision":        "C：ext 快照扫描并携带的父行版本，供装载合并校验",
	"ownerRevision":            "BPS 凭据归属代际：优先用独立 auth epoch，未设置时沿用 K，不读 C",
	"persistMissingRevision":   "K：RuleEngine 原子计数（缺乏期望 K 的 persist 失败）",
	"persistStaleRevision":     "K：RuleEngine 原子计数（K 已陈旧的 persist 失败）",
	"revision":                 "泛化名：候选事实、健康键、Codex 轮转与 bpsVersion 的 K；支付配置缓存版本与账号集合覆盖水位各自独立",
	"scanAccountExtRevision":   "K：仓库层扫描器名（一条 SQL 读出凭据投影 + 父行 K；名字里的 Revision 指它读出的那个 K）",
}

// revisionTags 是扫描面上全部含 "revision" 的结构体标签（已去引号）。
var revisionTags = map[string]string{
	`json:"identity_revision"`: "K：continuation 绑定线格式的第三分量",
	// persist 失败分类（spec 2026-11-14 §2）：两个 tag 里的 revision 指 K（缺 K / K 已陈旧），
	// 与 C 无关——保留"_revision"后缀是刻意与既有哨兵名对齐，不是复用泛化名。
	`json:"persist_failures_missing_revision"`: "K：缺期望身份代际的 persist 失败计数（观测面）",
	`json:"persist_failures_stale_revision"`:   "K：K 已陈旧（被管理面推进）的 persist 失败计数（观测面）",
	`json:"approved_revision"`:                 "结算单审批的 CAS revision（risk_review JSON 字段；与 ApprovedRevision/approvedRevision 同义，非账号代际 C/K）",
}

// --- 扫描基础设施 ---

// gateFile 是一个已解析的源文件。
type gateFile struct {
	dir  string // 相对模块根的斜杠路径
	name string
	fset *token.FileSet
	file *ast.File
}

// gateRoot 定位模块根：本文件在 <root>/internal/scheduler/ 下，向上找到含 go.mod 的目录。
func gateRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok, "runtime.Caller 必须可用")
	dir := filepath.Dir(file)
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		require.NotEqual(t, parent, dir, "向上未找到 go.mod：模块根定位失败")
		dir = parent
	}
}

// gateSources 解析 dirs 下全部非测试、非生成代码的 .go 文件。
func gateSources(t *testing.T, root string, dirs []string) []gateFile {
	t.Helper()
	var out []gateFile
	for _, d := range dirs {
		abs := filepath.Join(root, filepath.FromSlash(d))
		ents, err := os.ReadDir(abs)
		require.NoError(t, err, "扫描目录必须存在：%s", d)
		// 逐目录非空：末尾那条 require.NotEmpty(out) 是**全局**的，一个目录有文件就
		// 能让所有目录的空扫描面全绿（路径写错 / 目录被清空的静默缩小）。
		filesInDir := 0
		for _, e := range ents {
			n := e.Name()
			if !e.IsDir() && strings.HasSuffix(n, ".go") && !strings.HasSuffix(n, "_test.go") && !strings.HasSuffix(n, ".gen.go") {
				filesInDir++
			}
		}
		require.Positive(t, filesInDir, "扫描目录里必须真的有可扫描的非测试 .go：%s（0 = 扫描面静默缩小）", d)
		for _, e := range ents {
			n := e.Name()
			if e.IsDir() || !strings.HasSuffix(n, ".go") || strings.HasSuffix(n, "_test.go") || strings.HasSuffix(n, ".gen.go") {
				continue
			}
			fset := token.NewFileSet()
			f, perr := parser.ParseFile(fset, filepath.Join(abs, n), nil, parser.SkipObjectResolution)
			require.NoError(t, perr, "解析失败：%s/%s", d, n)
			out = append(out, gateFile{dir: d, name: n, fset: fset, file: f})
		}
	}
	require.NotEmpty(t, out, "扫描面不得为空")
	return out
}

// cRead 是一处 C 字段拼写的**选择器读取**及其所属顶层函数。比较必然蕴含读取，
// 故"无读取"比"无比较"更强。
type cRead struct {
	dir, file, fn, sel string
	line               int
}

func (r cRead) site() string { return r.dir + "/" + r.file + "#" + r.fn }

// gateCReads 枚举 srcs 中所有 C 字段选择器，包含赋值左侧与扫描取址。
func gateCReads(t *testing.T, srcs []gateFile, spellings []string) []cRead {
	t.Helper()
	want := make(map[string]bool, len(spellings))
	for _, s := range spellings {
		want[s] = true
	}
	var out []cRead
	for _, src := range srcs {
		for _, decl := range src.file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				se, ok := n.(*ast.SelectorExpr)
				if !ok || !want[se.Sel.Name] {
					return true
				}
				out = append(out, cRead{src.dir, src.name, fn.Name.Name, se.Sel.Name, src.fset.Position(se.Pos()).Line})
				return true
			})
		}
	}
	return out
}

func sortedUniqueSites(reads []cRead) []string {
	seen := make(map[string]bool, len(reads))
	out := make([]string, 0, len(reads))
	for _, r := range reads {
		if seen[r.site()] {
			continue
		}
		seen[r.site()] = true
		out = append(out, r.site())
	}
	sort.Strings(out)
	return out
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedStrings(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

// --- 断言 ---

// TestInFlightPathsNeverReadTheClientToken 在途包内不存在以 C 作判据的读取：
// 允许出现的 C 字段读取站点必须**恰好**等于 cReadsAllowedInFlight（编译水位）。
// 相等断言双向生效——水位读取若消失（比如水位机制被改掉）同样失败。
func TestInFlightPathsNeverReadTheClientToken(t *testing.T) {
	root := gateRoot(t)
	srcs := gateSources(t, root, inFlightDirs)
	got := sortedUniqueSites(gateCReads(t, srcs, cFieldSpellings))
	require.Equal(t, sortedStrings(cReadsAllowedInFlight), got,
		"在途包的工件判据必须按 (I,K)：C 只允许留在编译水位")
}

// TestClientTokenReadsStayInsideTheDeclaredWhitelist 全枚举面上每一处 C 读取都
// 必须落在显式声明的白名单站点内（前置条件 / 回显 / 装载一致性 / 水位）。白名单条目必须**活着**
// ——没有对应读取的条目意味着白名单在腐烂，也失败。
func TestClientTokenReadsStayInsideTheDeclaredWhitelist(t *testing.T) {
	root := gateRoot(t)
	srcs := gateSources(t, root, scanDirs)
	got := sortedUniqueSites(gateCReads(t, srcs, cFieldSpellings))
	require.Equal(t, sortedKeys(cReadWhitelist), got,
		"C 读取集合与声明白名单必须相等：新增即失败，修掉即陈旧")
	for site, why := range cReadWhitelist {
		require.NotEmpty(t, strings.TrimSpace(why), "白名单条目必须写明保留 C 的理由：%s", site)
	}
	// 在途包必须被全枚举面覆盖，否则"在途无 C 读取"是空断言。
	for _, d := range inFlightDirs {
		require.Contains(t, scanDirs, d, "在途包必须属于枚举面：%s", d)
	}
}

// structShape 是一个结构体的字段名与标签集合。
type structShape struct {
	fields map[string]bool
	tags   map[string]bool
}

func gateStructShape(t *testing.T, srcs []gateFile, dir, typ string) (structShape, bool) {
	t.Helper()
	for _, src := range srcs {
		if src.dir != dir {
			continue
		}
		for _, decl := range src.file.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.TYPE {
				continue
			}
			for _, spec := range gd.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok || ts.Name.Name != typ {
					continue
				}
				st, ok := ts.Type.(*ast.StructType)
				if !ok {
					continue
				}
				shape := structShape{fields: map[string]bool{}, tags: map[string]bool{}}
				for _, f := range st.Fields.List {
					if f.Tag != nil {
						if s, uerr := strconv.Unquote(f.Tag.Value); uerr == nil {
							shape.tags[s] = true
						}
					}
					for _, n := range f.Names {
						shape.fields[n.Name] = true
					}
				}
				return shape, true
			}
		}
	}
	return structShape{}, false
}

// TestIdentityCarryingStructsUseTheRenamedSpellings 承载身份/内容代际的结构体必须
// 用更名后的拼写，被替换掉的拼写必须缺席。这是"符号枚举"对**键结构**那一半的落点：
// `HealthKey.Revision`、`LatchKey.Revision`、`Binding.Revision`、
// `Attempt.LifecycleRevision`、`Event.ExpectedRevision`、`failureRetryTask.revision`
// 都不得复活。
func TestIdentityCarryingStructsUseTheRenamedSpellings(t *testing.T) {
	root := gateRoot(t)
	srcs := gateSources(t, root, scanDirs)
	require.NotEmpty(t, structFieldSpecs, "字段表不得为空")
	for _, spec := range structFieldSpecs {
		shape, found := gateStructShape(t, srcs, spec.dir, spec.typ)
		require.True(t, found, "结构体必须存在：%s.%s", spec.dir, spec.typ)
		for _, f := range spec.wantFields {
			require.True(t, shape.fields[f], "%s.%s 必须带字段 %s（代际归属显式化）", spec.dir, spec.typ, f)
		}
		for _, f := range spec.noFields {
			require.False(t, shape.fields[f], "%s.%s 不得再有泛化/旧拼写字段 %s", spec.dir, spec.typ, f)
		}
		for _, tg := range spec.wantTags {
			require.True(t, shape.tags[tg], "%s.%s 必须带标签 %s", spec.dir, spec.typ, tg)
		}
		for _, tg := range spec.noTags {
			require.False(t, shape.tags[tg], "%s.%s 不得再有旧标签 %s", spec.dir, spec.typ, tg)
		}
	}
}

// TestRevisionVocabularyIsFullyDeclared 枚举面上每个含 "revision" 的标识符与结构体
// 标签都必须在词表里显式声明，且词表里每条都必须真的出现。前者拦住"新起一个 C
// 拼写而无人注意"，后者拦住"改名后词表腐烂"。
func TestRevisionVocabularyIsFullyDeclared(t *testing.T) {
	root := gateRoot(t)
	srcs := gateSources(t, root, scanDirs)
	idents := map[string]bool{}
	tags := map[string]bool{}
	for _, src := range srcs {
		ast.Inspect(src.file, func(n ast.Node) bool {
			switch v := n.(type) {
			case *ast.Ident:
				if strings.Contains(strings.ToLower(v.Name), "revision") {
					idents[v.Name] = true
				}
			case *ast.Field:
				if v.Tag == nil {
					return true
				}
				if s, uerr := strconv.Unquote(v.Tag.Value); uerr == nil && strings.Contains(strings.ToLower(s), "revision") {
					tags[s] = true
				}
			}
			return true
		})
	}
	observedIdents := make([]string, 0, len(idents))
	for n := range idents {
		observedIdents = append(observedIdents, n)
	}
	sort.Strings(observedIdents)
	observedTags := make([]string, 0, len(tags))
	for n := range tags {
		observedTags = append(observedTags, n)
	}
	sort.Strings(observedTags)

	require.Equal(t, sortedKeys(revisionVocabulary), observedIdents,
		"枚举面上出现未声明的 revision 命名标识符")
	require.Equal(t, sortedKeys(revisionTags), observedTags,
		"枚举面上出现未声明的 revision 结构体标签")
	for name, why := range revisionVocabulary {
		require.NotEmpty(t, strings.TrimSpace(why), "词表条目必须写明该名字指哪个代际：%s", name)
	}
	// 词表必须覆盖 C 的全部字段拼写，否则"在途无 C 读取"可能只是没搜到。
	for _, s := range cFieldSpellings {
		require.Contains(t, revisionVocabulary, s, "C 字段拼写必须进词表：%s", s)
	}
}

// TestGenerationScanSurfaceDeclaresP5Dirs 是**防静默缩小**的显式断言：目录清单本身必须
// 含这四/两个包。gateSources 的 require.NoError（目录必须存在）与逐目录非空挡住"路径写
// 错"，但挡不住"把某一行从 scanDirs 里删掉"——删掉之后没人再去读那个目录，全部门禁照绿，
// 而扫描面已经少了一个包。新增目录时这里必须一起改，改不动就说明清单被改坏了。
func TestGenerationScanSurfaceDeclaresP5Dirs(t *testing.T) {
	// P5-1 新增进符号枚举面的包：api（数据面/控制面契约）、identitypool（会话池）、
	// rulepersist（规则落库）、identityfence（候选指纹与三个哨兵）。
	for _, d := range []string{
		"internal/api",
		"internal/identitypool",
		"internal/rulepersist",
		"internal/identityfence",
	} {
		require.Contains(t, scanDirs, d,
			"%s 必须在 scanDirs 里：从清单删一行会让该包从代际枚举面静默消失（没有断言会红）", d)
	}
	// 在途判定归属包：这两个包持有 (I,K) 判据与 canonical 哨兵，必须在 inFlightDirs 里
	// （否则它们可以悄悄以 C 作在途判据）。
	for _, d := range []string{"internal/rulepersist", "internal/identityfence"} {
		require.Contains(t, inFlightDirs, d,
			"%s 必须在 inFlightDirs 里：在途工件的有效性判定不得以 C 作判据", d)
	}
}

// --- continuation：陈旧与缺失必须仍是两条路径 ---

// TestContinuationStaleAndMissingStayDistinct 陈旧绑定（409）与缺失绑定（410）必须
// 是两个不同的哨兵、两个不同的码，且都被真的产生。合并它们会把"续跑引用了别人
// 的响应 id"与"身份已变"混成一个响应。
func TestContinuationStaleAndMissingStayDistinct(t *testing.T) {
	root := gateRoot(t)
	srcs := gateSources(t, root, []string{"internal/proxy"})
	type contErr struct {
		statusSel string
		msg       string
	}
	decls := map[string]contErr{}
	uses := map[string]int{}
	for _, src := range srcs {
		if src.name != "continuation.go" {
			continue
		}
		for _, decl := range src.file.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.VAR {
				continue
			}
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok || len(vs.Names) != 1 || len(vs.Values) != 1 {
					continue
				}
				cl, ok := vs.Values[0].(*ast.CompositeLit)
				if !ok {
					// 取址复合字面量（&formatError{...}）包了一层一元表达式。
					ue, uok := vs.Values[0].(*ast.UnaryExpr)
					if !uok {
						continue
					}
					cl, ok = ue.X.(*ast.CompositeLit)
					if !ok {
						continue
					}
				}
				var ce contErr
				for _, elt := range cl.Elts {
					kv, ok := elt.(*ast.KeyValueExpr)
					if !ok {
						continue
					}
					key, ok := kv.Key.(*ast.Ident)
					if !ok {
						continue
					}
					switch key.Name {
					case "status":
						se, ok := kv.Value.(*ast.SelectorExpr)
						if !ok {
							continue
						}
						pkg, ok := se.X.(*ast.Ident)
						if !ok {
							continue
						}
						ce.statusSel = pkg.Name + "." + se.Sel.Name
					case "msg":
						bl, ok := kv.Value.(*ast.BasicLit)
						if !ok || bl.Kind != token.STRING {
							continue
						}
						if s, uerr := strconv.Unquote(bl.Value); uerr == nil {
							ce.msg = s
						}
					}
				}
				decls[vs.Names[0].Name] = ce
			}
		}
	}
	stale, ok := decls["errContStale"]
	require.True(t, ok, "errContStale 必须存在")
	missing, ok := decls["errContNotFound"]
	require.True(t, ok, "errContNotFound 必须存在")
	require.Equal(t, "http.StatusConflict", stale.statusSel, "陈旧绑定 → 409")
	require.Equal(t, "http.StatusGone", missing.statusSel, "缺失绑定 → 410")
	require.NotEqual(t, stale.statusSel, missing.statusSel, "陈旧与缺失必须是两个码")
	require.Contains(t, strings.ToLower(stale.msg), "stale", "陈旧路径的文案须可辨识")
	require.Contains(t, strings.ToLower(missing.msg), "not found", "缺失路径的文案须可辨识")

	// 两者都必须被真的产生：声明之外至少各有一处引用。
	for _, src := range srcs {
		ast.Inspect(src.file, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && (id.Name == "errContStale" || id.Name == "errContNotFound") {
				uses[id.Name]++
			}
			return true
		})
	}
	require.Greater(t, uses["errContStale"], 1, "errContStale 必须被产生（不能只剩声明）")
	require.Greater(t, uses["errContNotFound"], 1, "errContNotFound 必须被产生（不能只剩声明）")
}
