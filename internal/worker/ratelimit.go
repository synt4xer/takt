package worker

import (
	"context"
	"math/rand"
	"strings"
	"sync"
	"time"
)

const (
	MaxRateLimitRetries                 = 3
	DefaultRateLimitEscalationThreshold = 2
	RateLimitBaseBackoff                = 5 * time.Second
	RateLimitMaxBackoff                 = 60 * time.Second
)

type runnerLimitState struct {
	activeLimit    int
	consecutive429 int
	cooldownUntil  time.Time
}

// RateLimiter bounds global concurrency and tracks per-runner 429 cooldown state.
type RateLimiter struct {
	mu             sync.Mutex
	cond           *sync.Cond
	maxConcurrency int
	activeLimit    int
	inFlight       int
	consecutive429 int
	cooldownUntil  time.Time
	runnerStates   map[string]*runnerLimitState
	runnerInFlight map[string]int
}

// NewRateLimiter creates a RateLimiter bounded by maxConcurrency (>= 1).
func NewRateLimiter(maxConcurrency int) *RateLimiter {
	if maxConcurrency < 1 {
		maxConcurrency = 1
	}
	rl := &RateLimiter{
		maxConcurrency: maxConcurrency,
		activeLimit:    maxConcurrency,
		runnerStates:   make(map[string]*runnerLimitState),
		runnerInFlight: make(map[string]int),
	}
	rl.cond = sync.NewCond(&rl.mu)
	return rl
}

func (rl *RateLimiter) runnerStateLocked(runner string) *runnerLimitState {
	state, ok := rl.runnerStates[runner]
	if !ok {
		state = &runnerLimitState{activeLimit: rl.maxConcurrency}
		rl.runnerStates[runner] = state
	}
	return state
}

// ActiveLimit returns the current adaptive concurrency limit.
func (rl *RateLimiter) ActiveLimit() int {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	return rl.activeLimit
}

// ActiveLimitForRunner returns the adaptive concurrency limit for runner.
func (rl *RateLimiter) ActiveLimitForRunner(runner string) int {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if runner == "" {
		return rl.activeLimit
	}
	return rl.runnerStateLocked(runner).activeLimit
}

func waitCooldownContext(ctx context.Context, untilFn func() time.Time) error {
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		wait := time.Until(untilFn())
		if wait <= 0 {
			return nil
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// WaitIfCoolingDown blocks until any active rate-limit cooldown expires.
func (rl *RateLimiter) WaitIfCoolingDown() {
	_ = rl.WaitIfCoolingDownContext(context.Background())
}

// WaitIfCoolingDownContext blocks until any active rate-limit cooldown expires or ctx is canceled.
func (rl *RateLimiter) WaitIfCoolingDownContext(ctx context.Context) error {
	return waitCooldownContext(ctx, func() time.Time {
		rl.mu.Lock()
		defer rl.mu.Unlock()
		return rl.cooldownUntil
	})
}

// WaitIfRunnerCoolingDown blocks until runner's cooldown expires without blocking other runners.
func (rl *RateLimiter) WaitIfRunnerCoolingDown(runner string) {
	_ = rl.WaitIfRunnerCoolingDownContext(context.Background(), runner)
}

// WaitIfRunnerCoolingDownContext blocks until runner's cooldown expires or ctx is canceled.
func (rl *RateLimiter) WaitIfRunnerCoolingDownContext(ctx context.Context, runner string) error {
	if runner == "" {
		return rl.WaitIfCoolingDownContext(ctx)
	}
	return waitCooldownContext(ctx, func() time.Time {
		rl.mu.Lock()
		defer rl.mu.Unlock()
		return rl.runnerStateLocked(runner).cooldownUntil
	})
}

// AcquireSlot blocks until an execution slot is available under ActiveLimit.
func (rl *RateLimiter) AcquireSlot() {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	for rl.inFlight >= rl.activeLimit {
		rl.cond.Wait()
	}
	rl.inFlight++
}

// AcquireSlotForRunner blocks until global and per-runner capacity is available.
func (rl *RateLimiter) AcquireSlotForRunner(runner string) {
	_ = rl.AcquireSlotForRunnerContext(context.Background(), runner)
}

// AcquireSlotForRunnerContext blocks until global and per-runner capacity is available or ctx is canceled.
func (rl *RateLimiter) AcquireSlotForRunnerContext(ctx context.Context, runner string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() {
		rl.mu.Lock()
		rl.cond.Broadcast()
		rl.mu.Unlock()
	})
	defer stop()

	rl.mu.Lock()
	defer rl.mu.Unlock()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		state := rl.runnerStateLocked(runner)
		if rl.inFlight < rl.maxConcurrency && rl.runnerInFlight[runner] < state.activeLimit {
			break
		}
		rl.cond.Wait()
	}
	rl.inFlight++
	rl.runnerInFlight[runner]++
	return nil
}

