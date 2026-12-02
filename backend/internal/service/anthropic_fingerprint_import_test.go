//go:build unit

package service

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type anthropicImportAccountRepoStub struct {
	mockAccountRepoForGemini
	nextID  int64
	created []*Account
}

func (r *anthropicImportAccountRepoStub) Create(_ context.Context, account *Account) error {
	r.nextID++
	account.ID = r.nextID
	r.created = append(r.created, account)
	return nil
}

type anthropicImportGroupRepoStub struct {
	GroupRepository
}

func (r *anthropicImportGroupRepoStub) ListActiveByPlatform(_ context.Context, _ string) ([]Group, error) {
	return nil, nil
}

type anthropicImportFingerprintRepoStub struct {
	ordered     []CapturedFingerprint
	accountRepo *anthropicImportAccountRepoStub
}

func (r *anthropicImportFingerprintRepoStub) Upsert(_ context.Context, fingerprint CapturedFingerprint) error {
	fingerprint.CaptureCount++
	if fingerprint.FirstSeenAt.IsZero() {
		fingerprint.FirstSeenAt = time.Now()
	}
	if fingerprint.LastSeenAt.IsZero() {
		fingerprint.LastSeenAt = time.Now()
	}
	for i := range r.ordered {
		if r.ordered[i].Platform == fingerprint.Platform && r.ordered[i].ID == fingerprint.ID {
			r.ordered[i] = fingerprint
			return nil
		}
	}
	r.ordered = append(r.ordered, fingerprint)
	return nil
}

func (r *anthropicImportFingerprintRepoStub) List(_ context.Context, platform string, _ int) ([]CapturedFingerprint, error) {
	result := make([]CapturedFingerprint, 0, len(r.ordered))
	for _, fp := range r.ordered {
		if fp.Platform == platform {
			result = append(result, fp)
		}
	}
	return result, nil
}

func (r *anthropicImportFingerprintRepoStub) Get(_ context.Context, platform, id string) (*CapturedFingerprint, error) {
	for i := range r.ordered {
		if r.ordered[i].Platform == platform && r.ordered[i].ID == id {
			fp := r.ordered[i]
			return &fp, nil
		}
	}
	return nil, nil
}

func (r *anthropicImportFingerprintRepoStub) ListOpenAIFingerprintAssignments(_ context.Context) ([]FingerprintAccountAssignment, error) {
	if r.accountRepo == nil {
		return nil, nil
	}
	var assignments []FingerprintAccountAssignment
	for _, acc := range r.accountRepo.created {
		if acc.Platform != PlatformOpenAI || acc.Type != AccountTypeOAuth {
			continue
		}
		fpID := strings.TrimSpace(acc.GetExtraString(OpenAIFingerprintExtraKey))
		if fpID == "" {
			continue
		}
		assignments = append(assignments, FingerprintAccountAssignment{
			FingerprintID: fpID,
			AccountID:     acc.ID,
			AccountName:   acc.Name,
		})
	}
	return assignments, nil
}

func (r *anthropicImportFingerprintRepoStub) ListAnthropicFingerprintAssignments(_ context.Context) ([]FingerprintAccountAssignment, error) {
	if r.accountRepo == nil {
		return nil, nil
	}
	var assignments []FingerprintAccountAssignment
	for _, acc := range r.accountRepo.created {
		if acc.Platform != PlatformAnthropic || !acc.IsOAuth() {
			continue
		}
		fpID := strings.TrimSpace(acc.GetExtraString(AnthropicFingerprintExtraKey))
		if fpID == "" {
			continue
		}
		assignments = append(assignments, FingerprintAccountAssignment{
			FingerprintID: fpID,
			AccountID:     acc.ID,
			AccountName:   acc.Name,
		})
	}
	return assignments, nil
}

func newTestAnthropicFingerprintIdentityService(accountRepo *anthropicImportAccountRepoStub, fps []CapturedFingerprint) *IdentityService {
	fpRepo := &anthropicImportFingerprintRepoStub{
		ordered:     fps,
		accountRepo: accountRepo,
	}
	identitySvc := NewIdentityService(&identityCacheStub{})
	identitySvc.SetClientFingerprintRepository(fpRepo)
	return identitySvc
}

