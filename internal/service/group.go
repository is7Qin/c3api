// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

import (
	"context"
	"fmt"
	"unicode"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/inputmodel"
	"github.com/is7qin/c3api/internal/notify"
	"github.com/is7qin/c3api/internal/protoconv"
	"github.com/is7qin/c3api/pkg/logx"
)

// CreateGroup 创建分组（平台容量池）。priceMultiplier 万分数：nil = 未指定
// （归一 10000 = ×1，恒写入——API 边界 nullable 可表达显式 0 = 免费组）；
// 0~100000 显式写入；超界 → 400。protocolConverts：转换方向集合（缺省 nil =
// 不转换）——off 元素归一剔除（空/仅 off → 空数组）；非法方向/重复方向/
// 同客户端格式多方向 → 400。serviceTierForce：档位 → 精确模型名 allowlist
// （缺省/null/{} = 无强制配置）——非法档位/非法模型名/重复模型/超上限 → 400；
// 空列表档位与全空配置归一为 nil。创建后 Multipliers()：新组倍率须即刻进余额倍率
// 快照（缺失 = ×1 计费窗口，组倍率矩阵——组创建即倍率设定）。
func (s *Service) CreateGroup(ctx context.Context, name string, description string, visibility domain.GroupVisibility, priceMultiplier *int, protocolConverts []domain.ProtocolConvert, serviceTierForce map[string][]string) (*domain.Group, error) {
	if name == "" {
		return nil, ErrInvalidInput
	}
	if !visibility.Valid() {
		visibility = domain.GroupVisibilityPublic
	}
	converts, err := normalizeProtocolConverts(protocolConverts)
	if err != nil {
		return nil, err
	}
	force, err := normalizeServiceTierForce(serviceTierForce)
	if err != nil {
		return nil, err
	}
	mult := 10000 // 缺省 → ×1（与 DB 默认同值，恒写入）
	if priceMultiplier != nil {
		if *priceMultiplier < 0 || *priceMultiplier > 100000 {
			return nil, ErrInvalidInput
		}
		mult = *priceMultiplier
	}
	g := &domain.Group{Name: name, Description: description, Visibility: visibility, PriceMultiplier: mult, ProtocolConverts: converts, ServiceTierForce: force}
	created, err := s.store.CreateGroup(ctx, g)
	if err != nil {
		return nil, mapRepoErr(err) // name 唯一冲突 → ErrConflict（409）
	}
	s.inv.Multipliers()
	s.publish(ctx, notify.Change{Multipliers: true})
	s.log.Info("group created", logx.Int64("id", created.ID), logx.String("name", name))
	return created, nil
}

func (s *Service) GetGroup(ctx context.Context, id int64) (*domain.Group, error) {
	g, err := s.store.GetGroup(ctx, id)
	if err != nil {
		return nil, mapRepoErr(err)
	}
	return g, nil
}

// getGroupLive 取未软删的组（建 key/授 assignment 三调用点共用——
// repo GetGroup 不过滤 deleted_at，软删组不可用的过滤在 service 层做，管理面
// GET 详情/GetGroupAssignments 仍可查已删项）。
func (s *Service) getGroupLive(ctx context.Context, id int64) (*domain.Group, error) {
	g, err := s.store.GetGroup(ctx, id)
	if err != nil {
		return nil, mapRepoErr(err)
	}
	if g.DeletedAt != nil {
		return nil, ErrNotFound
	}
	return g, nil
}

func (s *Service) ListGroups(ctx context.Context, q inputmodel.ListQuery) ([]*domain.Group, int64, error) {
	if err := validateListQuery(q, listSortFields["groups"]); err != nil {
		return nil, 0, err
	}
	return s.store.ListGroups(ctx, q)
}

