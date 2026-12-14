// SPDX-License-Identifier: AGPL-3.0-or-later
package domain

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
)

func TestRoutingRouteClassGolden(t *testing.T) {
	id, err := RouteClassID(42, FormatOpenAIChat, "gpt-4o", OpChatCompletions)
	require.NoError(t, err)
	require.Equal(t, "fa87b2998fb6a5b5a5a967b6def64d778f2a5a7619120205f43bfa370632b5a6", RouteClassIDHex(id))
	id2, err := RouteClassID(42, FormatOpenAIChat, "gpt-4o", OpChatCompletions)
	require.NoError(t, err)
	require.Equal(t, id, id2)
	id3, err := RouteClassID(42, FormatOpenAIResponses, "o3", OpResponses)
	require.NoError(t, err)
	require.Equal(t, "cf0467b3595157fdfae2ea3940c5336d01ace0dc8035fccea09328ba68732d0f", RouteClassIDHex(id3))
}

func TestRoutingRouteClassComposition(t *testing.T) {
	base, _ := RouteClassID(1, FormatOpenAIChat, "gpt-4o", OpChatCompletions)
	changedGroup, _ := RouteClassID(2, FormatOpenAIChat, "gpt-4o", OpChatCompletions)
	require.NotEqual(t, base, changedGroup, "group_id changes ID")
	changedFormat, _ := RouteClassID(1, FormatOpenAIResponses, "gpt-4o", OpChatCompletions)
	require.NotEqual(t, base, changedFormat, "client_format changes ID")
	changedModel, _ := RouteClassID(1, FormatOpenAIChat, "gpt-4o-mini", OpChatCompletions)
	require.NotEqual(t, base, changedModel, "requested_model changes ID")
	changedOp, _ := RouteClassID(1, FormatOpenAIChat, "gpt-4o", OpResponses)
	require.NotEqual(t, base, changedOp, "operation_tag changes ID")
}

func TestRoutingQualityClassGolden(t *testing.T) {
	qid, err := QualityClassID(CallerChat, FormatOpenAIChat, "gpt-4o", OpChatCompletions)
	require.NoError(t, err)
	require.Equal(t, "847bba3ba902936e2c794ec31b3ad169eae8892d2881f3f86d02069d8d27897a", QualityClassIDHex(qid))
}

func TestRoutingQualityClassComposition(t *testing.T) {
	base, _ := QualityClassID(CallerChat, FormatOpenAIChat, "gpt-4o", OpChatCompletions)
	changedCaller, _ := QualityClassID(CallerResponses, FormatOpenAIChat, "gpt-4o", OpChatCompletions)
	require.NotEqual(t, base, changedCaller)
	changedFormat, _ := QualityClassID(CallerChat, FormatAnthropic, "gpt-4o", OpChatCompletions)
	require.NotEqual(t, base, changedFormat)
	changedModel, _ := QualityClassID(CallerChat, FormatOpenAIChat, "o3", OpChatCompletions)
	require.NotEqual(t, base, changedModel, "resolved model changes quality class")
	changedOp, _ := QualityClassID(CallerChat, FormatOpenAIChat, "gpt-4o", OpResponses)
	require.NotEqual(t, base, changedOp)
}

