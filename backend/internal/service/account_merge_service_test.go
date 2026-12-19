package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type accountMergeRepoStub struct {
	accounts   []Account
	mergedLogs []struct {
		keeperID int64
		loserIDs []int64
		merged   *Account
	}
}

func (r *accountMergeRepoStub) ListAllForMerge(_ context.Context) ([]Account, error) {
	return append([]Account(nil), r.accounts...), nil
}

func (r *accountMergeRepoStub) MergeDuplicateAccounts(_ context.Context, keeperID int64, loserIDs []int64, merged *Account) error {
	cp := *merged
	r.mergedLogs = append(r.mergedLogs, struct {
		keeperID int64
		loserIDs []int64
		merged   *Account
	}{keeperID: keeperID, loserIDs: append([]int64(nil), loserIDs...), merged: &cp})
	return nil
}

type mergeSettingRepoStub struct {
	SettingRepository
	values map[string]string
}

func (s *mergeSettingRepoStub) GetValue(_ context.Context, key string) (string, error) {
	if s.values == nil {
		return "", nil
	}
	return s.values[key], nil
}

func (s *mergeSettingRepoStub) Set(_ context.Context, key, value string) error {
	if s.values == nil {
		s.values = make(map[string]string)
	}
	s.values[key] = value
	return nil
}

func TestGroupDuplicateAccounts_IdentityAndConflictGuards(t *testing.T) {
	accounts := []Account{
		{
			ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
			Credentials: map[string]any{"chatgpt_account_id": "team-1", "chatgpt_user_id": "user-a", "email": "a@example.com"},
		},
		{
			ID: 2, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
			Credentials: map[string]any{"chatgpt_account_id": "team-1", "chatgpt_user_id": "user-a"},
		},
		{
			ID: 3, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
			Credentials: map[string]any{"chatgpt_account_id": "team-1", "chatgpt_user_id": "user-b", "email": "b@example.com"},
		},
		{
			ID: 4, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
			Credentials: map[string]any{"chatgpt_account_id": "team-1", "email": "c@example.com"},
		},
		{
			ID: 5, Platform: PlatformAnthropic, Type: AccountTypeOAuth,
			Credentials: map[string]any{"account_uuid": "anth-1", "org_uuid": "org-1"},
		},
		{
			ID: 6, Platform: PlatformAnthropic, Type: AccountTypeOAuth,
			Credentials: map[string]any{"account_uuid": "anth-1", "org_uuid": "org-1"},
		},
		{
			ID: 7, Platform: PlatformAnthropic, Type: AccountTypeOAuth,
			Credentials: map[string]any{"account_uuid": "anth-1", "org_uuid": "org-2"},
		},
		{
			ID: 8, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
			Credentials: map[string]any{"access_token": "no-account-id-1"},
		},
		{
			ID: 9, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
			Credentials: map[string]any{"access_token": "no-account-id-2"},
		},
	}

	groups := GroupDuplicateAccounts(accounts)
	require.Len(t, groups, 2)
	require.Equal(t, []int64{1, 2}, []int64{groups[0][0].ID, groups[0][1].ID})
	require.Equal(t, []int64{5, 6}, []int64{groups[1][0].ID, groups[1][1].ID})
}

func TestBuildMergedAccount_KeepsUsableTokenAndUnionsMetadata(t *testing.T) {
	now := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	proxyID := int64(77)
	note := "kept note"

	keeper, loserIDs, merged := BuildMergedAccount([]Account{
		{
			ID: 10, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
			Status: StatusError, Schedulable: false, ErrorMessage: "Token refresh failed: 401 unauthorized",
			ProxyID:  &proxyID,
			Notes:    &note,
			GroupIDs: []int64{1, 2},
			Credentials: map[string]any{
				"chatgpt_account_id": "acct-1",
				"access_token":       "dead-access",
				"refresh_token":      "dead-refresh",
				"expires_at":         now.Add(-time.Hour).Format(time.RFC3339),
			},
			Extra: map[string]any{"privacy_mode": "training_off"},
		},
		{
			ID: 25, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
			Status: StatusActive, Schedulable: true,
			GroupIDs: []int64{2, 3},
			Credentials: map[string]any{
				"chatgpt_account_id": "acct-1",
				"email":              "owner@example.com",
				"plan_type":          "prolite",
				"access_token":       "good-access",
				"expires_at":         now.Add(2 * time.Hour).Format(time.RFC3339),
			},
			Extra: map[string]any{"codex_usage_updated_at": now.Format(time.RFC3339)},
		},
	}, now)

	require.Equal(t, int64(10), keeper.ID)
	require.Equal(t, []int64{25}, loserIDs)
	require.Equal(t, StatusActive, merged.Status)
	require.True(t, merged.Schedulable)
	require.Empty(t, merged.ErrorMessage)
	require.Equal(t, "good-access", merged.Credentials["access_token"])
	// Must NOT backfill refresh_token from a 401 auth-errored loser.
	_, hasRefresh := merged.Credentials["refresh_token"]
	require.False(t, hasRefresh)
	require.Equal(t, "owner@example.com", merged.Credentials["email"])
	require.Equal(t, "prolite", merged.Credentials["plan_type"])
	require.Equal(t, "training_off", merged.Extra["privacy_mode"])
	require.Equal(t, int64(77), *merged.ProxyID)
	require.Equal(t, "kept note", *merged.Notes)
	require.Equal(t, []int64{1, 2, 3}, merged.GroupIDs)
}

