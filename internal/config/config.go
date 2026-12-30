// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package config

import (
	"encoding"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // 单二进制内嵌 IANA 库：Alpine 运行镜像不安装 tzdata。
	"unicode"
	"unicode/utf8"

	"github.com/go-viper/mapstructure/v2"
	"github.com/knadh/koanf/parsers/toml/v2"
	"github.com/knadh/koanf/providers/env/v2"
	"github.com/knadh/koanf/providers/file"
	"github.com/knadh/koanf/v2"

	"github.com/is7qin/c3api/internal/domain"
)

type Config struct {
	Server    ServerConfig    `koanf:"server"`
	Log       LogConfig       `koanf:"log"`
	Auth      AuthConfig      `koanf:"auth"`
	DB        DBConfig        `koanf:"db"`
	Redis     RedisConfig     `koanf:"redis"`
	Proxy     ProxyConfig     `koanf:"proxy"`
	Upstream  UpstreamConfig  `koanf:"upstream"`
	Scheduler SchedulerConfig `koanf:"scheduler"`
	Usage     UsageConfig     `koanf:"usage"`
	Billing   BillingConfig   `koanf:"billing"`
	Routing   RoutingConfig   `koanf:"routing"`
	Supplier  SupplierConfig  `koanf:"supplier"`
}

// RoutingConfig 路由观测的**运维/存储**参数。策略参数（分层阈值、探索比例、
// 窗口长度等）仍不可配——它们是算法事实（编译正确性输入），不是部署旋钮；
// 保留深度则是存储成本与可查深度的权衡，必须可配。
//
// observation_retention_days 地板 = 正确性回看下界 + 24h 边际（见 validate）：
// 低于地板则编译器/事故判定的 24h 基线窗会读到已被 retention DROP 的分钟，
// 静默少算 → 启动即失败（fail-fast，不给"看起来能跑"的降级路径）。
type RoutingConfig struct {
	// ObservationRetentionDays 观测面（flow/frontier 读 + 保留 worker DROP）
	// 保留天数。默认 7；地板 2（= BaselineLookback 24h + 24h 边际）。
	ObservationRetentionDays int `koanf:"observation_retention_days"`
}

type ServerConfig struct {
	Addr              string        `koanf:"addr"`
	ReadHeaderTimeout time.Duration `koanf:"read_header_timeout"`
	MaxHeaderBytes    int           `koanf:"max_header_bytes"`
	TimeZone          string        `koanf:"time_zone"`
	// ShutdownDrain HTTP 优雅停机窗口：SIGTERM 后先给在途请求这么长时间收尾，到点才
	// Close 强断长连接（流式请求由客户端断开触发的 abort 照常结算**已收到**的 usage）。
	// 默认 2s。它与固定尾部组成**共享主 deadline**（ShutdownBudget），不是"进程必在该
	// 时间内退出"的保证：尾部里还有各自重设预算的收尾（实例除名 2s、quality 终态快照
	// 1s），会越过主 deadline——见 GracefulStopBudget。
	ShutdownDrain time.Duration `koanf:"shutdown_drain"`
}

// shutdownTailBudget 主 deadline 里"非 HTTP 窗口"的那一段：等在途归零、worker 反向
// 排空（recorder 排空/refill 收敛）、终态日志。
//
// 不给配的理由是它没有策略含义（随部署变化的是 HTTP 窗口，那个才是 shutdown_drain），
// 不是"配小了会谎称干净退出"——排空失败本身有独立上报路径（shutdownTail 的 Error 级
// "shutdown incomplete"）。数值 8s 是从改造前的 10s−2s 直接减出来的，不是新拍的。
const shutdownTailBudget = 8 * time.Second

// shutdownIndependentTailBudget 会在主 deadline **之后**继续跑的收尾：实例除名
// （discovery 的 ZREM 用 WithoutCancel 后自设 2s）与 quality recorder 终态快照（自设
// 1s）。它们不受 ShutdownBudget 约束，所以编排器的 grace 必须额外加这一段。
const shutdownIndependentTailBudget = 3 * time.Second

// ShutdownBudget 停机主 deadline = HTTP 优雅窗口 + 固定尾部。它约束
// Shutdown → Close → 等在途归零 → worker 排空这条链（main 用它建 context）。
func (s ServerConfig) ShutdownBudget() time.Duration {
	return s.ShutdownDrain + shutdownTailBudget
}