func TestRoutingFingerprintGolden(t *testing.T) {
	fp, err := CandidateFingerprint(CandidateKey{
		AccountID:        1,
		TemplateID:       10,
		CredType:         credential.TypeAPIKey,
		EffectiveBaseURL: "https://api.openai.com",
		UpstreamKey:      "sk-abc123",
		InstallationID:   "inst",
	})
	require.NoError(t, err)
	require.Equal(t, "b78d9ed2fcd0d990e2bf237a1da01ca7a180c3b08cd9a6af999b7cc8325162d4", CandidateFPHex(fp))
	fp2, err := CandidateFingerprint(CandidateKey{
		AccountID:        1,
		TemplateID:       10,
		CredType:         credential.TypeCodexPAT,
		EffectiveBaseURL: "https://api.openai.com",
		PATKey:           "pat_abc",
		InstallationID:   "inst",
	})
	require.NoError(t, err)
	require.Equal(t, "d381eb847a824fcf16ba17c727038fea3dc1195b6a8878502eb6e7481d5eee67", CandidateFPHex(fp2))
	fp3, err := CandidateFingerprint(CandidateKey{
		AccountID:        1,
		TemplateID:       10,
		CredType:         credential.TypeCodexOAuth,
		EffectiveBaseURL: "https://api.openai.com",
		CodexEmail:       "user@example.com",
		CodexAccountID:   "acc-123",
		InstallationID:   "install-1",
	})
	require.NoError(t, err)
	require.Equal(t, "c58742d44acd63dfe8a7edc29931ac7753b6e669817df5eb3414ee4d2f9c53b8", CandidateFPHex(fp3))
	// email must not affect oauth fingerprint
	fp3b, err := CandidateFingerprint(CandidateKey{
		AccountID:        1,
		TemplateID:       10,
		CredType:         credential.TypeCodexOAuth,
		EffectiveBaseURL: "https://api.openai.com",
		CodexEmail:       "other@example.com",
		CodexAccountID:   "acc-123",
		InstallationID:   "install-1",
	})
	require.NoError(t, err)
	require.Equal(t, fp3, fp3b, "oauth email must not change fingerprint")
}

func TestBPSCandidateFingerprintUsesFixedEndpointAndProfileDigest(t *testing.T) {
	profile := []byte(`{"profile_id":"p","device_id":"d"}`)
	base := CandidateKey{
		AccountID:        7,
		TemplateID:       11,
		CredType:         credential.TypeBPS,
		BPSProfileDigest: BPSProfileHash(profile),
	}
	fp, err := CandidateFingerprint(base)
	require.NoError(t, err)
	changed := base
	changed.BPSProfileDigest = BPSProfileHash([]byte(`{"profile_id":"other"}`))
	fpChanged, err := CandidateFingerprint(changed)
	require.NoError(t, err)
	require.NotEqual(t, fp, fpChanged)
	badEndpoint := base
	badEndpoint.EffectiveBaseURL = "https://evil.example/api"
	_, err = CandidateFingerprint(badEndpoint)
	require.Error(t, err)
	missingProfile := base
	missingProfile.BPSProfileDigest = ""
	_, err = CandidateFingerprint(missingProfile)
	require.Error(t, err)
}

func TestRoutingFingerprintInvalidation(t *testing.T) {
	base := CandidateKey{
		AccountID:        1,
		TemplateID:       10,
		CredType:         credential.TypeAPIKey,
		EffectiveBaseURL: "https://api.openai.com",
		UpstreamKey:      "sk-abc123",
		InstallationID:   "inst",
	}
	baseFP, _ := CandidateFingerprint(base)
	changedAccount := base
	changedAccount.AccountID = 2
	fp, _ := CandidateFingerprint(changedAccount)
	require.NotEqual(t, baseFP, fp, "account_id changes fingerprint")
	changedTpl := base
	changedTpl.TemplateID = 11
	fp, _ = CandidateFingerprint(changedTpl)
	require.NotEqual(t, baseFP, fp, "template_id changes fingerprint")
	changedType := base
	changedType.CredType = credential.TypeResponsesSpecial
	fp, _ = CandidateFingerprint(changedType)
	require.NotEqual(t, baseFP, fp, "credential_type changes fingerprint")
	changedURL := base
	changedURL.EffectiveBaseURL = "https://api.anthropic.com"
	fp, _ = CandidateFingerprint(changedURL)
	require.NotEqual(t, baseFP, fp, "baseURL changes fingerprint")
	changedStrip := base
	changedStrip.StripImageTools = true
	fp, _ = CandidateFingerprint(changedStrip)
	require.NotEqual(t, baseFP, fp, "strip flag changes fingerprint")
	changedInst := base
	changedInst.InstallationID = "inst2"
	fp, _ = CandidateFingerprint(changedInst)
	require.NotEqual(t, baseFP, fp, "installation_id changes fingerprint")
	changedCodexAcc := base
	changedCodexAcc.CodexAccountID = "other-acc"
	fp, _ = CandidateFingerprint(changedCodexAcc)
	require.NotEqual(t, baseFP, fp, "codex_account_id changes fingerprint")
	sameFP, _ := CandidateFingerprint(base)
	require.Equal(t, baseFP, sameFP)
	_, err := CandidateFingerprint(CandidateKey{
		AccountID:      1,
		TemplateID:     10,
		CredType:       credential.TypeAPIKey,
		UpstreamKey:    "sk-abc123",
		InstallationID: "inst",
	})
	require.Error(t, err, "empty effectiveBaseURL must be rejected")
}

