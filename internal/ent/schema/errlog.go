package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

// ErrLog 错误明细审计表（分表设计：err_logs 独立于 usage_logs，不混表）：
// 拒绝/异常路径的错误审计字段（status_code/error_message 等 usage_logs 瘦身去掉
// 的排障列）由本表承载——瘦表，无 token/价格列。写入来源：recordRejected（本地
// 预用量拒绝 + 401 鉴权失败）+ record/finish 的错误行（abort/failover/4xx/5xx/
// network 半异常双轨，request_id 关联 usage_logs 同请求）。
// 分区表 DDL 由版本迁移管理（ent 钩子排除，测试自举另补增量列），
// 保留期独立（usage.err_log_retention_days，默认 7 天短保留）。
type ErrLog struct{ ent.Schema }

func (ErrLog) Fields() []ent.Field {
	return []ent.Field{
		field.Int64("id"),
		field.String("request_id"),
		// attempt_ordinal 尝试序号（spec 2026-11-18 retry-observability §4）：
		// 与 request_id 合成 S3 的去重键——同一 attempt 若在 attempt_logs 与
		// err_logs 都出现，attempt_logs 行优先。**物理列由 0003_attempt_logs.up.sql
		// 的 ALTER 加**（本表是分区表，被 migrateHookExcludesPartitioned 从 ent
		// 迁移里排除 ⇒ 本字段不进 0001 产物；errLogColumnDefs 也刻意不含它）。
		//
		// 只有 failover 循环内的四处产出点填值（首字节前客户端取消 / SDK fatal /
		// 循环可见 4xx / 耗尽），其余一律 NULL：recordRejected 的本地拒绝、
		// record、codex 本地拒绝、caller 侧 handled=true 终态都没有 attempt
		// 语义（S3 显示为 ordinal_unknown）。
		field.Int16("attempt_ordinal").Optional().Nillable(),
		// client_ip 审计列——供应商头识别 + RemoteAddr
		// 兜底（proxy.behind_cdn 开关门控；与 usage_logs 同列同步加）；拒绝行
		// （401 鉴权失败等）也带（guardPipeline 入口鉴权前提取）。NULL = Optional
		// 未 Set。
		field.String("client_ip").Optional().Nillable(),
		field.Int64("group_id").Optional().Nillable(),
		field.Int64("account_id").Optional().Nillable(),
		field.Int64("template_id").Optional().Nillable(),
		// 归属字段（context 传递，0 = 无）：401 鉴权失败行无 KeyMeta → 全部
		// 0/NULL（无效 key 本质不可归因，可接受——架构审查 A1；仅 request_id +
		// format + status 可关联）。
		field.Int64("user_id").Optional().Nillable(),
		field.Int64("key_id").Optional().Nillable(),
		field.String("model").Default(""),
		field.Enum("format").
			// gemini：/v1beta 客户端面拒绝/错误行同鉴（不过 validator 会静默丢行）。
			Values("openai-chat", "openai-responses", "openai-responses-ws", "openai-images", "anthropic", "openai-search", "gemini"),
		field.Int("status_code").Default(0),
		field.String("error_type").Default("none"),
		// commit_state 交付事实（spec-stream-failure-truth §5.2/§5.4，可空）：
		// 错误明细侧同样带交付事实——离线统计从 err_logs 取「纯错误行」时必须
		// 排除 commit_state ∈ {sent_ambiguous, response_started}
		// 的**已交付**失败行（那些行同时在 usage_logs，重复计
		// 数会虚增错误数）。取值域与语义同 usage_logs.commit_state；NULL = 未知
		// （历史行），保守不计入放行侧。
		field.String("commit_state").Optional().Nillable(),
		// 错误文本：连接级 err.Error() / 4xx+ 上游 body / 拒绝文案，域内截断
		// 500 字符（domain.TruncateErrMsg）；NULL = 无错误文本。
		field.String("error_message").Optional().Nillable(),
		field.Int64("latency_ms").Default(0),
		// 计费档位审计：service_tier 归一化值（priority/flex/fast/ultrafast/auto）
		// ——tier reject 的 tier 维度审计保留；NULL = 未计费路径。
		field.String("billing_tier").Optional().Nillable(),
		field.Time("created_at").Default(time.Now),
		// 0026：signals 为 NULL 表示未采集，字节零值和终态 false 都是实测值。
		field.Int16("stream_signals").Optional().Nillable(),
		field.Int64("stream_business_bytes").Optional().Nillable(),
		field.Bool("stream_source_terminal_seen").Optional().Nillable(),
	}
}

func (ErrLog) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("created_at"),
		// 查询面索引（架构审查 S1）：/err_logs 按用户/组过滤（/user/err_logs
		// 强制 user_id）——风暴表无 (user_id/group_id, created_at) 索引将逐
		// 分区 seq scan。
		index.Fields("group_id", "created_at"),
		index.Fields("user_id", "created_at"),
	}
}
