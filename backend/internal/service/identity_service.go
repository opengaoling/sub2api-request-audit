package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/claude"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// 预编译正则表达式（避免每次调用重新编译）
var (
	// 匹配 User-Agent 版本号: xxx/x.y.z
	userAgentVersionRegex = regexp.MustCompile(`/(\d+)\.(\d+)\.(\d+)`)
)

// Anthropic Claude Code 客户端最低支持版本（Anthropic 上游强制要求 >= 2.1.290）
const (
	MinAnthropicClaudeCodeMajor = 2
	MinAnthropicClaudeCodeMinor = 1
	MinAnthropicClaudeCodePatch = 290
)

func isAnthropicClaudeCodeVersionAtLeast(ua string, minMajor, minMinor, minPatch int) bool {
	major, minor, patch, ok := parseUserAgentVersion(ua)
	if !ok {
		return false
	}
	if major > minMajor {
		return true
	}
	if major < minMajor {
		return false
	}
	if minor > minMinor {
		return true
	}
	if minor < minMinor {
		return false
	}
	return patch >= minPatch
}

// 默认指纹值（当客户端未提供时使用）
var defaultFingerprint = Fingerprint{
	UserAgent:               "claude-cli/" + claude.CLICurrentVersion + " (external, cli)",
	StainlessLang:           "js",
	StainlessPackageVersion: "0.94.0",
	StainlessOS:             "Linux",
	StainlessArch:           "arm64",
	StainlessRuntime:        "node",
	StainlessRuntimeVersion: "v24.3.0",
}

// Fingerprint represents account fingerprint data
type Fingerprint struct {
	ClientID                string
	UserAgent               string
	Originator              string
	OpenAIBeta              string
	ClientVersion           string
	Accept                  string
	AcceptLanguage          string
	StainlessLang           string
	StainlessPackageVersion string
	StainlessOS             string
	StainlessArch           string
	StainlessRuntime        string
	StainlessRuntimeVersion string
	UpdatedAt               int64 `json:",omitempty"` // Unix timestamp，用于判断是否需要续期TTL
}

// IdentityCache defines cache operations for identity service
type IdentityCache interface {
	GetFingerprint(ctx context.Context, accountID int64) (*Fingerprint, error)
	SetFingerprint(ctx context.Context, accountID int64, fp *Fingerprint) error
	ListFingerprints(ctx context.Context) ([]*Fingerprint, error)
	GetGlobalFingerprint(ctx context.Context) (*Fingerprint, error)
	SetGlobalFingerprint(ctx context.Context, fp *Fingerprint) error
	// GetMaskedSessionID 获取固定的会话ID（用于会话ID伪装功能）
	// 返回的 sessionID 是一个 UUID 格式的字符串
	// 如果不存在或已过期（15分钟无请求），返回空字符串
	GetMaskedSessionID(ctx context.Context, accountID int64) (string, error)
	// SetMaskedSessionID 设置固定的会话ID，TTL 为 15 分钟
	// 每次调用都会刷新 TTL
	SetMaskedSessionID(ctx context.Context, accountID int64, sessionID string) error
}

type FingerprintCandidate struct {
	ID                      string            `json:"id"`
	Platform                string            `json:"platform"`
	Headers                 map[string]string `json:"headers"`
	CaptureCount            int64             `json:"capture_count"`
	FirstSeenAt             int64             `json:"first_seen_at"`
	UserAgent               string            `json:"user_agent"`
	Originator              string            `json:"originator"`
	OpenAIBeta              string            `json:"openai_beta"`
	ClientVersion           string            `json:"client_version"`
	Accept                  string            `json:"accept"`
	AcceptLanguage          string            `json:"accept_language"`
	StainlessLang           string            `json:"stainless_lang"`
	StainlessPackageVersion string            `json:"stainless_package_version"`
	StainlessOS             string            `json:"stainless_os"`
	StainlessArch           string            `json:"stainless_arch"`
	StainlessRuntime        string            `json:"stainless_runtime"`
	StainlessRuntimeVersion string            `json:"stainless_runtime_version"`
	AccountCount            int               `json:"account_count"`
	Used                    bool              `json:"used"`
	CurrentAccount          bool              `json:"current_account"`
	UsedByAccountID         *int64            `json:"used_by_account_id,omitempty"`
	UsedByAccountName       string            `json:"used_by_account_name,omitempty"`
	UpdatedAt               int64             `json:"updated_at"`
}

type CapturedFingerprint struct {
	ID           string
	Platform     string
	Headers      map[string]string
	UserAgent    string
	CaptureCount int64
	FirstSeenAt  time.Time
	LastSeenAt   time.Time
}

type ClientFingerprintRepository interface {
	Upsert(ctx context.Context, fingerprint CapturedFingerprint) error
	List(ctx context.Context, platform string, limit int) ([]CapturedFingerprint, error)
	Get(ctx context.Context, platform, id string) (*CapturedFingerprint, error)
}

type FingerprintAccountAssignment struct {
	FingerprintID string
	AccountID     int64
	AccountName   string
}

type clientFingerprintAssignmentRepository interface {
	ListOpenAIFingerprintAssignments(ctx context.Context) ([]FingerprintAccountAssignment, error)
	ListAnthropicFingerprintAssignments(ctx context.Context) ([]FingerprintAccountAssignment, error)
}

const OpenAIFingerprintExtraKey = "openai_fingerprint_id"

// AnthropicFingerprintExtraKey 是 Anthropic OAuth/SetupToken 账号固定客户端指纹在 extra 中的键。
const AnthropicFingerprintExtraKey = "anthropic_fingerprint_id"

// ClaudeCodeFingerprintVersionProvider 提供 Anthropic OAuth 指纹采集与使用的最低版本限制。
type ClaudeCodeFingerprintVersionProvider interface {
	GetClaudeCodeFingerprintMinVersion(ctx context.Context) (major, minor, patch int)
}

