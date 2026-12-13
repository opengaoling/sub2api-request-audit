//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/stretchr/testify/require"
)

func newOpenAIOAuthAccountForModelTest() *Account {
	return &Account{
		ID:       1,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
	}
}

func TestIsModelSupported_OpenAIOAuthEmptyMapping_ServableModels(t *testing.T) {
	account := newOpenAIOAuthAccountForModelTest()

	servable := []string{
		"", // 空模型交由上层必填校验
		"gpt-5.4",
		"gpt-5.4-high", // 推理后缀变体
		"gpt-5.3-codex",
		"gpt-5.1-codex-mini",
		"gpt-5",
		"codex-mini-latest",
		"gpt5.3codexspark",  // 别名拼写
		"gpt-image-1",       // 图像生成模型
		"claude-sonnet-4-6", // /v1/messages 调度默认映射兜底
		"claude-3-opus-20240229",
		"gpt-4o",          // 保守 fail-open：非黑名单模型保持允许
		"my-custom-alias", // 自定义别名可能由渠道级映射在转发前改写，保持允许
	}
	for _, model := range servable {
		require.True(t, account.IsModelSupported(model), "expected %q to be servable by empty-mapping OpenAI OAuth account", model)
	}
}

func TestIsModelSupported_OpenAIOAuthEmptyMapping_RejectsForeignModels(t *testing.T) {
	account := newOpenAIOAuthAccountForModelTest()

	// Codex 上游必然以不可重试的 400 拒绝这些厂商家族；调度阶段就应跳过
	// 该账号，让显式声明支持的 API Key 账号接手（#3662）。
	foreign := []string{
		"deepseek-v4",
		"deepseek-chat",
		"glm-4.7",
		"kimi-k2",
		"moonshot-v1-128k",
		"gemini-3.0-pro",
		"grok-4",
		"qwen3-max",
		"minimax-m2.5",
		"llama-3.3-70b",
		"provider/deepseek-v4", // vendor/model 形式取最后一段判定
	}
	for _, model := range foreign {
		require.False(t, account.IsModelSupported(model), "expected %q to be rejected by empty-mapping OpenAI OAuth account", model)
	}
}

func TestIsModelSupported_OpenAIOAuthExplicitMappingUnchanged(t *testing.T) {
	account := newOpenAIOAuthAccountForModelTest()
	account.Credentials = map[string]any{
		"model_mapping": map[string]any{"deepseek-v4": "gpt-5.4"},
	}

	// 显式映射沿用原有语义：命中映射即支持，未命中即不支持。
	require.True(t, account.IsModelSupported("deepseek-v4"))
	require.False(t, account.IsModelSupported("glm-4.7"))
}