func TestMergeIncomingAccount_PreservesFreshExistingTokenOverExpiredIncoming(t *testing.T) {
	now := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	existing := &Account{
		ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
		Status: StatusActive, Schedulable: true,
		Credentials: map[string]any{
			"chatgpt_account_id": "acct-1",
			"access_token":       "fresh-access",
			"refresh_token":      "fresh-refresh",
			"expires_at":         now.Add(3 * time.Hour).Format(time.RFC3339),
		},
	}
	incoming := &Account{
		Platform: PlatformOpenAI, Type: AccountTypeOAuth,
		Status: StatusActive, Schedulable: true,
		Credentials: map[string]any{
			"chatgpt_account_id": "acct-1",
			"plan_type":          "pro",
			"access_token":       "expired-access",
			"expires_at":         now.Add(-time.Hour).Format(time.RFC3339),
		},
	}

	merged, incomingWins := MergeIncomingAccount(existing, incoming, now)
	require.False(t, incomingWins)
	require.Equal(t, "fresh-access", merged.Credentials["access_token"])
	require.Equal(t, "fresh-refresh", merged.Credentials["refresh_token"])
	require.Equal(t, "pro", merged.Credentials["plan_type"])
}

func TestAccountMergeService_RunOnceForVersion(t *testing.T) {
	now := time.Now()
	repo := &accountMergeRepoStub{
		accounts: []Account{
			{
				ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
				Status: StatusError, ErrorMessage: "401 unauthorized",
				Credentials: map[string]any{"chatgpt_account_id": "acct-dup", "access_token": "old"},
			},
			{
				ID: 2, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
				Status: StatusActive, Schedulable: true,
				Credentials: map[string]any{
					"chatgpt_account_id": "acct-dup",
					"access_token":       "new",
					"expires_at":         now.Add(time.Hour).Format(time.RFC3339),
				},
			},
		},
	}
	settings := &mergeSettingRepoStub{}
	svc := NewAccountMergeService(repo, settings, nil, nil)

	res, err := svc.RunOnceForVersion(context.Background(), "0.2.21")
	require.NoError(t, err)
	require.False(t, res.Skipped)
	require.Equal(t, 1, res.GroupsMerged)
	require.Equal(t, 1, res.AccountsRemoved)
	require.Equal(t, "0.2.21", settings.values[accountAutoMergeSettingKey])
	require.Len(t, repo.mergedLogs, 1)
	require.Equal(t, "new", repo.mergedLogs[0].merged.Credentials["access_token"])

	// Re-running with the same version skips immediately.
	res2, err := svc.RunOnceForVersion(context.Background(), "0.2.21")
	require.NoError(t, err)
	require.True(t, res2.Skipped)
	require.Len(t, repo.mergedLogs, 1)

	// Upgrading to a new version runs again.
	res3, err := svc.RunOnceForVersion(context.Background(), "0.2.22")
	require.NoError(t, err)
	require.False(t, res3.Skipped)
	require.Equal(t, "0.2.22", settings.values[accountAutoMergeSettingKey])
}

type accountTokenProberStub struct {
	results map[int64]AccountTokenProbeResult
	calls   []int64
}

func (p *accountTokenProberStub) ProbeOrRefresh(_ context.Context, account *Account) AccountTokenProbeResult {
	p.calls = append(p.calls, account.ID)
	if res, ok := p.results[account.ID]; ok {
		return res
	}
	return AccountTokenProbeResult{Outcome: TokenProbeInconclusive, Account: account}
}