// IdentityService 管理OAuth账号的请求身份指纹
type IdentityService struct {
	cache              IdentityCache
	fingerprintRepo    ClientFingerprintRepository
	fingerprintPersist sync.Map
	versionProvider    ClaudeCodeFingerprintVersionProvider
}

// NewIdentityService 创建新的IdentityService
func NewIdentityService(cache IdentityCache) *IdentityService {
	return &IdentityService{cache: cache}
}

func (s *IdentityService) SetClientFingerprintRepository(repository ClientFingerprintRepository) {
	s.fingerprintRepo = repository
}

func (s *IdentityService) SetClaudeCodeFingerprintVersionProvider(provider ClaudeCodeFingerprintVersionProvider) {
	s.versionProvider = provider
}

func (s *IdentityService) getClaudeCodeFingerprintMinVersion(ctx context.Context) (int, int, int) {
	if s != nil && s.versionProvider != nil {
		major, minor, patch := s.versionProvider.GetClaudeCodeFingerprintMinVersion(ctx)
		if major > 0 || minor > 0 || patch > 0 {
			return major, minor, patch
		}
	}
	return MinAnthropicClaudeCodeMajor, MinAnthropicClaudeCodeMinor, MinAnthropicClaudeCodePatch
}

// GetOrCreateFingerprint 获取或创建账号的指纹
// 如果缓存存在，检测user-agent版本，新版本则更新
// 如果缓存不存在，生成随机ClientID并从请求头创建指纹，然后缓存
func (s *IdentityService) GetOrCreateFingerprint(ctx context.Context, accountID int64, headers http.Header) (*Fingerprint, error) {
	// 尝试从缓存获取指纹
	cached, err := s.cache.GetFingerprint(ctx, accountID)
	if err == nil && cached != nil {
		needWrite := false

		// 检查客户端的user-agent是否是更新版本
		clientUA := headers.Get("User-Agent")
		if clientUA != "" && isNewerVersion(clientUA, cached.UserAgent) {
			// 版本升级：merge 语义 — 仅更新请求中实际携带的字段，保留缓存值
			// 避免缺失的头被硬编码默认值覆盖（如新 CLI 版本 + 旧 SDK 默认值的不一致）
			mergeHeadersIntoFingerprint(cached, headers)
			needWrite = true
			logger.LegacyPrintf("service.identity", "Updated fingerprint for account %d: %s (merge update)", accountID, clientUA)
		} else if time.Since(time.Unix(cached.UpdatedAt, 0)) > 24*time.Hour {
			// 距上次写入超过24小时，续期TTL
			needWrite = true
		}

		if needWrite {
			cached.UpdatedAt = time.Now().Unix()
			if err := s.cache.SetFingerprint(ctx, accountID, cached); err != nil {
				logger.LegacyPrintf("service.identity", "Warning: failed to refresh fingerprint for account %d: %v", accountID, err)
			}
		}
		return s.applyGlobalFingerprint(ctx, cached), nil
	}

	// 缓存不存在或解析失败，创建新指纹
	fp := s.createFingerprintFromHeaders(headers)

	// 生成随机ClientID
	fp.ClientID = generateClientID()
	fp.UpdatedAt = time.Now().Unix()

	// 保存到缓存（7天TTL，每24小时自动续期）
	if err := s.cache.SetFingerprint(ctx, accountID, fp); err != nil {
		logger.LegacyPrintf("service.identity", "Warning: failed to cache fingerprint for account %d: %v", accountID, err)
	}

	logger.LegacyPrintf("service.identity", "Created new fingerprint for account %d with client_id: %s", accountID, fp.ClientID)
	return s.applyGlobalFingerprint(ctx, fp), nil
}

func (s *IdentityService) ListFingerprintCandidates(ctx context.Context) ([]FingerprintCandidate, string, error) {
	fingerprints, err := s.cache.ListFingerprints(ctx)
	if err != nil {
		return nil, "", err
	}
	byID := make(map[string]FingerprintCandidate)
	for _, fp := range fingerprints {
		if fp == nil {
			continue
		}
		candidate := fingerprintCandidate(fp)
		existing, ok := byID[candidate.ID]
		if ok {
			existing.AccountCount++
			if candidate.UpdatedAt > existing.UpdatedAt {
				existing.UpdatedAt = candidate.UpdatedAt
			}
			byID[candidate.ID] = existing
			continue
		}
		candidate.AccountCount = 1
		byID[candidate.ID] = candidate
	}
	candidates := make([]FingerprintCandidate, 0, len(byID))
	for _, candidate := range byID {
		candidates = append(candidates, candidate)
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].UpdatedAt > candidates[j].UpdatedAt })
	selectedID := ""
	if selected, selectedErr := s.cache.GetGlobalFingerprint(ctx); selectedErr == nil && selected != nil {
		selectedID = fingerprintID(selected)
	}
	return candidates, selectedID, nil
}

func (s *IdentityService) CaptureClientFingerprint(ctx context.Context, platform string, headers http.Header) error {
	_, err := s.CaptureClientFingerprintID(ctx, platform, headers)
	return err
}

