package admin

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

type refreshRecoveryAdminServiceStub struct {
	*stubAdminService
	account                *service.Account
	setSchedulableCalls    int
	lastSetSchedulableFlag bool
	clearErrorCalls        int
}

func (s *refreshRecoveryAdminServiceStub) SetAccountSchedulable(ctx context.Context, id int64, schedulable bool) (*service.Account, error) {
	s.setSchedulableCalls++
	s.lastSetSchedulableFlag = schedulable
	s.account.Schedulable = schedulable
	cp := *s.account
	return &cp, nil
}

func (s *refreshRecoveryAdminServiceStub) ClearAccountError(ctx context.Context, id int64) (*service.Account, error) {
	s.clearErrorCalls++
	s.account.Status = service.StatusActive
	s.account.ErrorMessage = ""
	s.account.TempUnschedulableUntil = nil
	s.account.TempUnschedulableReason = ""
	cp := *s.account
	return &cp, nil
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
