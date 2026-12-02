//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCreateAccount_AutoAssignsOpenAIOAuthFingerprintWithoutReuse(t *testing.T) {
	accountRepo := &anthropicImportAccountRepoStub{}
	identitySvc := newTestAnthropicFingerprintIdentityService(accountRepo, []CapturedFingerprint{
		{
			ID:        "oa-non-codex",
			Platform:  string(PlatformOpenAI),
			UserAgent: "curl/8.0.0",
			Headers:   map[string]string{"user-agent": "curl/8.0.0"},
		},
		{
			ID:        "oa-1",
			Platform:  string(PlatformOpenAI),
			UserAgent: "codex_cli_rs/0.1.0",
			Headers:   map[string]string{"user-agent": "codex_cli_rs/0.1.0", "originator": "codex_cli_rs"},
		},
		{
			ID:        "oa-2",
			Platform:  string(PlatformOpenAI),
			UserAgent: "codex_cli_rs/0.2.0",
			Headers:   map[string]string{"user-agent": "codex_cli_rs/0.2.0", "originator": "codex_cli_rs"},
		},
	})

	svc := &adminServiceImpl{
		accountRepo:     accountRepo,
		groupRepo:       &anthropicImportGroupRepoStub{},
		identityService: identitySvc,
	}

	// 1. 首个导入的 OpenAI OAuth 账号跳过非 Codex 指纹，分配未占用的 oa-1
	acc1, err := svc.CreateAccount(context.Background(), &CreateAccountInput{
		Name:                 "imported-openai-1",
		Platform:             PlatformOpenAI,
		Type:                 AccountTypeOAuth,
		Credentials:          map[string]any{"access_token": "tok-1"},
		SkipDefaultGroupBind: true,
	})
	require.NoError(t, err)
	require.Equal(t, "oa-1", acc1.GetExtraString(OpenAIFingerprintExtraKey))

	// 2. 第二个导入的 OpenAI OAuth 账号分配未占用的 oa-2
	acc2, err := svc.CreateAccount(context.Background(), &CreateAccountInput{
		Name:                 "imported-openai-2",
		Platform:             PlatformOpenAI,
		Type:                 AccountTypeOAuth,
		Credentials:          map[string]any{"access_token": "tok-2"},
		SkipDefaultGroupBind: true,
	})
	require.NoError(t, err)
	require.Equal(t, "oa-2", acc2.GetExtraString(OpenAIFingerprintExtraKey))

	// 3. 第三个导入账号在所有指纹均已被占用时，不复用已有指纹（受唯一索引约束），保持未绑定
	acc3, err := svc.CreateAccount(context.Background(), &CreateAccountInput{
		Name:                 "imported-openai-3",
		Platform:             PlatformOpenAI,
		Type:                 AccountTypeOAuth,
		Credentials:          map[string]any{"access_token": "tok-3"},
		SkipDefaultGroupBind: true,
	})
	require.NoError(t, err)
	require.Empty(t, acc3.GetExtraString(OpenAIFingerprintExtraKey))

	// 4. OpenAI APIKey 账号不分配 OpenAI OAuth 指纹
	apiKeyAcc, err := svc.CreateAccount(context.Background(), &CreateAccountInput{
		Name:                 "openai-apikey",
		Platform:             PlatformOpenAI,
		Type:                 AccountTypeAPIKey,
		Credentials:          map[string]any{"api_key": "sk-openai-1"},
		SkipDefaultGroupBind: true,
	})
	require.NoError(t, err)
	require.Empty(t, apiKeyAcc.GetExtraString(OpenAIFingerprintExtraKey))
}

func TestCreateAccount_OpenAIExplicitFingerprintValidationAndConflict(t *testing.T) {
	accountRepo := &anthropicImportAccountRepoStub{}
	identitySvc := newTestAnthropicFingerprintIdentityService(accountRepo, []CapturedFingerprint{
		{
			ID:        "oa-1",
			Platform:  string(PlatformOpenAI),
			UserAgent: "codex_cli_rs/0.1.0",
			Headers:   map[string]string{"user-agent": "codex_cli_rs/0.1.0"},
		},
		{
			ID:        "oa-2",
			Platform:  string(PlatformOpenAI),
			UserAgent: "codex_cli_rs/0.2.0",
			Headers:   map[string]string{"user-agent": "codex_cli_rs/0.2.0"},
		},
	})

	svc := &adminServiceImpl{
		accountRepo:     accountRepo,
		groupRepo:       &anthropicImportGroupRepoStub{},
		identityService: identitySvc,
	}

	// 导入携带合法且未被占用指纹 oa-2 的账号应保留原指纹
	accValid, err := svc.CreateAccount(context.Background(), &CreateAccountInput{
		Name:        "openai-explicit-valid",
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Credentials: map[string]any{"access_token": "tok-valid"},
		Extra: map[string]any{
			OpenAIFingerprintExtraKey: "oa-2",
		},
		SkipDefaultGroupBind: true,
	})
	require.NoError(t, err)
	require.Equal(t, "oa-2", accValid.GetExtraString(OpenAIFingerprintExtraKey))

	// 导入携带已被占用指纹 oa-2 的账号应自动换绑为未占用的 oa-1，避免唯一索引冲突
	accConflict, err := svc.CreateAccount(context.Background(), &CreateAccountInput{
		Name:        "openai-explicit-conflict",
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Credentials: map[string]any{"access_token": "tok-conflict"},
		Extra: map[string]any{
			OpenAIFingerprintExtraKey: "oa-2",
		},
		SkipDefaultGroupBind: true,
	})
	require.NoError(t, err)
	require.Equal(t, "oa-1", accConflict.GetExtraString(OpenAIFingerprintExtraKey))

	// 当池中所有合规指纹均已占用时，携带冲突指纹或无效指纹的导入账号应清除该键，保证正常落库
	accConflictNoAvail, err := svc.CreateAccount(context.Background(), &CreateAccountInput{
		Name:        "openai-conflict-no-avail",
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Credentials: map[string]any{"access_token": "tok-conflict-2"},
		Extra: map[string]any{
			OpenAIFingerprintExtraKey: "oa-1",
		},
		SkipDefaultGroupBind: true,
	})
	require.NoError(t, err)
	require.Empty(t, accConflictNoAvail.GetExtraString(OpenAIFingerprintExtraKey))
	_, hasKey := accConflictNoAvail.Extra[OpenAIFingerprintExtraKey]
	require.False(t, hasKey)

	accInvalidNoAvail, err := svc.CreateAccount(context.Background(), &CreateAccountInput{
		Name:        "openai-invalid-no-avail",
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Credentials: map[string]any{"access_token": "tok-invalid"},
		Extra: map[string]any{
			OpenAIFingerprintExtraKey: "nonexistent-fp",
		},
		SkipDefaultGroupBind: true,
	})
	require.NoError(t, err)
	require.Empty(t, accInvalidNoAvail.GetExtraString(OpenAIFingerprintExtraKey))
	_, hasInvalidKey := accInvalidNoAvail.Extra[OpenAIFingerprintExtraKey]
	require.False(t, hasInvalidKey)
}
