package cipherclient

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"time"
)

const (
	policyRetryBudgetEnv = "CIPHER_POLICY_STALE_RETRY_BUDGET"
	policyRetryDefault   = 5 * time.Minute
	policyRetryMin       = 3 * time.Minute
	policyRetryMax       = time.Hour
)

var errPolicyRetryBudget = errors.New("policy-stale retry budget exhausted")

func IsPolicyStale(status int, code string) bool {
	return status == http.StatusServiceUnavailable && code == "POLICY_STALE"
}

type PolicyRetry struct {
	started  time.Time
	deadline time.Time
	step     time.Duration
	retries  int
}

func NewPolicyRetry() PolicyRetry {
	return PolicyRetry{started: time.Now()}
}

func (r *PolicyRetry) Context(ctx context.Context) (context.Context, context.CancelFunc) {
	budget, err := time.ParseDuration(os.Getenv(policyRetryBudgetEnv))
	if err != nil || budget < policyRetryMin || budget > policyRetryMax {
		budget = policyRetryDefault
	}
	r.deadline = r.started.Add(budget)
	return context.WithDeadlineCause(ctx, r.deadline, errPolicyRetryBudget)
}

func (r *PolicyRetry) Wait(ctx context.Context, after time.Duration, log *slog.Logger, operation string) error {
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	r.step = min(max(2*r.step, 500*time.Millisecond), 8*time.Second)
	half := r.step / 2
	delay := max(after, half+time.Duration(rand.Int64N(int64(half))))
	if deadline, ok := ctx.Deadline(); ok && !deadline.Before(r.deadline) && delay >= time.Until(r.deadline) {
		return errPolicyRetryBudget
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
	}
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	r.retries++
	if log == nil {
		log = slog.Default()
	}
	log.WarnContext(ctx, "retrying after HTTP 503 POLICY_STALE", "operation", operation, "retry", r.retries, "wait", delay)
	return nil
}

type policyStaleRefusal interface {
	PolicyStaleRetryAfter() (time.Duration, bool)
}

func RetryPolicyStale[T any](ctx context.Context, log *slog.Logger, operation string, call func(context.Context) (T, error)) (T, error) {
	retry := NewPolicyRetry()
	var stale error
	for {
		value, err := call(ctx)
		if err == nil {
			return value, nil
		}
		var refusal policyStaleRefusal
		if !errors.As(err, &refusal) {
			if stale != nil && ctx.Err() != nil && errors.Is(err, ctx.Err()) {
				return value, fmt.Errorf("%w: %w", context.Cause(ctx), stale)
			}
			return value, err
		}
		delay, ok := refusal.PolicyStaleRetryAfter()
		if !ok {
			return value, err
		}
		if stale == nil {
			var cancel context.CancelFunc
			ctx, cancel = retry.Context(ctx)
			defer cancel()
		}
		stale = err
		if err := retry.Wait(ctx, delay, log, operation); err != nil {
			return value, fmt.Errorf("%w: %w", err, stale)
		}
	}
}