// GracefulStopBudget 编排器（docker stop_grace_period / k8s
// terminationGracePeriodSeconds）必须给的最小 grace = 主 deadline + 独立收尾。
// 本进程看不见编排器的设置，只能靠部署模板与部署契约门禁对齐。
func (s ServerConfig) GracefulStopBudget() time.Duration {
	return s.ShutdownBudget() + shutdownIndependentTailBudget
}

type LogConfig struct {
	Level  string `koanf:"level"`
	Output string `koanf:"output"`
}

// AuthConfig JWT 密钥：强制（C3API_AUTH_JWT_SECRET），缺失启动失败——
// 随机生成 = 重启全失效 + 多实例不一致（评审定夺①）。
type AuthConfig struct {
	JWTSecret string `koanf:"jwt_secret"`
}

// DBConfig 数据库连接。DSN 无需手工写 lock_timeout——OpenPG 统一补丁
// （计费路径防卡死 lock_timeout=5s 会话级 + 计费结算事务 per-tx
// 10s 超时 + MaxConnLifetime=30m 滚动轮换，详见 repository.OpenPG /
// BillingRepo.SettleBalanceBatch/SettleFefoBatch；statement_timeout 不设
// 会话级——与 admin 面 ScanStats 大窗口聚合实测冲突降级，见
// f1-impl-report.md；用户 DSN 已显式配置同名参数时尊重用户配置不覆盖）。
type DBConfig struct {
	DSN      string `koanf:"dsn"`
	MaxConns int    `koanf:"max_conns"`
}

// RedisConfig Redis 连接（spec 2026-08-25-redis-foundation-design §2.1）：Redis 自
// 本期起为必需依赖（与 PostgreSQL 并列）——addr 必填，空 = 启动即 fatal；Ping 校验
// 在 main 的 redisx.Open（配置层零 go-redis 依赖，纯数据）。env 覆盖
// C3API_REDIS_ADDR / C3API_REDIS_PASSWORD / C3API_REDIS_DB（首下划线替换惯例自动
// 成立：redis.addr 等）；未知键经 ErrorUnused 启动报错。
type RedisConfig struct {
	Addr     string `koanf:"addr"`
	Password string `koanf:"password"`
	DB       int    `koanf:"db"` // <0 非法（0 = 默认库）
}

type ProxyConfig struct {
	FilesModel             string        `koanf:"files_model"`
	FilesTemplateID        int64         `koanf:"files_template_id"`
	MaxBodySize            int64         `koanf:"max_body_size"`
	MaxInflight            int64         `koanf:"max_inflight"`
	ConcurrencyWaitTimeout time.Duration `koanf:"concurrency_wait_timeout"`
	AffinityWaitTimeout    time.Duration `koanf:"affinity_wait_timeout"`
	MaxWaiting             int           `koanf:"max_waiting"`
	UpstreamTimeout        time.Duration `koanf:"upstream_timeout"` // 非流式上游请求超时，含完整响应体读取
	UpstreamStreamTimeout  time.Duration `koanf:"upstream_stream_timeout"`
	// FailoverAttempts 总尝试次数（含首次）——合法域 1..8（intelligent routing
	// 契约：AttemptPlan 固定 [8] attempted-ID 集去重，>8 无法保证不重复选号；
	// 0/负值启动即拒绝：failover 循环零次执行，首次选号占用的并发槽永不释放，
	// 组内账号耗尽后全组 429 死锁）。
	FailoverAttempts int  `koanf:"failover_attempts"`
	UsageCapture     bool `koanf:"usage_capture"`
	// BehindCDN 客户端 IP 识别开关（config 文件键，非 admin
	// setting；2026-10-07 默认翻转 false → true）：true（默认）→ 按序采信
	// CF-Connecting-IP / True-Client-IP / X-Real-IP（首个非空头），全空回退
	// RemoteAddr；false → 完全不读供应商头，直取 RemoteAddr（零伪造面，与直连
	// 行为一致）。部署前提：默认采信供应商头仅当源站只对 CDN/反向代理暴露
	// （防火墙层封直连）时安全——直连公网暴露可自填任意值，此时须显式置 false；
	// client_ip 为审计/排障的尽力而为标识，非安全边界。可选键，旧配置不带此键
	// → 默认 true（注意：与旧版零值 false 行为不同）。
	BehindCDN bool `koanf:"behind_cdn"`
	// LowBalanceMaxConcurrency 低余额时用户级并发上限（默认 5；0 = 关闭该特性，
	// 退回原 UserMaxConc）。
	LowBalanceMaxConcurrency int `koanf:"low_balance_max_concurrency"`
	// LowBalanceThresholdUSD 触发阈值（USD，默认 10）；余额严格小于它时把
	// 用户级并发上限钳为 LowBalanceMaxConcurrency。派生单位 = USDToUnits（×1e9）取整。
	LowBalanceThresholdUSD float64 `koanf:"low_balance_threshold_usd"`
	// StreamKeepaliveInterval 上游响应后，网关在静默期向客户端写心跳的间隔
	// （默认 10s；0 = 关闭通用定时心跳）。Gemini SSE 写空分隔符 `\n\n`，
	// Gemini JSON 数组不发心跳；其它 SSE（含 typed images）写 `: keepalive\n`。
	// 不改写上游透传字节。codex images 合成路径由 SDK 自带 60s 保活驱动，
	// 不受此键影响（60s 不满足最严 LB 的 ≤60s 读超时）。
	StreamKeepaliveInterval time.Duration `koanf:"stream_keepalive_interval"`
}

