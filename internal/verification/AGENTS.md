# internal/verification — 邮箱验证码、人机验证 token 与人工订单口令限流的 Redis 存储

> 根 `AGENTS.md` 覆盖项目级约定。spec 2026-08-25-emailcode-redis-migration §2
> （邮箱验证码）+ spec captcha-provider §2.6（CAPTCHA token 一次性消费）。

## 职责

- `store.go` 的 `Store` / `New`：一个 `(purpose, email)` 一个 HASH，四命令直映
  `service.EmailCodeStore`，**零 Lua**。
- `consume_captcha.go` 的 `ConsumeCaptchaToken`：CAPTCHA token 的**一次性消费**，
  直映 `service.CaptchaTokenStore`。
- `order_confirmation.go` 的 `AllowOrderConfirmation`：人工订单口令校验的固定窗限流，
  直映 `service.OrderConfirmationLimiter`。三个窄接口共用同一个 `*Store` 实例。

## 协议

```
邮箱验证码
key    c3api:emailcode:<purpose>:<email>
fields code_sha256 / attempts / updated_at(unixmilli)
expiry EXPIREAT <expires_at>

CAPTCHA token（一次性消费）
key    c3api:captcha:<sha256hex>      # 不含 purpose：跨面复用由上层 action 校验拦
value  "1"
expiry SET NX EX <provider.TokenValidity()>

人工订单口令限流（补收、新增、强制关单共用）
key    c3api:order-confirm:<uid>      # 仅操作者 ID，不含订单、口令或哈希
value  INCR                          # 前 5 次允许校验，含成功和重放
expiry EXPIRE 60 NX                  # 与 INCR 同一 TxPipeline，首请求起 60 秒，拒绝也不续期
```

## 不变量

- **原生 TTL 取代 PG 版 `expires_at` 列的判定职责**：过期键由 Redis 删除 ⇒ `Get` 返回 `(nil, nil)`
  ⇒ 服务层走 "code invalid" 分支。**不要**在 Go 里再判一次时间。
- **`code_sha256` 不是明文**：验证码不落明文。
- `attempts` 计数在 Redis 内自增（防爆破），不要搬到内存。
- **`ConsumeCaptchaToken` 必须是单条 `SET NX EX`**：`GET`/`EXISTS` 后再 `SET` 在并发下
  全部通过（Turnstile 自身的重放检测是最终一致的，5s 窗口内同 token 可多次成功），
  这道 SET NX 是重放的唯一确定性防线。`consume_captcha_gate_test.go` 是**白名单**门禁：
  扫全包找 `ConsumeCaptchaToken` 的实现（必须恰 1 个——同包新增文件也算），再对它**函数体
  内**的 selector 逐个比对 `allowed` 表（`client`/`SetNX`/`Result`/`Errorf`），任何白名单
  外的方法调用都红。**换机制必须同时改那张白名单**，这个摩擦是特性。
  还钉死**接收者链**：`SetNX` 必须直接挂在 `<Store>.client` 上，且函数体必须真的碰
  `s.client`（"只允许不必须"= 可绕）。原因是同包内一个**名叫 `SetNX` 的方法**是不可见
  自由区——评审实测过这条 6 行旁路（同名方法里做 `Exists`+`Set`，`ConsumeCaptchaToken`
  只 `return s.SetNX(...)`）能让门禁取消前的版本与**全部行为测试同时通过**。
  注意判据只能是调用形状：miniredis 把往返串行化 ⇒ 并发行为测试对"单命令"与"读后写"
  两种实现同为绿（已用 mutation 实测），所以本包**没有**并发用例，也不该加。
- **`ttl <= 0` 是错误**：go-redis 把 0/负 TTL 解释为**永不过期**，某 provider 声明 0
  有效期会在这里留下永不回收的键。
- `SetNX` 的 `(false, nil)` **不是错误**：那是"别人先消费了"（上层 400）。Redis 故障才是
  error（上层 503）。
- `sha256` 只为不把**可用凭据**原样放进 Redis key；TTL 取 `provider.TokenValidity()`
  （换 provider 不改本包）。

## 验证

```bash
go test ./internal/verification/ -count=1
```
