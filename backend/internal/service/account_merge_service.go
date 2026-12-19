package service

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	openaipkg "github.com/Wei-Shaw/sub2api/internal/pkg/openai"
)

const (
	accountAutoMergeSettingKey = "account_auto_merge_last_version"
	accountAutoMergeLockTTL    = 5 * time.Minute
)

// AccountMergeRepository is the narrow persistence port used for deduplicating
// accounts with the same provider account ID inside a single DB transaction.
type AccountMergeRepository interface {
	ListAllForMerge(ctx context.Context) ([]Account, error)
	MergeDuplicateAccounts(ctx context.Context, keeperID int64, loserIDs []int64, merged *Account) error
}

// AccountMergeIdentity captures provider-scoped account identity fields used to
// determine whether two OAuth accounts represent the same upstream account.
type AccountMergeIdentity struct {
	Platform   string
	Type       string
	PrimaryKey string
	AccountID  string
	UserID     string
	OrgID      string
	Email      string
}

// AccountTokenScore ranks account token usability deterministically from local
// metadata without issuing risky upstream probe requests.
type AccountTokenScore struct {
	HasAccessToken  int
	NotAuthError    int
	HealthRank      int // 3=active+schedulable, 2=active+paused, 1=inactive, 0=error
	NotExpired      int
	HasRefreshToken int
	ExpiresAtUnix   int64
	LastUsedAtUnix  int64
	UpdatedAtUnix   int64
	ID              int64
}

// AccountMergeResult summarizes a duplicate-merge pass.
type AccountMergeResult struct {
	GroupsMerged    int
	AccountsRemoved int
	Skipped         bool
}

// AccountMergeService merges duplicate OAuth accounts sharing the same upstream
// account ID while preserving the most usable token bundle and historical data.
type AccountMergeService struct {
	mergeRepo             AccountMergeRepository
	settingRepo           SettingRepository
	leaderLocks           LeaderLockCache
	tokenCacheInvalidator TokenCacheInvalidator
	tokenProber           AccountTokenProber
}

// NewAccountMergeService constructs an AccountMergeService.
func NewAccountMergeService(
	mergeRepo AccountMergeRepository,
	settingRepo SettingRepository,
	leaderLocks LeaderLockCache,
	tokenCacheInvalidator TokenCacheInvalidator,
) *AccountMergeService {
	return &AccountMergeService{
		mergeRepo:             mergeRepo,
		settingRepo:           settingRepo,
		leaderLocks:           leaderLocks,
		tokenCacheInvalidator: tokenCacheInvalidator,
	}
}

// SetTokenProber attaches an optional live usage-API + RT-refresh prober.
func (s *AccountMergeService) SetTokenProber(prober AccountTokenProber) {
	if s == nil {
		return
	}
	s.tokenProber = prober
}

// RunOnceForVersion executes a duplicate-account merge once per image version.
// Subsequent restarts of the same version skip the pass unless the version changes.
func (s *AccountMergeService) RunOnceForVersion(ctx context.Context, version string) (*AccountMergeResult, error) {
	if s == nil || s.mergeRepo == nil {
		return &AccountMergeResult{Skipped: true}, nil
	}
	version = strings.TrimSpace(version)
	if version == "" {
		return &AccountMergeResult{Skipped: true}, nil
	}

	if s.settingRepo != nil {
		lastVersion, err := s.settingRepo.GetValue(ctx, accountAutoMergeSettingKey)
		if err != nil {
			// Treat missing setting as "never ran"; surface unexpected DB errors.
			if !strings.Contains(strings.ToLower(err.Error()), "not found") {
				return nil, fmt.Errorf("read %s setting: %w", accountAutoMergeSettingKey, err)
			}
		}
		if strings.TrimSpace(lastVersion) == version {
			slog.Debug("account_auto_merge.skipped_already_ran", "version", version)
			return &AccountMergeResult{Skipped: true}, nil
		}
	}

	if s.leaderLocks != nil {
		owner, err := generateMergeLockOwner()
		if err != nil {
			return nil, fmt.Errorf("generate lock owner: %w", err)
		}
		lockKey := "account:auto-merge:" + version
		acquired, lockErr := s.leaderLocks.TryAcquireLeaderLock(ctx, lockKey, owner, accountAutoMergeLockTTL)
		if lockErr != nil {
			return nil, fmt.Errorf("acquire auto-merge lock: %w", lockErr)
		}
		if !acquired {
			slog.Info("account_auto_merge.skipped_lock_held", "version", version)
			return &AccountMergeResult{Skipped: true}, nil
		}
		defer func() {
			releaseCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = s.leaderLocks.ReleaseLeaderLock(releaseCtx, lockKey, owner)
		}()

		// Re-check marker after acquiring lock in case another replica just finished.
		if s.settingRepo != nil {
			if lastVersion, err := s.settingRepo.GetValue(ctx, accountAutoMergeSettingKey); err == nil && strings.TrimSpace(lastVersion) == version {
				return &AccountMergeResult{Skipped: true}, nil
			}
		}
	}

	start := time.Now()
	result, err := s.MergeAllDuplicates(ctx)
	if err != nil {
		return result, err
	}

	if s.settingRepo != nil {
		if setErr := s.settingRepo.Set(ctx, accountAutoMergeSettingKey, version); setErr != nil {
			slog.Warn("account_auto_merge.persist_version_failed", "version", version, "error", setErr)
			return result, fmt.Errorf("persist %s setting: %w", accountAutoMergeSettingKey, setErr)
		}
	}

	slog.Info("account_auto_merge.completed",
		"version", version,
		"groups_merged", result.GroupsMerged,
		"accounts_removed", result.AccountsRemoved,
		"duration_ms", time.Since(start).Milliseconds(),
	)
	return result, nil
}

