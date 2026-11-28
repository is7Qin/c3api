// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package main

import (
	"io"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/db/migrate"
)

// captureStdout 跑 fn 并把它写进 os.Stdout 的内容收回来。
//
// 为什么不用 time.Sleep 等管道：fn 是同步的，写完即返回；先关闭写端再读，读到
// EOF 即全部内容——轮询/等待在这里只会引入不确定性。
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	orig := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = orig }()

	fn()

	require.NoError(t, w.Close())
	body, err := io.ReadAll(r)
	require.NoError(t, err)
	require.NoError(t, r.Close())
	return string(body)
}

// TestRunMigrateDownWarnsWhenRollbackDropsBelowRequiredVersion 钉住 CLI 呈现层
// 的那一句：回滚把库降到 RequiredVersion 之下时，`-migrate down` 的成功输出里
// **必须**出现 readonly 警告与正确的升级顺序。
//
// 为什么这条在 CLI 层而不是 migrate 包：判据（`head < RequiredVersion`）在
// DownResult 里，与 Decide 同源（migrate 包已单独断言）。这一层要证明的是
// **它真的被说出来**——一条只存在于结构体里的警告等于没有：运维看不到它，
// 就会以为"回滚成功 = 一切照旧"，然后在下次启动时撞上 ModeReadonly。
func TestRunMigrateDownWarnsWhenRollbackDropsBelowRequiredVersion(t *testing.T) {
	db := openProbeDB(t)
	// 真实迁移集跑到 head（head = RequiredVersion），再回滚一步即跌破水位。
	_, err := migrate.Up(t.Context(), db, migrate.UpOptions{})
	require.NoError(t, err)

	out := captureStdout(t, func() {
		code := runMigrateDown(t.Context(), db, migrateOptions{
			Command:          migrateCmdDown,
			AllowDestructive: true,
		})
		require.Equal(t, 0, code, "回滚本身必须成功（提示的是**随后**启动的行为，不是这次操作失败）")
	})

	require.Contains(t, out, "rolled back",
		"前提：这一次确实回滚了东西，否则下面的断言是空转")
	require.Contains(t, out, "READONLY",
		"回滚到 required version 之下必须在 CLI 输出里明说本二进制随后 readonly")
	require.Contains(t, out, "upgrade schema first",
		"必须给出正确的顺序：先迁移再切二进制（反过来就是新二进制 + 旧 schema = 只读）")
	require.Contains(t, out, "-migrate up")
	require.NotContains(t, out, "-target 4",
		"`-migrate down -target <v>` 这种用法不存在（CLI 明确拒绝交叉 flag），提示里不得复活它")

	// 对照：水位仍够高时不得刷这句（否则它退化成噪声，运维学会忽略它）。
	_, err = migrate.Up(t.Context(), db, migrate.UpOptions{})
	require.NoError(t, err)
	out2 := captureStdout(t, func() {
		require.Equal(t, 0, runMigrateDown(t.Context(), db, migrateOptions{Command: migrateCmdDown, AllowDestructive: true}))
	})
	require.True(t, strings.Contains(out2, "rolled back"), "前提：第二次也真的回滚了")
	// head 现在是 RequiredVersion-1 —— 仍低于水位，所以**应当**再警告一次。
	// 这条不是"反例"，而是确认提示不是一次性的：连回两次都要看得见。
	require.Contains(t, out2, "READONLY", "每一次把库留在水位之下，都要再说一遍")
}
