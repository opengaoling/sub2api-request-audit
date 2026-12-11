package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type refreshRecoveryAdminServiceStub struct {
	*stubAdminService
	mu                     sync.Mutex
	account                *service.Account
	accountsByID           map[int64]*service.Account
	setSchedulableCalls    int
	lastSetSchedulableFlag bool
	clearErrorCalls        int
	setErrorCalls          int
	lastSetErrorMsg        string
	setErrorCtxErr         error
}

func (s *refreshRecoveryAdminServiceStub) targetAccountLocked(id int64) *service.Account {
	if s.accountsByID != nil {
		if acc, ok := s.accountsByID[id]; ok {
			return acc
		}
	}
	if s.account != nil && s.account.ID == id {
		return s.account
	}
	return s.account
}

func (s *refreshRecoveryAdminServiceStub) GetAccount(ctx context.Context, id int64) (*service.Account, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if acc := s.targetAccountLocked(id); acc != nil {
		cp := *acc
		return &cp, nil
	}
	return nil, errors.New("account not found")
}

func (s *refreshRecoveryAdminServiceStub) GetAccountsByIDs(ctx context.Context, ids []int64) ([]*service.Account, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*service.Account, 0, len(ids))
	for _, id := range ids {
		if acc := s.targetAccountLocked(id); acc != nil {
			cp := *acc
			out = append(out, &cp)
		}
	}
	return out, nil
}

func (s *refreshRecoveryAdminServiceStub) SetAccountSchedulable(ctx context.Context, id int64, schedulable bool) (*service.Account, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setSchedulableCalls++
	s.lastSetSchedulableFlag = schedulable
	acc := s.targetAccountLocked(id)
	acc.Schedulable = schedulable
	cp := *acc
	return &cp, nil
}

func (s *refreshRecoveryAdminServiceStub) ClearAccountError(ctx context.Context, id int64) (*service.Account, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clearErrorCalls++
	acc := s.targetAccountLocked(id)
	acc.Status = service.StatusActive
	acc.ErrorMessage = ""
	acc.TempUnschedulableUntil = nil
	acc.TempUnschedulableReason = ""
	cp := *acc
	return &cp, nil
}

func (s *refreshRecoveryAdminServiceStub) SetAccountError(ctx context.Context, id int64, errorMsg string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setErrorCalls++
	s.lastSetErrorMsg = errorMsg
	s.setErrorCtxErr = ctx.Err()
	if acc := s.targetAccountLocked(id); acc != nil {
		acc.Status = service.StatusError
		acc.ErrorMessage = errorMsg
		acc.Schedulable = false
	}
	return nil
}

type tokenCacheInvalidatorRecorderStub struct {
	mu             sync.Mutex
	invalidatedIDs []int64
}

func (s *tokenCacheInvalidatorRecorderStub) InvalidateToken(ctx context.Context, account *service.Account) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if account != nil {
		s.invalidatedIDs = append(s.invalidatedIDs, account.ID)
	}
	return nil
}

type failingOpenAIClientStub struct {
	err error
}

func (s *failingOpenAIClientStub) ExchangeCode(ctx context.Context, code, codeVerifier, redirectURI, proxyURL, clientID string) (*openai.TokenResponse, error) {
	return nil, s.err
}

func (s *failingOpenAIClientStub) RefreshToken(ctx context.Context, refreshToken, proxyURL string) (*openai.TokenResponse, error) {
	return nil, s.err
}

func (s *failingOpenAIClientStub) RefreshTokenWithClientID(ctx context.Context, refreshToken, proxyURL string, clientID string) (*openai.TokenResponse, error) {
	return nil, s.err
}

func TestRecoverAccountAfterTokenRefresh_RestoresErrorAndUnschedulable(t *testing.T) {
	svc := &refreshRecoveryAdminServiceStub{
		stubAdminService: newStubAdminService(),
		account: &service.Account{
			ID:           10,
			Platform:     service.PlatformOpenAI,
			Type:         service.AccountTypeOAuth,
			Status:       service.StatusError,
			ErrorMessage: "token expired",
			Schedulable:  false,
		},
	}

	got := recoverAccountAfterTokenRefresh(context.Background(), svc, svc.account)
	require.NotNil(t, got)
	require.Equal(t, 1, svc.setSchedulableCalls)
	require.True(t, svc.lastSetSchedulableFlag)
	require.Equal(t, 1, svc.clearErrorCalls)
	require.Equal(t, service.StatusActive, got.Status)
	require.Empty(t, got.ErrorMessage)
	require.True(t, got.Schedulable)
}