// MergeAllDuplicates scans all OAuth accounts and merges every non-conflicting
// duplicate group sharing the same account ID.
func (s *AccountMergeService) MergeAllDuplicates(ctx context.Context) (*AccountMergeResult, error) {
	result := &AccountMergeResult{}
	if s == nil || s.mergeRepo == nil {
		return result, nil
	}

	accounts, err := s.mergeRepo.ListAllForMerge(ctx)
	if err != nil {
		return result, fmt.Errorf("list accounts for merge: %w", err)
	}

	groups := GroupDuplicateAccounts(accounts)
	now := time.Now()
	for _, group := range groups {
		keeper, loserIDs, merged := BuildMergedAccountWithProbe(ctx, s.tokenProber, group, now)
		if keeper == nil || len(loserIDs) == 0 || merged == nil {
			continue
		}
		if err := s.mergeRepo.MergeDuplicateAccounts(ctx, keeper.ID, loserIDs, merged); err != nil {
			return result, fmt.Errorf("merge duplicate group keeper=%d losers=%v: %w", keeper.ID, loserIDs, err)
		}
		if s.tokenCacheInvalidator != nil {
			for i := range group {
				_ = s.tokenCacheInvalidator.InvalidateToken(ctx, &group[i])
			}
		}
		result.GroupsMerged++
		result.AccountsRemoved += len(loserIDs)
		slog.Info("account_auto_merge.group_merged",
			"platform", merged.Platform,
			"keeper_id", keeper.ID,
			"loser_ids", loserIDs,
			"status", merged.Status,
			"schedulable", merged.Schedulable,
		)
	}
	return result, nil
}

// ExtractAccountMergeIdentity extracts the provider-scoped account ID and
// conflict-guard metadata for an account.
func ExtractAccountMergeIdentity(acc *Account) AccountMergeIdentity {
	if acc == nil {
		return AccountMergeIdentity{}
	}
	platform := strings.ToLower(strings.TrimSpace(acc.Platform))
	accType := strings.ToLower(strings.TrimSpace(acc.Type))
	id := AccountMergeIdentity{
		Platform: platform,
		Type:     accType,
	}
	if accType != AccountTypeOAuth {
		return id
	}

	switch platform {
	case PlatformOpenAI:
		accountID := strings.TrimSpace(acc.GetCredential("chatgpt_account_id"))
		userID := strings.TrimSpace(acc.GetCredential("chatgpt_user_id"))
		email := strings.ToLower(strings.TrimSpace(acc.GetCredential("email")))
		if (accountID == "" || userID == "" || email == "") && acc.GetCredential("id_token") != "" {
			if claims, err := openaipkg.ParseIDToken(acc.GetCredential("id_token")); err == nil && claims != nil {
				if accountID == "" {
					accountID = strings.TrimSpace(claims.OpenAIAuth.ChatGPTAccountID)
				}
				if userID == "" {
					userID = strings.TrimSpace(claims.OpenAIAuth.ChatGPTUserID)
				}
				if userID == "" {
					userID = strings.TrimSpace(claims.Sub)
				}
				if email == "" {
					email = strings.ToLower(strings.TrimSpace(claims.Email))
				}
			}
		}
		id.AccountID = accountID
		id.UserID = userID
		id.Email = email
		if accountID != "" {
			id.PrimaryKey = "openai:oauth:account:" + strings.ToLower(accountID)
		}
	case PlatformAnthropic:
		accountID := strings.TrimSpace(acc.GetCredential("account_uuid"))
		orgID := strings.TrimSpace(acc.GetCredential("org_uuid"))
		email := strings.ToLower(strings.TrimSpace(acc.GetCredential("email_address")))
		if email == "" {
			email = strings.ToLower(strings.TrimSpace(acc.GetCredential("email")))
		}
		id.AccountID = accountID
		id.OrgID = orgID
		id.Email = email
		if accountID != "" {
			id.PrimaryKey = "anthropic:oauth:account:" + strings.ToLower(accountID)
		}
	}
	return id
}

