// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

import "sort"

// 本文件只把**族表键集**以只读形式暴露给测试（`_test.go` 才参与编译，不进生产二进制）。
//
// 为什么需要它：跨仓一致性门禁（`usage_face_gate_test.go`，`package domain_test`）必须
// 能全量遍历容量族，与 SDK 的配额族做双向差集；而族表本身必须保持包级私有——它不是
// API，是一个判据实现细节，谁都能改就没人能保证「新增键必须同时改 SDK 侧」。
// spec §5 D5（R2 finding：`declFamilyTables` 是私有测试符号，外部测试包用不到）。

// DeclCapacityCodes 返回容量/背压族（declCapacityCodes）的键集副本，字典序。
//
// **仅供测试读取**：族表保持包级私有，生产代码不得依赖本函数（它只在 `_test.go`
// 里存在，编译期就能挡住误用）。返回副本：调用方改返回值不影响族表。
func DeclCapacityCodes() []string {
	codes := make([]string, 0, len(declCapacityCodes))
	for code := range declCapacityCodes {
		codes = append(codes, code)
	}
	sort.Strings(codes)
	return codes
}
