//go:build unit

package service

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/stretchr/testify/require"
)

type accountTestStatusRepo struct {
	mockAccountRepoForGemini
	setErrorCalls       int
	setErrorID          int64
	setErrorMsg         string
	rateLimitedCalls    int
	rateLimitedID       int64
	rateLimitedAt       *time.Time
	tempUnschedCalls    int
	tempUnschedID       int64
	tempUnschedUntil    *time.Time
	tempUnschedReason   string
	overloadedCalls     int
	overloadedID        int64
	overloadedUntil     *time.Time
	clearedErrorID      int64
	modelRateLimitCalls int
	modelRateLimitScope string
}

func (r *accountTestStatusRepo) SetError(_ context.Context, id int64, errorMsg string) error {
	r.setErrorCalls++
	r.setErrorID = id
	r.setErrorMsg = errorMsg
	return nil
}

func (r *accountTestStatusRepo) ClearError(_ context.Context, id int64) error {
	r.clearedErrorID = id
	return nil
}

func (r *accountTestStatusRepo) SetRateLimited(_ context.Context, id int64, resetAt time.Time) error {
	r.rateLimitedCalls++
	r.rateLimitedID = id
	r.rateLimitedAt = &resetAt
	return nil
}

func (r *accountTestStatusRepo) SetTempUnschedulable(_ context.Context, id int64, until time.Time, reason string) error {
	r.tempUnschedCalls++
	r.tempUnschedID = id
	r.tempUnschedUntil = &until
	r.tempUnschedReason = reason
	return nil
}

func (r *accountTestStatusRepo) SetOverloaded(_ context.Context, id int64, until time.Time) error {
	r.overloadedCalls++
	r.overloadedID = id
	r.overloadedUntil = &until
	return nil
}

func (r *accountTestStatusRepo) SetModelRateLimit(_ context.Context, id int64, scope string, resetAt time.Time, reason ...string) error {
	r.modelRateLimitCalls++
	r.modelRateLimitScope = scope
	return nil
}

type anyProtocolHTTPUpstream struct {
	responses []*http.Response
	requests  []*http.Request
}

func (u *anyProtocolHTTPUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	u.requests = append(u.requests, req)
	if len(u.responses) == 0 {
		return nil, fmt.Errorf("no mocked response")
	}
	resp := u.responses[0]
	u.responses = u.responses[1:]
	return resp, nil
}

func (u *anyProtocolHTTPUpstream) DoWithTLS(req *http.Request, proxyURL string, accountID int64, accountConcurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxyURL, accountID, accountConcurrency)
}

func newTestAccountTestServiceWithRateLimit(repo *accountTestStatusRepo, upstream HTTPUpstream, invalidator TokenCacheInvalidator, openAI403Cache OpenAI403CounterCache) *AccountTestService {
	cfg := &config.Config{
		Security: config.SecurityConfig{
			URLAllowlist: config.URLAllowlistConfig{Enabled: false},
		},
		RateLimit: config.RateLimitConfig{
			OverloadCooldownMinutes: 10,
		},
	}
	rateLimitSvc := NewRateLimitService(repo, nil, cfg, nil, nil)
	if invalidator != nil {
		rateLimitSvc.SetTokenCacheInvalidator(invalidator)
	}
	if openAI403Cache != nil {
		rateLimitSvc.SetOpenAI403CounterCache(openAI403Cache)
	}
	agGateway := &AntigravityGatewayService{
		accountRepo:      repo,
		tokenProvider:    &AntigravityTokenProvider{},
		rateLimitService: rateLimitSvc,
		httpUpstream:     upstream,
	}
	svc := NewAccountTestService(repo, nil, nil, agGateway, upstream, cfg, nil, nil)
	svc.SetRateLimitService(rateLimitSvc)
	return svc
}