// AccountMergeConflicts reports whether two identities must NOT be merged.
func AccountMergeConflicts(a, b AccountMergeIdentity) bool {
	if a.PrimaryKey == "" || b.PrimaryKey == "" {
		return true
	}
	if a.Platform != b.Platform || a.Type != b.Type || a.PrimaryKey != b.PrimaryKey {
		return true
	}
	switch a.Platform {
	case PlatformOpenAI:
		if a.UserID != "" && b.UserID != "" && a.UserID != b.UserID {
			return true
		}
		if (a.UserID == "" || b.UserID == "") && a.Email != "" && b.Email != "" && a.Email != b.Email {
			return true
		}
	case PlatformAnthropic:
		if a.OrgID != "" && b.OrgID != "" && a.OrgID != b.OrgID {
			return true
		}
	}
	return false
}

// GroupDuplicateAccounts clusters non-conflicting OAuth accounts sharing the
// same account ID. Only clusters with at least 2 accounts are returned.
func GroupDuplicateAccounts(accounts []Account) [][]Account {
	type cluster struct {
		identities []AccountMergeIdentity
		accounts   []Account
	}

	buckets := make(map[string][]*cluster)
	var keyOrder []string

	for i := range accounts {
		acc := accounts[i]
		ident := ExtractAccountMergeIdentity(&acc)
		if ident.PrimaryKey == "" {
			continue
		}
		existingClusters, ok := buckets[ident.PrimaryKey]
		if !ok {
			keyOrder = append(keyOrder, ident.PrimaryKey)
		}
		placed := false
		for _, cl := range existingClusters {
			conflict := false
			for _, member := range cl.identities {
				if AccountMergeConflicts(member, ident) {
					conflict = true
					break
				}
			}
			if !conflict {
				cl.identities = append(cl.identities, ident)
				cl.accounts = append(cl.accounts, acc)
				placed = true
				break
			}
		}
		if !placed {
			buckets[ident.PrimaryKey] = append(buckets[ident.PrimaryKey], &cluster{
				identities: []AccountMergeIdentity{ident},
				accounts:   []Account{acc},
			})
		}
	}

	var result [][]Account
	for _, key := range keyOrder {
		for _, cl := range buckets[key] {
			if len(cl.accounts) >= 2 {
				result = append(result, cl.accounts)
			}
		}
	}
	return result
}

// ScoreAccountToken computes a deterministic local usability score for an account.
func ScoreAccountToken(acc *Account, now time.Time) AccountTokenScore {
	if acc == nil {
		return AccountTokenScore{}
	}
	accessToken := strings.TrimSpace(acc.GetCredential("access_token"))
	if accessToken == "" {
		accessToken = strings.TrimSpace(acc.GetCredential("token"))
	}
	refreshToken := strings.TrimSpace(acc.GetCredential("refresh_token"))

	score := AccountTokenScore{
		ID: acc.ID,
	}
	if accessToken != "" {
		score.HasAccessToken = 1
	}
	if refreshToken != "" {
		score.HasRefreshToken = 1
	}

	score.NotAuthError = 1
	if acc.Status == StatusError && isAuthFailureMessage(acc.ErrorMessage) {
		score.NotAuthError = 0
	}

	switch {
	case acc.Status == StatusActive && acc.Schedulable:
		score.HealthRank = 3
	case acc.Status == StatusActive:
		score.HealthRank = 2
	case acc.Status == StatusError:
		score.HealthRank = 0
	default:
		score.HealthRank = 1
	}

	if exp, ok := extractAccountTokenExpiry(acc, accessToken); ok {
		score.ExpiresAtUnix = exp.Unix()
		if exp.After(now) {
			score.NotExpired = 1
		}
	}
	if acc.LastUsedAt != nil {
		score.LastUsedAtUnix = acc.LastUsedAt.Unix()
	}
	if !acc.UpdatedAt.IsZero() {
		score.UpdatedAtUnix = acc.UpdatedAt.Unix()
	}
	return score
}