func TestIsModelSupported_OpenAIOAuthMigratedWhitelist(t *testing.T) {
	account := newOpenAIOAuthAccountForModelTest()
	// 验证包含迁移后的 5.6+ 白名单时，新模型支持正常、别名映射正常，5.6 之前模型拒绝
	mapping := make(map[string]any, len(domain.DefaultOpenAIOAuthModelMapping))
	for k, v := range domain.DefaultOpenAIOAuthModelMapping {
		mapping[k] = v
	}
	account.Credentials = map[string]any{
		"model_mapping": mapping,
	}

	supported := []string{
		"gpt-6.3-astra",
		"gpt-6.2-sol",
		"gpt-6.2-astra",
		"gpt-6.1-sol",
		"gpt-6.1-terra",
		"gpt-6-astra",
		"gpt-6-sol",
		"gpt-6-luna",
		"gpt-5.6-sol",
		"gpt-5.6-terra",
		"gpt-5.6-luna",
		"codex-auto-review",
	}
	for _, model := range supported {
		require.True(t, account.IsModelSupported(model), "expected %q to be supported", model)
	}

	rejectedLegacy := []string{
		"gpt-6.3",
		"gpt-6.2",
		"gpt-6.1",
		"gpt-6",
		"gpt-5.6",
		"gpt-6-cyber",
		"gpt-5.6-cyber",
		"gpt-daybreak-blue-latest",
		"gpt-daybreak-red-latest",
		"gpt-image-2.5-flare",
		"gpt-image-2.5-sunburst",
		"gpt-image-2.6-flare",
		"gpt-image-2.6-sunburst",
		"gpt-realtime-1.5",
		"gpt-realtime-2",
		"gpt-realtime-2.1",
		"gpt-realtime-2.1-mini",
		"gpt-realtime-translate",
		"gpt-4o-realtime-preview",
		"gpt-5.2-2025-12-11",
		"gpt-5.2-pro-2025-12-11",
		"gpt-5.5",
		"gpt-5.5-pro",
		"gpt-5.4",
		"gpt-5.4-mini",
		"gpt-5.3-codex-spark",
		"gpt-5.2",
		"o1",
		"o3",
		"o4-mini",
		"gpt-4.1",
		"gpt-4o",
		"gpt-4",
		"gpt-3.5-turbo",
		"gpt-image-1",
		"gpt-image-1.5",
		"gpt-image-2",
	}
	for _, model := range rejectedLegacy {
		require.False(t, account.IsModelSupported(model), "expected legacy model %q to be rejected", model)
	}

	require.Equal(t, "gpt-6.3-astra", account.GetMappedModel("gpt-6.3-astra"))
	require.Equal(t, "gpt-6.2-sol", account.GetMappedModel("gpt-6.2-sol"))
	require.Equal(t, "gpt-6.1-sol", account.GetMappedModel("gpt-6.1-sol"))
	require.Equal(t, "gpt-6-astra", account.GetMappedModel("gpt-6-astra"))
	require.Equal(t, "gpt-5.6-sol", account.GetMappedModel("gpt-5.6-sol"))
}

func TestCreateAccount_AutoAssignsOpenAIOAuthGPT56PlusWhitelist(t *testing.T) {
	svc := &adminServiceImpl{
		accountRepo: &anthropicImportAccountRepoStub{},
		groupRepo:   &anthropicImportGroupRepoStub{},
	}

	// 1. 未显式传入 model_mapping 时自动填充 5.6+ 白名单
	oauthAcc, err := svc.CreateAccount(context.Background(), &CreateAccountInput{
		Name:                 "openai-oauth-default",
		Platform:             PlatformOpenAI,
		Type:                 AccountTypeOAuth,
		Credentials:          map[string]any{"access_token": "tok-1"},
		SkipDefaultGroupBind: true,
	})
	require.NoError(t, err)
	require.True(t, oauthAcc.IsModelSupported("gpt-6.3-astra"))
	require.True(t, oauthAcc.IsModelSupported("gpt-6.2-sol"))
	require.True(t, oauthAcc.IsModelSupported("gpt-5.6-sol"))
	require.True(t, oauthAcc.IsModelSupported("codex-auto-review"))
	require.False(t, oauthAcc.IsModelSupported("gpt-5.6-cyber"))
	require.False(t, oauthAcc.IsModelSupported("gpt-image-2.6-flare"))
	require.False(t, oauthAcc.IsModelSupported("gpt-5.5"))
	require.False(t, oauthAcc.IsModelSupported("gpt-4o"))

	// 2. 显式传入空 model_mapping 时尊重调用方选择（不自动覆盖）
	unrestrictedAcc, err := svc.CreateAccount(context.Background(), &CreateAccountInput{
		Name:     "openai-oauth-explicit-empty",
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			"access_token":  "tok-2",
			"model_mapping": map[string]any{},
		},
		SkipDefaultGroupBind: true,
	})
	require.NoError(t, err)
	rawMapping, ok := unrestrictedAcc.Credentials["model_mapping"].(map[string]any)
	require.True(t, ok)
	require.Empty(t, rawMapping)

	// 3. 透传模式不写入默认白名单
	passthroughAcc, err := svc.CreateAccount(context.Background(), &CreateAccountInput{
		Name:                 "openai-oauth-passthrough",
		Platform:             PlatformOpenAI,
		Type:                 AccountTypeOAuth,
		Credentials:          map[string]any{"access_token": "tok-3"},
		Extra:                map[string]any{"openai_passthrough": true},
		SkipDefaultGroupBind: true,
	})
	require.NoError(t, err)
	_, hasMapping := passthroughAcc.Credentials["model_mapping"]
	require.False(t, hasMapping)

	// 4. OpenAI API Key 账号不自动填充 OAuth 白名单
	apiKeyAcc, err := svc.CreateAccount(context.Background(), &CreateAccountInput{
		Name:                 "openai-apikey",
		Platform:             PlatformOpenAI,
		Type:                 AccountTypeAPIKey,
		Credentials:          map[string]any{"api_key": "sk-1"},
		SkipDefaultGroupBind: true,
	})
	require.NoError(t, err)
	_, hasAPIKeyMapping := apiKeyAcc.Credentials["model_mapping"]
	require.False(t, hasAPIKeyMapping)
}

