package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

const siwcNotEligibleCode = "subscription_sharing_user_not_eligible"
const siwcUsageLimitCode = "subscription_sharing_usage_limit_exceeded"
const siwcUsageLimitMessage = "The ChatGPT user has reached their Subscription Sharing usage limit. Ask the user to try again after their usage limit resets or use an API key instead."

// The error does not include a reset time. Five hours is the shortest ChatGPT
// plan window, so the account stays out of scheduling instead of being retried
// on the next request. An explicit reset in the body or Retry-After replaces it.
const siwcUsageLimitFallbackCooldown = 5 * time.Hour
const siwcUsageLimitMaxCooldown = 8 * 24 * time.Hour
const siwcNotEligibleMessage = "ChatGPT plan usage is unavailable for the selected user, workspace, or policy. Review SIWC eligibility before trying again."

// Only inspect known error objects, never arbitrary nested strings or echoed
// request data. A 502 wrapper must retain structured evidence of the rejection.
func isSIWCEligibilityRejection(account *Account, status int, body []byte) bool {
	if !account.IsSIWCEnabled() || (status != http.StatusForbidden && status != http.StatusBadGateway) {
		return false
	}
	var payload struct {
		Error struct {
			Code          string `json:"code"`
			Type          string `json:"type"`
			Message       string `json:"message"`
			UpstreamError struct {
				Code string `json:"code"`
				Type string `json:"type"`
			} `json:"upstream_error"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return false
	}
	e := payload.Error
	if e.Code == siwcNotEligibleCode || e.Type == siwcNotEligibleCode || e.UpstreamError.Code == siwcNotEligibleCode || e.UpstreamError.Type == siwcNotEligibleCode {
		return true
	}
	// Legacy text is accepted only as a complete, unambiguous diagnostic in the
	// error message of a direct 403; it is never treated as evidence of risk flags.
	return status == http.StatusForbidden && strings.EqualFold(strings.TrimSpace(e.Message), "User is not eligible for subscription sharing.")
}

func writeSIWCEligibilityRejection(c *gin.Context, account *Account, resp *http.Response) error {
	MarkResponseCommitted(c)
	setOpsUpstreamError(c, resp.StatusCode, siwcNotEligibleCode, "")
	// Clear a previous attempt's optional detail, even when body logging is on.
	c.Set(OpsUpstreamErrorDetailKey, "")
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		ProxyID: opsUpstreamProxyID(account), ProxyName: opsUpstreamProxyName(account),
		Platform: account.Platform, AccountID: account.ID, AccountName: account.Name,
		UpstreamStatusCode: resp.StatusCode, UpstreamRequestID: resp.Header.Get("x-request-id"),
		Passthrough: true, Kind: "siwc_eligibility", Message: siwcNotEligibleCode,
	})
	body, _ := json.Marshal(gin.H{"error": gin.H{"type": "upstream_error", "code": siwcNotEligibleCode, "message": siwcNotEligibleMessage}})
	if !writeOpenAICompactSSEBridge(c, http.StatusBadGateway, body) {
		writeOpenAIPassthroughErrorHeaders(c.Writer.Header(), nil)
		c.Data(http.StatusBadGateway, "application/json; charset=utf-8", body)
	}
	return errors.New("SIWC eligibility rejected: " + siwcNotEligibleCode)
}

type siwcUsageErrorObject struct {
	Code            string          `json:"code"`
	Type            string          `json:"type"`
	Message         string          `json:"message"`
	ResetsAt        json.RawMessage `json:"resets_at"`
	ResetsInSeconds json.RawMessage `json:"resets_in_seconds"`
	UpstreamError   struct {
		Code string `json:"code"`
		Type string `json:"type"`
	} `json:"upstream_error"`
}

func siwcUsageNumber(raw json.RawMessage) float64 {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return 0
	}
	var number float64
	if json.Unmarshal(raw, &number) == nil {
		return number
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		if parsed, err := strconv.ParseFloat(strings.TrimSpace(text), 64); err == nil {
			return parsed
		}
	}
	return 0
}

func siwcUsageErrorObjects(body []byte) []siwcUsageErrorObject {
	var payload struct {
		Error    siwcUsageErrorObject `json:"error"`
		Response struct {
			Error siwcUsageErrorObject `json:"error"`
		} `json:"response"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return nil
	}
	return []siwcUsageErrorObject{payload.Error, payload.Response.Error}
}

func siwcUsageErrorIsLimit(err siwcUsageErrorObject) bool {
	for _, value := range []string{err.Code, err.Type, err.UpstreamError.Code, err.UpstreamError.Type} {
		if strings.EqualFold(strings.TrimSpace(value), siwcUsageLimitCode) {
			return true
		}
	}
	return strings.TrimSpace(err.Message) == siwcUsageLimitMessage
}

// siwcSubscriptionUsageLimited reports the ChatGPT plan usage cap.
// Eligibility is not a window: it disables scheduling instead of cooling.
func siwcSubscriptionUsageLimited(body []byte) bool {
	for _, err := range siwcUsageErrorObjects(body) {
		if siwcUsageErrorIsLimit(err) {
			return true
		}
	}
	return false
}

func siwcUsageLimitResetAt(headers http.Header, body []byte, now time.Time) time.Time {
	within := func(reset time.Time) bool {
		return reset.After(now.Add(time.Second)) && reset.Before(now.Add(siwcUsageLimitMaxCooldown))
	}
	for _, err := range siwcUsageErrorObjects(body) {
		if !siwcUsageErrorIsLimit(err) {
			continue
		}
		if resetsAt := siwcUsageNumber(err.ResetsAt); resetsAt > 0 && within(time.Unix(int64(resetsAt), 0)) {
			return time.Unix(int64(resetsAt), 0)
		}
		if resetsIn := siwcUsageNumber(err.ResetsInSeconds); resetsIn > 0 && within(now.Add(time.Duration(resetsIn)*time.Second)) {
			return now.Add(time.Duration(resetsIn) * time.Second)
		}
	}
	if reset := parseRetryAfterResetTime(headers, now); reset != nil && within(*reset) {
		return *reset
	}
	return now.Add(siwcUsageLimitFallbackCooldown)
}

// limitSIWCSubscriptionUsage parks the account until the usage window resets.
// SIWC errors otherwise return before any rate-limit handling so they cannot
// revoke the account's Codex credential; this cap still has to stop scheduling.
func (s *RateLimitService) limitSIWCSubscriptionUsage(ctx context.Context, account *Account, headers http.Header, body []byte) {
	if s == nil || s.accountRepo == nil || account == nil || account.ID <= 0 {
		return
	}
	now := time.Now()
	resetAt := siwcUsageLimitResetAt(headers, body, now)
	if account.RateLimitResetAt != nil && account.RateLimitResetAt.After(resetAt) {
		resetAt = *account.RateLimitResetAt
	}
	s.notifyAccountSchedulingBlocked(account, resetAt, "siwc_usage_limit")
	if err := s.accountRepo.SetRateLimited(ctx, account.ID, resetAt); err != nil {
		slog.Warn("siwc_usage_limit_set_failed", "account_id", account.ID, "error", err)
		return
	}
	account.RateLimitResetAt = &resetAt
	slog.Info("siwc_subscription_usage_limited", "account_id", account.ID, "reset_at", resetAt)
}

const siwcNotEligibleLegacyMessage = "User is not eligible for subscription sharing."

// siwcUserNotEligible matches only the structured eligibility code, or the
// legacy sentence when it is the whole error message. It does not scan
// arbitrary text.
func siwcUserNotEligible(body []byte) bool {
	for _, err := range siwcUsageErrorObjects(body) {
		for _, value := range []string{err.Code, err.Type, err.UpstreamError.Code, err.UpstreamError.Type} {
			if strings.EqualFold(strings.TrimSpace(value), siwcNotEligibleCode) {
				return true
			}
		}
		if strings.EqualFold(strings.TrimSpace(err.Message), siwcNotEligibleLegacyMessage) {
			return true
		}
	}
	return false
}

func (s *OpenAIGatewayService) stopSIWCEligibilityScheduling(ctx context.Context, account *Account) {
	s.stopSIWCScheduling(ctx, account, "siwc_not_eligible")
}

func (s *OpenAIGatewayService) stopSIWCAuthScheduling(ctx context.Context, account *Account) {
	s.stopSIWCScheduling(ctx, account, "siwc_token_invalid")
}

func (s *OpenAIGatewayService) stopSIWCScheduling(ctx context.Context, account *Account, reason string) {
	if s == nil || s.rateLimitService == nil || account == nil || !account.IsSIWCEnabled() {
		return
	}
	stateCtx, cancel := openAIAccountStateContext(ctx)
	defer cancel()
	s.rateLimitService.disableSIWCScheduling(stateCtx, account, reason)
}

// recoverSIWCUnauthorized refreshes a rejected SIWC access token once. A new
// token is retried on the same account. A grant the authorization server has
// rejected stops scheduling. Codex credentials stay in place.
func (s *OpenAIGatewayService) recoverSIWCUnauthorized(ctx context.Context, account *Account, usedToken string) (retry bool, permanent bool) {
	if s == nil || s.excelOAuthReauth == nil || account == nil || !account.IsSIWCEnabled() || account.AuthConnectionID != "" {
		return false, false
	}
	var cache OpenAITokenCache
	if s.openAITokenProvider != nil {
		cache = s.openAITokenProvider.tokenCache
	}
	token, err := s.excelOAuthReauth.SIWCAccessToken(ctx, account, cache)
	if err != nil {
		if isPermanentSIWCCredentialError(err) {
			s.stopSIWCAuthScheduling(ctx, account)
			return false, true
		}
		return false, false
	}
	if token != "" && token != usedToken {
		return true, false
	}
	s.stopSIWCAuthScheduling(ctx, account)
	return false, true
}

func (s *OpenAIGatewayService) recoverSIWCStreamUnauthorized(ctx context.Context, account *Account) {
	if s == nil || s.excelOAuthReauth == nil || account == nil || !account.IsSIWCEnabled() || account.AuthConnectionID != "" {
		return
	}
	var cache OpenAITokenCache
	if s.openAITokenProvider != nil {
		cache = s.openAITokenProvider.tokenCache
	}
	s.excelOAuthReauth.expireSIWCAccessToken(ctx, account, cache)
	s.recoverSIWCUnauthorized(ctx, account, "")
}

// disableSIWCScheduling turns the account's scheduling switch off. The
// restriction has no reset time, so a cooldown would schedule the account
// again while ChatGPT plan usage is still unavailable. An administrator
// re-enables scheduling. Codex credentials are left in place.
func (s *RateLimitService) disableSIWCScheduling(ctx context.Context, account *Account, reason string) {
	if s == nil || s.accountRepo == nil || account == nil || account.ID <= 0 {
		return
	}
	if strings.TrimSpace(reason) == "" {
		reason = "siwc_not_eligible"
	}
	if err := s.accountRepo.SetSchedulable(ctx, account.ID, false); err != nil {
		slog.Warn("siwc_disable_scheduling_failed", "account_id", account.ID, "reason", reason, "error", err)
		return
	}
	account.Schedulable = false
	s.notifyAccountSchedulingBlocked(account, time.Time{}, reason)
	slog.Info("siwc_scheduling_disabled", "account_id", account.ID, "reason", reason)
}