// CompareAccountTokenScores returns 1 if a > b, -1 if a < b, 0 if equal.
func CompareAccountTokenScores(a, b AccountTokenScore) int {
	pairs := [][2]int64{
		{int64(a.HasAccessToken), int64(b.HasAccessToken)},
		{int64(a.NotAuthError), int64(b.NotAuthError)},
		{int64(a.HealthRank), int64(b.HealthRank)},
		{int64(a.NotExpired), int64(b.NotExpired)},
		{int64(a.HasRefreshToken), int64(b.HasRefreshToken)},
		{a.ExpiresAtUnix, b.ExpiresAtUnix},
		{a.LastUsedAtUnix, b.LastUsedAtUnix},
		{a.UpdatedAtUnix, b.UpdatedAtUnix},
		{a.ID, b.ID},
	}
	for _, p := range pairs {
		if p[0] > p[1] {
			return 1
		}
		if p[0] < p[1] {
			return -1
		}
	}
	return 0
}

// BuildMergedAccount selects keeper (lowest ID to keep historical references
// stable) and copies the highest-scoring token bundle and merged metadata onto it.
func BuildMergedAccount(group []Account, now time.Time) (keeper *Account, loserIDs []int64, merged *Account) {
	return BuildMergedAccountWithProbe(context.Background(), nil, group, now)
}

// BuildMergedAccountWithProbe ranks candidates by local score, optionally probes
// them via usage API (with RT refresh on 401), short-circuiting on the first
// confirmed usable token.
func BuildMergedAccountWithProbe(ctx context.Context, prober AccountTokenProber, group []Account, now time.Time) (keeper *Account, loserIDs []int64, merged *Account) {
	if len(group) < 2 {
		return nil, nil, nil
	}

	sorted := append([]Account(nil), group...)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].ID < sorted[j].ID
	})

	keeperCopy := sorted[0]
	keeper = &keeperCopy
	loserIDs = make([]int64, 0, len(sorted)-1)
	for i := 1; i < len(sorted); i++ {
		loserIDs = append(loserIDs, sorted[i].ID)
	}

	winner, allUnauthorized, lastAuthErr := selectWinningAccountCandidate(ctx, prober, sorted, now)
	if winner == nil {
		return nil, nil, nil
	}

	mergedCopy := *keeper
	mergedCopy.Credentials = mergeAccountCredentialsBundle(winner, sorted, now)
	mergedCopy.Extra = mergeAccountExtraBundle(winner, sorted)
	if allUnauthorized {
		mergedCopy.Status = StatusError
		mergedCopy.Schedulable = false
		if lastAuthErr != nil {
			mergedCopy.ErrorMessage = fmt.Sprintf("Token unusable after usage probe and refresh: %v", lastAuthErr)
		} else {
			mergedCopy.ErrorMessage = "Token unusable after usage probe and refresh (401)"
		}
	} else {
		mergedCopy.Status = winner.Status
		mergedCopy.Schedulable = winner.Schedulable
		mergedCopy.ErrorMessage = winner.ErrorMessage
	}
	mergedCopy.RateLimitedAt = winner.RateLimitedAt
	mergedCopy.RateLimitResetAt = winner.RateLimitResetAt
	mergedCopy.OverloadUntil = winner.OverloadUntil
	mergedCopy.TempUnschedulableUntil = winner.TempUnschedulableUntil
	mergedCopy.TempUnschedulableReason = winner.TempUnschedulableReason

	if mergedCopy.ProxyID == nil {
		for i := range sorted {
			if sorted[i].ProxyID != nil {
				id := *sorted[i].ProxyID
				mergedCopy.ProxyID = &id
				break
			}
		}
	}
	if mergedCopy.Notes == nil || strings.TrimSpace(*mergedCopy.Notes) == "" {
		for i := range sorted {
			if sorted[i].Notes != nil && strings.TrimSpace(*sorted[i].Notes) != "" {
				note := *sorted[i].Notes
				mergedCopy.Notes = &note
				break
			}
		}
	}

	groupSet := make(map[int64]struct{})
	for i := range sorted {
		for _, gid := range sorted[i].GroupIDs {
			groupSet[gid] = struct{}{}
		}
	}
	if len(groupSet) > 0 {
		mergedCopy.GroupIDs = make([]int64, 0, len(groupSet))
		for gid := range groupSet {
			mergedCopy.GroupIDs = append(mergedCopy.GroupIDs, gid)
		}
		sort.Slice(mergedCopy.GroupIDs, func(i, j int) bool {
			return mergedCopy.GroupIDs[i] < mergedCopy.GroupIDs[j]
		})
	}
	return keeper, loserIDs, &mergedCopy
}

