package service

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/imroc/req/v3"
	"github.com/stretchr/testify/require"
)

type tokenRefreshCandidateRepo struct {
	AccountRepository
	accounts              []Account
	updatedCredentialIDs  []int64
	clearTempUnschedIDs   []int64
	setErrorCalls         int
	setTempUnschedCalls   int
	lastTempUnschedReason string
	listActiveCalls       int
	listByPlatformCalls   int
}

func (r *tokenRefreshCandidateRepo) ListActive(context.Context) ([]Account, error) {
	r.listActiveCalls++
	return r.accounts, nil
}

func (r *tokenRefreshCandidateRepo) ListOAuthRefreshCandidates(context.Context) ([]Account, error) {
	candidates := make([]Account, 0, len(r.accounts))
	now := time.Now()
	for _, account := range r.accounts {
		refreshToken, _ := account.Credentials["refresh_token"].(string)
		inRetryCooldown := account.TempUnschedulableUntil != nil &&
			account.TempUnschedulableUntil.After(now) &&
			strings.HasPrefix(account.TempUnschedulableReason, tokenRefreshRetryExhaustedReasonPrefix)
		if account.Status != StatusActive ||
			!account.Schedulable ||
			account.Type != AccountTypeOAuth ||
			!isOAuthRefreshPlatform(account.Platform) ||
			strings.TrimSpace(refreshToken) == "" ||
			inRetryCooldown {
			continue
		}
		candidates = append(candidates, account)
	}
	return candidates, nil
}

func (r *tokenRefreshCandidateRepo) ListByPlatform(_ context.Context, platform string) ([]Account, error) {
	r.listByPlatformCalls++
	accounts := make([]Account, 0, len(r.accounts))
	for _, account := range r.accounts {
		if account.Platform == platform && account.Status == StatusActive {
			accounts = append(accounts, account)
		}
	}
	return accounts, nil
}

func (r *tokenRefreshCandidateRepo) UpdateCredentials(_ context.Context, id int64, _ map[string]any) error {
	r.updatedCredentialIDs = append(r.updatedCredentialIDs, id)
	return nil
}

func (r *tokenRefreshCandidateRepo) SetError(context.Context, int64, string) error {
	r.setErrorCalls++
	return nil
}

func (r *tokenRefreshCandidateRepo) SetTempUnschedulable(_ context.Context, _ int64, _ time.Time, reason string) error {
	r.setTempUnschedCalls++
	r.lastTempUnschedReason = reason
	return nil
}

func (r *tokenRefreshCandidateRepo) ClearTempUnschedulable(_ context.Context, id int64) error {
	r.clearTempUnschedIDs = append(r.clearTempUnschedIDs, id)
	return nil
}

func isOAuthRefreshPlatform(platform string) bool {
	switch platform {
	case PlatformAnthropic, PlatformOpenAI, PlatformGemini, PlatformAntigravity:
		return true
	default:
		return false
	}
}

type tokenRefreshTestRefresher struct {
	err error
}

func (r *tokenRefreshTestRefresher) CanRefresh(*Account) bool { return true }

func (r *tokenRefreshTestRefresher) NeedsRefresh(*Account, time.Duration) bool { return true }

func (r *tokenRefreshTestRefresher) Refresh(context.Context, *Account) (map[string]any, error) {
	if r.err != nil {
		return nil, r.err
	}
	return map[string]any{"access_token": "new-access-token", "refresh_token": "new-refresh-token"}, nil
}

