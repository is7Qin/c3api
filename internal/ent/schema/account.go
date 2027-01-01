package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
)

type Account struct{ ent.Schema }

func (Account) Fields() []ent.Field {
	return []ent.Field{
		field.Int64("id"),
		field.String("name"),
		field.Int64("template_id"),
		// base_url 账号级覆盖（路由属性，置于静态凭据面
		// upstream_key 之前）：nil = 继承模板 base_url；非空 = 覆盖模板值。
		// 无迁移逻辑——ent auto-migrate 自动加列（accounts 非分区表），无默认值/
		// 回填：旧行 NULL = 继承模板（旧行为天然成立）。
		field.String("base_url").Optional().Nillable(),
		field.String("upstream_key"),
		field.Int("max_concurrency").Default(8),
		field.String("last_error").Optional().Nillable(),
		field.Time("last_used_at").Optional().Nillable(),
		// failed_at SDK 上报的运行时失效时刻（SDK 接入 T1——
		// 仅此一列；失效原因复用既有 last_error，两原因字段并存会漂移）。nil =
		// 未失效；与 enabled=false（管理面手动禁用）语义分离，两者可并存。
		field.Time("failed_at").Optional().Nillable(),
		field.String("failure_source").Optional().Nillable(),
		// failure_epoch 判决环境代际（E，spec 2026-11-28 §4.1）：凡能让 failed_at
		// 变化的写面（FailAccountCAS / RecoverAccountCAS / SetAccountFailed）成功时
		// +1；配置写入、SDK token 刷新、健康写入、启用/禁用都不推进。它是失效判决的
		// **新鲜度围栏**：recover 清空 failed_at 后无法区分"从未失效"与"失效过但已
		// 恢复"，E 是唯一能表达"以前所有判决作废"的量。
		// Default(1) 必需：非空列在 schema 创建/ADD COLUMN 时需要默认值；旧行取 1
		// 表示"带外代际"（本列引入之前的判决），不表示"从未有过判决"。
		field.Int64("failure_epoch").Default(1),
		field.Bool("enabled").Default(true),
		field.Int64("lifecycle_revision").Default(1),
		// identity_revision 身份纪元（K，spec §5.2）：仅管理面身份类字段写入
		// （§2.1，含可轮换凭据）使其 +1；SDK 自动 token 刷新不推进。
		// Default(1) 必需：非空列在 schema 创建/ADD COLUMN 时需要默认值，
		// 且定义"新行初值 = 1"（§3.2 创建默认 identity_revision=1）。
		field.Int64("identity_revision").Default(1),
		field.Int("upstream_cost_multiplier_bp").Default(10000),
		field.String("cache_domain").Optional().Nillable(),
		// supplier_user_id 账号归属（spec 2026-10-09 §3.2）：NULL = 平台自有。
		// Identity = false：归属变更是账务属性，不推进 identity_revision（K）。
		// 无迁移逻辑——ent auto-migrate 自动加列（accounts 非分区表），旧行
		// NULL = 平台自有。
		field.Int64("supplier_user_id").Optional().Nillable(),
		// proxy_id 保留出口首项（NULL = 直连）；代理软删，不建 edge/外键。
		field.Int64("proxy_id").Optional().Nillable(),
		field.Time("updated_at").Default(time.Now).UpdateDefault(time.Now),
		field.Time("deleted_at").Optional().Nillable(), // 软删除时间戳（nil = 存活）；null 语义 = 未删除
		field.Time("created_at").Default(time.Now),
		// 0025_account_egress：只存第 2..N 项；BPS 持久凭据代际为 NULL 时沿用 K。
		field.JSON("additional_proxy_ids", []int64{}).Default([]int64{}),
		field.Int64("bps_auth_epoch").Optional().Nillable(),
		// 0028_account_reentry：仅删除时记录；旧墓碑没有额度放行证明。
		field.Bool("quota_unblocked_at_delete").Default(false),
	}
}

func (Account) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("template", Template.Type).
			Ref("accounts").
			Field("template_id").
			Unique().
			Required(),
		edge.To("groups", Group.Type),
		// ext 账号类型化鉴权扩展（1:1；api_key 类型无 ext 行）
		edge.To("ext", AccountExt.Type),
	}
}