func (s *IdentityService) CaptureClientFingerprintID(ctx context.Context, platform string, headers http.Header) (string, error) {
	if s.fingerprintRepo == nil {
		return "", nil
	}
	platform = strings.ToLower(strings.TrimSpace(platform))
	capturedHeaders := capturedHeadersForPlatform(platform, headers)
	if len(capturedHeaders) == 0 {
		return "", nil
	}
	if platform == string(PlatformOpenAI) && !isOpenAICodexUserAgent(capturedHeaders["user-agent"]) {
		return "", nil
	}
	if platform == string(PlatformAnthropic) {
		ua := capturedHeaders["user-agent"]
		minMajor, minMinor, minPatch := s.getClaudeCodeFingerprintMinVersion(ctx)
		if !isAnthropicClaudeUserAgent(ua) || !isAnthropicClaudeCodeVersionAtLeast(ua, minMajor, minMinor, minPatch) {
			return "", nil
		}
	}
	id := capturedFingerprintID(platform, capturedHeaders)
	now := time.Now()
	if persistedValue, ok := s.fingerprintPersist.Load(id); ok {
		if persistedAt, valid := persistedValue.(time.Time); valid && now.Sub(persistedAt) < time.Minute {
			return id, nil
		}
	}
	fingerprint := CapturedFingerprint{ID: id, Platform: platform, Headers: capturedHeaders, UserAgent: capturedHeaders["user-agent"]}
	if err := s.fingerprintRepo.Upsert(ctx, fingerprint); err != nil {
		return "", err
	}
	s.fingerprintPersist.Store(id, now)
	return id, nil
}

func (s *IdentityService) ListCapturedFingerprintCandidates(ctx context.Context, platform string) ([]FingerprintCandidate, string, error) {
	return s.ListCapturedFingerprintCandidatesForAccount(ctx, platform, 0)
}

func (s *IdentityService) ListCapturedFingerprintCandidatesForAccount(ctx context.Context, platform string, accountID int64) ([]FingerprintCandidate, string, error) {
	platform = strings.ToLower(strings.TrimSpace(platform))
	if !isCapturedFingerprintPlatform(platform) || s.fingerprintRepo == nil {
		return nil, "", fmt.Errorf("unsupported fingerprint platform")
	}
	fingerprints, err := s.fingerprintRepo.List(ctx, platform, 500)
	if err != nil {
		return nil, "", err
	}
	candidates := make([]FingerprintCandidate, 0, len(fingerprints))
	for _, fingerprint := range fingerprints {
		if !s.isAllowedCapturedFingerprint(ctx, platform, fingerprint) {
			continue
		}
		candidates = append(candidates, capturedFingerprintCandidate(fingerprint))
	}
	if err := s.applyFingerprintAssignments(ctx, platform, &candidates, accountID); err != nil {
		return nil, "", err
	}
	selectedID := ""
	if platform == string(PlatformAnthropic) {
		if selected, selectedErr := s.cache.GetGlobalFingerprint(ctx); selectedErr == nil && selected != nil {
			for _, fingerprint := range fingerprints {
				if identityFingerprintMatchesCaptured(selected, fingerprint.Headers) {
					selectedID = fingerprint.ID
					break
				}
			}
		}
	}
	return candidates, selectedID, nil
}

// applyFingerprintAssignments 标记已被其他账号占用的候选指纹（OpenAI/Anthropic 通用），
// 并把当前账号已绑定的指纹补回候选列表。
func (s *IdentityService) applyFingerprintAssignments(ctx context.Context, platform string, candidates *[]FingerprintCandidate, accountID int64) error {
	if platform != string(PlatformOpenAI) && platform != string(PlatformAnthropic) {
		return nil
	}
	assignmentsRepo, ok := s.fingerprintRepo.(clientFingerprintAssignmentRepository)
	if !ok {
		return nil
	}
	var assignments []FingerprintAccountAssignment
	var err error
	if platform == string(PlatformOpenAI) {
		assignments, err = assignmentsRepo.ListOpenAIFingerprintAssignments(ctx)
	} else {
		assignments, err = assignmentsRepo.ListAnthropicFingerprintAssignments(ctx)
	}
	if err != nil {
		return err
	}
	assignmentByFingerprint := make(map[string]FingerprintAccountAssignment, len(assignments))
	for _, assignment := range assignments {
		assignmentByFingerprint[assignment.FingerprintID] = assignment
		if accountID > 0 && assignment.AccountID == accountID {
			found := false
			for _, candidate := range *candidates {
				if candidate.ID == assignment.FingerprintID {
					found = true
					break
				}
			}
			if !found {
				if current, currentErr := s.fingerprintRepo.Get(ctx, platform, assignment.FingerprintID); currentErr == nil && current != nil && s.isAllowedCapturedFingerprint(ctx, platform, *current) {
					*candidates = append(*candidates, capturedFingerprintCandidate(*current))
				}
			}
		}
	}
	for index := range *candidates {
		assignment, assigned := assignmentByFingerprint[(*candidates)[index].ID]
		if !assigned {
			continue
		}
		(*candidates)[index].Used = true
		(*candidates)[index].UsedByAccountID = &assignment.AccountID
		(*candidates)[index].UsedByAccountName = assignment.AccountName
		(*candidates)[index].CurrentAccount = accountID > 0 && assignment.AccountID == accountID
	}
	return nil
}

func (s *IdentityService) GetCapturedFingerprint(ctx context.Context, platform, id string) (*CapturedFingerprint, error) {
	if s.fingerprintRepo == nil {
		return nil, nil
	}
	platform = strings.ToLower(strings.TrimSpace(platform))
	id = strings.TrimSpace(id)
	if !isCapturedFingerprintPlatform(platform) || id == "" {
		return nil, nil
	}
	fingerprint, err := s.fingerprintRepo.Get(ctx, platform, id)
	if err != nil {
		return nil, err
	}
	if fingerprint == nil || !s.isAllowedCapturedFingerprint(ctx, platform, *fingerprint) {
		return nil, nil
	}
	return fingerprint, nil
}

func (s *IdentityService) ApplyCapturedFingerprint(headers http.Header, fingerprint *CapturedFingerprint) {
	if headers == nil || fingerprint == nil {
		return
	}
	for key, value := range fingerprint.Headers {
		if strings.TrimSpace(value) == "" {
			continue
		}
		setHeaderRaw(headers, key, value)
	}
}

