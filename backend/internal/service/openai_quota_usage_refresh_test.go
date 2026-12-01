package service

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type usageRefreshTestRepo struct {
	autoResetTestAccountRepo
	rateLimitedUntil []time.Time
}

func (r *usageRefreshTestRepo) SetRateLimited(_ context.Context, _ int64, resetAt time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rateLimitedUntil = append(r.rateLimitedUntil, resetAt)
	return nil
}

func (r *usageRefreshTestRepo) rateLimitsForTest() []time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]time.Time(nil), r.rateLimitedUntil...)
}

// usageRefreshTestQuota persists its windows like OpenAIQuotaService.QueryUsage.
type usageRefreshTestQuota struct {
	autoResetTestQuota
	repo    *usageRefreshTestRepo
	updates map[string]any
}

func (q *usageRefreshTestQuota) QueryUsage(ctx context.Context, accountID int64) (*OpenAIQuotaUsage, error) {
	q.queryCalls.Add(1)
	if err := q.repo.UpdateExtra(ctx, accountID, q.updates); err != nil {
		return nil, err
	}
	return &OpenAIQuotaUsage{UsageCachePersisted: true, schedulingUpdates: q.updates}, nil
}

func usageRefreshTestAccount(id int64, bps bool, updatedAt time.Time, lastUsedAt *time.Time) *Account {
	extra := map[string]any{}
	if bps {
		extra["openai_excel_bps"] = true
	}
	if !updatedAt.IsZero() {
		extra["codex_usage_updated_at"] = updatedAt.Format(time.RFC3339Nano)
	}
	return &Account{ID: id, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true, Extra: extra, LastUsedAt: lastUsedAt}
}

func clearOpenAIUsageRefreshState(t *testing.T, ids ...int64) {
	t.Helper()
	reset := func() {
		for _, id := range ids {
			openAIUsageRefreshRequestedAt.Delete(id)
			openAIUsageRefreshAttemptedAt.Delete(id)
		}
	}
	reset()
	t.Cleanup(reset)
}

func TestOpenAIUsageRefreshDue(t *testing.T) {
	now := time.Now().UTC()
	stale := now.Add(-openAIUsageRefreshInterval - time.Minute)
	usedSince := now.Add(-time.Minute)
	usedBefore := stale.Add(-time.Minute)
	resetLater := now.Add(time.Hour)
	parentID := int64(9300)

	autoReset := usageRefreshTestAccount(9307, true, stale, &usedSince)
	autoReset.Extra[OpenAIAutoResetCreditEnabledExtraKey] = true
	rateLimited := usageRefreshTestAccount(9308, true, stale, &usedSince)
	rateLimited.RateLimitResetAt = &resetLater
	shadow := usageRefreshTestAccount(9309, false, stale, &usedSince)
	shadow.ParentAccountID = &parentID

	tests := []struct {
		name    string
		account *Account
		want    bool
	}{
		{"BPS used since a stale observation", usageRefreshTestAccount(9301, true, stale, &usedSince), true},
		{"BPS idle since its last observation", usageRefreshTestAccount(9302, true, stale, &usedBefore), false},
		{"BPS observation still fresh", usageRefreshTestAccount(9303, true, now.Add(-time.Minute), &usedSince), false},
		{"BPS used but never observed", usageRefreshTestAccount(9304, true, time.Time{}, &usedSince), true},
		{"BPS never used", usageRefreshTestAccount(9305, true, stale, nil), false},
		{"native accounts read response headers", usageRefreshTestAccount(9306, false, stale, &usedSince), false},
		{"auto reset already queries", autoReset, false},
		{"rate limited accounts are not scheduled", rateLimited, false},
		{"Spark shadow used since a stale observation", shadow, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			clearOpenAIUsageRefreshState(t, test.account.ID)
			require.Equal(t, test.want, openAIUsageRefreshDue(test.account, now))
		})
	}
}

func TestRequestOpenAIUsageRefreshSkipsFreshnessAtMostOncePerMinute(t *testing.T) {
	now := time.Now().UTC()
	usedSince := now.Add(-time.Minute)
	account := usageRefreshTestAccount(9311, true, now.Add(-time.Minute), &usedSince)
	clearOpenAIUsageRefreshState(t, account.ID)

	require.False(t, openAIUsageRefreshDue(account, now))
	requestOpenAIUsageRefresh(account.ID)
	require.True(t, openAIUsageRefreshDue(account, now), "a 429 without a reset time must query the quota endpoint")

	openAIUsageRefreshAttemptedAt.Store(account.ID, now)
	require.False(t, openAIUsageRefreshDue(account, now.Add(30*time.Second)))
	require.True(t, openAIUsageRefreshDue(account, now.Add(openAIUsageRefreshAfter429)))
}

func TestOpenAIQuotaAutoResetService_RefreshesUsageThatTrafficCannotUpdate(t *testing.T) {
	now := time.Now().UTC()
	stale := now.Add(-openAIUsageRefreshInterval - time.Minute)
	usedSince := now.Add(-time.Minute)
	sevenDayReset := now.Add(36 * time.Hour).Truncate(time.Second)
	parentID := int64(9320)

	shadow := usageRefreshTestAccount(9324, false, stale, &usedSince)
	shadow.ParentAccountID = &parentID

	tests := []struct {
		name        string
		account     *Account
		used7d      float64
		wantQueries int32
		wantLimited bool
	}{
		{"BPS quota used up", usageRefreshTestAccount(9321, true, stale, &usedSince), 100, 1, true},
		{"BPS quota left", usageRefreshTestAccount(9322, true, stale, &usedSince), 80, 1, false},
		{"native accounts are left to response headers", usageRefreshTestAccount(9323, false, stale, &usedSince), 100, 0, false},
		{"Spark shadows only refresh their windows", shadow, 100, 1, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			clearOpenAIUsageRefreshState(t, test.account.ID)
			repo := &usageRefreshTestRepo{}
			repo.account = test.account
			quota := &usageRefreshTestQuota{repo: repo, updates: map[string]any{
				"codex_usage_updated_at": now.Format(time.RFC3339Nano),
				"codex_5h_used_percent":  40.0,
				"codex_5h_reset_at":      now.Add(2 * time.Hour).Format(time.RFC3339),
				"codex_7d_used_percent":  test.used7d,
				"codex_7d_reset_at":      sevenDayReset.Format(time.RFC3339),
			}}
			service := NewOpenAIQuotaAutoResetService(repo, quota, autoResetTestRecoverer{}, nil, nil, nil, nil)

			require.NoError(t, service.evaluateAccount(context.Background(), test.account.ID))
			require.Equal(t, test.wantQueries, quota.queryCalls.Load())
			limits := repo.rateLimitsForTest()
			if test.wantLimited {
				require.Len(t, limits, 1)
				require.True(t, limits[0].Equal(sevenDayReset), "rate limit must last until the used-up window resets")
			} else {
				require.Empty(t, limits)
			}

			require.NoError(t, service.evaluateAccount(context.Background(), test.account.ID))
			require.Equal(t, test.wantQueries, quota.queryCalls.Load(), "a refreshed account must not be queried again within the interval")
		})
	}
}
