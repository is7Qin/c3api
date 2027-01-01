// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package scheduler

// 出口池的**消费方端口**与账号出口的**唯一解析点**（P5-3-B，账本 576）。
//
// 为什么端口声明在这里而不是 pkg/egress：方向必须从消费方指向实现。`pkg/egress.Pool`
// 若自己导出接口，`pkg` 就得知道"谁在消费我"；反过来，池凭**结构**满足本接口，
// 实现包一行不用改（与 scheduler.ClientResources 同一手法，P5-1）。
//
// 本文件也是"未接出口"这件事唯一的语义定义点：池为 nil 时**不再补一个空池**（那会
// 让"没注入"看起来像"注入了"），而是按账号是否绑定出口分成两条明确的路：未绑定 ⇒
// 直连是确定状态；绑定 ⇒ 装配违例，装载期直接报错。

import (
	"fmt"
	"net/http"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/egressapi"
)

// EgressPool 是出口池在本包的全部需求面——四个方法，一个不多。
//
//   - Direct / For 在**快照期**解析出口（buildSnapshots、accountRuntime.fullLocked）；
//   - Size / Detach 在**配置面**回收不再被引用的规格 client（pruneEgress）。
//
// 热路径一次都不调：请求只读快照上已解析好的 *egressapi.Client 指针，所以接口间接
// 调用不进每请求路径（`-gcflags=-m` 的结论见 P5-3-B 报告）。
type EgressPool interface {
	// Direct 直连出口（未绑定账号的出口；构造期单例，恒非 nil）。
	Direct() *egressapi.Client
	// For 按规格取/建出口 client（同键复用同一指针，连接池因此跨快照保留）。
	For(spec egressapi.Spec) *egressapi.Client
	// Detach 摘除并**返回**不再被 active 引用的规格 client（锁内只摘，关闭由调用方
	// 在锁外做）。
	Detach(active map[[16]byte]struct{}) []*egressapi.Client
	// Size 当前注册的规格 client 数（不含直连）；零代理部署据此跳过回收扫描。
	Size() int
}

// unwiredDirectEgress 是"出口池未注入"时的直连出口：默认传输，两个口味同一个
// client（http.DefaultClient）。
//
// 它复现的是被删掉的 `egress.NewPool(nil).Direct()` 在 nil 底座下的**实际形状**，
// 不是在本包重新发明"直连怎么派生"：NewPool(nil) 会把 base 落到 http.DefaultClient，
// 而 codexClientOf 对没有 Transport 的底座原样返回底座（pkg/egress/pool.go），于是
// 两个口味本来就是同一个 http.DefaultClient。代理规格的 transport 派生仍然只有实现
// 包一处；这里只是一个**没有底座**时的零值出口。
//
// 边界（写死）：只服务**未绑定**账号。绑定账号在 resolveAccountEgress 里直接 fail closed，
// 绝不到这里——那正是"未接出口"不能静默变成"直连"的地方。
var unwiredDirectEgress = egressapi.NewClient(egressapi.Spec{}, [egressapi.NumFlavours]*http.Client{
	egressapi.FlavourHTTP:          http.DefaultClient,
	egressapi.FlavourNoCompression: http.DefaultClient,
})

// accountEgress 只在配置面流转；代际和出口来自同一次账号读取。
// client 恒非 nil，但 primaryOK=false 时只是占位，不得用于业务出站。
type accountEgress struct {
	client    *egressapi.Client
	set       *egressSet // 直连和单项不分配集合
	member    *bpsMember
	primaryOK bool
	bps       bool                    // frozen from the template, never from leftover extension data
	keep      []domain.RetainedEgress // 只在账号全集中签发；非 nil 即不可变，至少含辅助直连。

	identityRevision, failureEpoch, bpsAuthEpoch int64
}

// members 保留原始顺序、停用项和同规格别名，硬绑定仍可逐 ID 验证。
// active 只含每个规格首个可用成员的下标；不可用成员不向池申请 client。
type egressSet struct {
	members []egressMember
	active  []int
}

type egressMember struct {
	id        int64
	key       domain.EgressResourceKey
	available bool
	client    *egressapi.Client
}

func versionedEgress(a *domain.Account, client *egressapi.Client, set *egressSet, ok bool) accountEgress {
	return accountEgress{client: client, set: set, primaryOK: ok,
		bps:              a.Template != nil && credential.ChannelOf(a.Template.CredentialType) == credential.ChannelBPS,
		identityRevision: a.IdentityRevision, failureEpoch: a.FailureEpoch, bpsAuthEpoch: a.BPSAuthEpoch}
}