func selectWinningAccountCandidate(ctx context.Context, prober AccountTokenProber, candidates []Account, now time.Time) (*Account, bool, error) {
	if len(candidates) == 0 {
		return nil, false, nil
	}
	order := make([]int, len(candidates))
	for i := range order {
		order[i] = i
	}
	sort.Slice(order, func(i, j int) bool {
		si := ScoreAccountToken(&candidates[order[i]], now)
		sj := ScoreAccountToken(&candidates[order[j]], now)
		return CompareAccountTokenScores(si, sj) > 0
	})

	if prober == nil {
		best := candidates[order[0]]
		return &best, false, nil
	}

	lastProxyHit := make(map[int64]time.Time, len(candidates))
	var firstInconclusive *Account
	unauthorizedCount := 0
	var lastAuthErr error

	for _, idx := range order {
		cand := candidates[idx]
		if !waitMergeProbeTurn(ctx, cand.ProxyID, lastProxyHit) {
			break
		}
		proxyKey := int64(0)
		if cand.ProxyID != nil {
			proxyKey = *cand.ProxyID
		}
		lastProxyHit[proxyKey] = time.Now()

		res := prober.ProbeOrRefresh(ctx, &cand)
		switch res.Outcome {
		case TokenProbeUsable:
			if res.Account != nil {
				cp := *res.Account
				return &cp, false, nil
			}
			cp := cand
			return &cp, false, nil
		case TokenProbeUnauthorized:
			unauthorizedCount++
			if res.Err != nil {
				lastAuthErr = res.Err
			}
		default:
			if firstInconclusive == nil {
				cp := cand
				firstInconclusive = &cp
			}
		}
	}

	if firstInconclusive != nil {
		return firstInconclusive, false, nil
	}
	best := candidates[order[0]]
	return &best, unauthorizedCount == len(candidates), lastAuthErr
}

// MergeIncomingAccount merges an incoming imported account with an existing
// account, returning the merged account and whether the incoming token replaced
// the existing token bundle.
func MergeIncomingAccount(existing, incoming *Account, now time.Time) (*Account, bool) {
	return MergeIncomingAccountWithProbe(context.Background(), nil, existing, incoming, now)
}