func TestCreateAccount_AutoAssignsAnthropicOAuthFingerprint(t *testing.T) {
	accountRepo := &anthropicImportAccountRepoStub{}
	identitySvc := newTestAnthropicFingerprintIdentityService(accountRepo, []CapturedFingerprint{
		{
			ID:        "fp-old",
			Platform:  string(PlatformAnthropic),
			UserAgent: "claude-cli/2.1.220 (external, cli)",
			Headers:   map[string]string{"user-agent": "claude-cli/2.1.220 (external, cli)"},
		},
		{
			ID:        "fp-1",
			Platform:  string(PlatformAnthropic),
			UserAgent: "claude-cli/2.1.290 (external, cli)",
			Headers:   map[string]string{"user-agent": "claude-cli/2.1.290 (external, cli)", "x-app": "cli"},
		},
		{
			ID:        "fp-2",
			Platform:  string(PlatformAnthropic),
			UserAgent: "claude-cli/2.1.295 (external, cli)",
			Headers:   map[string]string{"user-agent": "claude-cli/2.1.295 (external, cli)", "x-app": "cli"},
		},
	})

	svc := &adminServiceImpl{
		accountRepo:     accountRepo,
		groupRepo:       &anthropicImportGroupRepoStub{},
		identityService: identitySvc,
	}

	// 1. 首个导入的 Anthropic OAuth 账号应跳过不合规旧指纹 fp-old，分配未占用的 fp-1
	acc1, err := svc.CreateAccount(context.Background(), &CreateAccountInput{
		Name:                 "imported-oauth-1",
		Platform:             PlatformAnthropic,
		Type:                 AccountTypeOAuth,
		Credentials:          map[string]any{"access_token": "tok-1"},
		SkipDefaultGroupBind: true,
	})
	require.NoError(t, err)
	require.Equal(t, "fp-1", acc1.GetExtraString(AnthropicFingerprintExtraKey))

	// 2. 第二个导入的 SetupToken 账号应分配尚未被占用的 fp-2
	acc2, err := svc.CreateAccount(context.Background(), &CreateAccountInput{
		Name:                 "imported-setup-2",
		Platform:             PlatformAnthropic,
		Type:                 AccountTypeSetupToken,
		Credentials:          map[string]any{"access_token": "tok-2"},
		SkipDefaultGroupBind: true,
	})
	require.NoError(t, err)
	require.Equal(t, "fp-2", acc2.GetExtraString(AnthropicFingerprintExtraKey))

	// 3. 第三个导入账号在候选均已占用时，复用候选池首个合规指纹 fp-1
	acc3, err := svc.CreateAccount(context.Background(), &CreateAccountInput{
		Name:                 "imported-oauth-3",
		Platform:             PlatformAnthropic,
		Type:                 AccountTypeOAuth,
		Credentials:          map[string]any{"access_token": "tok-3"},
		SkipDefaultGroupBind: true,
	})
	require.NoError(t, err)
	require.Equal(t, "fp-1", acc3.GetExtraString(AnthropicFingerprintExtraKey))
}

func TestCreateAccount_PreservesValidExplicitFingerprintAndReplacesInvalid(t *testing.T) {
	accountRepo := &anthropicImportAccountRepoStub{}
	identitySvc := newTestAnthropicFingerprintIdentityService(accountRepo, []CapturedFingerprint{
		{
			ID:        "fp-1",
			Platform:  string(PlatformAnthropic),
			UserAgent: "claude-cli/2.1.290 (external, cli)",
			Headers:   map[string]string{"user-agent": "claude-cli/2.1.290 (external, cli)"},
		},
		{
			ID:        "fp-2",
			Platform:  string(PlatformAnthropic),
			UserAgent: "claude-cli/2.1.295 (external, cli)",
			Headers:   map[string]string{"user-agent": "claude-cli/2.1.295 (external, cli)"},
		},
	})

	svc := &adminServiceImpl{
		accountRepo:     accountRepo,
		groupRepo:       &anthropicImportGroupRepoStub{},
		identityService: identitySvc,
	}

	// 导入已携带合法指纹 fp-2 的账号应保留原指纹
	accValid, err := svc.CreateAccount(context.Background(), &CreateAccountInput{
		Name:        "explicit-valid",
		Platform:    PlatformAnthropic,
		Type:        AccountTypeOAuth,
		Credentials: map[string]any{"access_token": "tok-valid"},
		Extra: map[string]any{
			AnthropicFingerprintExtraKey: "fp-2",
		},
		SkipDefaultGroupBind: true,
	})
	require.NoError(t, err)
	require.Equal(t, "fp-2", accValid.GetExtraString(AnthropicFingerprintExtraKey))

	// 导入携带无效/不存在指纹的账号应自动换绑为可用合规指纹 fp-1
	accInvalid, err := svc.CreateAccount(context.Background(), &CreateAccountInput{
		Name:        "explicit-invalid",
		Platform:    PlatformAnthropic,
		Type:        AccountTypeOAuth,
		Credentials: map[string]any{"access_token": "tok-invalid"},
		Extra: map[string]any{
			AnthropicFingerprintExtraKey: "nonexistent-fp",
		},
		SkipDefaultGroupBind: true,
	})
	require.NoError(t, err)
	require.Equal(t, "fp-1", accInvalid.GetExtraString(AnthropicFingerprintExtraKey))
}

func TestCreateAccount_SkipsAnthropicFingerprintForNonAnthropicOrAPIKey(t *testing.T) {
	accountRepo := &anthropicImportAccountRepoStub{}
	identitySvc := newTestAnthropicFingerprintIdentityService(accountRepo, []CapturedFingerprint{
		{
			ID:        "fp-1",
			Platform:  string(PlatformAnthropic),
			UserAgent: "claude-cli/2.1.290 (external, cli)",
			Headers:   map[string]string{"user-agent": "claude-cli/2.1.290 (external, cli)"},
		},
	})

	svc := &adminServiceImpl{
		accountRepo:     accountRepo,
		groupRepo:       &anthropicImportGroupRepoStub{},
		identityService: identitySvc,
	}

	apiKeyAcc, err := svc.CreateAccount(context.Background(), &CreateAccountInput{
		Name:                 "anthropic-apikey",
		Platform:             PlatformAnthropic,
		Type:                 AccountTypeAPIKey,
		Credentials:          map[string]any{"api_key": "sk-ant-1"},
		SkipDefaultGroupBind: true,
	})
	require.NoError(t, err)
	require.Empty(t, apiKeyAcc.GetExtraString(AnthropicFingerprintExtraKey))

	openAIAcc, err := svc.CreateAccount(context.Background(), &CreateAccountInput{
		Name:                 "openai-oauth",
		Platform:             PlatformOpenAI,
		Type:                 AccountTypeOAuth,
		Credentials:          map[string]any{"access_token": "tok-openai"},
		SkipDefaultGroupBind: true,
	})
	require.NoError(t, err)
	require.Empty(t, openAIAcc.GetExtraString(AnthropicFingerprintExtraKey))
}