// ResolveOrAssignAnthropicOAuthFingerprint 解析 Anthropic OAuth/SetupToken 账号当前绑定的客户端指纹；
// 若未绑定或已失效（不存在或低于最低版本要求），则从候选池自动分配合规指纹
// （优先 preferredID，其次未被占用的候选指纹，最后复用候选池首个）。
// 返回最终选中的指纹 ID 和对应的 CapturedFingerprint；若暂无可用合规指纹则返回空字符串和 nil。
func (s *IdentityService) ResolveOrAssignAnthropicOAuthFingerprint(
	ctx context.Context,
	account *Account,
	preferredID string,
) (string, *CapturedFingerprint) {
	if s == nil || account == nil || account.Platform != PlatformAnthropic || !account.IsOAuth() {
		return "", nil
	}

	fingerprintID := strings.TrimSpace(account.GetExtraString(AnthropicFingerprintExtraKey))
	if fingerprintID != "" {
		if captured, err := s.GetCapturedFingerprint(ctx, string(PlatformAnthropic), fingerprintID); err == nil && captured != nil {
			return fingerprintID, captured
		}
	}

	candidates, _, listErr := s.ListCapturedFingerprintCandidatesForAccount(ctx, string(PlatformAnthropic), account.ID)
	if listErr != nil || len(candidates) == 0 {
		return "", nil
	}

	newFingerprintID := selectFingerprintCandidate(candidates, preferredID, true)
	captured, _ := s.GetCapturedFingerprint(ctx, string(PlatformAnthropic), newFingerprintID)
	return newFingerprintID, captured
}

// AssignAnthropicOAuthFingerprint 为 Anthropic OAuth/SetupToken 账号就地分配合规客户端指纹并写入 account.Extra。
// 若账号已绑定有效指纹则保持不变；若候选池暂无可用合规指纹则不做修改并返回空字符串。
func (s *IdentityService) AssignAnthropicOAuthFingerprint(ctx context.Context, account *Account) string {
	newFingerprintID, _ := s.ResolveOrAssignAnthropicOAuthFingerprint(ctx, account, "")
	if newFingerprintID == "" {
		return ""
	}
	if strings.TrimSpace(account.GetExtraString(AnthropicFingerprintExtraKey)) != newFingerprintID {
		if account.Extra == nil {
			account.Extra = make(map[string]any)
		}
		account.Extra[AnthropicFingerprintExtraKey] = newFingerprintID
	}
	return newFingerprintID
}

// ResolveOrAssignOpenAIOAuthFingerprint 解析 OpenAI OAuth 账号当前绑定的客户端指纹；
// 若未绑定、已失效或已被其他 OpenAI OAuth 账号占用，则从候选池挑选尚未被占用的合规指纹（不复用已占用指纹）。
// 返回最终选中的指纹 ID、CapturedFingerprint 以及是否成功查询了指纹仓储的错误。
func (s *IdentityService) ResolveOrAssignOpenAIOAuthFingerprint(
	ctx context.Context,
	account *Account,
	preferredID string,
) (string, *CapturedFingerprint, error) {
	if s == nil || account == nil || account.Platform != PlatformOpenAI || account.Type != AccountTypeOAuth {
		return "", nil, nil
	}

	fingerprintID := strings.TrimSpace(account.GetExtraString(OpenAIFingerprintExtraKey))
	if fingerprintID != "" {
		if captured, err := s.GetCapturedFingerprint(ctx, string(PlatformOpenAI), fingerprintID); err == nil && captured != nil {
			usedByOther, assignErr := s.isFingerprintUsedByOtherAccount(ctx, string(PlatformOpenAI), fingerprintID, account.ID)
			if assignErr == nil && !usedByOther {
				return fingerprintID, captured, nil
			}
		}
	}

	candidates, _, listErr := s.ListCapturedFingerprintCandidatesForAccount(ctx, string(PlatformOpenAI), account.ID)
	if listErr != nil {
		return "", nil, listErr
	}
	newFingerprintID := selectFingerprintCandidate(candidates, preferredID, false)
	if newFingerprintID == "" {
		return "", nil, nil
	}
	captured, _ := s.GetCapturedFingerprint(ctx, string(PlatformOpenAI), newFingerprintID)
	return newFingerprintID, captured, nil
}

// AssignOpenAIOAuthFingerprint 为 OpenAI OAuth 账号就地分配未被占用的合规客户端指纹并写入 account.Extra。
// 若账号已绑定有效且未冲突的指纹则保持不变；若原有指纹失效或与其他账号冲突且暂无可用未占用指纹，则移除该键避免触发唯一索引冲突。
func (s *IdentityService) AssignOpenAIOAuthFingerprint(ctx context.Context, account *Account) string {
	if s == nil || account == nil || account.Platform != PlatformOpenAI || account.Type != AccountTypeOAuth {
		return ""
	}
	currentID := strings.TrimSpace(account.GetExtraString(OpenAIFingerprintExtraKey))
	newFingerprintID, _, err := s.ResolveOrAssignOpenAIOAuthFingerprint(ctx, account, "")
	if err != nil {
		return ""
	}
	if newFingerprintID == "" {
		if currentID != "" && account.Extra != nil {
			delete(account.Extra, OpenAIFingerprintExtraKey)
		}
		return ""
	}
	if currentID != newFingerprintID {
		if account.Extra == nil {
			account.Extra = make(map[string]any)
		}
		account.Extra[OpenAIFingerprintExtraKey] = newFingerprintID
	}
	return newFingerprintID
}

// AssignOAuthClientFingerprint 在导入或创建账号时按平台自动分配对应的 OAuth 客户端指纹。
func (s *IdentityService) AssignOAuthClientFingerprint(ctx context.Context, account *Account) string {
	if s == nil || account == nil {
		return ""
	}
	switch account.Platform {
	case PlatformAnthropic:
		return s.AssignAnthropicOAuthFingerprint(ctx, account)
	case PlatformOpenAI:
		return s.AssignOpenAIOAuthFingerprint(ctx, account)
	default:
		return ""
	}
}