func TestIsModelSupported_OpenAIOAuthPassthroughAllowsAll(t *testing.T) {
	account := newOpenAIOAuthAccountForModelTest()
	account.Extra = map[string]any{"openai_passthrough": true}

	// 透传模式仅替换认证，模型语义由上游决定，保持"允许所有"。
	require.True(t, account.IsModelSupported("deepseek-v4"))
}

func TestIsModelSupported_OpenAIOAuthPassthroughIgnoresLeftoverMapping(t *testing.T) {
	account := newOpenAIOAuthAccountForModelTest()
	account.Extra = map[string]any{"openai_passthrough": true}
	// 账号从"白名单模式"切到透传后，credentials 里常残留旧的非空 model_mapping。
	// 透传应无视该白名单，放行不在其中的模型（issue #4936）；否则透传账号会被
	// 调度期的 IsModelSupported 排除，客户端收到 404 "not supported by any account"。
	account.Credentials = map[string]any{
		"model_mapping": map[string]any{"gpt-5.4": "gpt-5.4"},
	}

	require.True(t, account.IsModelSupported("gpt-5.6-sol"), "透传应放行不在残留白名单中的新模型")
	require.True(t, account.IsModelSupported("deepseek-v4"), "透传应放行任意模型")
}

func TestIsModelSupported_OpenAIAPIKeyEmptyMappingAllowsAll(t *testing.T) {
	account := &Account{
		ID:       2,
		Platform: PlatformOpenAI,
		Type:     AccountTypeAPIKey,
	}

	// API Key 账号（第三方 OpenAI 兼容上游）可服务任意别名，语义不变。
	require.True(t, account.IsModelSupported("deepseek-v4"))
	require.True(t, account.IsModelSupported("gpt-5.4"))
}

func TestIsModelSupported_NonOpenAIPlatformsUnchanged(t *testing.T) {
	anthropic := &Account{ID: 3, Platform: PlatformAnthropic, Type: AccountTypeOAuth}
	require.True(t, anthropic.IsModelSupported("claude-sonnet-4-6"))
	require.True(t, anthropic.IsModelSupported("deepseek-v4"))
}

func TestIsOpenAIOAuthServableModel(t *testing.T) {
	require.True(t, isOpenAIOAuthServableModel("gpt-5.4-high"))
	require.True(t, isOpenAIOAuthServableModel("  gpt-5.3-codex  "))
	require.True(t, isOpenAIOAuthServableModel("claude-3-5-haiku-20241022"))
	require.True(t, isOpenAIOAuthServableModel("DeepThink-x"))  // 非黑名单前缀，保持允许
	require.False(t, isOpenAIOAuthServableModel("DeepSeek-V4")) // 大小写不敏感
	require.False(t, isOpenAIOAuthServableModel("qwen3-235b-thinking"))
	require.True(t, isOpenAIOAuthServableModel("deepseekcoder")) // 无连字符 → 非黑名单前缀，保持允许
}

