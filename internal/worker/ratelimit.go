package worker

import (
	"math/rand"
	"strings"
	"sync"
	"time"
)

const (
	MaxRateLimitRetries  = 3
	RateLimitBaseBackoff = 5 * time.Second
	RateLimitMaxBackoff  = 60 * time.Second
)

// RateLimiter coordinates adaptive concurrency throttling and 429 cooldowns across workers.
type RateLimiter struct {
	mu             sync.Mutex
	cond           *sync.Cond
	maxConcurrency int
	activeLimit    int
	inFlight       int
	consecutive429 int
	cooldownUntil  time.Time
}

// NewRateLimiter creates a RateLimiter bounded by maxConcurrency (>= 1).
func NewRateLimiter(maxConcurrency int) *RateLimiter {
	if maxConcurrency < 1 {
		maxConcurrency = 1
	}
	rl := &RateLimiter{
		maxConcurrency: maxConcurrency,
		activeLimit:    maxConcurrency,
	}
	rl.cond = sync.NewCond(&rl.mu)
	return rl
}

// ActiveLimit returns the current adaptive concurrency limit.
func (rl *RateLimiter) ActiveLimit() int {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	return rl.activeLimit
}

// WaitIfCoolingDown blocks until any active rate-limit cooldown expires.
func (rl *RateLimiter) WaitIfCoolingDown() {
	for {
		rl.mu.Lock()
		wait := time.Until(rl.cooldownUntil)
		rl.mu.Unlock()
		if wait <= 0 {
			return
		}
		time.Sleep(wait)
	}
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

// ReleaseSlot releases an acquired execution slot.
func (rl *RateLimiter) ReleaseSlot() {
	rl.mu.Lock()
	if rl.inFlight > 0 {
		rl.inFlight--
	}
	rl.cond.Broadcast()
	rl.mu.Unlock()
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
	shift := rl.consecutive429 - 1
	if shift > 4 {
		shift = 4
	}
	backoff := RateLimitBaseBackoff * time.Duration(1<<shift)
	if backoff > RateLimitMaxBackoff {
		backoff = RateLimitMaxBackoff
	}
	jitter := time.Duration(rand.Int63n(int64(backoff/4) + 1))
	backoff += jitter
	until := time.Now().Add(backoff)
	if until.After(rl.cooldownUntil) {
		rl.cooldownUntil = until
	}
	return backoff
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