func selectFingerprintCandidate(candidates []FingerprintCandidate, preferredID string, allowReuseFallback bool) string {
	if len(candidates) == 0 {
		return ""
	}
	preferredID = strings.TrimSpace(preferredID)
	if preferredID != "" {
		for _, candidate := range candidates {
			if candidate.ID == preferredID && !candidate.Used {
				return candidate.ID
			}
		}
	}
	for _, candidate := range candidates {
		if !candidate.Used {
			return candidate.ID
		}
	}
	if allowReuseFallback {
		return candidates[0].ID
	}
	return ""
}

func (s *IdentityService) isFingerprintUsedByOtherAccount(ctx context.Context, platform, fingerprintID string, accountID int64) (bool, error) {
	assignmentsRepo, ok := s.fingerprintRepo.(clientFingerprintAssignmentRepository)
	if !ok {
		return false, nil
	}
	var assignments []FingerprintAccountAssignment
	var err error
	switch platform {
	case string(PlatformOpenAI):
		assignments, err = assignmentsRepo.ListOpenAIFingerprintAssignments(ctx)
	case string(PlatformAnthropic):
		assignments, err = assignmentsRepo.ListAnthropicFingerprintAssignments(ctx)
	default:
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, assignment := range assignments {
		if assignment.FingerprintID == fingerprintID && (accountID <= 0 || assignment.AccountID != accountID) {
			return true, nil
		}
	}
	return false, nil
}

func (s *IdentityService) SelectGlobalFingerprint(ctx context.Context, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return s.cache.SetGlobalFingerprint(ctx, nil)
	}
	if s.fingerprintRepo != nil {
		captured, err := s.fingerprintRepo.Get(ctx, string(PlatformAnthropic), id)
		if err != nil {
			return err
		}
		if captured != nil {
			return s.cache.SetGlobalFingerprint(ctx, identityFingerprintFromCapturedHeaders(captured.Headers))
		}
	}
	fingerprints, err := s.cache.ListFingerprints(ctx)
	if err != nil {
		return err
	}
	for _, fp := range fingerprints {
		if fp != nil && fingerprintID(fp) == id {
			selected := *fp
			selected.ClientID = ""
			return s.cache.SetGlobalFingerprint(ctx, &selected)
		}
	}
	return fmt.Errorf("fingerprint not found")
}

func (s *IdentityService) applyGlobalFingerprint(ctx context.Context, accountFingerprint *Fingerprint) *Fingerprint {
	if accountFingerprint == nil {
		return nil
	}
	global, err := s.cache.GetGlobalFingerprint(ctx)
	if err != nil || global == nil {
		return accountFingerprint
	}
	merged := *accountFingerprint
	merged.UserAgent = global.UserAgent
	merged.StainlessLang = global.StainlessLang
	merged.StainlessPackageVersion = global.StainlessPackageVersion
	merged.StainlessOS = global.StainlessOS
	merged.StainlessArch = global.StainlessArch
	merged.StainlessRuntime = global.StainlessRuntime
	merged.StainlessRuntimeVersion = global.StainlessRuntimeVersion
	return &merged
}

func fingerprintCandidate(fp *Fingerprint) FingerprintCandidate {
	return FingerprintCandidate{
		ID: fingerprintID(fp), UserAgent: fp.UserAgent, Originator: fp.Originator,
		OpenAIBeta: fp.OpenAIBeta, ClientVersion: fp.ClientVersion, Accept: fp.Accept,
		AcceptLanguage: fp.AcceptLanguage, StainlessLang: fp.StainlessLang,
		StainlessPackageVersion: fp.StainlessPackageVersion, StainlessOS: fp.StainlessOS,
		StainlessArch: fp.StainlessArch, StainlessRuntime: fp.StainlessRuntime,
		StainlessRuntimeVersion: fp.StainlessRuntimeVersion, UpdatedAt: fp.UpdatedAt,
	}
}

func fingerprintID(fp *Fingerprint) string {
	if fp == nil {
		return ""
	}
	value := strings.Join([]string{fp.UserAgent, fp.Originator, fp.OpenAIBeta, fp.ClientVersion, fp.Accept, fp.AcceptLanguage, fp.StainlessLang, fp.StainlessPackageVersion, fp.StainlessOS, fp.StainlessArch, fp.StainlessRuntime, fp.StainlessRuntimeVersion}, "\x00")
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:16])
}

var capturedFingerprintHeaders = map[string][]string{
	string(PlatformAnthropic): {
		"user-agent", "x-app", "anthropic-beta", "anthropic-version",
		"anthropic-dangerous-direct-browser-access", "x-stainless-lang",
		"x-stainless-package-version", "x-stainless-os", "x-stainless-arch",
		"x-stainless-runtime", "x-stainless-runtime-version", "x-stainless-retry-count",
		"x-stainless-timeout",
	},
	string(PlatformOpenAI): {
		"user-agent", "originator", "openai-beta", "version", "accept", "accept-language",
	},
}

func isCapturedFingerprintPlatform(platform string) bool {
	_, ok := capturedFingerprintHeaders[platform]
	return ok
}

func capturedHeadersForPlatform(platform string, headers http.Header) map[string]string {
	allowed, ok := capturedFingerprintHeaders[platform]
	if !ok {
		return nil
	}
	result := make(map[string]string)
	for _, name := range allowed {
		value := strings.TrimSpace(headers.Get(name))
		if value == "" {
			continue
		}
		if len(value) > 8192 {
			value = value[:8192]
		}
		result[name] = value
	}
	return result
}