func (s *Service) UpdateGroup(ctx context.Context, g *domain.Group) (*domain.Group, error) {
	if g.Name == "" {
		return nil, ErrInvalidInput
	}
	if g.PriceMultiplier < 0 || g.PriceMultiplier > 100000 {
		return nil, ErrInvalidInput
	}
	converts, err := normalizeProtocolConverts(g.ProtocolConverts)
	if err != nil {
		return nil, err
	}
	force, err := normalizeServiceTierForce(g.ServiceTierForce)
	if err != nil {
		return nil, err
	}
	// 副本写入：归一结果落在副本上，不原地改调用方入参（当前无实际影响，防未来踩坑）
	cp := *g
	cp.ProtocolConverts = converts
	cp.ServiceTierForce = force
	updated, err := s.store.UpdateGroup(ctx, &cp)
	if err != nil {
		return nil, mapRepoErr(err) // 改名撞已有 name → ErrConflict（409）
	}
	// 组倍率矩阵：倍率变更 → 余额倍率快照定向刷新（此处保守一并标记——去抖
	// 窗口内一次小表单查，可忽略）。
	// Keys：组更新（含 protocol_convert 与 **visibility** 变更——转 private 会
	// 让组内未授予的 key 变 403、转 public 让全部 key 恢复）→ 旧 key 的 auth
	// 快照全量 Reload 即时收敛：**本地** inv.Keys()（NOTIFY 自播被跳过，只
	// publish 不生效）+ 远端 publish{Keys:true}（姊妹路径；CreateGroup 不加——
	// 组创建时无 key，Keys reload 空转，组创建后建 key 的即时性由增量注册
	// 保证）。
	s.inv.Multipliers()
	s.inv.Keys()
	s.publish(ctx, notify.Change{Multipliers: true, Keys: true})
	return updated, nil
}

// DeleteGroup 删除组：删组前校验组内账号（含账号 → 409 "group has accounts"，
// 契约修正——软删 UPDATE 无 FK 约束，不再依赖仓库错误兜底）、前置清理组内
// 全部 key（key.group_id 外键约束；Auth 增量清理）与分组级价格覆盖，再删组。
// key/覆盖清理与组删除非同一事务——组删除失败时 key/覆盖已删、组未删，重试删除
// 即可（该中间态不提供服务——Auth 快照已移除 key）。
//
// 顺序 = key → 覆盖 → 软删组（spec §7.4 r4：覆盖在 key 之后删，避免「组仍在线但
// 覆盖已丢」；任一步失败即返回，重试收敛）。软删组不触发 FK CASCADE，故显式清理
// 覆盖行；覆盖删除失败时 key 已删、组未删（可用性已失去，无计费歧义）。
func (s *Service) DeleteGroup(ctx context.Context, id int64) error {
	if _, err := s.store.GetGroup(ctx, id); err != nil {
		return mapRepoErr(err)
	}
	if err := s.checkGroupEmpty(ctx, id); err != nil {
		return err
	}
	raws, err := s.store.DeleteKeysByGroup(ctx, id)
	if err != nil {
		return err
	}
	if s.keys != nil {
		for _, raw := range raws {
			s.keys.Delete(raw)
		}
	}
	if err := s.store.DeleteGroupPriceOverridesByGroup(ctx, id); err != nil {
		return mapRepoErr(err)
	}
	if err := s.store.DeleteGroup(ctx, id); err != nil {
		return mapRepoErr(err) // 竞态窗口缺 id → 404（前置 Get 已拦截常见路径）
	}
	// 价格覆盖随组删除：经定价统一出口重载快照（唯一价格出口，含 Pricing NOTIFY），
	// 否则本实例会保留不可达组的陈旧覆盖槽位（无害但徒增内存）。
	s.reloadPricingAndNotifyCompiler(ctx)
	// 组删除后倍率快照清理（陈旧条目无害；保守标记——组变更统一走倍率
	// 定向刷新）。组内账号删除前已显式校验（含账号 → 409，整批/单删同语义）
	// → 调度器快照不受组删除影响。
	// Keys：组删除经 Auth.Delete 移除组内全部 key——其余实例快照需全量覆盖
	// （key CRUD 缺口同语义），与 Multipliers 合并同一条 NOTIFY。
	s.inv.Multipliers()
	s.publish(ctx, notify.Change{Multipliers: true, Keys: true})
	return nil
}