// 空 base_url 的 codex 通道固定向量（在 baseURL 豁免改为按通道判断之前从 BASE
// 算出并钉死）：codex-pat / codex-oauth 的指纹必须逐字节不变。
const (
	codexPATEmptyBaseURLFP   = "f65e8fca177e74737531feca870f39e6df3d6810ea1fc49099c17a72693dcc72"
	codexOAuthEmptyBaseURLFP = "999a0f230ec7ff54702999d659d019baaa2ca3fc9b77d05a549eb4aa791c1ee9"
)

// TestRoutingFingerprintCodexEmptyBaseURL（blocker：codex 通道凭据 base_url 合法
// 为空——数据面 URL 归 SDK 官方默认所有，accountcred.go 契约）：codex 通道的
// 托管类型（codex-oauth/codex-pat/siwc）空 base_url 必须可产出 canonical
// fingerprint，凭据身份由 PAT/OAuth 身份输入或 siwc 常量版本串承载；api_key 族
// 空 base_url 仍拒绝（静态账号无 base_url = 不可路由）。空 base_url 下
// fingerprint 仍随凭据输入变化（fencing 权威不降级）；空/非空两条产线互不串扰。
func TestRoutingFingerprintCodexEmptyBaseURL(t *testing.T) {
	fpPAT, err := CandidateFingerprint(CandidateKey{
		AccountID:  1,
		TemplateID: 10,
		CredType:   credential.TypeCodexPAT,
		PATKey:     "pat_abc",
	})
	require.NoError(t, err, "codex-pat with empty base_url must fingerprint")
	require.NotEmpty(t, CandidateFPHex(fpPAT))
	require.Equal(t, codexPATEmptyBaseURLFP, CandidateFPHex(fpPAT), "codex-pat empty base_url fixed vector must not change")
	fpOAuth, err := CandidateFingerprint(CandidateKey{
		AccountID:      1,
		TemplateID:     10,
		CredType:       credential.TypeCodexOAuth,
		CodexEmail:     "user@example.com",
		CodexAccountID: "acc-123",
		InstallationID: "i",
	})
	require.NoError(t, err, "codex-oauth with empty base_url must fingerprint")
	require.NotEmpty(t, CandidateFPHex(fpOAuth))
	require.Equal(t, codexOAuthEmptyBaseURLFP, CandidateFPHex(fpOAuth), "codex-oauth empty base_url fixed vector must not change")
	// PAT 轮换 → fingerprint 变化（fencing 权威要求）。
	fpPAT2, err := CandidateFingerprint(CandidateKey{
		AccountID:  1,
		TemplateID: 10,
		CredType:   credential.TypeCodexPAT,
		PATKey:     "pat-two",
	})
	require.NoError(t, err)
	require.NotEqual(t, fpPAT, fpPAT2, "pat change must change fingerprint")
	// 空与非空 base_url 产线两条路径互不串扰。
	fpPATWithBase, err := CandidateFingerprint(CandidateKey{
		AccountID:        1,
		TemplateID:       10,
		CredType:         credential.TypeCodexPAT,
		EffectiveBaseURL: "https://api.openai.com",
		PATKey:           "pat_abc",
	})
	require.NoError(t, err)
	require.NotEqual(t, fpPAT, fpPATWithBase, "base_url presence must change fingerprint")
}