func capturedFingerprintID(platform string, headers map[string]string) string {
	keys := make([]string, 0, len(headers))
	for key := range headers {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := []string{platform}
	for _, key := range keys {
		parts = append(parts, key, headers[key])
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:16])
}

func capturedFingerprintCandidate(fingerprint CapturedFingerprint) FingerprintCandidate {
	headers := fingerprint.Headers
	return FingerprintCandidate{
		ID: fingerprint.ID, Platform: fingerprint.Platform, Headers: headers,
		CaptureCount: fingerprint.CaptureCount, AccountCount: int(fingerprint.CaptureCount), FirstSeenAt: fingerprint.FirstSeenAt.Unix(),
		UserAgent: headers["user-agent"], Originator: headers["originator"],
		OpenAIBeta: headers["openai-beta"], ClientVersion: headers["version"],
		Accept: headers["accept"], AcceptLanguage: headers["accept-language"],
		StainlessLang: headers["x-stainless-lang"], StainlessPackageVersion: headers["x-stainless-package-version"],
		StainlessOS: headers["x-stainless-os"], StainlessArch: headers["x-stainless-arch"],
		StainlessRuntime: headers["x-stainless-runtime"], StainlessRuntimeVersion: headers["x-stainless-runtime-version"],
		UpdatedAt: fingerprint.LastSeenAt.Unix(),
	}
}

func (s *IdentityService) isAllowedCapturedFingerprint(ctx context.Context, platform string, fingerprint CapturedFingerprint) bool {
	switch platform {
	case string(PlatformOpenAI):
		return isOpenAICodexFingerprint(fingerprint)
	case string(PlatformAnthropic):
		minMajor, minMinor, minPatch := s.getClaudeCodeFingerprintMinVersion(ctx)
		return isAnthropicClaudeFingerprintWithMinVersion(fingerprint, minMajor, minMinor, minPatch)
	}
	return true
}

func isOpenAICodexFingerprint(fingerprint CapturedFingerprint) bool {
	userAgent := strings.TrimSpace(fingerprint.UserAgent)
	if userAgent == "" {
		userAgent = strings.TrimSpace(fingerprint.Headers["user-agent"])
	}
	return isOpenAICodexUserAgent(userAgent)
}

func isOpenAICodexUserAgent(userAgent string) bool {
	return strings.Contains(strings.ToLower(strings.TrimSpace(userAgent)), "codex")
}

func isAnthropicClaudeFingerprintWithMinVersion(fingerprint CapturedFingerprint, minMajor, minMinor, minPatch int) bool {
	userAgent := strings.TrimSpace(fingerprint.UserAgent)
	if userAgent == "" {
		userAgent = strings.TrimSpace(fingerprint.Headers["user-agent"])
	}
	return isAnthropicClaudeUserAgent(userAgent) && isAnthropicClaudeCodeVersionAtLeast(userAgent, minMajor, minMinor, minPatch)
}

func isAnthropicClaudeUserAgent(userAgent string) bool {
	return strings.Contains(strings.ToLower(strings.TrimSpace(userAgent)), "claude")
}

func identityFingerprintMatchesCaptured(fingerprint *Fingerprint, headers map[string]string) bool {
	return fingerprint.UserAgent == headers["user-agent"] &&
		fingerprint.StainlessLang == headers["x-stainless-lang"] &&
		fingerprint.StainlessPackageVersion == headers["x-stainless-package-version"] &&
		fingerprint.StainlessOS == headers["x-stainless-os"] &&
		fingerprint.StainlessArch == headers["x-stainless-arch"] &&
		fingerprint.StainlessRuntime == headers["x-stainless-runtime"] &&
		fingerprint.StainlessRuntimeVersion == headers["x-stainless-runtime-version"]
}

func identityFingerprintFromCapturedHeaders(headers map[string]string) *Fingerprint {
	return &Fingerprint{
		UserAgent: headers["user-agent"], StainlessLang: headers["x-stainless-lang"],
		StainlessPackageVersion: headers["x-stainless-package-version"], StainlessOS: headers["x-stainless-os"],
		StainlessArch: headers["x-stainless-arch"], StainlessRuntime: headers["x-stainless-runtime"],
		StainlessRuntimeVersion: headers["x-stainless-runtime-version"],
	}
}

// createFingerprintFromHeaders 从请求头创建指纹
func (s *IdentityService) createFingerprintFromHeaders(headers http.Header) *Fingerprint {
	fp := &Fingerprint{}

	// 获取User-Agent
	if ua := headers.Get("User-Agent"); ua != "" {
		fp.UserAgent = ua
	} else {
		fp.UserAgent = defaultFingerprint.UserAgent
	}

	// 获取x-stainless-*头，如果没有则使用默认值
	fp.StainlessLang = getHeaderOrDefault(headers, "X-Stainless-Lang", defaultFingerprint.StainlessLang)
	fp.StainlessPackageVersion = getHeaderOrDefault(headers, "X-Stainless-Package-Version", defaultFingerprint.StainlessPackageVersion)
	fp.StainlessOS = getHeaderOrDefault(headers, "X-Stainless-OS", defaultFingerprint.StainlessOS)
	fp.StainlessArch = getHeaderOrDefault(headers, "X-Stainless-Arch", defaultFingerprint.StainlessArch)
	fp.StainlessRuntime = getHeaderOrDefault(headers, "X-Stainless-Runtime", defaultFingerprint.StainlessRuntime)
	fp.StainlessRuntimeVersion = getHeaderOrDefault(headers, "X-Stainless-Runtime-Version", defaultFingerprint.StainlessRuntimeVersion)

	return fp
}