// MergeIncomingAccountWithProbe performs MergeIncomingAccount using an optional
// live usage-API + RT-refresh prober to pick a verified usable token.
func MergeIncomingAccountWithProbe(ctx context.Context, prober AccountTokenProber, existing, incoming *Account, now time.Time) (*Account, bool) {
	if existing == nil {
		return incoming, true
	}
	if incoming == nil {
		return existing, false
	}

	existingScore := ScoreAccountToken(existing, now)
	incomingCandidate := *incoming
	if incomingCandidate.Status == "" {
		incomingCandidate.Status = StatusActive
		incomingCandidate.Schedulable = true
	}
	incomingScore := ScoreAccountToken(&incomingCandidate, now)

	// Prefer the incoming token on tie (newer import wins when both are equally usable).
	preferIncoming := CompareAccountTokenScores(incomingScore, existingScore) >= 0

	winner := existing
	other := &incomingCandidate
	incomingWins := preferIncoming
	allUnauthorized := false
	var lastAuthErr error

	if prober != nil {
		first, second := &incomingCandidate, existing
		firstIsIncoming := true
		if !preferIncoming {
			first, second = existing, &incomingCandidate
			firstIsIncoming = false
		}
		lastProxyHit := make(map[int64]time.Time, 2)
		var chosen *Account
		chosenIsIncoming := firstIsIncoming
		var firstInconclusive *Account
		firstInconclusiveIsIncoming := firstIsIncoming
		unauthorizedCount := 0

		for _, item := range []struct {
			acc        *Account
			isIncoming bool
		}{
			{acc: first, isIncoming: firstIsIncoming},
			{acc: second, isIncoming: !firstIsIncoming},
		} {
			if !waitMergeProbeTurn(ctx, item.acc.ProxyID, lastProxyHit) {
				break
			}
			proxyKey := int64(0)
			if item.acc.ProxyID != nil {
				proxyKey = *item.acc.ProxyID
			}
			lastProxyHit[proxyKey] = time.Now()
			res := prober.ProbeOrRefresh(ctx, item.acc)
			if res.Outcome == TokenProbeUsable {
				if res.Account != nil {
					chosen = res.Account
				} else {
					chosen = item.acc
				}
				chosenIsIncoming = item.isIncoming
				if res.Refreshed {
					// Refreshed token must replace stored credentials even if it originated from existing.
					chosenIsIncoming = true
				}
				break
			}
			if res.Outcome == TokenProbeUnauthorized {
				unauthorizedCount++
				if res.Err != nil {
					lastAuthErr = res.Err
				}
			} else if firstInconclusive == nil {
				firstInconclusive = item.acc
				firstInconclusiveIsIncoming = item.isIncoming
			}
		}

		if chosen != nil {
			winner = chosen
			incomingWins = chosenIsIncoming
			if chosenIsIncoming {
				other = existing
			} else {
				other = &incomingCandidate
			}
		} else if firstInconclusive != nil {
			winner = firstInconclusive
			incomingWins = firstInconclusiveIsIncoming
			if incomingWins {
				other = existing
			} else {
				other = &incomingCandidate
			}
		} else if unauthorizedCount == 2 {
			allUnauthorized = true
			winner = first
			incomingWins = firstIsIncoming
			other = second
		}
	} else if preferIncoming {
		winner = &incomingCandidate
		other = existing
	}

	merged := *existing
	merged.Credentials = mergeAccountCredentialsBundle(winner, []Account{*winner, *other}, now)
	merged.Extra = mergeAccountExtraBundle(winner, []Account{*winner, *other})

	if allUnauthorized {
		merged.Status = StatusError
		merged.Schedulable = false
		if lastAuthErr != nil {
			merged.ErrorMessage = fmt.Sprintf("Token unusable after usage probe and refresh: %v", lastAuthErr)
		} else {
			merged.ErrorMessage = "Token unusable after usage probe and refresh (401)"
		}
	} else if incomingWins {
		merged.Status = winner.Status
		if merged.Status == "" {
			merged.Status = StatusActive
		}
		merged.Schedulable = winner.Schedulable
		merged.ErrorMessage = ""
		merged.RateLimitedAt = nil
		merged.RateLimitResetAt = nil
		merged.OverloadUntil = nil
		merged.TempUnschedulableUntil = nil
		merged.TempUnschedulableReason = ""
	}
	if incoming.ProxyID != nil && merged.ProxyID == nil {
		id := *incoming.ProxyID
		merged.ProxyID = &id
	}
	if incoming.Notes != nil && strings.TrimSpace(*incoming.Notes) != "" {
		if merged.Notes == nil || strings.TrimSpace(*merged.Notes) == "" {
			note := *incoming.Notes
			merged.Notes = &note
		}
	}
	return &merged, incomingWins
}

var tokenBundleKeys = map[string]struct{}{
	"access_token":  {},
	"token":         {},
	"refresh_token": {},
	"id_token":      {},
	"expires_at":    {},
	"expires_in":    {},
	"client_id":     {},
	"token_type":    {},
	"scope":         {},
	"_token_version": {},
}

