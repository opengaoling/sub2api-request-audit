package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type openAIQuotaRecoveryRepo struct {
	AccountRepository
	clearRateLimitIDs []int64
}

func (r *openAIQuotaRecoveryRepo) ClearRateLimit(_ context.Context, accountID int64) error {
	r.clearRateLimitIDs = append(r.clearRateLimitIDs, accountID)
	return nil
}

func TestBuildOpenAIQuotaUsageExtraUpdatesMapsFiveHourAndSevenDayWindows(t *testing.T) {
	fetchedAt := time.Date(2026, 8, 5, 10, 0, 0, 0, time.UTC).Unix()
	updates := buildOpenAIQuotaUsageExtraUpdates(&OpenAIQuotaUsage{
		FetchedAt: fetchedAt,
		RateLimit: &OpenAIRateLimit{
			PrimaryWindow: &OpenAIRateLimitWindow{
				UsedPercent:        72.5,
				LimitWindowSeconds: 604800,
				ResetAfterSeconds:  500000,
			},
			SecondaryWindow: &OpenAIRateLimitWindow{
				UsedPercent:        18.25,
				LimitWindowSeconds: 18000,
				ResetAt:            fetchedAt + 1200,
			},
		},
		RateLimitResetCredits: &OpenAIRateLimitResetCredits{AvailableCount: 2},
	})

	if got := updates["codex_7d_used_percent"]; got != 72.5 {
		t.Fatalf("codex_7d_used_percent = %v, want 72.5", got)
	}
	if got := updates["codex_5h_used_percent"]; got != 18.25 {
		t.Fatalf("codex_5h_used_percent = %v, want 18.25", got)
	}
	if got := updates["codex_5h_reset_after_seconds"]; got != 1200 {
		t.Fatalf("codex_5h_reset_after_seconds = %v, want 1200", got)
	}
	if got := updates["codex_reset_credit_available_count"]; got != 2 {
		t.Fatalf("codex_reset_credit_available_count = %v, want 2", got)
	}
}

func TestIsOpenAIQuotaSnapshotStale(t *testing.T) {
	now := time.Date(2026, 8, 5, 10, 0, 0, 0, time.UTC)
	account := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth, Extra: map[string]any{
		"codex_usage_updated_at": now.Add(-openaiQuotaRefreshInterval - time.Second).Format(time.RFC3339),
	}}
	if !isOpenAIQuotaSnapshotStale(account, now) {
		t.Fatal("expected stale OpenAI quota snapshot")
	}
	account.Extra["codex_usage_updated_at"] = now.Add(-time.Minute).Format(time.RFC3339)
	if isOpenAIQuotaSnapshotStale(account, now) {
		t.Fatal("expected fresh OpenAI quota snapshot")
	}

	// 5h window reset passed after the last snapshot -> immediately stale.
	resetDue5h := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth, Extra: map[string]any{
		"codex_usage_updated_at": now.Add(-30 * time.Minute).Format(time.RFC3339),
		"codex_5h_reset_at":      now.Add(-5 * time.Minute).Format(time.RFC3339),
	}}
	require.True(t, isOpenAIQuotaSnapshotStale(resetDue5h, now))
	require.True(t, isOpenAIQuotaResetDueForAccount(resetDue5h, now))

	// Already refreshed after reset -> not stale and not reset-due.
	refreshedAfterReset := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth, Extra: map[string]any{
		"codex_usage_updated_at": now.Add(-5 * time.Minute).Format(time.RFC3339),
		"codex_5h_reset_at":      now.Add(-10 * time.Minute).Format(time.RFC3339),
	}}
	require.False(t, isOpenAIQuotaSnapshotStale(refreshedAfterReset, now))
	require.False(t, isOpenAIQuotaResetDueForAccount(refreshedAfterReset, now))

	// 7d window reset passed after the last snapshot -> immediately stale.
	resetDue7d := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth, Extra: map[string]any{
		"codex_usage_updated_at": now.Add(-30 * time.Minute).Format(time.RFC3339),
		"codex_7d_reset_at":      now.Add(-time.Minute).Format(time.RFC3339),
	}}
	require.True(t, isOpenAIQuotaSnapshotStale(resetDue7d, now))
	require.True(t, isOpenAIQuotaResetDueForAccount(resetDue7d, now))

	// Fallback to reset_after_seconds relative to codex_usage_updated_at.
	resetAfterDue := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth, Extra: map[string]any{
		"codex_usage_updated_at":       now.Add(-30 * time.Minute).Format(time.RFC3339),
		"codex_5h_reset_after_seconds": 600,
	}}
	require.True(t, isOpenAIQuotaSnapshotStale(resetAfterDue, now))

	resetAfterFuture := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth, Extra: map[string]any{
		"codex_usage_updated_at":       now.Add(-5 * time.Minute).Format(time.RFC3339),
		"codex_5h_reset_after_seconds": 600,
	}}
	require.False(t, isOpenAIQuotaSnapshotStale(resetAfterFuture, now))
}

