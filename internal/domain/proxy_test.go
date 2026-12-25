// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAccountProxyIDs(t *testing.T) {
	var a Account
	ids := []int64{9, 3, 8}
	require.NoError(t, a.SetProxyIDs(ids))
	ids[0], ids[1] = 1, 2
	require.Equal(t, int64(9), *a.ProxyID)
	require.Equal(t, []int64{3, 8}, a.AdditionalProxyIDs)
	out := a.ProxyIDs()
	require.Equal(t, []int64{9, 3, 8}, out)
	out[0], out[1] = 1, 2
	require.Equal(t, []int64{9, 3, 8}, a.ProxyIDs())

	a.Proxy = &Proxy{ID: 9, Scheme: ProxySchemeHTTP, Host: "p9.example", Port: 3128, Enabled: true}
	a.AdditionalProxies = []*Proxy{nil, {ID: 8, Scheme: ProxySchemeHTTP, Host: "p8.example", Port: 3128, Enabled: true}}
	for _, invalid := range [][]int64{
		{0}, {-1}, {4, 0}, {4, -1}, {4, 5, 4}, {4, 5, 5},
		{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17},
	} {
		require.Error(t, a.SetProxyIDs(invalid), "ids=%v", invalid)
		require.Equal(t, []int64{9, 3, 8}, a.ProxyIDs())
		require.NotNil(t, a.Proxy)
		require.Len(t, a.AdditionalProxies, 2)
	}
	require.NoError(t, a.SetProxyIDs([]int64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}))
	require.Len(t, a.AdditionalProxyIDs, 15)
	require.Nil(t, a.Proxy)
	require.Empty(t, a.AdditionalProxies)
	require.NoError(t, a.SetProxyIDs([]int64{7}))
	require.Equal(t, []int64{7}, a.ProxyIDs())
	require.Empty(t, a.AdditionalProxyIDs)
	require.NoError(t, a.SetProxyIDs([]int64{}))
	require.Nil(t, a.ProxyID)
	require.Empty(t, a.ProxyIDs())
}

func TestAccountProxyIDsFirstEnabled(t *testing.T) {
	var a Account
	check := func(want *Proxy, usable bool) {
		t.Helper()
		got, ok := a.FirstEnabledProxy()
		require.Equal(t, usable, ok)
		require.Same(t, want, got)
	}
	check(nil, true)
	require.NoError(t, a.SetProxyIDs([]int64{9}))
	check(nil, false)
	require.NoError(t, a.SetProxyIDs([]int64{9, 3, 8}))
	a.AdditionalProxies = []*Proxy{nil, {ID: 8, Scheme: ProxySchemeHTTP, Host: "p8.example", Port: 3128, Enabled: true}}
	check(a.AdditionalProxies[1], true)
	a.Proxy = &Proxy{ID: 9, Enabled: true}
	a.AdditionalProxies[0] = &Proxy{ID: 3, Host: "[]", Enabled: true} // 归一化后也是直连规格
	check(a.AdditionalProxies[1], true)
	a.AdditionalProxies[1].Enabled = false
	check(nil, false)
	a.AdditionalProxies[1].Enabled = true
	a.Proxy = &Proxy{ID: 9, Scheme: ProxySchemeHTTP, Host: "p9.example", Port: 3128}
	a.AdditionalProxies[0] = &Proxy{ID: 3, Scheme: ProxySchemeHTTP, Host: "p3.example", Port: 3128, Enabled: true}
	check(a.AdditionalProxies[0], true)
	a.Proxy.Enabled = true
	check(a.Proxy, true)
	a.Proxy.ID = 4 // 旧展开不是本次绑定的成员
	check(a.AdditionalProxies[0], true)
	a.Proxy.ID = 9
	a.Proxy.Enabled, a.AdditionalProxies[0].Enabled, a.AdditionalProxies[1].Enabled = false, false, false
	check(nil, false)

	// 损坏的持久值即使有可用的展开项，也不能派发或误判为直连。
	a.Proxy.Enabled = true
	a.AdditionalProxyIDs[0] = 9
	check(nil, false)
	a.AdditionalProxyIDs[0] = -1
	check(nil, false)
	a.ProxyID, a.Proxy = nil, nil
	check(nil, false)
}

func TestBPSAuthEpochIsInternal(t *testing.T) {
	for _, v := range []any{Account{BPSAuthEpoch: 3}, AccountCredential{BPSAuthEpoch: 3}} {
		b, err := json.Marshal(v)
		require.NoError(t, err)
		require.NotContains(t, string(b), "BPSAuthEpoch")
		require.NotContains(t, string(b), "bps_auth_epoch")
	}
}
