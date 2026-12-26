// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package user

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/rule"
)

// ruleEngineClassifier 测试夹具：把**真实** *rule.RuleEngine 装进本包声明的
// ErrLogClassifier 端口。
//
// 为什么这不违背"handler/user 不 import rule"：生产边已断，这里只剩测试夹具
// 需求（登记在 internal/architecture 的 testLedger）。convert_test /
// errlog_status_boundary_test 要验的是「种子规则表与透传规则**真的**生效」
// 以及「status_code=0 ⇒ 带 http_status 的规则**真的**不匹配」——那是引擎的判定
// 语义，换成 fake 就变成测替身，断言随之失去意义（与 P6-1 的 handler -> pricing
// 同型）。
//
// 翻译逻辑与生产适配器 cmd/server/errlog_classifier.go 刻意保持"同一件事"：
// 本文件多 import 一个 rule 是夹具代价，翻译公式却只有一条（rule.UnifiedMessage）。
// 若生产适配器改了翻译，这里会跟着红——这正是想要的信号。
type ruleEngineClassifier struct {
	engine *rule.RuleEngine
}

// ClassifyErrLog 实现 ErrLogClassifier。
func (c ruleEngineClassifier) ClassifyErrLog(_ context.Context, in ErrLogQuery) (string, bool) {
	then, _ := c.engine.Classify(rule.Event{
		AccountID:    in.AccountID,
		TemplateID:   in.TemplateID,
		GroupID:      in.GroupID,
		Model:        in.Model,
		Kind:         in.Kind,
		HTTPStatus:   in.HTTPStatus,
		ErrorMessage: in.ErrorMessage,
	})
	return rule.UnifiedMessage(then, in.ErrorMessage)
}

// 只有端口明确给出的文案才覆盖分类默认；显式空串和 nil 不同，改码不授予透传权限。
func TestErrLogAudienceMessages(t *testing.T) {
	for _, tc := range []struct {
		name string
		then domain.RuleThen
		want string
	}{
		{"custom", domain.RuleThen{CustomMessage: new("try later")}, "try later"},
		{"nil", domain.RuleThen{}, "upstream rejected request"},
		{"empty", domain.RuleThen{CustomMessage: new("")}, ""},
		{"code only", domain.RuleThen{ResponseCode: new(502)}, "upstream rejected request"},
		{"code and custom", domain.RuleThen{ResponseCode: new(502), CustomMessage: new("try later")}, "try later"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestUserAPI(t, domain.Rule{Name: "rejected", Enabled: true, Priority: 1,
				When: domain.RuleWhen{Kind: new("4xx"), Model: new("gpt-4o")}, Then: tc.then})
			view := h.toAPIErrLog(errRow(domain.Err4xx, 400, "private detail"))
			require.NotNil(t, view.ErrorMessage)
			require.Equal(t, tc.want, *view.ErrorMessage)
			require.Equal(t, 400, *view.StatusCode)
		})
	}
}