func TestTokenRefreshService_ProcessRefreshUsesOAuthRefreshCandidates(t *testing.T) {
	future := time.Now().Add(10 * time.Minute)
	repo := &tokenRefreshCandidateRepo{
		accounts: []Account{
			{
				ID:          1,
				Platform:    PlatformOpenAI,
				Type:        AccountTypeOAuth,
				Status:      StatusActive,
				Schedulable: true,
				Credentials: map[string]any{"refresh_token": "refresh-token"},
			},
			{
				ID:          2,
				Platform:    PlatformOpenAI,
				Type:        AccountTypeOAuth,
				Status:      StatusActive,
				Schedulable: true,
				Credentials: map[string]any{},
			},
			{
				ID:          3,
				Platform:    PlatformGemini,
				Type:        AccountTypeAPIKey,
				Status:      StatusActive,
				Credentials: map[string]any{"refresh_token": "refresh-token"},
			},
			{
				ID:                      4,
				Platform:                PlatformAntigravity,
				Type:                    AccountTypeOAuth,
				Status:                  StatusActive,
				Schedulable:             true,
				Credentials:             map[string]any{"refresh_token": "refresh-token"},
				TempUnschedulableUntil:  &future,
				TempUnschedulableReason: tokenRefreshRetryExhaustedReasonPrefix + " network timeout",
			},
			{
				ID:          5,
				Platform:    "other",
				Type:        AccountTypeOAuth,
				Status:      StatusActive,
				Schedulable: true,
				Credentials: map[string]any{"refresh_token": "refresh-token"},
			},
			{
				ID:                      6,
				Platform:                PlatformAntigravity,
				Type:                    AccountTypeOAuth,
				Status:                  StatusActive,
				Schedulable:             true,
				Credentials:             map[string]any{"refresh_token": "refresh-token"},
				Extra:                   map[string]any{"privacy_mode": AntigravityPrivacySet},
				TempUnschedulableUntil:  &future,
				TempUnschedulableReason: "OAuth 401: unauthorized",
			},
			{
				ID:          7,
				Platform:    PlatformOpenAI,
				Type:        AccountTypeOAuth,
				Status:      StatusActive,
				Schedulable: false,
				Credentials: map[string]any{"refresh_token": "permanently-rejected-token"},
			},
		},
	}
	svc := &TokenRefreshService{
		accountRepo:   repo,
		refreshers:    []TokenRefresher{&tokenRefreshTestRefresher{}},
		refreshPolicy: DefaultBackgroundRefreshPolicy(),
		cfg:           &config.TokenRefreshConfig{RefreshBeforeExpiryHours: 1, MaxRetries: 1},
	}

	svc.processRefresh()

	require.Zero(t, repo.listActiveCalls, "TokenRefreshService should not use the broad active-account query")
	require.Equal(t, []int64{1, 6}, repo.updatedCredentialIDs)
	require.Equal(t, []int64{6}, repo.clearTempUnschedIDs)
}

func TestTokenRefreshService_RefreshFailureDoesNotCallPrivacy(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{name: "retry exhausted", err: errors.New("temporary upstream timeout")},
		{name: "non retryable", err: errors.New("invalid_grant: token revoked")},
		{name: "unauthorized typed 401", err: infraerrors.Unauthorized("UNAUTHORIZED", "token rejected")},
		{name: "unauthorized plain status 401", err: errors.New("token refresh failed: status 401, body: {}")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := &tokenRefreshCandidateRepo{}
			svc := &TokenRefreshService{
				accountRepo:   repo,
				refreshPolicy: DefaultBackgroundRefreshPolicy(),
				cfg:           &config.TokenRefreshConfig{MaxRetries: 1, RetryBackoffSeconds: 0},
				privacyClientFactory: func(string) (*req.Client, error) {
					t.Fatalf("privacy client factory must not be called on refresh failure")
					return nil, errors.New("unexpected privacy call")
				},
			}
			account := &Account{
				ID:       11,
				Platform: PlatformOpenAI,
				Type:     AccountTypeOAuth,
				Credentials: map[string]any{
					"access_token":  "old-access-token",
					"refresh_token": "refresh-token",
				},
			}

			err := svc.refreshWithRetry(context.Background(), account, &tokenRefreshTestRefresher{err: tt.err}, nil, time.Hour)

			require.Error(t, err)
			if isNonRetryableRefreshError(tt.err) {
				require.Equal(t, 1, repo.setErrorCalls)
				require.Zero(t, repo.setTempUnschedCalls)
			} else {
				require.Zero(t, repo.setErrorCalls)
				require.Equal(t, 1, repo.setTempUnschedCalls)
				require.True(t, strings.HasPrefix(repo.lastTempUnschedReason, tokenRefreshRetryExhaustedReasonPrefix))
			}
		})
	}
}

type tokenRefreshOpenAIQuotaStub struct {
	accountIDs []int64
	errByID    map[int64]error
}

