package handler

import (
	"errors"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

// abandonOpenAISameAccountRetry 处理「同账号重试固定的原账号已经选不中」的情况。
//
// 同账号重试把请求固定在原账号上，调度器在固定生效时只认这一个账号：原账号在
// 重试等待期间变得不可用（重试窗口刚好到期、被限流或停调度、被运行期封禁、
// 被 BPS 优先规则让出等）时，它返回「无可用账号」而不会改选别的账号。这时本次
// 请求还没有排除过任何账号，调用方会把它当成整个分组无号，返回
// 503 Service temporarily unavailable，尽管分组里还有可调度的账号。
//
// 返回 true 表示已放弃这次重试固定，调用方应直接重新选号，由普通选号换到其他
// 可用账号。这里不排除原账号：仍须留在原账号的请求（续接上一轮、会话强绑定）
// 会被选回它，或按原有规则报错。固定清掉后不会再次进入本分支，重选失败时走
// 原有的无可用账号处理。
func abandonOpenAISameAccountRetry(c *gin.Context, err error, reqLog *zap.Logger) bool {
	if c == nil || c.Request == nil || err == nil {
		return false
	}
	ctx := c.Request.Context()
	owner := service.OpenAISameAccountRetryOwner(ctx)
	if owner <= 0 || ctx.Err() != nil || !errors.Is(err, service.ErrNoAvailableAccounts) {
		return false
	}
	if reqLog != nil {
		reqLog.Info("openai.same_account_retry_owner_unavailable",
			zap.Int64("account_id", owner),
			zap.Error(err),
		)
	}
	c.Request = c.Request.WithContext(service.WithOpenAISameAccountRetry(ctx, 0, nil))
	return true
}