func TestRecoverAccountAfterTokenRefresh_RestoresSchedulableOnlyWhenActive(t *testing.T) {
	svc := &refreshRecoveryAdminServiceStub{
		stubAdminService: newStubAdminService(),
		account: &service.Account{
			ID:          11,
			Platform:    service.PlatformOpenAI,
			Type:        service.AccountTypeOAuth,
			Status:      service.StatusActive,
			Schedulable: false,
		},
	}

	got := recoverAccountAfterTokenRefresh(context.Background(), svc, svc.account)
	require.NotNil(t, got)
	require.Equal(t, 1, svc.setSchedulableCalls)
	require.Equal(t, 0, svc.clearErrorCalls)
	require.True(t, got.Schedulable)
}

func TestRecoverAccountAfterTokenRefresh_ClearsTempUnschedulable(t *testing.T) {
	until := time.Now().Add(10 * time.Minute)
	svc := &refreshRecoveryAdminServiceStub{
		stubAdminService: newStubAdminService(),
		account: &service.Account{
			ID:                     12,
			Platform:               service.PlatformAnthropic,
			Type:                   service.AccountTypeOAuth,
			Status:                 service.StatusActive,
			Schedulable:            true,
			TempUnschedulableUntil: &until,
		},
	}

	got := recoverAccountAfterTokenRefresh(context.Background(), svc, svc.account)
	require.NotNil(t, got)
	require.Equal(t, 0, svc.setSchedulableCalls)
	require.Equal(t, 1, svc.clearErrorCalls)
	require.Nil(t, got.TempUnschedulableUntil)
}

func TestRecoverAccountAfterTokenRefresh_PreservesManuallyDisabledAccount(t *testing.T) {
	svc := &refreshRecoveryAdminServiceStub{
		stubAdminService: newStubAdminService(),
		account: &service.Account{
			ID:          13,
			Platform:    service.PlatformOpenAI,
			Type:        service.AccountTypeOAuth,
			Status:      service.StatusDisabled,
			Schedulable: false,
		},
	}

	got := recoverAccountAfterTokenRefresh(context.Background(), svc, svc.account)
	require.NotNil(t, got)
	require.Equal(t, 0, svc.setSchedulableCalls)
	require.Equal(t, 0, svc.clearErrorCalls)
	require.Equal(t, service.StatusDisabled, got.Status)
	require.False(t, got.Schedulable)
}

func TestIsUnauthorizedRefreshError(t *testing.T) {
	require.False(t, isUnauthorizedRefreshError(nil))
	require.True(t, isUnauthorizedRefreshError(infraerrors.New(http.StatusUnauthorized, "UNAUTHORIZED", "unauthorized")))
	require.True(t, isUnauthorizedRefreshError(infraerrors.Newf(http.StatusBadGateway, "OPENAI_OAUTH_TOKEN_REFRESH_FAILED", "token refresh failed: status 401, body: {\"error\":{\"code\":\"token_expired\"}}")))
	require.True(t, isUnauthorizedRefreshError(errors.New("failed to refresh credentials: token refresh failed after retries: token refresh failed: status 401, body: invalid_grant")))
	require.True(t, isUnauthorizedRefreshError(errors.New("token 刷新失败 (HTTP 401): unauthorized")))

	require.False(t, isUnauthorizedRefreshError(infraerrors.Newf(http.StatusBadGateway, "OPENAI_OAUTH_TOKEN_REFRESH_FAILED", "token refresh failed: status 400, body: {\"message\":\"status 401\"}")))
	require.False(t, isUnauthorizedRefreshError(errors.New("token 刷新失败 (HTTP 500): {\"message\":\"status 401\"}")))
	require.False(t, isUnauthorizedRefreshError(errors.New("token refresh failed: status 502, body: bad gateway")))
	require.False(t, isUnauthorizedRefreshError(errors.New("token refresh failed: status 4010, body: invalid")))
	require.False(t, isUnauthorizedRefreshError(errors.New("request failed: context deadline exceeded")))
}

