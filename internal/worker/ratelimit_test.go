package worker

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

func TestRateLimiter_AcquireReleaseAndCooldown(t *testing.T) {
	rl := NewRateLimiter(2)
	rl.AcquireSlot()
	rl.AcquireSlot()
	rl.ReleaseSlot()
	rl.ReleaseSlot()

	// No cooldown active: returns immediately
	rl.WaitIfCoolingDown()

	// Short cooldown test
	rl.mu.Lock()
	rl.cooldownUntil = time.Now().Add(15 * time.Millisecond)
	rl.mu.Unlock()
	start := time.Now()
	rl.WaitIfCoolingDown()
	if time.Since(start) < 10*time.Millisecond {
		t.Fatalf("expected WaitIfCoolingDown to block briefly")
	}

	_ = rl.RecordRateLimit()
	if rl.ActiveLimit() != 1 {
		t.Fatalf("expected ActiveLimit halved to 1, got %d", rl.ActiveLimit())
	}
	rl.RecordSuccess()
}

func TestRateLimiterPerRunnerCooldownIsolation(t *testing.T) {
	rl := NewRateLimiter(2)

	backoff, count := rl.RecordRunnerRateLimit("runner-a")
	if count != 1 {
		t.Fatalf("expected consecutive 429 count 1, got %d", count)
	}
	if backoff < RateLimitBaseBackoff {
		t.Fatalf("expected backoff >= %v, got %v", RateLimitBaseBackoff, backoff)
	}
	if got := rl.ActiveLimitForRunner("runner-a"); got != 1 {
		t.Fatalf("expected runner-a active limit 1, got %d", got)
	}
	if got := rl.ActiveLimitForRunner("runner-b"); got != 2 {
		t.Fatalf("expected runner-b active limit untouched at 2, got %d", got)
	}
	if got := rl.ConsecutiveRateLimits("runner-b"); got != 0 {
		t.Fatalf("expected runner-b consecutive 429 count 0, got %d", got)
	}
	if !rl.CooldownUntilForRunner("runner-a").After(time.Now()) {
		t.Fatal("expected runner-a to be cooling down")
	}
	if !rl.CooldownUntilForRunner("runner-b").IsZero() {
		t.Fatal("expected runner-b to have no cooldown")
	}

	rl.mu.Lock()
	rl.runnerStateLocked("runner-a").cooldownUntil = time.Now().Add(40 * time.Millisecond)
	rl.mu.Unlock()

	startB := time.Now()
	rl.WaitIfRunnerCoolingDown("runner-b")
	if elapsed := time.Since(startB); elapsed > 20*time.Millisecond {
		t.Fatalf("runner-b waited %v for runner-a cooldown", elapsed)
	}

	done := make(chan struct{})
	go func() {
		rl.AcquireSlotForRunner("runner-b")
		close(done)
		rl.ReleaseSlotForRunner("runner-b")
	}()
	select {
	case <-done:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("runner-b blocked by runner-a cooldown")
	}

	startA := time.Now()
	rl.WaitIfRunnerCoolingDown("runner-a")
	if elapsed := time.Since(startA); elapsed < 10*time.Millisecond {
		t.Fatalf("expected runner-a cooldown wait, returned after %v", elapsed)
	}

	rl.RecordRunnerSuccess("runner-a")
	if got := rl.ActiveLimitForRunner("runner-a"); got != 2 {
		t.Fatalf("expected runner-a active limit restored to 2, got %d", got)
	}
	if got := rl.ConsecutiveRateLimits("runner-a"); got != 0 {
		t.Fatalf("expected runner-a 429 count reset, got %d", got)
	}
	if !rl.CooldownUntilForRunner("runner-a").IsZero() {
		t.Fatal("expected runner-a cooldown cleared after success")
	}
}

func TestRateLimiterGlobalConcurrencyBound(t *testing.T) {
	rl := NewRateLimiter(1)
	rl.AcquireSlotForRunner("runner-a")

	acquired := make(chan struct{})
	go func() {
		rl.AcquireSlotForRunner("runner-b")
		close(acquired)
		rl.ReleaseSlotForRunner("runner-b")
	}()

	select {
	case <-acquired:
		t.Fatal("runner-b acquired slot beyond global concurrency limit")
	case <-time.After(50 * time.Millisecond):
	}

	rl.ReleaseSlotForRunner("runner-a")
	select {
	case <-acquired:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("runner-b failed to acquire released slot")
	}
}