// ReadAndProbeTimeout 让 HTTP 入站请求读取和账号健康探测沿用更短的上游超时，但不超过 120s。
func (p ProxyConfig) ReadAndProbeTimeout() time.Duration {
	return min(p.UpstreamTimeout, 2*time.Minute)
}

type UpstreamConfig struct {
	MaxIdleConns        int           `koanf:"max_idle_conns"`
	MaxIdleConnsPerHost int           `koanf:"max_idle_conns_per_host"`
	IdleConnTimeout     time.Duration `koanf:"idle_conn_timeout"`
	DialTimeout         time.Duration `koanf:"dial_timeout"`
	ForceHTTP2          bool          `koanf:"force_http2"`
	// HTTP2Shards h2 连接分片数（spec-upstream-h2-sharding）：>1 时上游并发摊到 N 个
	// 独立连接池，换 N 倍上行 BDP 与 1/N 的 TCP HOL 影响面；1 = 历史行为（回滚开关）。
	// 只在 force_http2 = true 时生效（h1 无共享连接窗，分片只会放大连接数）。
	HTTP2Shards int `koanf:"http2_shards"`
}

// SchedulerConfig 注意：cooldown_429 / backoff_base / backoff_max 已删除
// （不向后兼容）——配置含这些旧键将启动报错（ErrorUnused）。
type SchedulerConfig struct {
	DefaultMaxConcurrency int           `koanf:"default_max_concurrency"`
	SyncInterval          time.Duration `koanf:"sync_interval"`
}

type UsageConfig struct {
	BatchSize          int           `koanf:"batch_size"`
	FlushInterval      time.Duration `koanf:"flush_interval"`
	LogRetentionDays   int           `koanf:"log_retention_days"`
	QuotaFlushInterval time.Duration `koanf:"quota_flush_interval"` // quota 增量批量回写 cadence
	FlushWorkers       int           `koanf:"flush_workers"`        // flush 并行 worker 数（管道化分片并行；明细/额度共用）
	// StatsAggInterval 离线聚合周期（spec 2026-08-14：使用量统计离线聚合化——
	// 独立 worker 每周期从 DB 重建 usage_stats；默认 5m；0 = 禁用聚合）。
	StatsAggInterval time.Duration `koanf:"stats_agg_interval"`
	// err_logs 错误审计明细（分表设计）：有界队列 + 背压采样丢弃（风暴不淹没
	// DB 不爆内存；DB 写速率上界 = ErrLogBatchSize/ErrLogFlushInterval）。
	ErrLogQueueSize     int           `koanf:"errlog_queue_size"`     // 队列容量（默认 4096）
	ErrLogBatchSize     int           `koanf:"errlog_batch_size"`     // 每批落盘行数（默认 500）
	ErrLogFlushInterval time.Duration `koanf:"errlog_flush_interval"` // 批间隔（默认 500ms）
	ErrLogRetentionDays int           `koanf:"errlog_retention_days"` // err_logs 分区保留天数（默认 7 天短保留——错误审计；<= 0 = 不删除）
	// AttemptRetentionDays attempt_logs 分区保留天数（默认 7 天，与 err_logs 同档
	// ——尝试明细与错误审计是同一次失败的两个视角，保留期不该错开）；
	// <= 0 = 不删除。
	AttemptRetentionDays int `koanf:"attempt_retention_days"`
	// StatsRetentionDays usage_stats 分区保留天数（默认 180 天——聚合统计长保留；
	// usage_stats 也分区化，清理 DROP 分区 O(1)——PG DELETE 不释放空间；
	// <= 0 = 不删除）。
	StatsRetentionDays int `koanf:"stats_retention_days"`
}