func (s *tokenRefreshOpenAIQuotaStub) RefreshStaleUsage(_ context.Context, account *Account) error {
	s.accountIDs = append(s.accountIDs, account.ID)
	if s.errByID != nil {
		return s.errByID[account.ID]
	}
	return nil
}

func disableQuotaRefreshDelaysForTest(t *testing.T) {
	t.Helper()
	prevMin, prevMax, prevCooldown := quotaRefreshMinJitter, quotaRefreshMaxJitter, quotaRefreshPerProxyCooldown
	quotaRefreshMinJitter = 0
	quotaRefreshMaxJitter = 0
	quotaRefreshPerProxyCooldown = 0
	t.Cleanup(func() {
		quotaRefreshMinJitter = prevMin
		quotaRefreshMaxJitter = prevMax
		quotaRefreshPerProxyCooldown = prevCooldown
	})
}

func TestTokenRefreshService_RefreshesAllStaleOpenAIAndRateLimitedAnthropicQuotaSnapshots(t *testing.T) {
	disableQuotaRefreshDelaysForTest(t)
	future := time.Now().Add(time.Hour)
	fresh := time.Now().Add(-10 * time.Minute).Format(time.RFC3339)
	repo := &tokenRefreshCandidateRepo{accounts: []Account{
		{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: false, RateLimitResetAt: &future, Credentials: map[string]any{"chatgpt_account_id": "org-1"}},
		{ID: 2, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Credentials: map[string]any{"chatgpt_account_id": "org-2"}},
		{ID: 3, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, RateLimitResetAt: &future, Credentials: map[string]any{"chatgpt_account_id": "org-3"}, Extra: map[string]any{"codex_usage_updated_at": fresh}},
		{ID: 4, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, RateLimitResetAt: &future},
		{ID: 5, Platform: PlatformAnthropic, Type: AccountTypeOAuth, Status: StatusActive, RateLimitResetAt: &future, Credentials: map[string]any{"access_token": "tok-5"}},
		{ID: 6, Platform: PlatformAnthropic, Type: AccountTypeOAuth, Status: StatusActive, Credentials: map[string]any{"access_token": "tok-6"}},
		{ID: 7, Platform: PlatformAnthropic, Type: AccountTypeOAuth, Status: StatusActive, RateLimitResetAt: &future, Credentials: map[string]any{"access_token": "tok-7"}, Extra: map[string]any{"passive_usage_sampled_at": fresh}},
		{ID: 8, Platform: PlatformAnthropic, Type: AccountTypeSetupToken, Status: StatusActive, RateLimitResetAt: &future, Credentials: map[string]any{"access_token": "tok-8"}},
	}}
	openaiQuota := &tokenRefreshOpenAIQuotaStub{}
	anthropicQuota := &tokenRefreshOpenAIQuotaStub{}
	svc := &TokenRefreshService{
		accountRepo:             repo,
		openAIQuotaRefresher:    openaiQuota,
		anthropicQuotaRefresher: anthropicQuota,
	}

	svc.refreshQuotaSnapshots(context.Background())

	require.ElementsMatch(t, []int64{1, 2}, openaiQuota.accountIDs)
	require.Equal(t, []int64{5}, anthropicQuota.accountIDs)
	require.Equal(t, 2, repo.listByPlatformCalls)
}

func TestTokenRefreshService_ThrottlesAndBacksOffQuotaRefreshes(t *testing.T) {
	disableQuotaRefreshDelaysForTest(t)
	future := time.Now().Add(time.Hour)
	repo := &tokenRefreshCandidateRepo{accounts: []Account{
		{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, RateLimitResetAt: &future, Credentials: map[string]any{"chatgpt_account_id": "org-1"}},
	}}
	quota := &tokenRefreshOpenAIQuotaStub{
		errByID: map[int64]error{
			1: infraerrors.New(http.StatusTooManyRequests, "OPENAI_QUOTA_UPSTREAM_ERROR", "rate limited"),
		},
	}
	svc := &TokenRefreshService{accountRepo: repo, openAIQuotaRefresher: quota}

	svc.refreshQuotaSnapshots(context.Background())
	svc.refreshQuotaSnapshots(context.Background())

	require.Len(t, quota.accountIDs, 1)

	// After the 5-hour fallback cycle resets, the 429-backed-off account must still be skipped.
	svc.lastOpenAIQuotaFallbackRefresh = time.Now().Add(-openaiQuotaRefreshInterval)
	svc.refreshQuotaSnapshots(context.Background())
	require.Len(t, quota.accountIDs, 1)
	require.Zero(t, repo.setErrorCalls)
}