func TestMarkAccountErrorAfterTokenRefresh_MarksErrorOnlyOn401AndInvalidatesCache(t *testing.T) {
	svc := &refreshRecoveryAdminServiceStub{
		stubAdminService: newStubAdminService(),
		account: &service.Account{
			ID:          20,
			Platform:    service.PlatformOpenAI,
			Type:        service.AccountTypeOAuth,
			Status:      service.StatusActive,
			Schedulable: true,
		},
	}
	invalidator := &tokenCacheInvalidatorRecorderStub{}

	err401 := infraerrors.Newf(http.StatusBadGateway, "OPENAI_OAUTH_TOKEN_REFRESH_FAILED", `token refresh failed: status 401, body: {"error":"token_expired"}`)
	markAccountErrorAfterTokenRefresh(context.Background(), svc, invalidator, svc.account, err401)
	require.Equal(t, 1, svc.setErrorCalls)
	require.Contains(t, svc.lastSetErrorMsg, "status 401")
	require.Equal(t, service.StatusError, svc.account.Status)
	require.False(t, svc.account.Schedulable)
	require.Equal(t, []int64{20}, invalidator.invalidatedIDs)
}

func TestMarkAccountErrorAfterTokenRefresh_IgnoresNon401Errors(t *testing.T) {
	svc := &refreshRecoveryAdminServiceStub{
		stubAdminService: newStubAdminService(),
		account: &service.Account{
			ID:          23,
			Platform:    service.PlatformOpenAI,
			Type:        service.AccountTypeOAuth,
			Status:      service.StatusActive,
			Schedulable: true,
		},
	}
	invalidator := &tokenCacheInvalidatorRecorderStub{}

	markAccountErrorAfterTokenRefresh(context.Background(), svc, invalidator, svc.account, errors.New("token refresh failed: status 502, body: bad gateway"))
	markAccountErrorAfterTokenRefresh(context.Background(), svc, invalidator, svc.account, errors.New("request failed: context deadline exceeded"))
	markAccountErrorAfterTokenRefresh(context.Background(), svc, invalidator, svc.account, infraerrors.New(http.StatusBadRequest, "OPENAI_OAUTH_NO_REFRESH_TOKEN", "no refresh token available"))
	require.Equal(t, 0, svc.setErrorCalls)
	require.Equal(t, 0, svc.setSchedulableCalls)
	require.Equal(t, service.StatusActive, svc.account.Status)
	require.True(t, svc.account.Schedulable)
	require.Empty(t, invalidator.invalidatedIDs)
}

func TestMarkAccountErrorAfterTokenRefresh_PreservesManuallyDisabledAccount(t *testing.T) {
	svc := &refreshRecoveryAdminServiceStub{
		stubAdminService: newStubAdminService(),
		account: &service.Account{
			ID:          21,
			Platform:    service.PlatformOpenAI,
			Type:        service.AccountTypeOAuth,
			Status:      service.StatusDisabled,
			Schedulable: true,
		},
	}
	invalidator := &tokenCacheInvalidatorRecorderStub{}

	markAccountErrorAfterTokenRefresh(context.Background(), svc, invalidator, svc.account, errors.New("token refresh failed: status 401, body: unauthorized"))
	require.Equal(t, 0, svc.setErrorCalls)
	require.Equal(t, 1, svc.setSchedulableCalls)
	require.False(t, svc.lastSetSchedulableFlag)
	require.Equal(t, service.StatusDisabled, svc.account.Status)
	require.False(t, svc.account.Schedulable)
	require.Empty(t, invalidator.invalidatedIDs)
}

func TestMarkAccountErrorAfterTokenRefresh_IgnoresCanceledAndPersists401OnDeadlineExceeded(t *testing.T) {
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	svc := &refreshRecoveryAdminServiceStub{
		stubAdminService: newStubAdminService(),
		account: &service.Account{
			ID:          22,
			Platform:    service.PlatformOpenAI,
			Type:        service.AccountTypeOAuth,
			Status:      service.StatusActive,
			Schedulable: true,
		},
	}

	markAccountErrorAfterTokenRefresh(canceledCtx, svc, nil, svc.account, infraerrors.New(http.StatusUnauthorized, "UNAUTHORIZED", "unauthorized"))
	require.Equal(t, 0, svc.setErrorCalls)
	require.Equal(t, service.StatusActive, svc.account.Status)
	require.True(t, svc.account.Schedulable)

	expiredCtx, expireCancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer expireCancel()
	markAccountErrorAfterTokenRefresh(expiredCtx, svc, nil, svc.account, infraerrors.New(http.StatusUnauthorized, "UNAUTHORIZED", "unauthorized"))
	require.Equal(t, 1, svc.setErrorCalls)
	require.NoError(t, svc.setErrorCtxErr)
	require.Equal(t, service.StatusError, svc.account.Status)
	require.False(t, svc.account.Schedulable)
}