// ReleaseSlot releases an acquired execution slot.
func (rl *RateLimiter) ReleaseSlot() {
	rl.mu.Lock()
	if rl.inFlight > 0 {
		rl.inFlight--
	}
	rl.cond.Broadcast()
	rl.mu.Unlock()
}

// ReleaseSlotForRunner releases a slot acquired for runner.
func (rl *RateLimiter) ReleaseSlotForRunner(runner string) {
	rl.mu.Lock()
	if rl.inFlight > 0 {
		rl.inFlight--
	}
	if rl.runnerInFlight[runner] > 0 {
		rl.runnerInFlight[runner]--
	}
	rl.cond.Broadcast()
	rl.mu.Unlock()
}

func rateLimitBackoff(consecutive429 int) time.Duration {
	shift := consecutive429 - 1
	if shift > 4 {
		shift = 4
	}
	backoff := RateLimitBaseBackoff * time.Duration(1<<shift)
	if backoff > RateLimitMaxBackoff {
		backoff = RateLimitMaxBackoff
	}
	jitter := time.Duration(rand.Int63n(int64(backoff/4) + 1))
	return backoff + jitter
}

// RecordRateLimit halves ActiveLimit, sets jittered exponential cooldown, and returns backoff duration.
func (rl *RateLimiter) RecordRateLimit() time.Duration {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	rl.consecutive429++
	if rl.activeLimit > 1 {
		rl.activeLimit = rl.activeLimit / 2
		if rl.activeLimit < 1 {
			rl.activeLimit = 1
		}
	}
	backoff := rateLimitBackoff(rl.consecutive429)
	until := time.Now().Add(backoff)
	if until.After(rl.cooldownUntil) {
		rl.cooldownUntil = until
	}
	return backoff
}

// RecordRunnerRateLimit halves runner's ActiveLimit, sets its cooldown, and returns backoff and consecutive 429 count.
func (rl *RateLimiter) RecordRunnerRateLimit(runner string) (time.Duration, int) {
	if runner == "" {
		backoff := rl.RecordRateLimit()
		rl.mu.Lock()
		count := rl.consecutive429
		rl.mu.Unlock()
		return backoff, count
	}
	rl.mu.Lock()
	defer rl.mu.Unlock()
	state := rl.runnerStateLocked(runner)
	state.consecutive429++
	if state.activeLimit > 1 {
		state.activeLimit = state.activeLimit / 2
		if state.activeLimit < 1 {
			state.activeLimit = 1
		}
	}
	backoff := rateLimitBackoff(state.consecutive429)
	until := time.Now().Add(backoff)
	if until.After(state.cooldownUntil) {
		state.cooldownUntil = until
	}
	rl.cond.Broadcast()
	return backoff, state.consecutive429
}

// ConsecutiveRateLimits returns the current consecutive 429 count for runner.
func (rl *RateLimiter) ConsecutiveRateLimits(runner string) int {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if runner == "" {
		return rl.consecutive429
	}
	return rl.runnerStateLocked(runner).consecutive429
}

// CooldownUntilForRunner returns runner's current cooldown expiry time.
func (rl *RateLimiter) CooldownUntilForRunner(runner string) time.Time {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if runner == "" {
		return rl.cooldownUntil
	}
	return rl.runnerStateLocked(runner).cooldownUntil
}

// RecordSuccess resets consecutive 429 count and restores ActiveLimit to maxConcurrency.
func (rl *RateLimiter) RecordSuccess() {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	rl.consecutive429 = 0
	if rl.activeLimit < rl.maxConcurrency {
		rl.activeLimit = rl.maxConcurrency
		rl.cond.Broadcast()
	}
}

// RecordRunnerSuccess resets runner's consecutive 429 count and restores its ActiveLimit.
func (rl *RateLimiter) RecordRunnerSuccess(runner string) {
	if runner == "" {
		rl.RecordSuccess()
		return
	}
	rl.mu.Lock()
	defer rl.mu.Unlock()
	state := rl.runnerStateLocked(runner)
	state.consecutive429 = 0
	state.cooldownUntil = time.Time{}
	if state.activeLimit < rl.maxConcurrency {
		state.activeLimit = rl.maxConcurrency
		rl.cond.Broadcast()
	}
}

// IsRateLimitError reports whether detail or err indicates an HTTP 429 / quota exhaustion error.
func IsRateLimitError(detail string, err error) bool {
	combined := strings.ToLower(detail)
	if err != nil {
		combined += "\n" + strings.ToLower(err.Error())
	}
	signals := []string{
		"429",
		"rate limit",
		"rate_limit",
		"too many requests",
		"quota exceeded",
		"resource_exhausted",
	}
	for _, s := range signals {
		if strings.Contains(combined, s) {
			return true
		}
	}
	return false
}