// mergeHeadersIntoFingerprint 将请求头中实际存在的字段合并到现有指纹中（用于版本升级场景）
// 关键语义：请求中有的字段 → 用新值覆盖；缺失的头 → 保留缓存中的已有值
// 与 createFingerprintFromHeaders 的区别：后者用于首次创建，缺失头回退到 defaultFingerprint；
// 本函数用于升级更新，缺失头保留缓存值，避免将已知的真实值退化为硬编码默认值
func mergeHeadersIntoFingerprint(fp *Fingerprint, headers http.Header) {
	// User-Agent：版本升级的触发条件，一定存在
	if ua := headers.Get("User-Agent"); ua != "" {
		fp.UserAgent = ua
	}
	// X-Stainless-* 头：仅在请求中实际携带时才更新，否则保留缓存值
	mergeHeader(headers, "X-Stainless-Lang", &fp.StainlessLang)
	mergeHeader(headers, "X-Stainless-Package-Version", &fp.StainlessPackageVersion)
	mergeHeader(headers, "X-Stainless-OS", &fp.StainlessOS)
	mergeHeader(headers, "X-Stainless-Arch", &fp.StainlessArch)
	mergeHeader(headers, "X-Stainless-Runtime", &fp.StainlessRuntime)
	mergeHeader(headers, "X-Stainless-Runtime-Version", &fp.StainlessRuntimeVersion)
}

// mergeHeader 如果请求头中存在该字段则更新目标值，否则保留原值
func mergeHeader(headers http.Header, key string, target *string) {
	if v := headers.Get(key); v != "" {
		*target = v
	}
}

// getHeaderOrDefault 获取header值，如果不存在则返回默认值
func getHeaderOrDefault(headers http.Header, key, defaultValue string) string {
	if v := headers.Get(key); v != "" {
		return v
	}
	return defaultValue
}

// ApplyFingerprint 将指纹应用到请求头（覆盖原有的x-stainless-*头）
// 使用 setHeaderRaw 保持原始大小写（如 X-Stainless-OS 而非 X-Stainless-Os）
func (s *IdentityService) ApplyFingerprint(req *http.Request, fp *Fingerprint) {
	if fp == nil {
		return
	}

	// 设置user-agent
	if fp.UserAgent != "" {
		setHeaderRaw(req.Header, "User-Agent", fp.UserAgent)
	}

	// 设置x-stainless-*头（保持与 claude.DefaultHeaders 一致的大小写）
	if fp.StainlessLang != "" {
		setHeaderRaw(req.Header, "X-Stainless-Lang", fp.StainlessLang)
	}
	if fp.StainlessPackageVersion != "" {
		setHeaderRaw(req.Header, "X-Stainless-Package-Version", fp.StainlessPackageVersion)
	}
	if fp.StainlessOS != "" {
		setHeaderRaw(req.Header, "X-Stainless-OS", fp.StainlessOS)
	}
	if fp.StainlessArch != "" {
		setHeaderRaw(req.Header, "X-Stainless-Arch", fp.StainlessArch)
	}
	if fp.StainlessRuntime != "" {
		setHeaderRaw(req.Header, "X-Stainless-Runtime", fp.StainlessRuntime)
	}
	if fp.StainlessRuntimeVersion != "" {
		setHeaderRaw(req.Header, "X-Stainless-Runtime-Version", fp.StainlessRuntimeVersion)
	}
}

// RewriteUserID 重写body中的metadata.user_id
// 支持旧拼接格式和新 JSON 格式的 user_id 解析，
// 根据 fingerprintUA 版本选择输出格式。
//
// 重要：此函数使用 json.RawMessage 保留其他字段的原始字节，
// 避免重新序列化导致 thinking 块等内容被修改。
func (s *IdentityService) RewriteUserID(body []byte, accountID int64, accountUUID, cachedClientID, fingerprintUA string) ([]byte, error) {
	if len(body) == 0 || accountUUID == "" || cachedClientID == "" {
		return body, nil
	}

	metadata := gjson.GetBytes(body, "metadata")
	if !metadata.Exists() || metadata.Type == gjson.Null {
		return body, nil
	}
	if !strings.HasPrefix(strings.TrimSpace(metadata.Raw), "{") {
		return body, nil
	}

	userIDResult := metadata.Get("user_id")
	if !userIDResult.Exists() || userIDResult.Type != gjson.String {
		return body, nil
	}
	userID := userIDResult.String()
	if userID == "" {
		return body, nil
	}

	// 解析 user_id（兼容旧拼接格式和新 JSON 格式）
	parsed := ParseMetadataUserID(userID)
	if parsed == nil {
		return body, nil
	}

	sessionTail := parsed.SessionID // 原始session UUID

	// 生成新的session hash: SHA256(accountID::sessionTail) -> UUID格式
	seed := fmt.Sprintf("%d::%s", accountID, sessionTail)
	newSessionHash := generateUUIDFromSeed(seed)

	// 根据客户端版本选择输出格式
	version := ExtractCLIVersion(fingerprintUA)
	newUserID := FormatMetadataUserID(cachedClientID, accountUUID, newSessionHash, version)
	if newUserID == userID {
		return body, nil
	}

	newBody, err := sjson.SetBytes(body, "metadata.user_id", newUserID)
	if err != nil {
		return body, nil
	}
	return newBody, nil
}