func TestBuildMergedAccountWithProbe_Skips401AndKeepsUsableOrRefreshed(t *testing.T) {
	now := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	acctA := Account{
		ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
		Status: StatusActive, Schedulable: true,
		Credentials: map[string]any{
			"chatgpt_account_id": "acct-probe",
			"access_token":       "at-a",
			"expires_at":         now.Add(2 * time.Hour).Format(time.RFC3339),
		},
	}
	acctB := Account{
		ID: 2, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
		Status: StatusActive, Schedulable: true,
		Credentials: map[string]any{
			"chatgpt_account_id": "acct-probe",
			"access_token":       "at-b",
			"expires_at":         now.Add(time.Hour).Format(time.RFC3339),
		},
	}

	// Higher-scored A returns 401 -> falls through to B which returns 200.
	prober := &accountTokenProberStub{
		results: map[int64]AccountTokenProbeResult{
			1: {Outcome: TokenProbeUnauthorized, Account: &acctA, Err: errors.New("status 401")},
			2: {Outcome: TokenProbeUsable, Account: &acctB},
		},
	}
	_, _, merged := BuildMergedAccountWithProbe(context.Background(), prober, []Account{acctA, acctB}, now)
	require.Equal(t, []int64{1, 2}, prober.calls)
	require.Equal(t, "at-b", merged.Credentials["access_token"])
	require.Equal(t, StatusActive, merged.Status)

	// A refreshed via RT -> short-circuits without probing B.
	refreshedA := acctA
	refreshedA.Credentials = map[string]any{"chatgpt_account_id": "acct-probe", "access_token": "at-a-refreshed"}
	proberRefreshed := &accountTokenProberStub{
		results: map[int64]AccountTokenProbeResult{
			1: {Outcome: TokenProbeUsable, Account: &refreshedA, Refreshed: true},
			2: {Outcome: TokenProbeUsable, Account: &acctB},
		},
	}
	_, _, merged = BuildMergedAccountWithProbe(context.Background(), proberRefreshed, []Account{acctA, acctB}, now)
	require.Equal(t, []int64{1}, proberRefreshed.calls)
	require.Equal(t, "at-a-refreshed", merged.Credentials["access_token"])

	// All return 401 -> merged account marked error and unschedulable.
	proberAllDead := &accountTokenProberStub{
		results: map[int64]AccountTokenProbeResult{
			1: {Outcome: TokenProbeUnauthorized, Account: &acctA, Err: errors.New("status 401")},
			2: {Outcome: TokenProbeUnauthorized, Account: &acctB, Err: errors.New("status 401")},
		},
	}
	_, _, merged = BuildMergedAccountWithProbe(context.Background(), proberAllDead, []Account{acctA, acctB}, now)
	require.Equal(t, StatusError, merged.Status)
	require.False(t, merged.Schedulable)
}

func TestMergeIncomingAccountWithProbe_PersistsExistingRefreshedToken(t *testing.T) {
	now := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	existing := &Account{
		ID: 10, Platform: PlatformAnthropic, Type: AccountTypeOAuth,
		Status: StatusActive, Schedulable: true,
		Credentials: map[string]any{
			"account_uuid":  "anth-1",
			"access_token":  "old-at",
			"refresh_token": "good-rt",
			"expires_at":    now.Add(2 * time.Hour).Format(time.RFC3339),
		},
	}
	incoming := &Account{
		ID: 0, Platform: PlatformAnthropic, Type: AccountTypeOAuth,
		Status: StatusActive, Schedulable: true,
		Credentials: map[string]any{
			"account_uuid": "anth-1",
			"access_token": "bad-at",
			"expires_at":   now.Add(time.Hour).Format(time.RFC3339),
		},
	}
	refreshedExisting := *existing
	refreshedExisting.Credentials = map[string]any{
		"account_uuid":  "anth-1",
		"access_token":  "refreshed-at",
		"refresh_token": "new-rt",
	}
	prober := &accountTokenProberStub{
		results: map[int64]AccountTokenProbeResult{
			10: {Outcome: TokenProbeUsable, Account: &refreshedExisting, Refreshed: true},
			0:  {Outcome: TokenProbeUnauthorized, Account: incoming, Err: errors.New("status 401")},
		},
	}

	merged, shouldPersist := MergeIncomingAccountWithProbe(context.Background(), prober, existing, incoming, now)
	require.True(t, shouldPersist)
	require.Equal(t, "refreshed-at", merged.Credentials["access_token"])
	require.Equal(t, "new-rt", merged.Credentials["refresh_token"])
}