func TestRoutingFingerprintCredentialStability(t *testing.T) {
	fp1, _ := CandidateFingerprint(CandidateKey{
		AccountID:        1,
		TemplateID:       10,
		CredType:         credential.TypeCodexOAuth,
		EffectiveBaseURL: "https://api.openai.com",
		CodexEmail:       "user@example.com",
		CodexAccountID:   "acc-123",
		InstallationID:   "i",
	})
	fp2, _ := CandidateFingerprint(CandidateKey{
		AccountID:        1,
		TemplateID:       10,
		CredType:         credential.TypeCodexOAuth,
		EffectiveBaseURL: "https://api.openai.com",
		CodexEmail:       "other@example.com",
		CodexAccountID:   "acc-123",
		InstallationID:   "i",
	})
	require.Equal(t, fp1, fp2, "oauth email must not change fingerprint")
	// tokens/expiry are not inputs, so different upstreamKey/pat for OAuth must not change fingerprint
	fp1b, _ := CandidateFingerprint(CandidateKey{
		AccountID:        1,
		TemplateID:       10,
		CredType:         credential.TypeCodexOAuth,
		EffectiveBaseURL: "https://api.openai.com",
		UpstreamKey:      "sk-different",
		PATKey:           "pat-different",
		CodexEmail:       "user@example.com",
		CodexAccountID:   "acc-123",
		InstallationID:   "i",
	})
	require.Equal(t, fp1, fp1b, "oauth upstreamKey/pat must not change fingerprint")
	fp3, _ := CandidateFingerprint(CandidateKey{
		AccountID:        1,
		TemplateID:       10,
		CredType:         credential.TypeCodexOAuth,
		EffectiveBaseURL: "https://api.openai.com",
		CodexEmail:       "user@example.com",
		CodexAccountID:   "acc-123",
		InstallationID:   "i2",
	})
	require.NotEqual(t, fp1, fp3, "oauth installation change must change fingerprint")
	fpA1, _ := CandidateFingerprint(CandidateKey{
		AccountID:        5,
		TemplateID:       1,
		CredType:         credential.TypeAPIKey,
		EffectiveBaseURL: "https://api.openai.com",
		UpstreamKey:      "sk-one",
	})
	fpA2, _ := CandidateFingerprint(CandidateKey{
		AccountID:        5,
		TemplateID:       1,
		CredType:         credential.TypeAPIKey,
		EffectiveBaseURL: "https://api.openai.com",
		UpstreamKey:      "sk-two",
	})
	require.NotEqual(t, fpA1, fpA2, "upstreamKey change changes api_key fingerprint")
	fpP1, _ := CandidateFingerprint(CandidateKey{
		AccountID:        5,
		TemplateID:       1,
		CredType:         credential.TypeCodexPAT,
		EffectiveBaseURL: "https://api.openai.com",
		PATKey:           "pat-one",
	})
	fpP2, _ := CandidateFingerprint(CandidateKey{
		AccountID:        5,
		TemplateID:       1,
		CredType:         credential.TypeCodexPAT,
		EffectiveBaseURL: "https://api.openai.com",
		PATKey:           "pat-two",
	})
	require.NotEqual(t, fpP1, fpP2, "pat key change changes pat fingerprint")
}