// BillingConfig 计费：Enabled 默认开（全链默认开启：代码默认 +
// 模板默认一致；空价格表 = 全模型 402——首次启动需先同步价格（POST
// /api/admin/pricing/sync）；余额预检 + FEFO 条件扣费 + 优雅停机排空全链随之生效。
// 本地开发可用 enabled=false 显式退回纯代理模式）。
type BillingConfig struct {
	Enabled                bool          `koanf:"enabled"`
	FlushInterval          time.Duration `koanf:"flush_interval"`           // 计费游标轮询周期（ledger-cursor：每周期取批消费 unbilled 账本）
	BalanceRefreshInterval time.Duration `koanf:"balance_refresh_interval"` // 余额快照全量刷新周期
}

func defaults() *Config {
	return &Config{
		Server: ServerConfig{Addr: ":8080", ReadHeaderTimeout: 10 * time.Second, MaxHeaderBytes: 1 << 20, ShutdownDrain: 2 * time.Second},
		Log:    LogConfig{Level: "warn", Output: "stdout"},
		// 10→20（billing 8 worker + stats 8 worker + 余量；统计 COPY 批量写已改毫秒级短事务）。
		// 连接参数（lock_timeout=5s 会话级 + 计费结算 per-tx 10s 超时 + MaxConnLifetime=30m，
		// 计费路径防卡死）由 OpenPG/SettleBalance·SettleFefo 统一补，DSN 无需手工写（用户
		// 显式配置同名参数时尊重不覆盖；statement_timeout 不设会话级——副作用核实见 f1-impl-report.md）。
		DB: DBConfig{MaxConns: 20},
		Proxy: ProxyConfig{
			MaxBodySize: 64 << 20, MaxInflight: 50000,
			ConcurrencyWaitTimeout: 2 * time.Second, AffinityWaitTimeout: 150 * time.Millisecond, MaxWaiting: 512,
			UpstreamTimeout: 10 * time.Minute, UpstreamStreamTimeout: 30 * time.Minute,
			FailoverAttempts: domain.DefaultFailoverAttempts, UsageCapture: true, BehindCDN: true,
			LowBalanceMaxConcurrency: 5, LowBalanceThresholdUSD: 10, StreamKeepaliveInterval: 10 * time.Second,
		},
		Upstream:  UpstreamConfig{MaxIdleConns: 8192, MaxIdleConnsPerHost: 2048, IdleConnTimeout: 90 * time.Second, DialTimeout: 10 * time.Second, ForceHTTP2: true, HTTP2Shards: 1},
		Scheduler: SchedulerConfig{DefaultMaxConcurrency: 8, SyncInterval: 30 * time.Second},
		Usage:     UsageConfig{BatchSize: 500, FlushInterval: 500 * time.Millisecond, LogRetentionDays: 30, QuotaFlushInterval: 10 * time.Second, FlushWorkers: 8, StatsAggInterval: 5 * time.Minute, ErrLogQueueSize: 4096, ErrLogBatchSize: 500, ErrLogFlushInterval: 500 * time.Millisecond, ErrLogRetentionDays: 7, AttemptRetentionDays: 7, StatsRetentionDays: 180},
		Billing:   BillingConfig{Enabled: true, FlushInterval: 250 * time.Millisecond, BalanceRefreshInterval: 10 * time.Second},
		Routing:   RoutingConfig{ObservationRetentionDays: 7},
		Supplier: SupplierConfig{
			Enabled:              false,
			FreezeEnabled:        true,
			FreezeHours:          24,
			ThawGranularity:      2 * time.Hour,
			ShareBpDefault:       1000,
			PayoutMaxBacklogRows: 10000,
			PayoutMaxBacklogAge:  10 * time.Minute,
			PayoutMaxObserveAge:  3 * time.Minute,
			RiskReviewMaxAge:     24 * time.Hour,
		},
	}
}