func TestTokenRefreshService_RefreshesOpenAIOnResetDueBetweenFallbackCycles(t *testing.T) {
	disableQuotaRefreshDelaysForTest(t)
	now := time.Now()
	repo := &tokenRefreshCandidateRepo{accounts: []Account{
		{
			ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive,
			Credentials: map[string]any{"chatgpt_account_id": "org-1"},
			Extra: map[string]any{
				"codex_usage_updated_at": now.Add(-30 * time.Minute).Format(time.RFC3339),
				"codex_5h_reset_at":      now.Add(-5 * time.Minute).Format(time.RFC3339),
			},
		},
		{
			ID: 2, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive,
			Credentials: map[string]any{"chatgpt_account_id": "org-2"},
			Extra: map[string]any{
				"codex_usage_updated_at": now.Add(-30 * time.Minute).Format(time.RFC3339),
				"codex_5h_reset_at":      now.Add(4 * time.Hour).Format(time.RFC3339),
			},
		},
		{
			ID: 3, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive,
			Credentials: map[string]any{"chatgpt_account_id": "org-3"},
			Extra: map[string]any{
				"codex_usage_updated_at": now.Add(-5 * time.Minute).Format(time.RFC3339),
				"codex_5h_reset_at":      now.Add(-10 * time.Minute).Format(time.RFC3339),
			},
		},
		{
			ID: 4, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive,
			Credentials: map[string]any{"chatgpt_account_id": "org-4"},
		},
		{
			ID: 5, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive,
			Credentials: map[string]any{"chatgpt_account_id": "org-5"},
			Extra: map[string]any{
				"codex_usage_updated_at": now.Add(-6 * time.Hour).Format(time.RFC3339),
				"codex_5h_reset_at":      now.Add(time.Hour).Format(time.RFC3339),
			},
		},
	}}
	openaiQuota := &tokenRefreshOpenAIQuotaStub{}
	svc := &TokenRefreshService{
		accountRepo:                    repo,
		openAIQuotaRefresher:           openaiQuota,
		lastOpenAIQuotaFallbackRefresh: now,
	}

	svc.refreshQuotaSnapshots(context.Background())
	require.Equal(t, []int64{1}, openaiQuota.accountIDs)

	openaiQuota.accountIDs = nil
	svc.lastOpenAIQuotaFallbackRefresh = now.Add(-openaiQuotaRefreshInterval)
	svc.refreshQuotaSnapshots(context.Background())
	require.ElementsMatch(t, []int64{1, 4, 5}, openaiQuota.accountIDs)
}

func TestTokenRefreshService_MarksAccountErrorOnQuotaRefresh401(t *testing.T) {
	disableQuotaRefreshDelaysForTest(t)
	future := time.Now().Add(time.Hour)
	repo := &tokenRefreshCandidateRepo{accounts: []Account{
		{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, RateLimitResetAt: &future, Credentials: map[string]any{"chatgpt_account_id": "org-1"}},
		{ID: 2, Platform: PlatformAnthropic, Type: AccountTypeOAuth, Status: StatusActive, RateLimitResetAt: &future, Credentials: map[string]any{"access_token": "tok-2"}},
	}}
	openaiQuota := &tokenRefreshOpenAIQuotaStub{
		errByID: map[int64]error{
			1: infraerrors.New(http.StatusUnauthorized, "OPENAI_QUOTA_UPSTREAM_ERROR", "upstream returned status 401"),
		},
	}
	anthropicQuota := &tokenRefreshOpenAIQuotaStub{
		errByID: map[int64]error{
			2: infraerrors.New(http.StatusUnauthorized, "UPSTREAM_ERROR", "API returned status 401"),
		},
	}
	svc := &TokenRefreshService{
		accountRepo:             repo,
		openAIQuotaRefresher:    openaiQuota,
		anthropicQuotaRefresher: anthropicQuota,
	}

	svc.refreshQuotaSnapshots(context.Background())

	require.Equal(t, 2, repo.setErrorCalls)
}