func TestRoutingUTF8AndURL(t *testing.T) {
	_, err := RouteClassID(1, FormatOpenAIChat, string([]byte{0xff, 0xfe}), OpChatCompletions)
	require.Error(t, err, "invalid UTF-8 model must be rejected")
	// 带路径的 base_url 必须归一到裸源而不是被拒绝：路径是上游协议前缀
	// （/v1、/zen、/zen/go），同一 host 同属一个源。拒绝它会让这类账号指纹
	// 为空、被调度器空指纹门全部刷掉（429 "no available account"）。
	origPath, err := CanonicalOrigin("https://api.openai.com/v1")
	require.NoError(t, err)
	require.Equal(t, "https://api.openai.com:443", origPath)
	origDeep, err := CanonicalOrigin("https://opencode.ai/zen/go")
	require.NoError(t, err)
	require.Equal(t, "https://opencode.ai:443", origDeep)
	orig, err := CanonicalOrigin("https://API.OpenAI.COM:443/")
	require.NoError(t, err)
	require.Equal(t, "https://api.openai.com:443", orig)
	orig2, err := CanonicalOrigin("http://example.com:80")
	require.NoError(t, err)
	require.Equal(t, "http://example.com:80", orig2)
	orig3, err := CanonicalOrigin("https://api.openai.com")
	require.NoError(t, err)
	require.Equal(t, "https://api.openai.com:443", orig3)
	orig4, err := CanonicalOrigin("http://[::1]/")
	require.NoError(t, err)
	require.Equal(t, "http://[::1]:80", orig4)
	orig5, err := CanonicalOrigin("https://[2001:db8::1]:8443")
	require.NoError(t, err)
	require.Equal(t, "https://[2001:db8::1]:8443", orig5)
	orig6, err := CanonicalOrigin("http://192.168.1.1")
	require.NoError(t, err)
	require.Equal(t, "http://192.168.1.1:80", orig6)
	// 查询串、片段、userinfo 都不是源的组成部分：剥掉，与裸源同一结果。
	for _, raw := range []string{
		"https://api.openai.com?foo=bar",
		"https://api.openai.com?",
		"https://api.openai.com#frag",
		"https://api.openai.com#",
		"https://user:pass@api.openai.com/v1",
	} {
		got, err := CanonicalOrigin(raw)
		require.NoError(t, err, raw)
		require.Equal(t, "https://api.openai.com:443", got, raw)
	}
	_, err = CanonicalOrigin("")
	require.Error(t, err, "empty origin must be rejected")
	_, err = CanonicalOrigin("   ")
	require.Error(t, err, "blank origin must be rejected")
	_, err = CanonicalOrigin("not-a-url")
	require.Error(t, err)
	_, err = CanonicalOrigin("https://api.openai.com:99999")
	require.Error(t, err, "invalid port must be rejected")
	idLower, _ := RouteClassID(1, FormatOpenAIChat, "gpt-4o", OpChatCompletions)
	idUpper, _ := RouteClassID(1, FormatOpenAIChat, "GPT-4O", OpChatCompletions)
	require.NotEqual(t, idLower, idUpper, "model case sensitive")
}

func TestRoutingHexRoundtrip(t *testing.T) {
	id, _ := RouteClassID(99, FormatOpenAISearch, "search-model", OpSearch)
	hexStr := RouteClassIDHex(id)
	require.Len(t, hexStr, 64)
	parsed, err := HexToID(hexStr)
	require.NoError(t, err)
	require.Equal(t, [32]byte(id), parsed)
	_, err = HexToID("zzzz")
	require.Error(t, err)
}

func TestRoutingOperationTagsFixed(t *testing.T) {
	tags := []OperationTag{OpChatCompletions, OpResponses, OpResponsesWS, OpAnthropicMessages, OpImagesGenerations, OpImagesEdits, OpSearch}
	require.Len(t, tags, 7, "fixed seven operation tags")
	for _, tg := range tags {
		require.True(t, tg.Valid(), "each tag must be valid")
	}
	require.False(t, OperationTag("unknown").Valid())
}