func TestRateLimiterContextCancellation(t *testing.T) {
	t.Run("cooldown wait aborts on cancel", func(t *testing.T) {
		rl := NewRateLimiter(1)
		rl.mu.Lock()
		rl.runnerStateLocked("runner-a").cooldownUntil = time.Now().Add(5 * time.Second)
		rl.mu.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()

		start := time.Now()
		err := rl.WaitIfRunnerCoolingDownContext(ctx, "runner-a")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded, got %v", err)
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("cooldown wait took too long to abort: %v", elapsed)
		}
	})

	t.Run("slot wait aborts on cancel without leaking slot", func(t *testing.T) {
		rl := NewRateLimiter(1)
		rl.AcquireSlotForRunner("runner-a")
		defer rl.ReleaseSlotForRunner("runner-a")

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()

		start := time.Now()
		err := rl.AcquireSlotForRunnerContext(ctx, "runner-b")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded, got %v", err)
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("slot wait took too long to abort: %v", elapsed)
		}
		rl.mu.Lock()
		inFlight := rl.inFlight
		bInFlight := rl.runnerInFlight["runner-b"]
		rl.mu.Unlock()
		if inFlight != 1 || bInFlight != 0 {
			t.Fatalf("expected inFlight=1 and runner-b=0, got %d and %d", inFlight, bInFlight)
		}
	})
}

func TestRateLimiterGlobalRecoversAfterCooldownPlusGrace(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	rl := NewRateLimiter(4)
	rl.SetClock(func() time.Time { return now })
	rl.SetRecoveryGrace(10 * time.Second)

	rl.RecordRateLimit()
	rl.RecordRateLimit()
	if got := rl.ActiveLimit(); got != 1 {
		t.Fatalf("expected activeLimit 1 after two 429s, got %d", got)
	}
	cooldownUntil := rl.CooldownUntilForRunner("")

	now = cooldownUntil
	if got := rl.ActiveLimit(); got != 1 {
		t.Fatalf("expected activeLimit to remain 1 at cooldown expiry, got %d", got)
	}

	now = cooldownUntil.Add(10*time.Second - time.Nanosecond)
	if got := rl.ActiveLimit(); got != 1 {
		t.Fatalf("expected activeLimit to remain 1 before cooldown+grace, got %d", got)
	}

	now = cooldownUntil.Add(10 * time.Second)
	if got := rl.ActiveLimit(); got != 2 {
		t.Fatalf("expected first additive recovery step to 2, got %d", got)
	}

	now = now.Add(10 * time.Second)
	if got := rl.ActiveLimit(); got != 3 {
		t.Fatalf("expected second additive recovery step to 3, got %d", got)
	}

	now = now.Add(10 * time.Second)
	if got := rl.ActiveLimit(); got != 4 {
		t.Fatalf("expected activeLimit restored to max 4, got %d", got)
	}
	if got := rl.ConsecutiveRateLimits(""); got != 0 {
		t.Fatalf("expected consecutive 429 count reset after recovery, got %d", got)
	}
}

func TestRateLimiterRunnerRecoversAfterCooldownPlusGraceWithoutSuccess(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	rl := NewRateLimiter(3)
	rl.SetClock(func() time.Time { return now })
	rl.SetRecoveryGrace(30 * time.Second)

	_, count := rl.RecordRunnerRateLimit("runner-a")
	if count != 1 {
		t.Fatalf("expected consecutive 429 count 1, got %d", count)
	}
	if got := rl.ActiveLimitForRunner("runner-a"); got != 1 {
		t.Fatalf("expected runner-a activeLimit 1 after 429, got %d", got)
	}
	cooldownUntil := rl.CooldownUntilForRunner("runner-a")

	now = cooldownUntil
	if got := rl.ActiveLimitForRunner("runner-a"); got != 1 {
		t.Fatalf("expected runner-a activeLimit to remain 1 at cooldown expiry, got %d", got)
	}

	now = cooldownUntil.Add(30*time.Second - time.Nanosecond)
	if got := rl.ActiveLimitForRunner("runner-a"); got != 1 {
		t.Fatalf("expected runner-a activeLimit to remain 1 before grace, got %d", got)
	}

	now = cooldownUntil.Add(30 * time.Second)
	if got := rl.ActiveLimitForRunner("runner-a"); got != 2 {
		t.Fatalf("expected runner-a activeLimit to recover to 2, got %d", got)
	}

	now = now.Add(30 * time.Second)
	if got := rl.ActiveLimitForRunner("runner-a"); got != 3 {
		t.Fatalf("expected runner-a activeLimit restored to max 3, got %d", got)
	}
	if got := rl.ConsecutiveRateLimits("runner-a"); got != 0 {
		t.Fatalf("expected runner-a 429 count reset after recovery, got %d", got)
	}
	if got := rl.ActiveLimitForRunner("runner-b"); got != 3 {
		t.Fatalf("expected runner-b activeLimit untouched at 3, got %d", got)
	}
}