// Only the ordered business exits confer BPS membership. Active already
// collapses aliases, and does not include the auxiliary direct retention key.
func (eg *accountEgress) bpsClients() []*egressapi.Client {
	if !eg.bps || !eg.primaryOK {
		return nil
	}
	if eg.set == nil {
		return []*egressapi.Client{eg.client}
	}
	clients := make([]*egressapi.Client, len(eg.set.active))
	for i, j := range eg.set.active {
		clients[i] = eg.set.members[j].client
	}
	return clients
}

// Equal static keys already prove the same ordered specs, not the same
// objects: retrying an installation can rebuild even just one backup.
func (eg *accountEgress) sameClients(old accountEgress) bool {
	if eg.client != old.client {
		return false
	}
	if eg.set == nil || old.set == nil {
		return (eg.set == nil || len(eg.set.active) == 1) && (old.set == nil || len(old.set.active) == 1)
	}
	if len(eg.set.active) != len(old.set.active) {
		return false
	}
	for i, j := range eg.set.active {
		if old.set.members[old.set.active[i]].client != eg.set.members[j].client {
			return false
		}
	}
	return true
}

// 重派生组成员或构造资源批次时，只投影同一片不可变叶，不重新查池。
func (av *snapshotStatic) accountEgress() accountEgress {
	return versionedEgress(&av.acc, av.egress, av.egressSet, av.egressOK)
}

// 单项绑定未展开仍按 L8 从配置全集排除。多项首行缺失不能排除尾项。
func egressConfigSkip(a *domain.Account) bool {
	return a.ProxyID != nil && a.Proxy == nil && len(a.AdditionalProxyIDs) == 0
}

// egressNotWiredErr 是装配违例的**唯一**错误构造点：账号 + 绑定代理 id（ProxyID 为
// 空时只报账号，说明绑定来自未落库的规格）。
func egressNotWiredErr(acc *domain.Account) error {
	if acc == nil {
		return ErrEgressNotWired
	}
	if acc.ProxyID != nil {
		return fmt.Errorf("%w: account %d → proxy %d", ErrEgressNotWired, acc.ID, *acc.ProxyID)
	}
	return fmt.Errorf("%w: account %d → proxy spec", ErrEgressNotWired, acc.ID)
}

// resolveAccountEgress 是路由快照和未编组配置的唯一解析点。缺池是装配错误，
// 绑定缺失、禁用或损坏只影响本账号。FirstEnabledProxy 同时校验完整 ID 序列。
func resolveAccountEgress(pool EgressPool, a *domain.Account) (accountEgress, error) {
	if a == nil {
		a = &domain.Account{}
	}
	first, ok := a.FirstEnabledProxy()
	if pool == nil {
		if !ok || first != nil {
			return accountEgress{}, egressNotWiredErr(a)
		}
		return versionedEgress(a, unwiredDirectEgress, nil, true), nil
	}
	client := pool.Direct()
	if client == nil {
		return accountEgress{}, egressNotWiredErr(a)
	}
	if len(a.AdditionalProxyIDs) == 0 {
		if first != nil {
			spec := first.EgressSpec()
			client = pool.For(spec)
			if client == nil {
				return accountEgress{}, egressNotWiredErr(a)
			}
		}
		return versionedEgress(a, client, nil, ok), nil
	}
	if len(a.AdditionalProxyIDs) >= domain.MaxAccountProxies {
		return versionedEgress(a, client, nil, false), nil
	}
	ids := a.ProxyIDs()
	set := &egressSet{members: make([]egressMember, len(ids)), active: make([]int, 0, len(ids))}
	for i, id := range ids {
		m := &set.members[i]
		m.id = id
		p := a.Proxy
		if i > 0 {
			if i > len(a.AdditionalProxies) {
				continue
			}
			p = a.AdditionalProxies[i-1]
		}
		if p == nil || p.ID != id {
			continue
		}
		spec := p.EgressSpec()
		if spec == (egressapi.Spec{}) {
			continue
		}
		m.key = spec.Key()
		if !ok || !p.Enabled {
			continue
		}
		m.available = true
		for _, j := range set.active {
			if set.members[j].key == m.key {
				m.client = set.members[j].client
				break
			}
		}
		if m.client != nil {
			continue
		}
		m.client = pool.For(spec)
		if m.client == nil {
			return accountEgress{}, egressNotWiredErr(a)
		}
		set.active = append(set.active, i)
	}
	if len(set.active) != 0 {
		client = set.members[set.active[0]].client
	}
	return versionedEgress(a, client, set, len(set.active) != 0), nil
}