func TestNormalizeImportedOpenAIOAuthModelWhitelist(t *testing.T) {
	// 1. 含旧版 5.6 以前模型的显式映射：剔除旧模型、补充 5.6+ 默认模型、保留自定义与 5.6+ 覆盖
	legacyCreds := map[string]any{
		"access_token": "tok-1",
		"model_mapping": map[string]any{
			"gpt-4o":                   "gpt-4o",
			"gpt-4o-realtime-preview":  "gpt-4o-realtime-preview",
			"gpt-5.2-2025-12-11":       "gpt-5.2-2025-12-11",
			"gpt-5.2-pro-2025-12-11":   "gpt-5.2-pro-2025-12-11",
			"gpt-5.4":                  "gpt-5.4",
			"gpt-5.5-pro":              "gpt-5.5-pro",
			"gpt-5.6-cyber":            "gpt-5.6-cyber",
			"gpt-6-cyber":              "gpt-6-cyber",
			"gpt-daybreak-blue-latest": "gpt-daybreak-blue-latest",
			"gpt-daybreak-red-latest":  "gpt-daybreak-red-latest",
			"gpt-image-1.5":            "gpt-image-1.5",
			"gpt-image-2.5-flare":      "gpt-image-2.5-flare",
			"gpt-image-2.6-sunburst":   "gpt-image-2.6-sunburst",
			"gpt-realtime-2.1":         "gpt-realtime-2.1",
			"gpt-realtime-translate":   "gpt-realtime-translate",
			"gpt-5.6":                  "gpt-5.6-terra",
			"claude-sonnet-4-6":        "gpt-6.2-sol",
		},
	}
	normalized := NormalizeImportedOpenAIOAuthModelWhitelist(legacyCreds, nil, true)
	mapping, ok := normalized["model_mapping"].(map[string]any)
	require.True(t, ok)
	for _, removed := range []string{
		"gpt-4o", "gpt-4o-realtime-preview",
		"gpt-5.2-2025-12-11", "gpt-5.2-pro-2025-12-11",
		"gpt-5.4", "gpt-5.5-pro",
		"gpt-5.6-cyber", "gpt-6-cyber",
		"gpt-daybreak-blue-latest", "gpt-daybreak-red-latest",
		"gpt-image-1.5", "gpt-image-2.5-flare", "gpt-image-2.6-sunburst",
		"gpt-realtime-2.1", "gpt-realtime-translate",
	} {
		require.NotContains(t, mapping, removed)
	}
	require.Equal(t, "codex-auto-review", mapping["codex-auto-review"])
	require.Equal(t, "gpt-6.3-astra", mapping["gpt-6.3-astra"])
	require.Equal(t, "gpt-6.2-sol", mapping["gpt-6.2-sol"])
	require.Equal(t, "gpt-5.6-terra", mapping["gpt-5.6"])
	require.Equal(t, "gpt-6.2-sol", mapping["claude-sonnet-4-6"])
	require.NotContains(t, mapping, "gpt-6.2")
	require.NotContains(t, mapping, "gpt-6")

	// 2. 仅包含 5.6+ 模型（无旧模型）：保留调用方限制子集
	subsetCreds := map[string]any{
		"access_token": "tok-2",
		"model_mapping": map[string]any{
			"gpt-6.2-sol": "gpt-6.2-sol",
		},
	}
	subsetOut := NormalizeImportedOpenAIOAuthModelWhitelist(subsetCreds, nil, true)
	subsetMap := subsetOut["model_mapping"].(map[string]any)
	require.Len(t, subsetMap, 1)
	require.Equal(t, "gpt-6.2-sol", subsetMap["gpt-6.2-sol"])

	// 3. fillWhenEmpty 控制空映射行为
	emptyCreds := map[string]any{"access_token": "tok-3", "model_mapping": map[string]any{}}
	filledOut := NormalizeImportedOpenAIOAuthModelWhitelist(emptyCreds, nil, true)
	filledMap := filledOut["model_mapping"].(map[string]any)
	require.Equal(t, "gpt-6.2-sol", filledMap["gpt-6.2-sol"])
	require.NotContains(t, filledMap, "gpt-6.2")

	preservedEmptyOut := NormalizeImportedOpenAIOAuthModelWhitelist(emptyCreds, nil, false)
	preservedEmptyMap := preservedEmptyOut["model_mapping"].(map[string]any)
	require.Empty(t, preservedEmptyMap)

	// 4. 透传模式不改写
	passthroughOut := NormalizeImportedOpenAIOAuthModelWhitelist(legacyCreds, map[string]any{"openai_passthrough": true}, true)
	require.Equal(t, "gpt-4o", passthroughOut["model_mapping"].(map[string]any)["gpt-4o"])
}