func TestParseRetryAfter(t *testing.T) {
	future := time.Now().UTC().Add(45 * time.Second).Truncate(time.Second)
	dateHeader := "Retry-After: " + future.Format(http.TimeFormat)
	tests := []struct {
		name      string
		text      string
		want      time.Duration
		wantOK    bool
		tolerance time.Duration
	}{
		{name: "retry-after seconds header", text: "HTTP 429 Too Many Requests\nRetry-After: 45", want: 45 * time.Second, wantOK: true},
		{name: "retry-after lowercase", text: "retry-after: 7", want: 7 * time.Second, wantOK: true},
		{name: "retry shorthand duration", text: "rate limit exceeded, retry 30s", want: 30 * time.Second, wantOK: true},
		{name: "try again in", text: "429 too many requests, try again in 12s", want: 12 * time.Second, wantOK: true},
		{name: "retry after words", text: "please retry after 2m", want: 2 * time.Minute, wantOK: true},
		{name: "retry after seconds word", text: "Retry-After: 45 seconds", want: 45 * time.Second, wantOK: true},
		{name: "json style", text: `{"error":"rate limit","retry_after":30}`, want: 30 * time.Second, wantOK: true},
		{name: "http date", text: dateHeader, want: 45 * time.Second, wantOK: true, tolerance: 2 * time.Second},
		{name: "no hint", text: "syntax error: unexpected EOF", wantOK: false},
		{name: "empty", text: "", wantOK: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := ParseRetryAfter(tt.text)
			if ok != tt.wantOK {
				t.Fatalf("ParseRetryAfter(%q) ok=%v, want %v (duration=%v)", tt.text, ok, tt.wantOK, got)
			}
			if !tt.wantOK {
				return
			}
			diff := got - tt.want
			if diff < 0 {
				diff = -diff
			}
			if diff > tt.tolerance {
				t.Fatalf("ParseRetryAfter(%q) = %v, want %v (tolerance %v)", tt.text, got, tt.want, tt.tolerance)
			}
		})
	}
}

func TestRecordRunnerRateLimitWithHint(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	rl := NewRateLimiter(4)
	rl.SetClock(func() time.Time { return now })

	backoff, count := rl.RecordRunnerRateLimitWithHint("runner-a", "HTTP 429 Too Many Requests\nRetry-After: 45")
	if count != 1 {
		t.Fatalf("expected consecutive 429 count 1, got %d", count)
	}
	if backoff != 45*time.Second {
		t.Fatalf("expected Retry-After backoff 45s, got %v", backoff)
	}
	if got := rl.ActiveLimitForRunner("runner-a"); got != 2 {
		t.Fatalf("expected runner-a activeLimit halved to 2, got %d", got)
	}
	if got := rl.CooldownUntilForRunner("runner-a"); !got.Equal(now.Add(45 * time.Second)) {
		t.Fatalf("expected cooldown until %v, got %v", now.Add(45*time.Second), got)
	}

	rlBounded := NewRateLimiter(2)
	rlBounded.SetClock(func() time.Time { return now })
	boundedBackoff, boundedCount := rlBounded.RecordRunnerRateLimitWithHint("runner-b", "retry after 3600s")
	if boundedCount != 1 {
		t.Fatalf("expected consecutive 429 count 1, got %d", boundedCount)
	}
	if boundedBackoff != RateLimitMaxBackoff {
		t.Fatalf("expected Retry-After hint clamped to %v, got %v", RateLimitMaxBackoff, boundedBackoff)
	}

	rlFallback := NewRateLimiter(2)
	rlFallback.SetClock(func() time.Time { return now })
	fallbackBackoff, fallbackCount := rlFallback.RecordRunnerRateLimitWithHint("runner-c", "429 too many requests")
	if fallbackCount != 1 {
		t.Fatalf("expected consecutive 429 count 1, got %d", fallbackCount)
	}
	if fallbackBackoff < RateLimitBaseBackoff {
		t.Fatalf("expected exponential fallback backoff >= %v, got %v", RateLimitBaseBackoff, fallbackBackoff)
	}
}
