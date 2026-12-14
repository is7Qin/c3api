// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// TestUpsertKeyMetaGroupEntitled 本实例生产者（spec group-entitlement §8 W4）：
// upsertKeyMetaInMemory 的三个调用点把组资格写进增量鉴权快照——
//   - CreateKey 私有组已授予 ⇒ 快照 GroupEntitled=true（首次请求即放行，不等
//     60s auth-sync 兜底；proxy 的请求期判据就是读这一个 bool）；
//   - UpdateKey **仅改名**（老的非授权 key）⇒ 不 400、快照保持 false（不得改调
//     checkGroupEligible 把改名叫成改组校验）；
//   - UpdateKey 改到已授予组 ⇒ true；
//   - RotateKey 非授权 key ⇒ false（轮换不拒绝，只写 false 快照）。
func TestUpsertKeyMetaGroupEntitled(t *testing.T) {
	fs := newFakeStore()
	keys := &fakeKeyRegistrar{}
	svc := &Service{store: fs, inv: &invRecorder{}, keys: keys, pub: &pubRecorder{}, log: nil}
	ctx := context.Background()

	user, err := fs.CreateUser(ctx, &domain.User{
		Email: "ent@example.com", Role: domain.RoleUser, Status: domain.UserStatusActive,
	})
	require.NoError(t, err)
	pub, err := fs.CreateGroup(ctx, &domain.Group{Name: "ent-pub", Visibility: domain.GroupVisibilityPublic})
	require.NoError(t, err)
	granted, err := fs.CreateGroup(ctx, &domain.Group{Name: "ent-priv-granted", Visibility: domain.GroupVisibilityPrivate})
	require.NoError(t, err)
	ungranted, err := fs.CreateGroup(ctx, &domain.Group{Name: "ent-priv-none", Visibility: domain.GroupVisibilityPrivate})
	require.NoError(t, err)
	fs.assign[granted.ID] = []int64{user.ID} // 直接授予（唯一判据来源同 fakestore_org）

	// ① CreateKey 私有组已授予 ⇒ 快照 GroupEntitled=true。
	created, err := svc.CreateKey(ctx, user.ID, "k-granted", granted.ID, 0, 0)
	require.NoError(t, err)
	require.NotZero(t, created.ID)
	meta := keys.lastMeta()
	require.NotNil(t, meta)
	require.True(t, meta.GroupEntitled, "CreateKey 已授予私有组 ⇒ 快照 GroupEntitled=true（首请放行）")
	require.Equal(t, granted.ID, meta.GroupID)

	// ② CreateKey 私有组未授予 ⇒ 400（既有可选性校验行为不变：groupEntitled 复用）。
	_, err = svc.CreateKey(ctx, user.ID, "k-none", ungranted.ID, 0, 0)
	require.ErrorIs(t, err, ErrGroupNotEligible)
	require.ErrorIs(t, err, ErrInvalidInput, "未授予私有组 ⇒ 400")

	// ③ UpdateKey 仅改名（老的非授权 key）：不 400，快照保持 false。
	old, err := svc.CreateKey(ctx, user.ID, "k-old", pub.ID, 0, 0)
	require.NoError(t, err)
	// 模拟存量非授权 key：key 行落在未授予私有组（本切片之前建的 key / 授予被
	// 撤销后尚未 Reload 收敛的形态）——只动 fakeStore 的 key 行。
	fs.keys[old.ID].GroupID = ungranted.ID
	name := "k-old-renamed"
	updated, err := svc.UpdateKey(ctx, user.ID, old.ID, &name, nil, nil, nil, nil)
	require.NoError(t, err, "仅改名不得因组未授权而 400（老 key 保命到 Reload 收敛）")
	require.Equal(t, "k-old-renamed", updated.Name)
	meta = keys.lastMeta()
	require.NotNil(t, meta)
	require.False(t, meta.GroupEntitled, "未改组 ⇒ 按当前组重算：未授予 ⇒ false")
	require.Equal(t, ungranted.ID, meta.GroupID)

	// ④ UpdateKey 改到已授予组 ⇒ true（改组走 checkGroupEligible 已过）。
	target := granted.ID
	updated, err = svc.UpdateKey(ctx, user.ID, old.ID, nil, nil, nil, nil, &target)
	require.NoError(t, err)
	require.Equal(t, granted.ID, updated.GroupID)
	meta = keys.lastMeta()
	require.NotNil(t, meta)
	require.True(t, meta.GroupEntitled, "改到已授予私有组 ⇒ GroupEntitled=true")
	require.Equal(t, granted.ID, meta.GroupID)

	// ⑤ RotateKey 非授权 key ⇒ false（不拒绝轮换，只写 false 快照）。
	rot, err := svc.CreateKey(ctx, user.ID, "k-rot", pub.ID, 0, 0)
	require.NoError(t, err)
	fs.keys[rot.ID].GroupID = ungranted.ID
	_, err = svc.RotateKey(ctx, user.ID, rot.ID)
	require.NoError(t, err, "非授权 key 轮换不拒绝（旧明文已替换为新明文）")
	meta = keys.lastMeta()
	require.NotNil(t, meta)
	require.False(t, meta.GroupEntitled, "RotateKey 未授权组 ⇒ GroupEntitled=false")
	require.Equal(t, ungranted.ID, meta.GroupID)
}