func TestOpenAIQuotaUsageRecoveredRequiresHealthyQuotaWindows(t *testing.T) {
	window := func(used float64) *OpenAIRateLimitWindow {
		return &OpenAIRateLimitWindow{UsedPercent: used}
	}

	tests := []struct {
		name      string
		usage     *OpenAIQuotaUsage
		recovered bool
	}{
		{
			name: "both windows below 100 percent",
			usage: &OpenAIQuotaUsage{RateLimit: &OpenAIRateLimit{
				Allowed: true, PrimaryWindow: window(72), SecondaryWindow: window(18),
			}},
			recovered: true,
		},
		{
			name: "one window remains exhausted",
			usage: &OpenAIQuotaUsage{RateLimit: &OpenAIRateLimit{
				Allowed: true, PrimaryWindow: window(100), SecondaryWindow: window(18),
			}},
		},
		{
			name: "upstream still rejects quota",
			usage: &OpenAIQuotaUsage{RateLimit: &OpenAIRateLimit{
				Allowed: false, LimitReached: true, PrimaryWindow: window(72),
			}},
		},
		{
			name:  "quota windows missing",
			usage: &OpenAIQuotaUsage{RateLimit: &OpenAIRateLimit{Allowed: true}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.recovered, openAIQuotaUsageRecovered(tt.usage))
		})
	}
}

func TestOpenAIQuotaService_ClearsRecoveredRateLimit(t *testing.T) {
	repo := &openAIQuotaRecoveryRepo{}
	svc := &OpenAIQuotaService{accountRepo: repo}
	resetAt := time.Now().Add(time.Hour)
	account := &Account{
		ID:               42,
		Platform:         PlatformOpenAI,
		Type:             AccountTypeOAuth,
		RateLimitResetAt: &resetAt,
	}
	usage := &OpenAIQuotaUsage{RateLimit: &OpenAIRateLimit{
		Allowed:         true,
		PrimaryWindow:   &OpenAIRateLimitWindow{UsedPercent: 72},
		SecondaryWindow: &OpenAIRateLimitWindow{UsedPercent: 18},
	}}

	require.NoError(t, svc.reconcileRecoveredRateLimit(context.Background(), account, usage))
	require.Equal(t, []int64{42}, repo.clearRateLimitIDs)
}

func TestOpenAIQuotaService_KeepsUnrecoveredRateLimit(t *testing.T) {
	repo := &openAIQuotaRecoveryRepo{}
	svc := &OpenAIQuotaService{accountRepo: repo}
	resetAt := time.Now().Add(time.Hour)
	account := &Account{
		ID:               43,
		Platform:         PlatformOpenAI,
		Type:             AccountTypeOAuth,
		RateLimitResetAt: &resetAt,
	}
	usage := &OpenAIQuotaUsage{RateLimit: &OpenAIRateLimit{
		Allowed:         true,
		PrimaryWindow:   &OpenAIRateLimitWindow{UsedPercent: 100},
		SecondaryWindow: &OpenAIRateLimitWindow{UsedPercent: 18},
	}}

	require.NoError(t, svc.reconcileRecoveredRateLimit(context.Background(), account, usage))
	require.Empty(t, repo.clearRateLimitIDs)
}