// checkGroupEmpty 组内账号校验：LoadGroupAccounts 非空 → 409（含账号组
// 删除会让账号静默脱离路由——显式拒绝；已删账号不过滤进结果，不阻断）。
func (s *Service) checkGroupEmpty(ctx context.Context, groupID int64) error {
	accs, err := s.store.LoadGroupAccounts(ctx, groupID)
	if err != nil {
		return err
	}
	if len(accs) > 0 {
		return fmt.Errorf("%w: group has accounts", ErrConflict)
	}
	return nil
}

func (s *Service) DeleteGroupsBatch(ctx context.Context, ids []int64) error {
	if err := validateIDs(ids); err != nil {
		return err
	}
	// 预扫描：先全量校验（所有组先验完存在性 + 组内账号，任一含账号 →
	// 整批拒绝 409），后开始删 key——间插校验会在中途拒绝时制造"组存 key 亡"
	// 的不可恢复中间态。
	for _, id := range ids {
		if _, err := s.store.GetGroup(ctx, id); err != nil {
			return mapRepoErr(err) // 404 缺 id
		}
	}
	for _, id := range ids {
		if err := s.checkGroupEmpty(ctx, id); err != nil {
			return err
		}
	}
	for _, id := range ids {
		raws, err := s.store.DeleteKeysByGroup(ctx, id)
		if err != nil {
			return err
		}
		if s.keys != nil {
			for _, raw := range raws {
				s.keys.Delete(raw)
			}
		}
	}
	// 覆盖清理逐组进行（顺序同单删：key → 覆盖 → 批量软删；失败即返回，重试收敛）。
	for _, id := range ids {
		if err := s.store.DeleteGroupPriceOverridesByGroup(ctx, id); err != nil {
			return mapRepoErr(err)
		}
	}
	if err := mapRepoErr(s.store.DeleteGroupsBatch(ctx, ids)); err != nil {
		return err // 事务回滚；key 已删但 DB 未删——与单删同性质（软删 key 不可重载复活，失败须重试收敛终态）
	}
	// 批量软删后统一重载一次定价快照（唯一价格出口；Pricing NOTIFY 一次）。
	s.reloadPricingAndNotifyCompiler(ctx)
	s.inv.Multipliers()
	s.publish(ctx, notify.Change{Multipliers: true, Keys: true}) // 组删除同删组内 key（Auth.Delete）→ keys 覆盖
	return nil
}

// UpdateGroupsBatch 批量更新组（仅 name/visibility——GroupPatch 无倍率字段，
// 不触发倍率快照重载；倍率批量变更走单组 UpdateGroup）。
// 可见性变更改变**组资格**判据（public ↔ private）⇒ 本地 inv.Keys() +
// publish{Keys:true}；name-only 仍零失效（既有门 invalidator_test /
// service_test 钉住）。
func (s *Service) UpdateGroupsBatch(ctx context.Context, ids []int64, p inputmodel.GroupPatch) error {
	if err := validateIDs(ids); err != nil {
		return err
	}
	if p.Name != nil && *p.Name == "" {
		return ErrInvalidInput
	}
	if p.Visibility != nil && !p.Visibility.Valid() {
		return ErrInvalidInput
	}
	if err := mapRepoErr(s.store.UpdateGroupsBatch(ctx, ids, p)); err != nil {
		return err
	}
	if p.Visibility != nil {
		s.inv.Keys()
		s.publish(ctx, notify.Change{Keys: true})
	}
	return nil
}

// convertCapability 能力查询的间接层（测试可替换）：闸门是"未 GA 方向不许配置"，
// 但参数化后既能测"全 GA 时接受"，也能注入一个非 GA 方向验拒绝分支。
var convertCapability = protoconv.Capability

