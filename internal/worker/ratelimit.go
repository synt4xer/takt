package worker

import (
	"context"
	"math/rand"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	MaxRateLimitRetries                 = 3
	DefaultRateLimitEscalationThreshold = 2
	RateLimitBaseBackoff                = 5 * time.Second
	RateLimitMaxBackoff                 = 60 * time.Second
	RateLimitRecoveryGrace              = 60 * time.Second
)

type runnerLimitState struct {
	activeLimit    int
	consecutive429 int
	cooldownUntil  time.Time
	nextRecoveryAt time.Time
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
	nextRecoveryAt time.Time
	recoveryGrace  time.Duration
	now            func() time.Time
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
		recoveryGrace:  RateLimitRecoveryGrace,
		now:            time.Now,
		runnerStates:   make(map[string]*runnerLimitState),
		runnerInFlight: make(map[string]int),
	}
	rl.cond = sync.NewCond(&rl.mu)
	return rl
}

func (rl *RateLimiter) clockNow() time.Time {
	if rl.now != nil {
		return rl.now()
	}
	return time.Now()
}

func (rl *RateLimiter) recoveryGraceDuration() time.Duration {
	if rl.recoveryGrace > 0 {
		return rl.recoveryGrace
	}
	return RateLimitRecoveryGrace
}

// SetRecoveryGrace configures the half-open recovery grace period used for both
// global and per-runner additive increases. Values <= 0 reset the default.
func (rl *RateLimiter) SetRecoveryGrace(grace time.Duration) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if grace <= 0 {
		grace = RateLimitRecoveryGrace
	}
	rl.recoveryGrace = grace
}

// SetClock overrides the limiter clock for deterministic tests. Pass nil to restore time.Now.
func (rl *RateLimiter) SetClock(now func() time.Time) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if now == nil {
		now = time.Now
	}
	rl.now = now
}

func recoverySteps(now, next time.Time, grace time.Duration) int {
	if grace <= 0 {
		grace = RateLimitRecoveryGrace
	}
	steps := int(now.Sub(next)/grace) + 1
	if steps < 1 {
		return 1
	}
	return steps
}

func (rl *RateLimiter) recoverGlobalLocked(now time.Time) {
	if rl.activeLimit >= rl.maxConcurrency || rl.nextRecoveryAt.IsZero() || now.Before(rl.nextRecoveryAt) {
		return
	}
	grace := rl.recoveryGraceDuration()
	steps := recoverySteps(now, rl.nextRecoveryAt, grace)
	nextLimit := rl.activeLimit + steps
	if nextLimit >= rl.maxConcurrency {
		rl.activeLimit = rl.maxConcurrency
		rl.consecutive429 = 0
		rl.cooldownUntil = time.Time{}
		rl.nextRecoveryAt = time.Time{}
	} else {
		rl.activeLimit = nextLimit
		rl.nextRecoveryAt = rl.nextRecoveryAt.Add(time.Duration(steps) * grace)
		rl.consecutive429 = 0
	}
	rl.cond.Broadcast()
}

func (rl *RateLimiter) recoverRunnerLocked(state *runnerLimitState, now time.Time) {
	if state.activeLimit >= rl.maxConcurrency || state.nextRecoveryAt.IsZero() || now.Before(state.nextRecoveryAt) {
		return
	}
	grace := rl.recoveryGraceDuration()
	steps := recoverySteps(now, state.nextRecoveryAt, grace)
	nextLimit := state.activeLimit + steps
	if nextLimit >= rl.maxConcurrency {
		state.activeLimit = rl.maxConcurrency
		state.consecutive429 = 0
		state.cooldownUntil = time.Time{}
		state.nextRecoveryAt = time.Time{}
	} else {
		state.activeLimit = nextLimit
		state.nextRecoveryAt = state.nextRecoveryAt.Add(time.Duration(steps) * grace)
		state.consecutive429 = 0
	}
	rl.cond.Broadcast()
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
	rl.recoverGlobalLocked(rl.clockNow())
	return rl.activeLimit
}

// ActiveLimitForRunner returns the adaptive concurrency limit for runner.
func (rl *RateLimiter) ActiveLimitForRunner(runner string) int {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if runner == "" {
		rl.recoverGlobalLocked(rl.clockNow())
		return rl.activeLimit
	}
	state := rl.runnerStateLocked(runner)
	rl.recoverRunnerLocked(state, rl.clockNow())
	return state.activeLimit
}