func TestOpenAIQuotaRefreshIntervalIsFiveHours(t *testing.T) {
	if openaiQuotaRefreshInterval != 5*time.Hour {
		t.Fatalf("openaiQuotaRefreshInterval = %v, want %v", openaiQuotaRefreshInterval, 5*time.Hour)
	}
}

type failingProxyRepoStub struct {
	ProxyRepository
	proxy *Proxy
	err   error
}

func (r *failingProxyRepoStub) GetByID(_ context.Context, _ int64) (*Proxy, error) {
	return r.proxy, r.err
}

func TestResolveRequiredProxyURL_FailsClosedWhenProxyUnavailable(t *testing.T) {
	proxyID := int64(99)
	account := &Account{ID: 1, ProxyID: &proxyID}

	_, err := resolveRequiredProxyURL(context.Background(), account, nil)
	require.Error(t, err)

	_, err = resolveRequiredProxyURL(context.Background(), account, &failingProxyRepoStub{err: errors.New("db error")})
	require.Error(t, err)

	_, err = resolveRequiredProxyURL(context.Background(), account, &failingProxyRepoStub{proxy: nil})
	require.Error(t, err)

	directURL, err := resolveRequiredProxyURL(context.Background(), &Account{ID: 2}, nil)
	require.NoError(t, err)
	require.Empty(t, directURL)
}

func TestOpenAIQuotaService_RefreshStaleUsageIncludesNonRateLimited(t *testing.T) {
	svc := &OpenAIQuotaService{}
	staleAccount := &Account{
		ID:          10,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Credentials: map[string]any{"chatgpt_account_id": "org-1"},
	}
	err := svc.RefreshStaleUsage(context.Background(), staleAccount)
	require.Error(t, err)
	require.Contains(t, err.Error(), "OPENAI_QUOTA_NOT_CONFIGURED")

	freshAccount := &Account{
		ID:          11,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Credentials: map[string]any{"chatgpt_account_id": "org-2"},
		Extra:       map[string]any{"codex_usage_updated_at": time.Now().Add(-time.Minute).Format(time.RFC3339)},
	}
	require.NoError(t, svc.RefreshStaleUsage(context.Background(), freshAccount))
}

func TestAnthropicQuotaSnapshotStaleAndRecovered(t *testing.T) {
	now := time.Date(2026, 8, 5, 10, 0, 0, 0, time.UTC)
	account := &Account{
		Platform: PlatformAnthropic,
		Type:     AccountTypeOAuth,
		Extra:    map[string]any{"passive_usage_sampled_at": now.Add(-anthropicQuotaRefreshInterval - time.Second).Format(time.RFC3339)},
	}
	require.True(t, isAnthropicQuotaSnapshotStale(account, now))
	account.Extra["passive_usage_sampled_at"] = now.Add(-5 * time.Minute).Format(time.RFC3339)
	require.False(t, isAnthropicQuotaSnapshotStale(account, now))

	resetAt := now.Add(time.Hour)
	require.False(t, anthropicUsageRecovered(&UsageInfo{FiveHour: &UsageProgress{Utilization: 0}}))
	require.False(t, anthropicUsageRecovered(&UsageInfo{FiveHour: &UsageProgress{Utilization: 100, ResetsAt: &resetAt}}))
	require.True(t, anthropicUsageRecovered(&UsageInfo{FiveHour: &UsageProgress{Utilization: 0, ResetsAt: &resetAt}}))
	require.True(t, anthropicUsageRecovered(&UsageInfo{FiveHour: &UsageProgress{Utilization: 55, ResetsAt: &resetAt}}))
}