// Load 先应用默认值，再叠加 TOML 文件，最后叠加 C3API_ 前缀 env（前缀必须大写），
// 然后统一校验（validate：duration/数值下限、必填、占位密钥、未知键——fail-fast）。
// 配置仅启动时读取，变更需滚动重启（无热更新）。
func Load(path string) (*Config, error) {
	c := defaults()
	k := koanf.New(".")
	if path != "" {
		if err := k.Load(file.Provider(path), toml.Parser()); err != nil {
			return nil, err
		}
	}
	if err := k.Load(env.Provider(".", env.Opt{
		Prefix: "C3API_",
		TransformFunc: func(k, v string) (string, any) {
			k = strings.ToLower(strings.TrimPrefix(k, "C3API_"))
			if i := strings.Index(k, "_"); i >= 0 {
				k = k[:i] + "." + k[i+1:]
			}
			return k, v
		},
	}), nil); err != nil {
		return nil, err
	}
	// ErrorUnused：配置显式写未知键（拼写错误/已删旧键）→ 启动报错。
	// ⚠ DecoderConfig 必须完整复制 koanf 默认（StringToTimeDurationHookFunc +
	// textUnmarshalerHookFunc + WeaklyTypedInput: true）——漏任一：duration 字符串
	// 解析（"500ms"）全失效，且 env 路径裸数字 fail-fast 保护丢失（交叉风险）。
	if err := k.UnmarshalWithConf("", c, koanf.UnmarshalConf{
		DecoderConfig: &mapstructure.DecoderConfig{
			DecodeHook: mapstructure.ComposeDecodeHookFunc(
				checkProxyTypes,
				mapstructure.StringToTimeDurationHookFunc(),
				textUnmarshalerHookFunc()),
			WeaklyTypedInput: true,
			ErrorUnused:      true,
		},
	}); err != nil {
		return nil, err
	}
	return c, validate(c)
}

// 在 WeaklyTypedInput 把 false、0.5 截成 0（关闭等待）或 true 变成 1 个等待位之前拦截。
func checkProxyTypes(_ reflect.Type, to reflect.Type, data any) (any, error) {
	if to != reflect.TypeOf(ProxyConfig{}) {
		return data, nil
	}
	fields, _ := data.(map[string]any)
	// Only omission disables Files. Catch explicit zero, aliases and weak conversions
	// before they can select a different deployment-wide namespace.
	var modelSet, idSet bool
	for name, value := range fields {
		switch {
		case strings.EqualFold(name, "files_model"):
			model, _ := value.(string)
			if modelSet || model == "" {
				return nil, fmt.Errorf("proxy.files_model must be a single non-empty string")
			}
			modelSet = true
		case strings.EqualFold(name, "files_template_id"):
			id, ok := value.(int64)
			if raw, isString := value.(string); isString {
				parsed, err := strconv.ParseInt(raw, 10, 64)
				id, ok = parsed, err == nil && strconv.FormatInt(parsed, 10) == raw
			}
			if idSet || !ok || id <= 0 {
				return nil, fmt.Errorf("proxy.files_template_id must be a single positive integer")
			}
			idSet = true
		}
		switch value.(type) {
		case bool, float64:
			// 与解码器的字段匹配规则一致，不能只查小写键。
			for _, key := range []string{"concurrency_wait_timeout", "affinity_wait_timeout", "max_waiting"} {
				if strings.EqualFold(name, key) {
					return nil, fmt.Errorf("proxy.%s: invalid type %T", key, value)
				}
			}
		}
	}
	return data, nil
}

// validate Load 末尾统一校验（fail-fast，错误含 koanf 字段路径，形如
// "scheduler.sync_interval must be > 0"）：
//   - duration 字段 ≥1ms 硬校验：拦截 5 处 time.NewTicker panic 面（scheduler/
//     usage×2/flusher×2）与 errlog.go:123 第 6 个 ticker 的 500ns 烧穿面（
//     裸数字 `flush_interval = 500` → 500ns ticker → 队列非空 DB 写风暴 / 队列空
//     CPU 忙轮询）。errlog_flush_interval=0 由"钳位到默认"变为"启动报错"——有意
//     选择（errlog 无文档化"0=禁用"语义，取"全部 duration 字段"立场）；
//   - 数值字段 ≥1：DefaultMaxConcurrency（silent 全坏面——从"健康地拒绝全流量"
//     转启动即报错）、DB.MaxConns（puddle 层报 MaxSize 无法归因到 db.max_conns）；
//   - 必填：auth.jwt_secret / db.dsn（自 main.go:64-66 移入内聚；静态管理面
//     token 配置键已删除——/admin 仅接受 platform_admin 身份（JWT 或其管理 key））；
//   - 占位密钥精确匹配拒绝（change-me 系列防原样部署鉴权绕过；精确匹配防误杀恰
//     以 change-me 开头的合法随机值，派生占位由"空值 + 强制 env"形态兜底）。
//
// 明确排除：retention 天数（<=0 = 不删除，文档化惯例）、int 型钳位字段
// （BatchSize/FlushWorkers/ErrLogQueueSize/ErrLogBatchSize）。
// Proxy.MaxInflight 由 EffectiveMaxInflight 统一校验和派生。
// routingRetentionMargin 观测保留地板在正确性回看下界之上的边际（24h）：覆盖
// 日分区边界（分区按 UTC 日 DROP，cutoff 落在分区内时该分区仍存活）与时钟抖动。
const routingRetentionMargin = 24 * time.Hour

