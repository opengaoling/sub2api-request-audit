package service

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

const (
	accountMergeProbeTimeout  = 15 * time.Second
	accountMergeProbeCooldown = time.Second
)

// TokenProbeOutcome classifies the result of testing an OAuth token bundle
// against the provider's usage endpoint (with optional RT refresh fallback).
type TokenProbeOutcome int

const (
	TokenProbeInconclusive TokenProbeOutcome = iota
	TokenProbeUsable
	TokenProbeUnauthorized
)

// AccountTokenProbeResult holds the outcome and optionally refreshed account copy.
type AccountTokenProbeResult struct {
	Outcome   TokenProbeOutcome
	Account   *Account
	Refreshed bool
	Err       error
}

// AccountTokenProber verifies whether an account's access token is usable via
// the provider usage API, and attempts refresh_token renewal when AT returns 401.
type AccountTokenProber interface {
	ProbeOrRefresh(ctx context.Context, account *Account) AccountTokenProbeResult
}

// DefaultAccountTokenProber performs live usage probes and RT refreshes for
// OpenAI and Anthropic OAuth accounts using strict fail-closed proxy resolution.
type DefaultAccountTokenProber struct {
	proxyRepo            ProxyRepository
	privacyClientFactory PrivacyClientFactory
	openaiOAuthService   *OpenAIOAuthService
	claudeOAuthService   *OAuthService
	claudeUsageFetcher   ClaudeUsageFetcher
	identityCache        IdentityCache
	tlsFPProfileService  *TLSFingerprintProfileService
}

// NewDefaultAccountTokenProber builds the default prober from existing services.
func NewDefaultAccountTokenProber(
	proxyRepo ProxyRepository,
	privacyClientFactory PrivacyClientFactory,
	openaiOAuthService *OpenAIOAuthService,
	claudeOAuthService *OAuthService,
	claudeUsageFetcher ClaudeUsageFetcher,
	identityCache IdentityCache,
	tlsFPProfileService *TLSFingerprintProfileService,
) *DefaultAccountTokenProber {
	return &DefaultAccountTokenProber{
		proxyRepo:            proxyRepo,
		privacyClientFactory: privacyClientFactory,
		openaiOAuthService:   openaiOAuthService,
		claudeOAuthService:   claudeOAuthService,
		claudeUsageFetcher:   claudeUsageFetcher,
		identityCache:        identityCache,
		tlsFPProfileService:  tlsFPProfileService,
	}
}

// ProbeOrRefresh checks AT usability against the usage API; if AT is missing or
// returns 401, it attempts to refresh AT using RT via the same proxy and re-checks.
// Non-401 failures (429/403/5xx/network/proxy lookup errors) return Inconclusive.
func (p *DefaultAccountTokenProber) ProbeOrRefresh(ctx context.Context, account *Account) AccountTokenProbeResult {
	if p == nil || account == nil || account.Type != AccountTypeOAuth {
		return AccountTokenProbeResult{Outcome: TokenProbeInconclusive, Account: account}
	}

	proxyURL, proxyErr := resolveRequiredProxyURL(ctx, account, p.proxyRepo)
	if proxyErr != nil {
		slog.Warn("account_merge_probe.proxy_unavailable", "account_id", account.ID, "platform", account.Platform, "error", proxyErr)
		return AccountTokenProbeResult{Outcome: TokenProbeInconclusive, Account: account, Err: proxyErr}
	}

	accessToken := strings.TrimSpace(account.GetCredential("access_token"))
	if accessToken == "" {
		accessToken = strings.TrimSpace(account.GetCredential("token"))
	}
	refreshToken := strings.TrimSpace(account.GetCredential("refresh_token"))

	if accessToken != "" {
		outcome, probeErr := p.probeUsageAPI(ctx, account, accessToken, proxyURL)
		if outcome == TokenProbeUsable {
			return AccountTokenProbeResult{Outcome: TokenProbeUsable, Account: account}
		}
		if outcome == TokenProbeInconclusive {
			return AccountTokenProbeResult{Outcome: TokenProbeInconclusive, Account: account, Err: probeErr}
		}
		slog.Info("account_merge_probe.access_token_unauthorized", "account_id", account.ID, "platform", account.Platform, "has_refresh_token", refreshToken != "")
		if refreshToken == "" {
			return AccountTokenProbeResult{Outcome: TokenProbeUnauthorized, Account: account, Err: probeErr}
		}
	} else if refreshToken == "" {
		return AccountTokenProbeResult{Outcome: TokenProbeUnauthorized, Account: account, Err: fmt.Errorf("missing access_token and refresh_token")}
	}

	refreshedAccount, refreshErr := p.refreshTokenViaRT(ctx, account, refreshToken, proxyURL)
	if refreshErr != nil {
		if isUnusableRefreshTokenError(refreshErr) {
			return AccountTokenProbeResult{Outcome: TokenProbeUnauthorized, Account: account, Err: refreshErr}
		}
		return AccountTokenProbeResult{Outcome: TokenProbeInconclusive, Account: account, Err: refreshErr}
	}

	newAT := strings.TrimSpace(refreshedAccount.GetCredential("access_token"))
	if newAT == "" {
		return AccountTokenProbeResult{Outcome: TokenProbeUnauthorized, Account: account, Err: fmt.Errorf("refresh returned empty access_token")}
	}
	outcome, probeErr := p.probeUsageAPI(ctx, refreshedAccount, newAT, proxyURL)
	if outcome == TokenProbeUnauthorized {
		return AccountTokenProbeResult{Outcome: TokenProbeUnauthorized, Account: account, Err: probeErr}
	}
	// A freshly minted token whose follow-up probe is 200 or transiently inconclusive is considered usable.
	return AccountTokenProbeResult{Outcome: TokenProbeUsable, Account: refreshedAccount, Refreshed: true}
}