func TestAccountTestService_RunTestBackgroundDetailed_UpdatesAccountStatusOnErrors(t *testing.T) {
	t.Run("claude oauth 401 marks error and invalidates token cache", func(t *testing.T) {
		account := &Account{
			ID:          101,
			Platform:    PlatformAnthropic,
			Type:        AccountTypeOAuth,
			Status:      StatusActive,
			Schedulable: true,
			Concurrency: 1,
			Credentials: map[string]any{"access_token": "tok-1", "refresh_token": "ref-1"},
		}
		repo := &accountTestStatusRepo{
			mockAccountRepoForGemini: mockAccountRepoForGemini{accountsByID: map[int64]*Account{account.ID: account}},
		}
		invalidator := &tokenCacheInvalidatorRecorder{}
		upstream := &anyProtocolHTTPUpstream{
			responses: []*http.Response{newJSONResponse(http.StatusUnauthorized, `{"error":{"message":"invalid bearer token"}}`)},
		}
		svc := newTestAccountTestServiceWithRateLimit(repo, upstream, invalidator, nil)

		res, err := svc.RunTestBackgroundDetailed(context.Background(), account.ID, "claude-sonnet-4-5")
		require.NoError(t, err)
		require.Equal(t, "failed", res.Status)
		require.Equal(t, 1, repo.setErrorCalls)
		require.Equal(t, account.ID, repo.setErrorID)
		require.Contains(t, repo.setErrorMsg, "Authentication failed (401)")
		require.Len(t, invalidator.accounts, 1)
		require.Equal(t, account.ID, invalidator.accounts[0].ID)
	})

	t.Run("claude apikey 403 marks error", func(t *testing.T) {
		account := &Account{
			ID:          102,
			Platform:    PlatformAnthropic,
			Type:        AccountTypeAPIKey,
			Status:      StatusActive,
			Schedulable: true,
			Concurrency: 1,
			Credentials: map[string]any{"api_key": "sk-ant-1"},
		}
		repo := &accountTestStatusRepo{
			mockAccountRepoForGemini: mockAccountRepoForGemini{accountsByID: map[int64]*Account{account.ID: account}},
		}
		upstream := &anyProtocolHTTPUpstream{
			responses: []*http.Response{newJSONResponse(http.StatusForbidden, `{"error":{"message":"account banned"}}`)},
		}
		svc := newTestAccountTestServiceWithRateLimit(repo, upstream, nil, nil)

		res, err := svc.RunTestBackgroundDetailed(context.Background(), account.ID, "claude-sonnet-4-5")
		require.NoError(t, err)
		require.Equal(t, "failed", res.Status)
		require.Equal(t, 1, repo.setErrorCalls)
		require.Equal(t, account.ID, repo.setErrorID)
		require.Contains(t, repo.setErrorMsg, "Access forbidden (403)")
	})

	t.Run("claude oauth 429 window exhausted marks rate limited", func(t *testing.T) {
		account := &Account{
			ID:          103,
			Platform:    PlatformAnthropic,
			Type:        AccountTypeOAuth,
			Status:      StatusActive,
			Schedulable: true,
			Concurrency: 1,
			Credentials: map[string]any{"access_token": "tok-1"},
		}
		repo := &accountTestStatusRepo{
			mockAccountRepoForGemini: mockAccountRepoForGemini{accountsByID: map[int64]*Account{account.ID: account}},
		}
		resp := newJSONResponse(http.StatusTooManyRequests, `{"error":{"message":"rate limited"}}`)
		resetTs := strconv.FormatInt(time.Now().Add(2*time.Hour).Unix(), 10)
		resp.Header.Set("anthropic-ratelimit-unified-5h-status", "rejected")
		resp.Header.Set("anthropic-ratelimit-unified-5h-reset", resetTs)
		upstream := &anyProtocolHTTPUpstream{responses: []*http.Response{resp}}
		svc := newTestAccountTestServiceWithRateLimit(repo, upstream, nil, nil)

		res, err := svc.RunTestBackgroundDetailed(context.Background(), account.ID, "claude-sonnet-4-5")
		require.NoError(t, err)
		require.Equal(t, "failed", res.Status)
		require.Equal(t, 1, repo.rateLimitedCalls)
		require.Equal(t, account.ID, repo.rateLimitedID)
		require.NotNil(t, repo.rateLimitedAt)
		require.Zero(t, repo.setErrorCalls)
	})

	t.Run("claude apikey 529 marks overloaded", func(t *testing.T) {
		account := &Account{
			ID:          104,
			Platform:    PlatformAnthropic,
			Type:        AccountTypeAPIKey,
			Status:      StatusActive,
			Schedulable: true,
			Concurrency: 1,
			Credentials: map[string]any{"api_key": "sk-ant-1"},
		}
		repo := &accountTestStatusRepo{
			mockAccountRepoForGemini: mockAccountRepoForGemini{accountsByID: map[int64]*Account{account.ID: account}},
		}
		upstream := &anyProtocolHTTPUpstream{
			responses: []*http.Response{newJSONResponse(529, `{"error":{"message":"overloaded"}}`)},
		}
		svc := newTestAccountTestServiceWithRateLimit(repo, upstream, nil, nil)

		res, err := svc.RunTestBackgroundDetailed(context.Background(), account.ID, "claude-sonnet-4-5")
		require.NoError(t, err)
		require.Equal(t, "failed", res.Status)
		require.Equal(t, 1, repo.overloadedCalls)
		require.Equal(t, account.ID, repo.overloadedID)
		require.NotNil(t, repo.overloadedUntil)
	})

	t.Run("gemini apikey 401 403 and 429 update status", func(t *testing.T) {
		for _, tc := range []struct {
			name            string
			statusCode      int
			wantSetError    int
			wantRateLimited int
		}{
			{name: "401", statusCode: http.StatusUnauthorized, wantSetError: 1},
			{name: "403", statusCode: http.StatusForbidden, wantSetError: 1},
			{name: "429", statusCode: http.StatusTooManyRequests, wantRateLimited: 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				account := &Account{
					ID:          201,
					Platform:    PlatformGemini,
					Type:        AccountTypeAPIKey,
					Status:      StatusActive,
					Schedulable: true,
					Concurrency: 1,
					Credentials: map[string]any{"api_key": "gem-key"},
				}
				repo := &accountTestStatusRepo{
					mockAccountRepoForGemini: mockAccountRepoForGemini{accountsByID: map[int64]*Account{account.ID: account}},
				}
				upstream := &anyProtocolHTTPUpstream{
					responses: []*http.Response{newJSONResponse(tc.statusCode, `{"error":{"message":"upstream error"}}`)},
				}
				svc := newTestAccountTestServiceWithRateLimit(repo, upstream, nil, nil)

				res, err := svc.RunTestBackgroundDetailed(context.Background(), account.ID, "gemini-2.5-flash")
				require.NoError(t, err)
				require.Equal(t, "failed", res.Status)
				require.Equal(t, tc.wantSetError, repo.setErrorCalls)
				require.Equal(t, tc.wantRateLimited, repo.rateLimitedCalls)
			})
		}
	})

	t.Run("openai oauth 403 uses temp unschedulable then permanent error at threshold", func(t *testing.T) {
		account := &Account{
			ID:          301,
			Platform:    PlatformOpenAI,
			Type:        AccountTypeOAuth,
			Status:      StatusActive,
			Schedulable: true,
			Concurrency: 1,
			Credentials: map[string]any{"access_token": "oa-tok"},
		}
		repo := &accountTestStatusRepo{
			mockAccountRepoForGemini: mockAccountRepoForGemini{accountsByID: map[int64]*Account{account.ID: account}},
		}
		counter := &openAI403CounterCacheStub{counts: []int64{1, 3}}
		upstream := &anyProtocolHTTPUpstream{
			responses: []*http.Response{
				newJSONResponse(http.StatusForbidden, `{"error":{"message":"edge forbidden"}}`),
				newJSONResponse(http.StatusForbidden, `{"error":{"message":"account forbidden"}}`),
			},
		}
		svc := newTestAccountTestServiceWithRateLimit(repo, upstream, nil, counter)

		res1, err := svc.RunTestBackgroundDetailed(context.Background(), account.ID, "gpt-5.4")
		require.NoError(t, err)
		require.Equal(t, "failed", res1.Status)
		require.Equal(t, 1, repo.tempUnschedCalls)
		require.Equal(t, 0, repo.setErrorCalls)

		res2, err := svc.RunTestBackgroundDetailed(context.Background(), account.ID, "gpt-5.4")
		require.NoError(t, err)
		require.Equal(t, "failed", res2.Status)
		require.Equal(t, 1, repo.setErrorCalls)
		require.Contains(t, repo.setErrorMsg, "consecutive_403=3/3")
	})

	t.Run("openai apikey 429 without reset headers uses fallback rate limit", func(t *testing.T) {
		account := &Account{
			ID:          302,
			Platform:    PlatformOpenAI,
			Type:        AccountTypeAPIKey,
			Status:      StatusActive,
			Schedulable: true,
			Concurrency: 1,
			Credentials: map[string]any{"api_key": "sk-oa-1"},
		}
		repo := &accountTestStatusRepo{
			mockAccountRepoForGemini: mockAccountRepoForGemini{accountsByID: map[int64]*Account{account.ID: account}},
		}
		upstream := &anyProtocolHTTPUpstream{
			responses: []*http.Response{newJSONResponse(http.StatusTooManyRequests, `{"error":{"message":"rate limit reached"}}`)},
		}
		svc := newTestAccountTestServiceWithRateLimit(repo, upstream, nil, nil)

		res, err := svc.RunTestBackgroundDetailed(context.Background(), account.ID, "gpt-5.4")
		require.NoError(t, err)
		require.Equal(t, "failed", res.Status)
		require.Equal(t, 1, repo.rateLimitedCalls)
		require.NotNil(t, repo.rateLimitedAt)
		require.Zero(t, repo.setErrorCalls)
	})

	t.Run("antigravity 401 and 403 mark error", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			statusCode int
			wantSubstr string
		}{
			{name: "401", statusCode: http.StatusUnauthorized, wantSubstr: "Authentication failed (401)"},
			{name: "403", statusCode: http.StatusForbidden, wantSubstr: "Access forbidden (403)"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				account := &Account{
					ID:          401,
					Platform:    PlatformAntigravity,
					Type:        AccountTypeUpstream,
					Status:      StatusActive,
					Schedulable: true,
					Concurrency: 1,
					Credentials: map[string]any{"api_key": "ag-key", "project_id": "proj-1"},
				}
				repo := &accountTestStatusRepo{
					mockAccountRepoForGemini: mockAccountRepoForGemini{accountsByID: map[int64]*Account{account.ID: account}},
				}
				upstream := &anyProtocolHTTPUpstream{
					responses: []*http.Response{newJSONResponse(tc.statusCode, `{"error":{"message":"blocked"}}`)},
				}
				svc := newTestAccountTestServiceWithRateLimit(repo, upstream, nil, nil)

				res, err := svc.RunTestBackgroundDetailed(context.Background(), account.ID, "claude-sonnet-4-5")
				require.NoError(t, err)
				require.Equal(t, "failed", res.Status)
				require.Equal(t, 1, repo.setErrorCalls)
				require.Equal(t, account.ID, repo.setErrorID)
				require.Contains(t, repo.setErrorMsg, tc.wantSubstr)
			})
		}
	})
}
