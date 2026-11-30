-- 0008_probe_observer.up.sql — 手写迁移（**非生成物**，probe 面是 raw SQL 面）。
--
-- 把探测从「规则 → 二值结论 → 旁表」改成「selector 一等化的观测器 → 目标级观测事实
-- → 账号级 condition 投影」（spec probe-conditions §4.1）：
--
--   ① probe_rules    三维选择器 targets(jsonb) + 探测语义参数 format/kind/latency_budget_ms；
--   ② 数据回填        既有单组选择器 group_id → targets.groups（可重跑）；
--   ③ 形状/词表 CHECK；
--   ④ probe_rule_state 七个观测事实列（availability/assertion/latency/status_code/
--                      error_class/preview_truncated/probed_at）；
--   ⑤ account_conditions 账号级条件投影（type 词表由 DB 兜底）。
--
-- **纯 expand**：只加列/加表/加索引 + 一次数据回填，不删列、不 TRUNCATE、不改类型。
-- probe_rules.group_id 与 probe_rule_state.outcome/reason 的物理列**保留**（前者代码
-- 停止读写，后两者降级为兼容镜像列），清理属后续 *_contract 迁移。
--
-- ⚠ 已应用迁移不可变；本文件一经合并即冻结（checksum 漂移会让二进制 NotReady）。
SET search_path = public;

-- ① probe_rules：三维选择器 + 探测语义参数。
-- 全部带默认值 ⇒ 既有行天然合法（DEFAULT 是新列在存量行上的唯一取值来源）。
-- group_id 列保留但不写：新规则插入恒为 NULL，读面不再用它（只有本迁移的回填读它）。
ALTER TABLE public.probe_rules
  ADD COLUMN targets jsonb NOT NULL DEFAULT '{}'::jsonb,
  -- format 是「探测请求按哪种文本格式发」：四值 = 执行器真正支持的四条文本车道
  -- （openai-images/openai-search 不进规则面，见 spec §2 非目标）。
  ADD COLUMN format character varying(32) NOT NULL DEFAULT 'openai-chat',
  -- kind 是断言形态：answer（expect_regex 匹配 output_preview）/ reachability
  -- （断言 = availability_status）/ latency（断言 = 成功且 latency<=budget）。
  ADD COLUMN kind character varying(16) NOT NULL DEFAULT 'answer',
  -- latency_budget_ms 只在 kind='latency' 时为正（见下面的等价 CHECK）。
  ADD COLUMN latency_budget_ms integer NOT NULL DEFAULT 0;

-- ② 数据回填：既有单组选择器 → targets.groups。
-- `targets = '{}'::jsonb` 让本语句幂等（重跑不会把已改成别的选择器的行改回去）。
-- 注意**只回填仍为空的行**：形状 CHECK 要求 targets 是 object，此处回填的就是 object。
UPDATE public.probe_rules
   SET targets = jsonb_build_object('groups', jsonb_build_array(group_id))
 WHERE group_id IS NOT NULL AND targets = '{}'::jsonb;

-- ③ 约束。
-- CHECK 不是 ExpandOnly 的收紧项（catalog 只比列/表/索引/序列的形状），所以形状与
-- 词表约束可以放心加在这里。长度检查用 CASE 包裹：`AND` 的求值顺序**不被保证**，
-- `jsonb_array_length(targets->'groups')` 直接写会被 PG 重排到类型判断之前，标量值
-- 上会 cannot get array length of a scalar（真库实测）。CASE 给定显式顺序。
--
-- ⚠ 这个 CHECK 在 catalog 指纹里**会折成多行**：PG 把约束定义渲染成多行文本，
-- `pg_get_constraintdef` 的输出不受源文件排版影响（写不写成单行都一样）。指纹是
-- 「每对象一行、行间比较」（catalog.go 的 Static），续行不含 `|` 字段分隔符，因此
-- `runner_pg_test` 的认领表必须把续行随父对象一起认领（`claimedPrev`）——不要试图
-- 在 SQL 里把 CHECK 写成单行来回避，那既无效也会让后来者误解指纹的口径。
ALTER TABLE public.probe_rules
  ADD CONSTRAINT probe_rules_targets_shape_chk CHECK (
        jsonb_typeof(targets) = 'object'
    AND CASE WHEN jsonb_typeof(targets->'groups') IS NULL OR jsonb_typeof(targets->'groups') = 'array' THEN jsonb_array_length(COALESCE(targets->'groups','[]'::jsonb)) <= 200 ELSE false END
    AND CASE WHEN jsonb_typeof(targets->'templates') IS NULL OR jsonb_typeof(targets->'templates') = 'array' THEN jsonb_array_length(COALESCE(targets->'templates','[]'::jsonb)) <= 200 ELSE false END
    AND CASE WHEN jsonb_typeof(targets->'accounts') IS NULL OR jsonb_typeof(targets->'accounts') = 'array' THEN jsonb_array_length(COALESCE(targets->'accounts','[]'::jsonb)) <= 200 ELSE false END),
  ADD CONSTRAINT probe_rules_format_chk CHECK (
        format IN ('openai-chat','openai-responses','openai-responses-ws','anthropic')),
  ADD CONSTRAINT probe_rules_kind_chk CHECK (kind IN ('answer','reachability','latency')),
  -- 双向等价：kind='latency' ⟺ budget>0。单方向的 `budget>0 ⇒ latency` 会放过
  -- 「kind=latency 但 budget=0」——那种规则永远判失败，是一个纯配置陷阱。
  ADD CONSTRAINT probe_rules_latency_budget_chk CHECK ((kind = 'latency') = (latency_budget_ms > 0));