func (p *DefaultAccountTokenProber) probeUsageAPI(ctx context.Context, account *Account, accessToken, proxyURL string) (TokenProbeOutcome, error) {
	probeCtx, cancel := context.WithTimeout(ctx, accountMergeProbeTimeout)
	defer cancel()

	switch strings.ToLower(strings.TrimSpace(account.Platform)) {
	case PlatformOpenAI:
		if p.privacyClientFactory == nil {
			return TokenProbeInconclusive, fmt.Errorf("privacy client factory unavailable")
		}
		ident := ExtractAccountMergeIdentity(account)
		accountID := strings.TrimSpace(account.GetCredential("chatgpt_account_id"))
		if accountID == "" {
			accountID = strings.TrimSpace(account.GetCredential("organization_id"))
		}
		if accountID == "" {
			accountID = ident.AccountID
		}
		if accountID == "" {
			return TokenProbeInconclusive, fmt.Errorf("missing chatgpt_account_id")
		}

		client, err := p.privacyClientFactory(proxyURL)
		if err != nil {
			return TokenProbeInconclusive, err
		}
		resp, err := client.R().
			SetContext(probeCtx).
			SetHeaders(buildCodexCommonHeaders(accessToken, accountID)).
			Get(chatGPTUsageURL)
		if err != nil {
			return TokenProbeInconclusive, err
		}
		switch resp.StatusCode {
		case 200:
			return TokenProbeUsable, nil
		case 401:
			return TokenProbeUnauthorized, fmt.Errorf("openai usage returned status 401")
		default:
			return TokenProbeInconclusive, fmt.Errorf("openai usage returned status %d", resp.StatusCode)
		}

	case PlatformAnthropic:
		if p.claudeUsageFetcher == nil {
			return TokenProbeInconclusive, fmt.Errorf("claude usage fetcher unavailable")
		}
		opts := &ClaudeUsageFetchOptions{
			AccessToken: accessToken,
			ProxyURL:    proxyURL,
			AccountID:   account.ID,
		}
		if p.tlsFPProfileService != nil {
			opts.TLSProfile = p.tlsFPProfileService.ResolveTLSProfile(account)
		}
		if p.identityCache != nil && account.ID > 0 {
			if fp, err := p.identityCache.GetFingerprint(probeCtx, account.ID); err == nil && fp != nil {
				opts.Fingerprint = fp
			}
		}
		if _, err := p.claudeUsageFetcher.FetchUsageWithOptions(probeCtx, opts); err != nil {
			if IsUnauthorizedRefreshError(err) {
				return TokenProbeUnauthorized, err
			}
			return TokenProbeInconclusive, err
		}
		return TokenProbeUsable, nil

	default:
		return TokenProbeInconclusive, fmt.Errorf("unsupported platform %q", account.Platform)
	}
}

