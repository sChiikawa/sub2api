package service

import (
	"context"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestOpenAIWaitOrderWithOverflowAppendsPeers(t *testing.T) {
	top := openAIAccountCandidateScore{
		account:   &Account{ID: 1, Platform: PlatformOpenAI, Status: StatusActive, Schedulable: true, Concurrency: 1},
		loadInfo:  &AccountLoadInfo{AccountID: 1, CurrentConcurrency: 1, LoadRate: 100},
		loadKnown: true,
	}
	overflow := openAIAccountCandidateScore{
		account:   &Account{ID: 2, Platform: PlatformOpenAI, Status: StatusActive, Schedulable: true, Concurrency: 1},
		loadInfo:  &AccountLoadInfo{AccountID: 2, CurrentConcurrency: 1, LoadRate: 100},
		loadKnown: true,
	}
	plan := openAIAccountLoadPlan{
		selectionOrder: []openAIAccountCandidateScore{top},
		candidates:     []openAIAccountCandidateScore{top, overflow},
		topK:           1,
	}

	order := openAIWaitOrderWithOverflow(plan)
	require.Len(t, order, 2)
	require.Equal(t, int64(1), order[0].account.ID)
	require.Equal(t, int64(2), order[1].account.ID)

	plan.includeOverflowFallback = true
	require.Nil(t, openAIWaitOrderWithOverflow(plan))
}

func TestFinishLoadBalanceSelectionFallback_WaitsOnOverflowWhenTopKIneligible(t *testing.T) {
	topK := &Account{
		ID: 101, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Status: StatusError, Schedulable: true, Concurrency: 1,
	}
	overflow := &Account{
		ID: 102, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Status: StatusActive, Schedulable: true, Concurrency: 1,
	}
	cfg := &config.Config{}
	cfg.Gateway.Scheduling.FallbackWaitTimeout = 0
	cfg.Gateway.Scheduling.FallbackMaxWaiting = 10
	scheduler := &defaultOpenAIAccountScheduler{service: &OpenAIGatewayService{
		accountRepo: schedulerTestOpenAIAccountRepo{accounts: []Account{*topK, *overflow}},
		cfg:         cfg,
	}}
	req := OpenAIAccountScheduleRequest{Platform: PlatformOpenAI, RequestedModel: "gpt-5.1"}
	topScore := openAIAccountCandidateScore{
		account: topK, loadInfo: &AccountLoadInfo{AccountID: 101, CurrentConcurrency: 1}, loadKnown: true,
	}
	overflowScore := openAIAccountCandidateScore{
		account: overflow, loadInfo: &AccountLoadInfo{AccountID: 102, CurrentConcurrency: 1}, loadKnown: true,
	}

	selection, _, _, _, err := scheduler.finishLoadBalanceSelectionFallback(
		context.Background(),
		req,
		openAIAccountLoadSelectionAttempt{selectionOrder: []openAIAccountCandidateScore{topScore}},
		newOpenAISelectionProbeBudget(),
		openAISelectionFilterStats{},
	)
	require.Error(t, err)
	require.Nil(t, selection)
	require.ErrorIs(t, err, ErrNoAvailableAccounts)

	selection, _, _, _, err = scheduler.finishLoadBalanceSelectionFallback(
		context.Background(),
		req,
		openAIAccountLoadSelectionAttempt{
			selectionOrder: []openAIAccountCandidateScore{topScore},
			waitOrder:      []openAIAccountCandidateScore{topScore, overflowScore},
		},
		newOpenAISelectionProbeBudget(),
		openAISelectionFilterStats{},
	)
	require.NoError(t, err)
	require.NotNil(t, selection)
	require.False(t, selection.Acquired)
	require.NotNil(t, selection.WaitPlan)
	require.Equal(t, int64(102), selection.WaitPlan.AccountID)
}

func TestTrySelectByLoadBalancePool_SetsWaitOrderBeyondTopK(t *testing.T) {
	resetOpenAIAdvancedSchedulerSettingCacheForTest()
	defer resetOpenAIAdvancedSchedulerSettingCacheForTest()

	accounts := []*Account{
		{ID: 301, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, Concurrency: 1, Priority: 0},
		{ID: 302, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, Concurrency: 1, Priority: 5},
	}
	cfg := &config.Config{}
	cfg.Gateway.OpenAIWS.LBTopK = 1
	cfg.Gateway.OpenAIWS.SchedulerScoreWeights.Priority = 1
	cfg.Gateway.OpenAIWS.SchedulerScoreWeights.Load = 1
	concurrencyCache := schedulerTestConcurrencyCache{
		loadMap: map[int64]*AccountLoadInfo{
			301: {AccountID: 301, CurrentConcurrency: 1, LoadRate: 100},
			302: {AccountID: 302, CurrentConcurrency: 1, LoadRate: 100},
		},
		acquireResults: map[int64]bool{301: false, 302: false},
	}
	scheduler := &defaultOpenAIAccountScheduler{service: &OpenAIGatewayService{
		accountRepo:        schedulerTestOpenAIAccountRepo{accounts: []Account{*accounts[0], *accounts[1]}},
		cfg:                cfg,
		concurrencyService: NewConcurrencyService(concurrencyCache),
		rateLimitService:   newOpenAIAdvancedSchedulerRateLimitService("true"),
	}}

	attempt := scheduler.trySelectByLoadBalancePool(
		context.Background(),
		OpenAIAccountScheduleRequest{Platform: PlatformOpenAI, RequestedModel: "gpt-5.1"},
		accounts,
		map[int64]*AccountLoadInfo{
			301: {AccountID: 301, CurrentConcurrency: 1, LoadRate: 100},
			302: {AccountID: 302, CurrentConcurrency: 1, LoadRate: 100},
		},
		newOpenAISelectionProbeBudget(),
	)
	require.NoError(t, attempt.err)
	require.Nil(t, attempt.result)
	require.Len(t, attempt.selectionOrder, 1)
	require.Equal(t, int64(301), attempt.selectionOrder[0].account.ID)
	require.Len(t, attempt.waitOrder, 2)
	require.Equal(t, int64(301), attempt.waitOrder[0].account.ID)
	require.Equal(t, int64(302), attempt.waitOrder[1].account.ID)
}
