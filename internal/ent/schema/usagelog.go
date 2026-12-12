package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

type UsageLog struct{ ent.Schema }

func (UsageLog) Fields() []ent.Field {
	return []ent.Field{
		field.Int64("id"),
		field.String("request_id"),
		// client_ip 审计列——供应商头识别
		// （CF-Connecting-IP / True-Client-IP / X-Real-IP 按序）+ RemoteAddr 兜底，
		// proxy.behind_cdn 开关门控；审计/排障的尽力而为标识，非安全边界。
		// NULL = Optional 未 Set（空 = 无）。
		field.String("client_ip").Optional().Nillable(),
		field.Int64("group_id").Optional().Nillable(),
		field.Int64("account_id").Optional().Nillable(),
		field.Int64("template_id").Optional().Nillable(),
		field.Int64("user_id").Optional().Nillable(), // 鉴权 key 归属用户（context 传递，0 = 无）
		field.Int64("key_id").Optional().Nillable(),  // 鉴权 key（context 传递，0 = 无）
		field.String("model").Default(""),
		field.String("mapped_model").Optional().Nillable(),
		field.Enum("format").
			// 图片生成（spec §4.3）：openai-images——/v1/images/generations|edits
			// 落库 format；分区表 format 列为 varchar（无 DB enum），本枚举为
			// 客户端面校验（ent FormatValidator / COPY 逐行 FormatValidator）。
			// openai-search（统一计费模型 spec 2026-08-13）：codex search 端点
			// 落库 format——本 task 只扩枚举（search 端点接入为独立 task，消费
			// 本枚举 + call_count 落账）。
			// gemini（spec gemini-client-chat §4.1）：/v1beta 客户端面落库 format。
			Values("openai-chat", "openai-responses", "openai-responses-ws", "anthropic", "openai-images", "openai-search", "gemini"),
		// err_logs 分表设计 + 升级原则：usage_logs 瘦身去 2 留 1——
		// status_code（成功行恒 200 无信息量）与 error_message（纯排障文本列）
		// 移入 err_logs 独立审计表；error_type 保留（半异常计费行标记；分表后
		// usage_logs = 纯计费明细（仅 cost>0），值域收敛为 none/abort 两值——
		// 4xx/5xx/network 等 cost=0 错误行不写 usage_logs（不计费不入明细）。
		// 错误审计字段（status_code/error_message 等）由 err_logs 承载（见
		// errlog.go）。
		field.String("error_type").Default("none"),
		// commit_state 交付事实（spec-stream-failure-truth §5.2，可空）：
		// 取值域 = proxy.CommitState.String()（not_sent / sent_ambiguous /
		// upstream_responded / response_started）。
		// 计费资格与 error_type **解耦**：本列 ∈ {sent_ambiguous,
		// response_started} 即可计费（已交付的失败照常计费）。
		// NULL = 未知（历史行/未接事实的路径）——不得回填、不得重判，也不得
		// 解释为 not_sent/upstream_responded。新列仅全新部署（分区表首次创建）
		// 时建立，已装库不补齐（beta 哲学，同 supplier_* 三列）。
		field.String("commit_state").Optional().Nillable(),
		field.Int64("latency_ms").Default(0),
		// TTFT（首 token 时间毫秒）：caller 流式首 chunk 采集（ctx 传递）；
		// 非流式/失败/无首 token 路径 = NULL。
		field.Int64("ttft_ms").Optional().Nillable(),
		field.Int64("input_tokens").Default(0),
		// 价格快照（每 M token 单位，1 USD = 1e9 单位；pricing 同款单位）：
		// 请求时点生效基础单价，applyBilling 填充（GetPrice 已取价，零额外查找）；
		// 各价格列紧邻其 tokens 列（单价 × tokens = cost 可读性）。null =
		// 未计费路径（no_price 防御）；缓存价 null = 该请求无缓存读或无缓存价。
		field.Int64("price_input_millis").Optional().Nillable(),
		field.Int64("output_tokens").Default(0),
		field.Int64("price_output_millis").Optional().Nillable(),
		field.Int64("total_tokens").Default(0),
		field.Int64("cache_read_tokens").Default(0),
		field.Int64("price_cache_read_millis").Optional().Nillable(),
		// cache_creation_1h_tokens：Anthropic 缓存写入 **1h TTL** 的 token 数
		// （spec 2026-12-01-cache-ttl-billing R4.1）。它是 cache_creation_tokens
		// （扁平总量）的**子集**，恒 ≤ 该列；5m/未归属部分 = 总量 − 本列。
		// ⚠ 物理列由 0015_usage_log_cache_ttl ADD COLUMN 建立，**不得**回流到冻结的
		// usageLogColumnDefs/0001 baseline（列集锚见 TestUsageLogEntColumnsCoveredByMigrations）。
		field.Int64("cache_creation_1h_tokens").Default(0),
		field.Int64("cache_creation_tokens").Default(0),
		field.Int64("price_cache_creation_millis").Optional().Nillable(),
		// price_cache_creation_1h_millis：价表解析出的 1h 单价快照（单位/1M tokens，
		// 未打折）；NULL = 本行无 1h 用量 或 价表未发布 1h 价（成本已回退 5m 价）。
		// 同上：物理列由 0015 建立，不进 baseline。
		field.Int64("price_cache_creation_1h_millis").Optional().Nillable(),
		// 统一计费模型功能调用分量（spec 2026-08-13；search 端点 task 消费）：
		// call_count 功能调用计数——spec 2026-11-29 hosted-tool-call-billing R6.1
		// 扩义为 **图片张数 + 宿主工具调用次数**（Responses web_search_call /
		// file_search_call、Anthropic server_tool_use 两键）、search = 1；
		// **不入 TotalTokens**（功能调用非 token——对齐原 image_count
		// 语义）；统计 sum(call_count) = 功能调用量。price_per_call_millis 按单元
		// 价**生效均价**快照（**单位/单元**——search 每次 / 图片每张 / 工具每次；
		// 例外于本表其余 price_*_millis 列的"单位/1M tokens"口径——per-call 计费
		// 不走 /1e6 除法，spec §4.2 例外说明）；nil = 无按单元分量（含多类工具
		// 全部无价）。原图片 6 专列（image input/output_tokens、image_count +
		// 3 价格快照）已删除——image token 并入 input/output_tokens（TotalTokens
		// 口径不变），per-image 价迁移为 price_per_call_millis。
		field.Int64("call_count").Default(0),
		field.Int64("price_per_call_millis").Optional().Nillable(),
		// 计费列（Phase 5）：cost 单位（1 USD = 1e9 单位）；billing_tier
		// 请求 service_tier 归一化值（priority/flex/fast/ultrafast/auto；
		// nil = 未计费路径）；
		// above_hit 任一分量超 above_threshold 命中分段；overdraft 本次扣费透支
		// （负余额）。错误请求（402/4xx）cost = 0。
		// raw_cost（spec 2026-08-18）：乘倍率前的原始成本（单位）——免费组
		// cost=0 但 raw 有值（"实际消耗"可见）；历史行/缺省 = 0（fresh setup
		// 不迁移）。恒落（对齐 cost 恒落语义）。
		field.Int64("cost").Default(0),
		field.Int64("raw_cost").Default(0),
		field.String("billing_tier").Optional().Nillable(),
		field.Bool("above_hit").Default(false),
		field.Bool("overdraft").Default(false),
		// billed（F2 ledger-cursor，spec 2026-08-23）：扣费收敛标记——false=待
		// 对账消费（出生未扣），true=已结算（扣费事务内原子标记或出生吸收态）。
		// 计费游标 = 部分索引 (id) WHERE NOT billed——ent 无部分索引表达力，
		// 仅存于 repository/partition.go usageLogIndexDDLs（双轨声明单向）。
		field.Bool("billed").Default(false),
		// 供应商收益快照（spec 2026-10-09 §3.3）：三列——归属 uid 快照（请求
		// 时点）、收益额快照（单位）、记账游标（出生定态）。**无 supplier_share_bp**
		// （分成率只在请求时算 earn，不参与此后消费；§2.3 显式接受审计损失）。
		// 两个部分索引（消费索引 (id)、报表索引 (supplier_user_id, created_at)）
		// 在 ent 无表达力，仅存于 repository/partition.go usageLogIndexDDLs（双轨
		// 声明单向，谓词手写断言）。列集由 TestUsageLogColumnDefsMatchCreateDDL 锚定。
		field.Int64("supplier_user_id").Optional().Nillable(),
		field.Int64("supplier_earn_millis").Default(0),
		field.Bool("supplier_credited").Default(false),
		// 付款主体出生快照（spec 2026-12-12-org-shared-balance §4.3，K2）：
		// 两列可空**成对**——NULL = 个人付款（P2 的全部行）；非 NULL =
		// `payer_kind='org'` + `payer_id` = 组织 id（P3 起由付款决议接线）。
		// 出生冻结：唯一写点是 proxy 的请求元数据盖章（routeLog 出生定态邻域），
		// 结算侧**永不重解析**（K2）。值域/成对性由 0017 的一条合并 CHECK 承载
		// （NOT VALID 建、VALIDATE 在 0018）——**不要**在这里加 Index/Default：
		// 两列在 P2 没有消费者，组织车道部分索引属 P3。
		// ⚠ 物理列由 0018_usage_log_payer ADD COLUMN 建立（分区父表 ⇒ bootstrap
		// 幂等 ALTER 组 repository.usageLogPayerDDLs 同步补），**不得**回流到冻结的
		// usageLogColumnDefs/0001 baseline（列集锚见
		// TestUsageLogEntColumnsCoveredByMigrations）。
		field.String("payer_kind").Optional().Nillable(),
		field.Int64("payer_id").Optional().Nillable(),
		field.Time("created_at").Default(time.Now),
	}
}

func (UsageLog) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("created_at"),
		index.Fields("group_id", "created_at"),
		index.Fields("account_id", "created_at"),
		index.Fields("user_id", "created_at"),
		index.Fields("key_id", "created_at"),
		// 幂等键（方向 A 批次 1a，A-P2-3；双轨声明——分区表 DDL 见
		// repository/partition.go usageLogIndexDDLs，migrate 经钩子跳过本表）：
		// request_id 等值 + 分区键 created_at 收尾（分区表唯一索引必须含分区键）。
		// COMMIT 歧义窗口重试撞 23505 → flusher 按成功处理（防双扣，见
		// internal/billing/flusher.go isUniqueLogConflict）。
		index.Fields("request_id", "created_at").Unique(),
	}
}