func (p *DefaultAccountTokenProber) refreshTokenViaRT(ctx context.Context, account *Account, refreshToken, proxyURL string) (*Account, error) {
	refreshCtx, cancel := context.WithTimeout(ctx, accountMergeProbeTimeout)
	defer cancel()

	cloned := cloneAccountForMerge(account)
	switch strings.ToLower(strings.TrimSpace(account.Platform)) {
	case PlatformOpenAI:
		if p.openaiOAuthService == nil {
			return nil, fmt.Errorf("openai oauth service unavailable")
		}
		clientID := strings.TrimSpace(account.GetCredential("client_id"))
		tokenInfo, err := p.openaiOAuthService.RefreshTokenWithClientID(refreshCtx, refreshToken, proxyURL, clientID)
		if err != nil {
			return nil, err
		}
		newCreds := p.openaiOAuthService.BuildAccountCredentials(tokenInfo)
		for k, v := range newCreds {
			cloned.Credentials[k] = v
		}
		cloned.Credentials["_token_version"] = time.Now().UnixMilli()
		cloned.Status = StatusActive
		cloned.Schedulable = true
		cloned.ErrorMessage = ""
		return cloned, nil

	case PlatformAnthropic:
		if p.claudeOAuthService == nil {
			return nil, fmt.Errorf("claude oauth service unavailable")
		}
		tokenInfo, err := p.claudeOAuthService.RefreshToken(refreshCtx, refreshToken, proxyURL)
		if err != nil {
			return nil, err
		}
		cloned.Credentials["access_token"] = tokenInfo.AccessToken
		if strings.TrimSpace(tokenInfo.RefreshToken) != "" {
			cloned.Credentials["refresh_token"] = tokenInfo.RefreshToken
		}
		if tokenInfo.ExpiresAt > 0 {
			cloned.Credentials["expires_at"] = time.Unix(tokenInfo.ExpiresAt, 0).UTC().Format(time.RFC3339)
		}
		if strings.TrimSpace(tokenInfo.TokenType) != "" {
			cloned.Credentials["token_type"] = tokenInfo.TokenType
		}
		if strings.TrimSpace(tokenInfo.Scope) != "" {
			cloned.Credentials["scope"] = tokenInfo.Scope
		}
		cloned.Credentials["_token_version"] = time.Now().UnixMilli()
		cloned.Status = StatusActive
		cloned.Schedulable = true
		cloned.ErrorMessage = ""
		return cloned, nil

	default:
		return nil, fmt.Errorf("unsupported platform %q", account.Platform)
	}
}

func cloneAccountForMerge(acc *Account) *Account {
	if acc == nil {
		return nil
	}
	cp := *acc
	cp.Credentials = make(map[string]any, len(acc.Credentials))
	for k, v := range acc.Credentials {
		cp.Credentials[k] = v
	}
	if acc.Extra != nil {
		cp.Extra = make(map[string]any, len(acc.Extra))
		for k, v := range acc.Extra {
			cp.Extra[k] = v
		}
	}
	return &cp
}

func waitMergeProbeTurn(ctx context.Context, proxyID *int64, lastProxyHit map[int64]time.Time) bool {
	if accountMergeProbeCooldown <= 0 {
		return true
	}
	key := int64(0)
	if proxyID != nil {
		key = *proxyID
	}
	prev, ok := lastProxyHit[key]
	if !ok {
		return true
	}
	wait := accountMergeProbeCooldown - time.Since(prev)
	if wait <= 0 {
		return true
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func isUnusableRefreshTokenError(err error) bool {
	if err == nil {
		return false
	}
	if IsUnauthorizedRefreshError(err) || isNonRetryableRefreshError(err) {
		return true
	}
	if appErr := infraerrors.FromError(err); appErr != nil {
		switch appErr.Code {
		case 400, 401, 403:
			return true
		}
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "revoked") || strings.Contains(lower, "invalid_token")
}