-- ④ probe_rule_state：观测事实列（**增列**，不动既有 outcome/reason/计数器/索引）。
-- probed_at 与既有 observed_at 是两个位：
--   - observed_at 会被 AdvanceDueBulk 在「跳过」时推进（调度面事实）；
--   - probed_at 只由 SaveState（真探测）写（观测面事实）。
-- 账号级条件的「新鲜度」只认 probed_at：用 observed_at 会让一条从未探过的规则
-- 因为跳过而显得「刚刚观测过」（spec §5.3）。
ALTER TABLE public.probe_rule_state
  ADD COLUMN availability_status character varying(8) NOT NULL DEFAULT 'unknown',
  ADD COLUMN assertion_status    character varying(8) NOT NULL DEFAULT 'unknown',
  ADD COLUMN latency_ms          integer NOT NULL DEFAULT 0,
  ADD COLUMN status_code         integer NOT NULL DEFAULT 0,
  ADD COLUMN error_class         character varying(64) NOT NULL DEFAULT '',
  ADD COLUMN preview_truncated   boolean NOT NULL DEFAULT false,
  ADD COLUMN probed_at           timestamptz NULL,
  ADD CONSTRAINT probe_rule_state_availability_chk CHECK (availability_status IN ('true','false','unknown')),
  ADD CONSTRAINT probe_rule_state_assertion_chk    CHECK (assertion_status    IN ('true','false','unknown')),
  ADD CONSTRAINT probe_rule_state_latency_non_negative CHECK (latency_ms >= 0 AND status_code >= 0);

-- ⑤ 账号级条件投影：每个 (账号, type) 一行，只存最新值（不落观测历史）。
-- type 词表由 DB 兜底：Go 侧的唯一来源是 domain.ProbeConditionType*，扩类型 = 加迁移；
-- 漂移（Go 加了常量忘了迁移）会在 UPSERT 的 CHECK 上**响亮失败**，而不是写进一行
-- 读面永远不认识的脏数据。
CREATE TABLE public.account_conditions (
  account_id          bigint       NOT NULL,
  type                character varying(32) NOT NULL,
  status              character varying(8)  NOT NULL,
  -- reason 只装固定词表（domain.ProbeError* / ProbeReasonPreviewTruncated /
  -- ProbeReasonLatencyBudgetExceeded），空串 = 无原因（status=true 或「答错」）。
  reason              character varying(64) NOT NULL DEFAULT '',
  -- observed_at = 支撑该 status 的观测集合里 MAX(probed_at)。**非单调**：规则被删/
  -- 改/停用后观测集合收缩，这个值会回退——回退是正确值，不是陈旧。
  observed_at         timestamptz  NOT NULL,
  -- last_transition_at = 最近一次 status 改变时那一批的 observed_at（批级近似）。
  last_transition_at  timestamptz  NOT NULL,
  -- observed_generation = 账号当前 identity_revision（读面据此识别「观测早于身份变更」）。
  observed_generation bigint       NOT NULL,
  PRIMARY KEY (account_id, type),
  CONSTRAINT account_conditions_account_fk
    FOREIGN KEY (account_id) REFERENCES public.accounts (id) ON DELETE CASCADE,
  CONSTRAINT account_conditions_type_chk   CHECK (type   IN ('probe.availability','probe.assertion')),
  CONSTRAINT account_conditions_status_chk CHECK (status IN ('true','false','unknown'))
);
-- 读面按 type+status 过滤（「所有 assertion 为 false 的账号」是唯一的列表诉求）。
CREATE INDEX account_conditions_type_status ON public.account_conditions (type, status);