func validate(c *Config) error {
	if model := c.Proxy.FilesModel; model != "" || c.Proxy.FilesTemplateID != 0 {
		if c.Proxy.FilesTemplateID <= 0 || model == "" || len(model) > 256 || !utf8.ValidString(model) ||
			strings.IndexFunc(model, func(r rune) bool { return !unicode.IsPrint(r) || unicode.IsSpace(r) || r == '*' }) != -1 {
			return fmt.Errorf("proxy.files_model (one logical model, 1..256 bytes) and proxy.files_template_id (>0) must be set together")
		}
	}
	for _, d := range []struct {
		path      string
		value     time.Duration
		allowZero bool // 0 = 合法语义（禁用以外的 duration 字段）
	}{
		{"proxy.upstream_timeout", c.Proxy.UpstreamTimeout, false},
		{"proxy.upstream_stream_timeout", c.Proxy.UpstreamStreamTimeout, false},
		// stream_keepalive_interval：0 = 关闭通用定时心跳（合法语义）；
		// 非 0 必须 ≥1ms（防 ticker panic 面）。
		{"proxy.stream_keepalive_interval", c.Proxy.StreamKeepaliveInterval, true},
		{"scheduler.sync_interval", c.Scheduler.SyncInterval, false},
		{"usage.flush_interval", c.Usage.FlushInterval, false},
		{"usage.quota_flush_interval", c.Usage.QuotaFlushInterval, false},
		{"usage.errlog_flush_interval", c.Usage.ErrLogFlushInterval, false},
		// stats_agg_interval：0 = 禁用聚合（合法语义）；非 0 必须 ≥1ms（防 ticker
		// panic 面——裸数字 500 → 500ns 合法值域外）。
		{"usage.stats_agg_interval", c.Usage.StatsAggInterval, true},
		{"billing.flush_interval", c.Billing.FlushInterval, false},
		{"billing.balance_refresh_interval", c.Billing.BalanceRefreshInterval, false},
		// upstream 连接池超时：0 = 永不回收 idle 连接 / 无拨号超时（与 fail-fast
		// 哲学相悖——spec 2026-08-17 补下限；默认 90s/10s 安全不受影响）。
		// server.shutdown_drain：0 会让 http.Server.Shutdown 立即超时（优雅停机名存
		// 实亡，长流一律被强断），启动即拒绝；上限见下方 int/时长上界段。
		{"server.shutdown_drain", c.Server.ShutdownDrain, false},
		{"upstream.idle_conn_timeout", c.Upstream.IdleConnTimeout, false},
		{"upstream.dial_timeout", c.Upstream.DialTimeout, false},
	} {
		if d.allowZero && d.value == 0 {
			continue
		}
		if d.value < time.Millisecond {
			return fmt.Errorf("%s must be >= 1ms (got %s)", d.path, d.value)
		}
	}
	// 总时限与亲和宽限各自允许关闭；宽限按剩余总预算截断。
	for _, wait := range []struct {
		path string
		d    time.Duration
	}{
		{"proxy.concurrency_wait_timeout", c.Proxy.ConcurrencyWaitTimeout},
		{"proxy.affinity_wait_timeout", c.Proxy.AffinityWaitTimeout},
	} {
		if wait.d != 0 && (wait.d < time.Millisecond || wait.d > 30*time.Second) {
			return fmt.Errorf("%s must be 0 or 1ms..30s (got %s)", wait.path, wait.d)
		}
	}
	if c.Proxy.MaxWaiting < 1 || c.Proxy.MaxWaiting > 65536 {
		return fmt.Errorf("proxy.max_waiting must be 1..65536 (got %d)", c.Proxy.MaxWaiting)
	}
	// int 下限表——proxy.failover_attempts 语义为"总尝试次数（含首次）"（total
	// attempts, first attempt counts）：0 会绕过 failover 循环且首次选号占用的
	// 并发槽永不释放（组内账号耗尽后全组 429 死锁），启动即拒绝。
	for _, n := range []struct {
		path  string
		value int
	}{
		{"scheduler.default_max_concurrency", c.Scheduler.DefaultMaxConcurrency},
		{"db.max_conns", c.DB.MaxConns},
		{"proxy.failover_attempts", c.Proxy.FailoverAttempts},
		// proxy.max_body_size：n<1 经 MaxBytesReader 归一 0 → 全量非空请求 413
		// （internal/proxy/caller.go 用法；spec 2026-08-17 补下限，启动即拒绝）。
		{"proxy.max_body_size", int(c.Proxy.MaxBodySize)},
		{"upstream.http2_shards", c.Upstream.HTTP2Shards},
	} {
		if n.value < 1 {
			return fmt.Errorf("%s must be >= 1 (got %d)", n.path, n.value)
		}
	}
	// proxy.failover_attempts 上限 8（intelligent routing 契约）：AttemptPlan 用
	// 固定 [8] attempted-ID 集做跨账号去重，>8 无法保证不重复选号；启动即拒绝，
	// 与下限 1 成对锁定合法域 1..8（默认 3）。
	// server.shutdown_drain 上限 10m：长流不靠 drain 收尾——到点由 Close 强断并按已收到
	// 的 usage 结算；分钟级的窗口只是把 pod 拖住，不会多救回一条流。与其留一个"配了也不
	// 产生收益"的旋钮，启动即拒绝（默认 2s 不受影响）。
	if c.Server.ShutdownDrain > 10*time.Minute {
		return fmt.Errorf("server.shutdown_drain must be <= 10m (got %s)", c.Server.ShutdownDrain)
	}
	// upstream.http2_shards 上限 64：分片数就是连接数与 fd 的乘数（每个活跃 origin
	// 每片一条长连），再大只会在 TLS 握手上烧 CPU；合法域 1..64，默认 1（opt-in）。
	if c.Upstream.HTTP2Shards > 64 {
		return fmt.Errorf("upstream.http2_shards must be <= 64 (got %d)", c.Upstream.HTTP2Shards)
	}
	if c.Proxy.FailoverAttempts > domain.MaxFailoverAttempts {
		return fmt.Errorf("proxy.failover_attempts must be <= %d (got %d)", domain.MaxFailoverAttempts, c.Proxy.FailoverAttempts)
	}
	// proxy.low_balance_max_concurrency：并发上限不能为负——<0 启动即拒绝。
	// 仅当 >0（特性开启）时才要求阈值 >0（否则阈值无意义/钳制恒不触发）；
	// ==0（关闭）→ 两键均不参与校验，阈值任意值一律忽略。
	if c.Proxy.LowBalanceMaxConcurrency < 0 {
		return fmt.Errorf("proxy.low_balance_max_concurrency must be >= 0 (got %d)", c.Proxy.LowBalanceMaxConcurrency)
	}
	if c.Proxy.LowBalanceMaxConcurrency > 0 && c.Proxy.LowBalanceThresholdUSD <= 0 {
		return fmt.Errorf("proxy.low_balance_threshold_usd must be > 0 (got %v) when proxy.low_balance_max_concurrency > 0", c.Proxy.LowBalanceThresholdUSD)
	}
	for _, r := range []struct {
		path  string
		value string
		hint  string // env 覆盖变量名（错误文案可归因）
	}{
		{"auth.jwt_secret", c.Auth.JWTSecret, "C3API_AUTH_JWT_SECRET"},
		{"db.dsn", c.DB.DSN, "C3API_DB_DSN"},
		// Redis 必选（foundation spec §2.1：空 = 配置缺失 → 启动即 fatal）。
		{"redis.addr", c.Redis.Addr, "C3API_REDIS_ADDR"},
	} {
		if r.value == "" {
			return fmt.Errorf("%s is required (set in config file or %s)", r.path, r.hint)
		}
	}
	for _, p := range []struct {
		path  string
		value string
	}{
		{"auth.jwt_secret", c.Auth.JWTSecret},
		// redis.password 复用既有占位密钥校验（foundation spec §2.1）；空 = 无鉴权，合法。
		{"redis.password", c.Redis.Password},
	} {
		switch p.value {
		case "change-me", "change-me-too", "dev-jwt-secret-for-local":
			return fmt.Errorf("%s must not be a placeholder value (got %q); inject via C3API_AUTH_JWT_SECRET", p.path, p.value)
		}
	}
	if c.Redis.DB < 0 {
		return fmt.Errorf("redis.db must be >= 0 (got %d)", c.Redis.DB)
	}
	// routing.observation_retention_days 地板：观测保留深度必须完整覆盖
	// 正确性回看下界（BaselineLookback 24h）再加 24h 边际——1day == 24h 精确
	// 相等，故 24h 地板零边际，必须加 24h 覆盖日分区边界与时钟抖动。
	// 低于地板 = 编译/事故判定的基线窗会读到已 DROP 的分钟（静默少算）→ 启动失败。
	routingMinDays := int((domain.BaselineLookback + routingRetentionMargin) / (24 * time.Hour))
	if c.Routing.ObservationRetentionDays < routingMinDays {
		return fmt.Errorf("routing.observation_retention_days must be >= %d (got %d): the observation floor is BaselineLookback %s + %s margin",
			routingMinDays, c.Routing.ObservationRetentionDays, domain.BaselineLookback, routingRetentionMargin)
	}
	if c.Server.TimeZone != "" {
		if _, err := time.LoadLocation(c.Server.TimeZone); err != nil {
			return fmt.Errorf("server.time_zone: invalid IANA timezone %q: %w", c.Server.TimeZone, err)
		}
	}
	if _, err := EffectiveMaxInflight(c.Proxy.MaxInflight); err != nil {
		return err
	}
	// 供应商收益（spec 2026-10-09 §6.4）：专用校验函数（非既有两个表）。
	if err := validateSupplier(&c.Supplier); err != nil {
		return err
	}
	return nil
}

