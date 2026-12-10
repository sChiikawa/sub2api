//go:build unit

package handler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func newSameAccountRetryFallbackContext(owner int64) *gin.Context {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	if owner > 0 {
		failure := &service.UpstreamFailoverError{RetryableOnSameAccount: true}
		c.Request = c.Request.WithContext(service.WithOpenAISameAccountRetry(c.Request.Context(), owner, failure))
	}
	return c
}

func TestAbandonOpenAISameAccountRetry(t *testing.T) {
	ownerUnavailable := fmt.Errorf("%w: same-account retry owner unavailable", service.ErrNoAvailableAccounts)

	t.Run("owner unavailable drops the pin so selection can switch", func(t *testing.T) {
		c := newSameAccountRetryFallbackContext(7)
		require.True(t, abandonOpenAISameAccountRetry(c, ownerUnavailable, zap.NewNop()))
		require.Zero(t, service.OpenAISameAccountRetryOwner(c.Request.Context()))
		// 固定已清掉：同一个错误不会再次触发重选，避免空转。
		require.False(t, abandonOpenAISameAccountRetry(c, ownerUnavailable, zap.NewNop()))
	})

	t.Run("no pin leaves the selection error to the caller", func(t *testing.T) {
		c := newSameAccountRetryFallbackContext(0)
		require.False(t, abandonOpenAISameAccountRetry(c, ownerUnavailable, zap.NewNop()))
	})

	t.Run("other errors keep the pin", func(t *testing.T) {
		c := newSameAccountRetryFallbackContext(7)
		require.False(t, abandonOpenAISameAccountRetry(c, errors.New("redis unavailable"), zap.NewNop()))
		require.False(t, abandonOpenAISameAccountRetry(c, nil, zap.NewNop()))
		require.Equal(t, int64(7), service.OpenAISameAccountRetryOwner(c.Request.Context()))
	})

	t.Run("canceled request is not reselected", func(t *testing.T) {
		c := newSameAccountRetryFallbackContext(7)
		ctx, cancel := context.WithCancel(c.Request.Context())
		c.Request = c.Request.WithContext(ctx)
		cancel()
		require.False(t, abandonOpenAISameAccountRetry(c, ownerUnavailable, zap.NewNop()))
		require.Equal(t, int64(7), service.OpenAISameAccountRetryOwner(c.Request.Context()))
	})
}
