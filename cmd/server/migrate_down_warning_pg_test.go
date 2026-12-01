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
	_, err := migrate.Up(t.Context(), db, migrate.UpOptions{AllowContract: true})
	require.NoError(t, err)
	head, _ := migrate.Head()

	// rollBackToBelowWatermark 逐步回滚直到库低于 RequiredVersion，返回**跌破那一步**
	// 的 CLI 输出。
	//
	// 为什么不写「回滚一步」：head 与 RequiredVersion 不必相等（expand 迁移不抬高
	// 水位），所以「一步」只有在两者恰好相等时才是「跌破」。把步数写成常量会让这条
	// 用例在每新增一条 expand 迁移时假红一次——而它要钉的是「跌破时说了什么」。
	rollBackToBelowWatermark := func() string {
		t.Helper()
		for version := head; version >= migrate.RequiredVersion; version-- {
			out := captureStdout(t, func() {
				code := runMigrateDown(t.Context(), db, migrateOptions{
					Command:          migrateCmdDown,
					AllowDestructive: true,
				})
				require.Equal(t, 0, code, "回滚本身必须成功（提示的是**随后**启动的行为，不是这次操作失败）")
			})
			require.Contains(t, out, "rolled back",
				"前提：这一步确实回滚了东西，否则下面的断言是空转")
			if !strings.Contains(out, "READONLY") {
				continue
			}
			return out
		}
		t.Fatalf("回滚到 %d 之下仍未出现 READONLY 警告（RequiredVersion=%d, head=%d）",
			migrate.RequiredVersion, migrate.RequiredVersion, head)
		return ""
	}

	out := rollBackToBelowWatermark()
	require.Contains(t, out, "READONLY",
		"回滚到 required version 之下必须在 CLI 输出里明说本二进制随后 readonly")
	require.Contains(t, out, "upgrade schema first",
		"必须给出正确的顺序：先迁移再切二进制（反过来就是新二进制 + 旧 schema = 只读）")
	require.Contains(t, out, "-migrate up")
	require.NotContains(t, out, "-target 4",
		"`-migrate down -target <v>` 这种用法不存在（CLI 明确拒绝交叉 flag），提示里不得复活它")

	// 不是一次性的：库此刻已在水位之下，再回一步**仍然**要警告。
	out2 := captureStdout(t, func() {
		require.Equal(t, 0, runMigrateDown(t.Context(), db, migrateOptions{Command: migrateCmdDown, AllowDestructive: true}))
	})
	require.Contains(t, out2, "rolled back", "前提：第二次也真的回滚了")
	require.Contains(t, out2, "READONLY", "每一次把库留在水位之下，都要再说一遍")
}
