package service

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// Excel BPS and Spark shadow accounts get no usable x-codex headers from their
// traffic; only the quota endpoint updates their 5h/7d windows. Scheduling
// thresholds and quota auto-pause read those windows, so the auto-reset worker
// refreshes them on the account list's schedule instead of waiting for an admin
// to open it.
const (
	openAIUsageRefreshInterval = openAIProbeCacheTTL
	openAIUsageRefreshAfter429 = time.Minute
)

var (
	openAIUsageRefreshRequestedAt sync.Map // accountID(int64) -> time.Time
	openAIUsageRefreshAttemptedAt sync.Map // accountID(int64) -> time.Time
)

// requestOpenAIUsageRefresh asks for a prompt quota query after a 429 that does
// not say whether the 5h/7d quota is used up.
func requestOpenAIUsageRefresh(accountID int64) {
	if accountID <= 0 {
		return
	}
	now := time.Now()
	openAIUsageRefreshRequestedAt.Store(accountID, now)
	if attempted := openAIUsageRefreshTime(&openAIUsageRefreshAttemptedAt, accountID); !attempted.IsZero() && now.Sub(attempted) < openAIUsageRefreshAfter429 {
		return
	}
	notifyOpenAIAutoReset(accountID)
}

func openAIUsageRefreshTime(times *sync.Map, accountID int64) time.Time {
	value, _ := times.Load(accountID)
	at, _ := value.(time.Time)
	return at
}

func openAIUsageRefreshEligible(account *Account) bool {
	if account == nil || !account.IsOpenAIOAuth() || !account.IsSchedulable() {
		return false
	}
	if account.IsShadow() {
		return true
	}
	// Auto reset already queries its accounts on the same schedule.
	return account.IsExcelBPSEnabled() && !ResolveOpenAIAutoResetCreditConfig(account).Enabled
}

func openAIUsageRefreshDue(account *Account, now time.Time) bool {
	if !openAIUsageRefreshEligible(account) {
		return false
	}
	requested := !openAIUsageRefreshTime(&openAIUsageRefreshRequestedAt, account.ID).IsZero()
	cooldown := openAIUsageRefreshInterval
	if requested {
		cooldown = openAIUsageRefreshAfter429
	}
	if attempted := openAIUsageRefreshTime(&openAIUsageRefreshAttemptedAt, account.ID); !attempted.IsZero() && now.Sub(attempted) < cooldown {
		return false
	}
	if requested {
		return true
	}
	if !openAIAutoResetSnapshotStale(account.Extra, now) || account.LastUsedAt == nil {
		return false
	}
	// An idle account's usage cannot grow; its windows expire on their own.
	updatedAt, err := parseTime(fmt.Sprint(account.Extra["codex_usage_updated_at"]))
	return err != nil || account.LastUsedAt.After(updatedAt)
}

// refreshOpenAIUsage queries the quota endpoint like the account list does. A
// BPS account whose 5h/7d window is used up is then rate limited until it
// resets, as a native Codex 429 would do; BPS and Codex share that quota.
func (s *OpenAIQuotaAutoResetService) refreshOpenAIUsage(ctx context.Context, account *Account) {
	now := time.Now()
	if s == nil || s.quota == nil || s.accountRepo == nil || !openAIUsageRefreshDue(account, now) {
		return
	}
	requested, hasRequest := openAIUsageRefreshRequestedAt.Load(account.ID)
	openAIUsageRefreshAttemptedAt.Store(account.ID, now)
	usage, err := s.quota.QueryUsage(ctx, account.ID)
	if hasRequest {
		openAIUsageRefreshRequestedAt.CompareAndDelete(account.ID, requested)
	}
	if err != nil || usage == nil || !usage.UsageCachePersisted || account.IsShadow() {
		return
	}
	fresh, err := s.accountRepo.GetByID(ctx, account.ID)
	if err != nil || fresh == nil || !fresh.IsSchedulable() {
		return
	}
	exhausted := pickLatestResetSchedulingCandidate(openAIThresholdCandidates(fresh, now), 100, now)
	if exhausted == nil {
		return
	}
	if err := s.accountRepo.SetRateLimited(ctx, account.ID, *exhausted.until); err != nil {
		slog.Warn("openai_usage_refresh_rate_limit_failed", "account_id", account.ID, "error", err)
		return
	}
	slog.Info("openai_usage_refresh_quota_exhausted",
		"account_id", account.ID,
		"window", exhausted.window,
		"until", exhausted.until.UTC())
}