func EffectiveMaxInflight(raw int64) (int64, error) {
	if raw < 0 {
		return 0, fmt.Errorf("proxy.max_inflight must be >= 0 (got %d)", raw)
	}
	if raw == 0 {
		return 50000, nil
	}
	return raw, nil
}

// textUnmarshalerHookFunc 镜像 koanf v2.3.6 内部同名 hook（未导出，spec 要求完整
// 复制默认 DecoderConfig）：支持实现 encoding.TextUnmarshaler 的自定义 string 类型。
// 现配置结构无此类字段，保留与 koanf 默认行为逐位一致（防后续字段类型变更漂移）。
func textUnmarshalerHookFunc() mapstructure.DecodeHookFuncType {
	return func(
		f reflect.Type,
		t reflect.Type,
		data any,
	) (any, error) {
		if f.Kind() != reflect.String {
			return data, nil
		}
		result := reflect.New(t).Interface()
		unmarshaller, ok := result.(encoding.TextUnmarshaler)
		if !ok {
			return data, nil
		}

		// default text representation is the actual value of the `from` string
		var (
			dataVal = reflect.ValueOf(data)
			text    = []byte(dataVal.String())
		)
		if f.Kind() == t.Kind() {
			// source and target are of underlying type string
			var (
				err    error
				ptrVal = reflect.New(dataVal.Type())
			)
			if !ptrVal.Elem().CanSet() {
				// cannot set, skip, this should not happen
				if err := unmarshaller.UnmarshalText(text); err != nil {
					return nil, err
				}
				return result, nil
			}
			ptrVal.Elem().Set(dataVal)

			// We need to assert that both, the value type and the pointer type
			// do (not) implement the TextMarshaller interface before proceeding and simply
			// using the string value of the string type.
			// it might be the case that the internal string representation differs from
			// the (un)marshalled string.

			for _, v := range []reflect.Value{dataVal, ptrVal} {
				if marshaller, ok := v.Interface().(encoding.TextMarshaler); ok {
					text, err = marshaller.MarshalText()
					if err != nil {
						return nil, err
					}
					break
				}
			}
		}

		// text is either the source string's value or the source string type's marshaled value
		// which may differ from its internal string value.
		if err := unmarshaller.UnmarshalText(text); err != nil {
			return nil, err
		}
		return result, nil
	}
}
