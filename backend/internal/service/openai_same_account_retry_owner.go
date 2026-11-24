package service

import "context"

// OpenAISameAccountRetryOwner returns the account a same-account retry is
// pinned to, or 0 when the request may be scheduled normally.
func OpenAISameAccountRetryOwner(ctx context.Context) int64 {
	return openAISameAccountRetryFromContext(ctx).accountID
}
