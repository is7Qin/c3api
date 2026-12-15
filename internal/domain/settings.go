// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

// 内置设置注册表（类型化配置）：key/type/value 默认值。管理面 PUT 落库覆盖；
// DB 无行即默认（Get 读路径免初始化）。新增内置项 = 在此追加 + 管理面允许列表
// 同步（service.ValidateSetting 用）。
// 数值条目 Min/Max 域（nil = 无限制）：管理面 UpdateSetting 越界 → 400 拒绝
// （护栏前置，消费端零改动；仅注册表承载，不落库）。PolicyValues 枚举
// 域：字符串条目合法值清单（service 校验从注册表派生，消双处同步）。
var DefaultSettings = []Setting{
	{Key: "signup_enabled", Type: SettingTypeSwitch, Value: "true"},
	// 新用户初始资源：公开注册路径应用；管理面 CreateUser 不套默认（显式传值）。
	{Key: "default_user_max_concurrency", Type: SettingTypeNumber, Value: "0", Min: new(int64(0))}, // 0 = 不限
	{Key: "default_user_balance", Type: SettingTypeNumber, Value: "0", Min: new(int64(0))},         // 最小单位
	{Key: "default_user_temp_balance", Type: SettingTypeNumber, Value: "0", Min: new(int64(0))},    // 0 = 不送
	{Key: "default_user_temp_balance_ttl_days", Type: SettingTypeNumber, Value: "30", Min: new(int64(0))},
	// litellm 模型价格同步（计费价格来源）：worker 定期拉取 + 管理端手动设价。
	{Key: "price_source_url", Type: SettingTypeString,
		Value: "https://raw.githubusercontent.com/BerriAI/litellm/main/model_prices_and_context_window.json"},
	{Key: "price_sync_cron", Type: SettingTypeString, Value: "0 3 * * *"}, // cron 表达式（gronx 解析）
	// service_tier 转发策略（计费）：priority/flex/fast/ultrafast 请求分别按
	// 对应 key 处理转发体——passthrough（默认，原样转发）/ strip（删除该字段）
	// / reject（400 拒绝，不转发）；auto/空恒透传。PolicyValues 枚举域是值域
	// 单一事实源（service.UpdateSetting 校验从注册表派生，见 setting.go）。
	{Key: "service_tier_policy_priority", Type: SettingTypeString, Value: "passthrough",
		PolicyValues: []string{"passthrough", "strip", "reject"}},
	{Key: "service_tier_policy_flex", Type: SettingTypeString, Value: "passthrough",
		PolicyValues: []string{"passthrough", "strip", "reject"}},
	{Key: "service_tier_policy_fast", Type: SettingTypeString, Value: "passthrough",
		PolicyValues: []string{"passthrough", "strip", "reject"}},
	{Key: "service_tier_policy_ultrafast", Type: SettingTypeString, Value: "passthrough",
		PolicyValues: []string{"passthrough", "strip", "reject"}},
	// 邮件服务（email service）：全部走运行时设置，非 config.toml。
	{Key: "mail.enabled", Type: SettingTypeSwitch, Value: "false"},
	{Key: "mail.register_verification", Type: SettingTypeSwitch, Value: "false"},
	{Key: "mail.smtp_host", Type: SettingTypeString, Value: ""},
	{Key: "mail.smtp_port", Type: SettingTypeNumber, Value: "465", Min: new(int64(1)), Max: new(int64(65535))},
	{Key: "mail.smtp_username", Type: SettingTypeString, Value: ""},
	{Key: "mail.smtp_password", Type: SettingTypeString, Value: ""},
	{Key: "mail.from_address", Type: SettingTypeString, Value: ""},
	{Key: "mail.tls", Type: SettingTypeString, Value: "implicit", PolicyValues: []string{"starttls", "implicit", "none"}},
	// 余额预警全局开关（余额低于阈值时邮件通知）。
	{Key: "balance_warning.enabled", Type: SettingTypeSwitch, Value: "false"},
	// 支付网关（spec 支付网关 v2 §15-7）：**只剩 4 键**。
	// 账户凭据 / 渠道汇率 / 币种 / 单笔限额全部在 payment_accounts +
	// payment_channels 两行表里（"账户是数据"），v1 的 13 个键（epay 5 个、
	// min_usd/max_usd、alipay/wxpay 各 3 个）已删除——任何 v2 代码都不得再读写它们。
	//
	//  1. `payment.enabled` 只管**创建订单**（F16：拿开关闸 notify 直接造成资损）。
	//  2. notify/portal base_url 只填 scheme+host，路径由 service 拼（运维写路径 = 双重前缀）。
	//  3. 协议私钥不再进 settings：它属于账户 config（管理面掩码回显）。
	{Key: SettingPaymentEnabled, Type: SettingTypeSwitch, Value: "false"},
	// 只填 scheme+host：notify/return 的路径由 service 按账户 key 拼（运维写路径 = 双重前缀）。
	{Key: SettingNotifyBaseURL, Type: SettingTypeString, Value: ""},
	// 空 = 相对路径回退：/user/wallet?order=<out_trade_no>
	{Key: SettingPortalBaseURL, Type: SettingTypeString, Value: ""},
	// pending 单有效期（分钟，1..1440）：0 = 立即过期，等于把建单功能关掉。
	{Key: SettingOrderTTLMinutes, Type: SettingTypeNumber, Value: "30", Min: i64p(1), Max: i64p(1440)},
	// 自定义嵌入页（spec 2026-11-16 §4.1）：值为 JSON 数组字符串，顺序即展示顺序；
	// 默认 "[]" = 功能未启用。解析/归一/校验/序列化的唯一入口见 custompage.go。
	{Key: SettingCustomPages, Type: SettingTypeString, Value: "[]"},
	// 人机验证（spec captcha-provider §2.1）：值为**扁平** JSON（同时只有一个active
	// provider），默认 = 全关 JSON（**非空**，让"未加载"与"未配置"可区分）。
	// 类型/解析的唯一入口见 captcha.go；解析在 settingssnap.Reload 一次完成，
	// 语义校验在 service.UpdateSetting 的 captcha 分支。
	{Key: CaptchaSetting, Type: SettingTypeString,
		Value: `{"provider":"turnstile","sitekey":"","secret_key":"","pages":{"register":false,"register_code":false,"login":false,"forgot_password":false,"reset_password":false}}`},
	// 订阅制（设计 subscription-plans §7/§12；spec subscription-schema §4.3）：**4 键**。
	// 全部走运行时设置（不是 config.toml）：D2/D3 的消费方引用 subscription.go 里的
	// SettingSubscription* 常量，越界 400 由 service.UpdateSetting 从这里的 Min 派生。
	//
	//  1. `subscription.enabled` 只管「订阅面是否上架」，默认 false = 现状行为不变
	//     （与 payment.enabled 同一纪律：开关不承担资金语义）。
	//  2. sweep 周期秒数：自动续费/宽限/到期的判定粒度，也是首期折算容差的来源
	//     （容差 = 2 × 本值）。**Min 10**、无 Max——运维可以调大，但
	//     `domain.ProrationBP` 的判定顺序保证「整周期已过」永远先命中 0。
	//  3. `subscription_events` 保留天数（sweep 顺带分批删）：**Min 30**，没有 Max
	//     （留得越久只是表越大，不影响正确性）。
	//  4. 订阅报表窗口上限（天）：**Min 1**。与 `usage.stats_retention_days` 同一条
	//     「窗口来自配置」纪律（K17），不得在代码里写死天数。
	{Key: SettingSubscriptionEnabled, Type: SettingTypeSwitch, Value: "false"},
	{Key: SettingSubscriptionSweepIntervalSeconds, Type: SettingTypeNumber, Value: "60", Min: i64p(10)},
	{Key: SettingSubscriptionEventsRetentionDays, Type: SettingTypeNumber, Value: "365", Min: i64p(30)},
	{Key: SettingSubscriptionReportMaxDays, Type: SettingTypeNumber, Value: "365", Min: i64p(1)},
}

// i64p 注册表数值值域指针辅助（Min/Max 域字面量；nil = 无限制，见 Setting 注释）。
//
//go:fix inline
func i64p(v int64) *int64 { return new(v) }

// DefaultSetting 返回内置 key 的默认设置；未知 key 返回 nil。
func DefaultSetting(key string) *Setting {
	for i := range DefaultSettings {
		if DefaultSettings[i].Key == key {
			s := DefaultSettings[i]
			return &s
		}
	}
	return nil
}