func waitCooldownContext(ctx context.Context, nowFn func() time.Time, untilFn func() time.Time) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if nowFn == nil {
		nowFn = time.Now
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		wait := untilFn().Sub(nowFn())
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
	return waitCooldownContext(ctx, rl.clockNow, func() time.Time {
		rl.mu.Lock()
		defer rl.mu.Unlock()
		rl.recoverGlobalLocked(rl.clockNow())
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
	return waitCooldownContext(ctx, rl.clockNow, func() time.Time {
		rl.mu.Lock()
		defer rl.mu.Unlock()
		state := rl.runnerStateLocked(runner)
		rl.recoverRunnerLocked(state, rl.clockNow())
		return state.cooldownUntil
	})
}

// AcquireSlot blocks until an execution slot is available under ActiveLimit.
func (rl *RateLimiter) AcquireSlot() {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	for {
		rl.recoverGlobalLocked(rl.clockNow())
		if rl.inFlight < rl.activeLimit {
			break
		}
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
		rl.recoverRunnerLocked(state, rl.clockNow())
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

var (
	retryAfterHeaderRe = regexp.MustCompile(`(?i)["']?retry[-_\s]*after["']?\s*[:=]?\s*`)
	retryAfterPhraseRe = regexp.MustCompile(`(?i)(?:try\s+again|retry)\s+(?:in|after)\s+`)
	retryBareRe        = regexp.MustCompile(`(?i)\bretry\s+`)
	httpDateRe         = regexp.MustCompile(`(?i)(?:[A-Za-z]{3},\s+\d{1,2}\s+[A-Za-z]{3}\s+\d{4}\s+\d{2}:\d{2}:\d{2}\s+(?:GMT|UTC)|[A-Za-z]+,\s+\d{1,2}-[A-Za-z]{3}-\d{2}\s+\d{2}:\d{2}:\d{2}\s+(?:GMT|UTC)|[A-Za-z]{3}\s+[A-Za-z]{3}\s+\d{1,2}\s+\d{2}:\d{2}:\d{2}\s+\d{4})`)
	leadingDurationRe  = regexp.MustCompile(`(?i)^\s*["']?(\d+(?:\.\d+)?)\s*(ns|us|µs|ms|seconds?|secs?|s|minutes?|mins?|m|hours?|hrs?|h)?\b`)
)

func retryAfterUnit(unit string) (time.Duration, bool) {
	switch strings.ToLower(strings.TrimSpace(unit)) {
	case "ns":
		return time.Nanosecond, true
	case "us", "µs":
		return time.Microsecond, true
	case "ms":
		return time.Millisecond, true
	case "s", "sec", "secs", "second", "seconds":
		return time.Second, true
	case "m", "min", "mins", "minute", "minutes":
		return time.Minute, true
	case "h", "hr", "hrs", "hour", "hours":
		return time.Hour, true
	default:
		return 0, false
	}
}

func parseLeadingDuration(s string) (time.Duration, bool) {
	s = strings.TrimLeft(s, " \t\r\n\"'")
	if s == "" {
		return 0, false
	}
	token := s
	if idx := strings.IndexAny(token, " \t\r\n\"',;)"); idx >= 0 {
		token = token[:idx]
	}
	token = strings.TrimRight(token, ".,:;)")
	if token != "" {
		if d, err := time.ParseDuration(token); err == nil {
			if d < 0 {
				return 0, false
			}
			return d, true
		}
	}
	m := leadingDurationRe.FindStringSubmatch(s)
	if m == nil {
		return 0, false
	}
	val, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, false
	}
	unit := time.Second
	if m[2] != "" {
		var ok bool
		unit, ok = retryAfterUnit(m[2])
		if !ok {
			return 0, false
		}
	}
	d := time.Duration(val * float64(unit))
	if d < 0 {
		return 0, false
	}
	return d, true
}

func parseRetryToken(s string) (time.Duration, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	if dateMatch := httpDateRe.FindString(s); dateMatch != "" {
		if t, err := http.ParseTime(dateMatch); err == nil {
			delta := t.Sub(time.Now())
			if delta < 0 {
				delta = 0
			}
			return delta, true
		}
	}
	return parseLeadingDuration(s)
}

// ParseRetryAfter extracts a retry delay from common 429 error messages,
// including Retry-After seconds, HTTP-date values, and duration hints such as
// "retry 30s" or "try again in 12s".
func ParseRetryAfter(errText string) (time.Duration, bool) {
	text := strings.TrimSpace(errText)
	if text == "" {
		return 0, false
	}
	patterns := []*regexp.Regexp{retryAfterHeaderRe, retryAfterPhraseRe, retryBareRe}
	for _, re := range patterns {
		for _, loc := range re.FindAllStringIndex(text, -1) {
			if loc[1] >= len(text) {
				continue
			}
			if d, ok := parseRetryToken(text[loc[1]:]); ok {
				return d, true
			}
		}
	}
	return 0, false
}

func clampRetryAfterHint(d time.Duration) time.Duration {
	if d < 0 {
		return 0
	}
	if d > RateLimitMaxBackoff {
		return RateLimitMaxBackoff
	}
	return d
}

func (rl *RateLimiter) recordRateLimitLocked(hint *time.Duration) time.Duration {
	now := rl.clockNow()
	rl.recoverGlobalLocked(now)
	rl.consecutive429++
	if rl.activeLimit > 1 {
		rl.activeLimit = rl.activeLimit / 2
		if rl.activeLimit < 1 {
			rl.activeLimit = 1
		}
	}
	backoff := rateLimitBackoff(rl.consecutive429)
	if hint != nil {
		backoff = clampRetryAfterHint(*hint)
	}
	until := now.Add(backoff)
	if until.After(rl.cooldownUntil) {
		rl.cooldownUntil = until
	}
	rl.nextRecoveryAt = rl.cooldownUntil.Add(rl.recoveryGraceDuration())
	return backoff
}

func (rl *RateLimiter) recordRunnerRateLimitLocked(runner string, hint *time.Duration) (time.Duration, int) {
	state := rl.runnerStateLocked(runner)
	now := rl.clockNow()
	rl.recoverRunnerLocked(state, now)
	state.consecutive429++
	if state.activeLimit > 1 {
		state.activeLimit = state.activeLimit / 2
		if state.activeLimit < 1 {
			state.activeLimit = 1
		}
	}
	backoff := rateLimitBackoff(state.consecutive429)
	if hint != nil {
		backoff = clampRetryAfterHint(*hint)
	}
	until := now.Add(backoff)
	if until.After(state.cooldownUntil) {
		state.cooldownUntil = until
	}
	state.nextRecoveryAt = state.cooldownUntil.Add(rl.recoveryGraceDuration())
	rl.cond.Broadcast()
	return backoff, state.consecutive429
}

// RecordRateLimit halves ActiveLimit, sets jittered exponential cooldown, and returns backoff duration.
func (rl *RateLimiter) RecordRateLimit() time.Duration {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	return rl.recordRateLimitLocked(nil)
}

// RecordRunnerRateLimit halves runner's ActiveLimit, sets its cooldown, and returns backoff and consecutive 429 count.
func (rl *RateLimiter) RecordRunnerRateLimit(runner string) (time.Duration, int) {
	if runner == "" {
		rl.mu.Lock()
		defer rl.mu.Unlock()
		backoff := rl.recordRateLimitLocked(nil)
		return backoff, rl.consecutive429
	}
	rl.mu.Lock()
	defer rl.mu.Unlock()
	return rl.recordRunnerRateLimitLocked(runner, nil)
}

// RecordRunnerRateLimitWithHint behaves like RecordRunnerRateLimit but honors a
// Retry-After/duration hint parsed from errText when present.
func (rl *RateLimiter) RecordRunnerRateLimitWithHint(runner, errText string) (time.Duration, int) {
	var hint *time.Duration
	if parsed, ok := ParseRetryAfter(errText); ok {
		bounded := clampRetryAfterHint(parsed)
		hint = &bounded
	}
	if runner == "" {
		rl.mu.Lock()
		defer rl.mu.Unlock()
		backoff := rl.recordRateLimitLocked(hint)
		return backoff, rl.consecutive429
	}
	rl.mu.Lock()
	defer rl.mu.Unlock()
	return rl.recordRunnerRateLimitLocked(runner, hint)
}

// ConsecutiveRateLimits returns the current consecutive 429 count for runner.
func (rl *RateLimiter) ConsecutiveRateLimits(runner string) int {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if runner == "" {
		rl.recoverGlobalLocked(rl.clockNow())
		return rl.consecutive429
	}
	state := rl.runnerStateLocked(runner)
	rl.recoverRunnerLocked(state, rl.clockNow())
	return state.consecutive429
}

// CooldownUntilForRunner returns runner's current cooldown expiry time.
func (rl *RateLimiter) CooldownUntilForRunner(runner string) time.Time {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if runner == "" {
		rl.recoverGlobalLocked(rl.clockNow())
		return rl.cooldownUntil
	}
	state := rl.runnerStateLocked(runner)
	rl.recoverRunnerLocked(state, rl.clockNow())
	return state.cooldownUntil
}

// RecordSuccess resets consecutive 429 count and restores ActiveLimit to maxConcurrency.
func (rl *RateLimiter) RecordSuccess() {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	rl.consecutive429 = 0
	rl.nextRecoveryAt = time.Time{}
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
	state.nextRecoveryAt = time.Time{}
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