// normalizeProtocolConverts 校验并归一协议转换方向集合（Create/Update 共用）：
// off 元素归一剔除（空/仅 off/nil → 空数组 = 不转换）；非法方向/重复方向 →
// 400；同客户端格式多方向（chat_to_resp 与 chat_to_mess 并存——路由按客户端
// 格式命中，语义歧义）→ 400。返回去重后的集合（顺序 = 输入遍历序）。
func normalizeProtocolConverts(pcs []domain.ProtocolConvert) ([]domain.ProtocolConvert, error) {
	seen := make(map[domain.ProtocolConvert]struct{}, len(pcs))
	out := make([]domain.ProtocolConvert, 0, len(pcs))
	for _, pc := range pcs {
		if pc == domain.ProtocolConvertOff {
			continue // off 不进数组（不转换 = 空数组表达）
		}
		if !pc.Valid() {
			return nil, ErrInvalidInput
		}
		if _, dup := seen[pc]; dup {
			return nil, ErrInvalidInput
		}
		seen[pc] = struct{}{}
		out = append(out, pc)
	}
	if _, hasChatToResp := seen[domain.ProtocolConvertChatToResp]; hasChatToResp {
		if _, clash := seen[domain.ProtocolConvertChatToMess]; clash {
			return nil, ErrInvalidInput // chat 客户端格式两方向并存 → 400
		}
	}
	// 按客户端格式派生冲突判定（不再硬编码 chat 对）：路由按客户端格式命中
	// 第一个匹配方向（proxy/convertedRoute），同客户端格式两方向并存即语义
	// 歧义 ⇒ 400。四类客户端格式都要拦：chat×2 / mess×2 / resp×2 / gemini×3
	// （gemini 有 chat/resp/mess 三个上游目标，任取一对都歧义）。
	byClient := make(map[domain.RequestFormat]domain.ProtocolConvert, len(out))
	for _, pc := range out {
		client := pc.Client()
		if client == "" {
			return nil, ErrInvalidInput // 方向未登记客户端格式（枚举被改坏时的兜底）
		}
		if _, clash := byClient[client]; clash {
			return nil, ErrInvalidInput // 同客户端格式多方向并存 → 400
		}
		byClient[client] = pc
	}
	// 能力表闸门：三项未全真（尚未 GA）的方向不允许被配置——否则会得到
	// "能配置但请求 500/空流"的半成品窗口（spec §2.3）。
	for _, pc := range out {
		if c := convertCapability(pc); !c.Request || !c.Response || !c.Stream {
			return nil, ErrInvalidInput
		}
	}
	return out, nil
}

// serviceTierForceTiers 是强制 service_tier 允许的档位字面量（priority/flex/
// ultrafast；不含 anthropic 的 fast）。大小写变体由 JSON 字段名折叠在解码阶段
// 归一到规范键，本函数做字面量校验兜住服务直调/契约外调用面。
var serviceTierForceTiers = map[string]struct{}{
	"priority":  {},
	"ultrafast": {},
	"flex":      {},
}

const (
	// serviceTierForceMaxModels 强制档 allowlist 的全局模型总数上限。
	serviceTierForceMaxModels = 1000
	// serviceTierForceMaxModelLen 单个模型名的字节上限。
	serviceTierForceMaxModelLen = 128
)

// normalizeServiceTierForce 校验并归一强制 service_tier 配置（Create/Update
// 共用）：档位必须是 priority/ultrafast/flex 字面量；模型名非空、≤128 字节、
// 不含任何空白字符或控制字节（< 0x20、0x7f）；同档/跨档重复 → 400；总数
// > 1000 → 400。空列表档位归一删除；无剩余 → nil（无配置只有一种形态）。
func normalizeServiceTierForce(raw map[string][]string) (domain.ServiceTierForce, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make(domain.ServiceTierForce, len(raw))
	seen := make(map[string]struct{})
	total := 0
	for tier, models := range raw {
		if _, ok := serviceTierForceTiers[tier]; !ok {
			return nil, ErrInvalidInput
		}
		if len(models) == 0 {
			continue // 空列表档位 = 缺省（null/[] 同义），不留空键
		}
		out[tier] = make([]string, 0, len(models))
		for _, model := range models {
			if model == "" || len(model) > serviceTierForceMaxModelLen {
				return nil, ErrInvalidInput
			}
			for _, r := range model {
				if r < 0x20 || r == 0x7f || unicode.IsSpace(r) {
					return nil, ErrInvalidInput
				}
			}
			if _, dup := seen[model]; dup {
				return nil, ErrInvalidInput // 同档/跨档重复模型
			}
			seen[model] = struct{}{}
			total++
			if total > serviceTierForceMaxModels {
				return nil, ErrInvalidInput
			}
			out[tier] = append(out[tier], model)
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}