// RewriteUserIDWithMasking 重写body中的metadata.user_id，支持会话ID伪装
// 如果账号启用了会话ID伪装（session_id_masking_enabled），
// 则在完成常规重写后，将 session 部分替换为固定的伪装ID（15分钟内保持不变）
//
// 重要：此函数使用 json.RawMessage 保留其他字段的原始字节，
// 避免重新序列化导致 thinking 块等内容被修改。
func (s *IdentityService) RewriteUserIDWithMasking(ctx context.Context, body []byte, account *Account, accountUUID, cachedClientID, fingerprintUA string) ([]byte, error) {
	// 先执行常规的 RewriteUserID 逻辑
	newBody, err := s.RewriteUserID(body, account.ID, accountUUID, cachedClientID, fingerprintUA)
	if err != nil {
		return newBody, err
	}

	// 检查是否启用会话ID伪装
	if !account.IsSessionIDMaskingEnabled() {
		return newBody, nil
	}

	metadata := gjson.GetBytes(newBody, "metadata")
	if !metadata.Exists() || metadata.Type == gjson.Null {
		return newBody, nil
	}
	if !strings.HasPrefix(strings.TrimSpace(metadata.Raw), "{") {
		return newBody, nil
	}

	userIDResult := metadata.Get("user_id")
	if !userIDResult.Exists() || userIDResult.Type != gjson.String {
		return newBody, nil
	}
	userID := userIDResult.String()
	if userID == "" {
		return newBody, nil
	}

	// 解析已重写的 user_id
	uidParsed := ParseMetadataUserID(userID)
	if uidParsed == nil {
		return newBody, nil
	}

	// 获取或生成固定的伪装 session ID
	maskedSessionID, err := s.cache.GetMaskedSessionID(ctx, account.ID)
	if err != nil {
		logger.LegacyPrintf("service.identity", "Warning: failed to get masked session ID for account %d: %v", account.ID, err)
		return newBody, nil
	}

	if maskedSessionID == "" {
		// 首次或已过期，生成新的伪装 session ID
		maskedSessionID = generateRandomUUID()
		logger.LegacyPrintf("service.identity", "Generated new masked session ID for account %d: %s", account.ID, maskedSessionID)
	}

	// 刷新 TTL（每次请求都刷新，保持 15 分钟有效期）
	if err := s.cache.SetMaskedSessionID(ctx, account.ID, maskedSessionID); err != nil {
		logger.LegacyPrintf("service.identity", "Warning: failed to set masked session ID for account %d: %v", account.ID, err)
	}

	// 用 FormatMetadataUserID 重建（保持与 RewriteUserID 相同的格式）
	version := ExtractCLIVersion(fingerprintUA)
	newUserID := FormatMetadataUserID(uidParsed.DeviceID, uidParsed.AccountUUID, maskedSessionID, version)

	slog.Debug("session_id_masking_applied",
		"account_id", account.ID,
		"before", userID,
		"after", newUserID,
	)

	if newUserID == userID {
		return newBody, nil
	}

	maskedBody, setErr := sjson.SetBytes(newBody, "metadata.user_id", newUserID)
	if setErr != nil {
		return newBody, nil
	}
	return maskedBody, nil
}

// generateRandomUUID 生成随机 UUID v4 格式字符串
func generateRandomUUID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		// fallback: 使用时间戳生成
		h := sha256.Sum256([]byte(fmt.Sprintf("%d", time.Now().UnixNano())))
		b = h[:16]
	}

	// 设置 UUID v4 版本和变体位
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80

	return fmt.Sprintf("%x-%x-%x-%x-%x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// generateClientID 生成64位十六进制客户端ID（32字节随机数）
func generateClientID() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		// 极罕见的情况，使用时间戳+固定值作为fallback
		logger.LegacyPrintf("service.identity", "Warning: crypto/rand.Read failed: %v, using fallback", err)
		// 使用SHA256(当前纳秒时间)作为fallback
		h := sha256.Sum256([]byte(fmt.Sprintf("%d", time.Now().UnixNano())))
		return hex.EncodeToString(h[:])
	}
	return hex.EncodeToString(b)
}

// generateUUIDFromSeed 从种子生成确定性UUID v4格式字符串
func generateUUIDFromSeed(seed string) string {
	hash := sha256.Sum256([]byte(seed))
	bytes := hash[:16]

	// 设置UUID v4版本和变体位
	bytes[6] = (bytes[6] & 0x0f) | 0x40
	bytes[8] = (bytes[8] & 0x3f) | 0x80

	return fmt.Sprintf("%x-%x-%x-%x-%x",
		bytes[0:4], bytes[4:6], bytes[6:8], bytes[8:10], bytes[10:16])
}

// parseUserAgentVersion 解析user-agent版本号
// 例如：claude-cli/2.1.2 -> (2, 1, 2)
func parseUserAgentVersion(ua string) (major, minor, patch int, ok bool) {
	// 匹配 xxx/x.y.z 格式
	matches := userAgentVersionRegex.FindStringSubmatch(ua)
	if len(matches) != 4 {
		return 0, 0, 0, false
	}
	major, _ = strconv.Atoi(matches[1])
	minor, _ = strconv.Atoi(matches[2])
	patch, _ = strconv.Atoi(matches[3])
	return major, minor, patch, true
}

// extractProduct 提取 User-Agent 中 "/" 前的产品名
// 例如：claude-cli/2.1.22 (external, cli) -> "claude-cli"
func extractProduct(ua string) string {
	if idx := strings.Index(ua, "/"); idx > 0 {
		return strings.ToLower(ua[:idx])
	}
	return ""
}

// isNewerVersion 比较版本号，判断newUA是否比cachedUA更新
// 要求产品名一致（防止浏览器 UA 如 Mozilla/5.0 误判为更新版本）
func isNewerVersion(newUA, cachedUA string) bool {
	// 校验产品名一致性
	newProduct := extractProduct(newUA)
	cachedProduct := extractProduct(cachedUA)
	if newProduct == "" || cachedProduct == "" || newProduct != cachedProduct {
		return false
	}

	newMajor, newMinor, newPatch, newOk := parseUserAgentVersion(newUA)
	cachedMajor, cachedMinor, cachedPatch, cachedOk := parseUserAgentVersion(cachedUA)

	if !newOk || !cachedOk {
		return false
	}

	// 比较版本号
	if newMajor > cachedMajor {
		return true
	}
	if newMajor < cachedMajor {
		return false
	}

	if newMinor > cachedMinor {
		return true
	}
	if newMinor < cachedMinor {
		return false
	}

	return newPatch > cachedPatch
}