func TestAccountHandler_RefreshAndBatchRefresh_MarkErrorOnlyOn401Failure(t *testing.T) {
	gin.SetMode(gin.TestMode)

	accounts := map[int64]*service.Account{
		301: {
			ID:          301,
			Name:        "openai-1",
			Platform:    service.PlatformOpenAI,
			Type:        service.AccountTypeOAuth,
			Status:      service.StatusActive,
			Schedulable: true,
			Credentials: map[string]any{"refresh_token": "rt-301"},
		},
		302: {
			ID:          302,
			Name:        "openai-2",
			Platform:    service.PlatformOpenAI,
			Type:        service.AccountTypeOAuth,
			Status:      service.StatusActive,
			Schedulable: true,
			Credentials: map[string]any{"refresh_token": "rt-302"},
		},
	}

	svc := &refreshRecoveryAdminServiceStub{
		stubAdminService: newStubAdminService(),
		accountsByID:     accounts,
	}
	invalidator := &tokenCacheInvalidatorRecorderStub{}
	clientStub := &failingOpenAIClientStub{
		err: infraerrors.Newf(http.StatusBadGateway, "OPENAI_OAUTH_TOKEN_REFRESH_FAILED", `token refresh failed: status 401, body: {"error":"invalid_grant"}`),
	}
	oauthSvc := service.NewOpenAIOAuthService(nil, clientStub)
	handler := NewAccountHandler(svc, nil, oauthSvc, nil, nil, nil, nil, nil, nil, nil, nil, nil, invalidator)

	// Single refresh 401 failure marks error and disables schedulable
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Params = gin.Params{{Key: "id", Value: "301"}}
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/admin/accounts/301/refresh", nil)
	handler.Refresh(c)

	require.NotEqual(t, http.StatusOK, rec.Code)
	require.Equal(t, service.StatusError, accounts[301].Status)
	require.False(t, accounts[301].Schedulable)
	require.Contains(t, accounts[301].ErrorMessage, "status 401")
	require.Contains(t, invalidator.invalidatedIDs, int64(301))

	// Batch refresh 401 failure marks error and disables schedulable
	accounts[301].Status = service.StatusActive
	accounts[301].Schedulable = true
	accounts[301].ErrorMessage = ""

	body := bytes.NewBufferString(`{"account_ids":[301,302]}`)
	batchRec := httptest.NewRecorder()
	batchCtx, _ := gin.CreateTestContext(batchRec)
	batchCtx.Request = httptest.NewRequest(http.MethodPost, "/api/v1/admin/accounts/batch-refresh", body)
	batchCtx.Request.Header.Set("Content-Type", "application/json")
	handler.BatchRefresh(batchCtx)

	require.Equal(t, http.StatusOK, batchRec.Code)
	var resp struct {
		Data struct {
			Success int `json:"success"`
			Failed  int `json:"failed"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(batchRec.Body.Bytes(), &resp))
	require.Equal(t, 0, resp.Data.Success)
	require.Equal(t, 2, resp.Data.Failed)
	require.Equal(t, service.StatusError, accounts[301].Status)
	require.False(t, accounts[301].Schedulable)
	require.Equal(t, service.StatusError, accounts[302].Status)
	require.False(t, accounts[302].Schedulable)

	// Non-401 error (e.g. 502) does not mark error or disable schedulable
	accounts[301].Status = service.StatusActive
	accounts[301].Schedulable = true
	accounts[301].ErrorMessage = ""
	clientStub.err = infraerrors.Newf(http.StatusBadGateway, "OPENAI_OAUTH_TOKEN_REFRESH_FAILED", "token refresh failed: status 502, body: bad gateway")

	rec502 := httptest.NewRecorder()
	c502, _ := gin.CreateTestContext(rec502)
	c502.Params = gin.Params{{Key: "id", Value: "301"}}
	c502.Request = httptest.NewRequest(http.MethodPost, "/api/v1/admin/accounts/301/refresh", nil)
	handler.Refresh(c502)

	require.NotEqual(t, http.StatusOK, rec502.Code)
	require.Equal(t, service.StatusActive, accounts[301].Status)
	require.True(t, accounts[301].Schedulable)
	require.Empty(t, accounts[301].ErrorMessage)
}