func mergeAccountCredentialsBundle(winner *Account, all []Account, now time.Time) map[string]any {
	out := make(map[string]any)
	// First fill non-token metadata from losers (without overwriting winner).
	for i := range all {
		for k, v := range all[i].Credentials {
			if _, isToken := tokenBundleKeys[k]; isToken {
				continue
			}
			if isEmptyMergeValue(v) {
				continue
			}
			if _, exists := out[k]; !exists {
				out[k] = v
			}
		}
	}
	// Overlay all winner credentials (keeping the coherent token bundle intact).
	for k, v := range winner.Credentials {
		if v == nil {
			continue
		}
		if _, isToken := tokenBundleKeys[k]; !isToken && isEmptyMergeValue(v) {
			if _, exists := out[k]; exists {
				continue
			}
		}
		out[k] = v
	}

	// Only backfill refresh_token (and matching client_id) if winner lacks one
	// and a non-auth-errored loser carries a usable refresh_token.
	if strings.TrimSpace(stringValue(out["refresh_token"])) == "" {
		var bestRefreshAccount *Account
		var bestRefreshScore AccountTokenScore
		for i := range all {
			candidate := &all[i]
			if strings.TrimSpace(candidate.GetCredential("refresh_token")) == "" {
				continue
			}
			sc := ScoreAccountToken(candidate, now)
			if sc.NotAuthError == 0 {
				continue
			}
			if bestRefreshAccount == nil || CompareAccountTokenScores(sc, bestRefreshScore) > 0 {
				bestRefreshAccount = candidate
				bestRefreshScore = sc
			}
		}
		if bestRefreshAccount != nil {
			out["refresh_token"] = bestRefreshAccount.Credentials["refresh_token"]
			if strings.TrimSpace(stringValue(out["client_id"])) == "" {
				if cid := bestRefreshAccount.GetCredential("client_id"); cid != "" {
					out["client_id"] = cid
				}
			}
		}
	}
	return out
}

func mergeAccountExtraBundle(winner *Account, all []Account) map[string]any {
	out := make(map[string]any)
	for i := range all {
		for k, v := range all[i].Extra {
			if v == nil {
				continue
			}
			if _, exists := out[k]; !exists {
				out[k] = v
			}
		}
	}
	for k, v := range winner.Extra {
		if v == nil {
			continue
		}
		out[k] = v
	}
	return out
}

func extractAccountTokenExpiry(acc *Account, accessToken string) (time.Time, bool) {
	if acc != nil {
		if raw, ok := acc.Credentials["expires_at"]; ok && raw != nil {
			if t, ok := parseMergeTimeValue(raw); ok {
				return t, true
			}
		}
	}
	if t, ok := parseJWTExpiry(accessToken); ok {
		return t, true
	}
	if acc != nil {
		if t, ok := parseJWTExpiry(acc.GetCredential("id_token")); ok {
			return t, true
		}
	}
	return time.Time{}, false
}

func parseMergeTimeValue(raw any) (time.Time, bool) {
	switch v := raw.(type) {
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return time.Time{}, false
		}
		if t, err := parseTime(s); err == nil {
			return t, true
		}
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return unixAuto(n), true
		}
	case float64:
		if v > 0 {
			return unixAuto(int64(v)), true
		}
	case int64:
		if v > 0 {
			return unixAuto(v), true
		}
	case int:
		if v > 0 {
			return unixAuto(int64(v)), true
		}
	case json.Number:
		if n, err := v.Int64(); err == nil && n > 0 {
			return unixAuto(n), true
		}
	}
	return time.Time{}, false
}

func unixAuto(n int64) time.Time {
	if n > 1e12 {
		return time.UnixMilli(n).UTC()
	}
	return time.Unix(n, 0).UTC()
}

func parseJWTExpiry(token string) (time.Time, bool) {
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) != 3 {
		return time.Time{}, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}, false
	}
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil || claims.Exp <= 0 {
		return time.Time{}, false
	}
	return time.Unix(claims.Exp, 0).UTC(), true
}

func isAuthFailureMessage(msg string) bool {
	if strings.TrimSpace(msg) == "" {
		return false
	}
	lower := strings.ToLower(msg)
	for _, needle := range []string{
		"401",
		"unauthorized",
		"invalid_grant",
		"invalid_refresh_token",
		"token_expired",
		"refresh_token_reused",
		"refresh_token_invalidated",
		"app_session_terminated",
		"token has expired",
		"token revoked",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func isEmptyMergeValue(v any) bool {
	if v == nil {
		return true
	}
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s) == ""
	}
	return false
}

func stringValue(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func generateMergeLockOwner() (string, error) {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}
