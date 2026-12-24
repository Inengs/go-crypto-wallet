package ledger

import (
	"context"
	"errors"
	"math/rand/v2"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

const (
	retryMaxAttempts = 5
	retryBaseDelay   = 10 * time.Millisecond
	retryMaxDelay    = 250 * time.Millisecond
)

type retryPolicy struct {
	maxAttempts int
	baseDelay   time.Duration
	maxDelay    time.Duration
	sleep       func(context.Context, time.Duration) error
	jitter      func(time.Duration) time.Duration
}

func withRetry(ctx context.Context, operation func(context.Context) error) error {
	return retryWithPolicy(ctx, defaultRetryPolicy(), operation)
}

func defaultRetryPolicy() retryPolicy {
	return retryPolicy{
		maxAttempts: retryMaxAttempts,
		baseDelay:   retryBaseDelay,
		maxDelay:    retryMaxDelay,
		sleep:       sleepContext,
		jitter:      jitterDelay,
	}
}

func retryWithPolicy(ctx context.Context, policy retryPolicy, operation func(context.Context) error) error {
	if policy.maxAttempts < 1 {
		return errors.New("retry max attempts must be positive")
	}
	for attempt := 1; attempt <= policy.maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := operation(ctx)
		if err == nil || !isRetryable(err) {
			return err
		}
		if attempt == policy.maxAttempts {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		delay := exponentialDelay(policy.baseDelay, policy.maxDelay, attempt)
		if policy.jitter != nil {
			delay = policy.jitter(delay)
		}
		if err := policy.sleep(ctx, delay); err != nil {
			return err
		}
	}
	return nil
}

func isRetryable(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	return pgErr.Code == "40001" || pgErr.Code == "40P01"
}

func exponentialDelay(base, maximum time.Duration, attempt int) time.Duration {
	delay := base
	for i := 1; i < attempt && delay < maximum; i++ {
		if delay > maximum/2 {
			return maximum
		}
		delay *= 2
	}
	if delay > maximum {
		return maximum
	}
	return delay
}

func jitterDelay(delay time.Duration) time.Duration {
	if delay <= 1 {
		return delay
	}
	half := int64(delay / 2)
	return time.Duration(half + rand.Int64N(int64(delay)-half+1))
}

func sleepContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
