package assistant

import (
	"testing"
	"time"
)

// First ICE attempt fails fast (NAT/STUN warm-up burns the whole
// budget); retries keep the full slack. Attempt count is unchanged.
func TestJoinAttemptTimeouts(t *testing.T) {
	if joinAttempts != 4 {
		t.Fatalf("joinAttempts = %d, want 4", joinAttempts)
	}
	if got := joinAttemptTimeout(1); got != 6*time.Second {
		t.Fatalf("attempt 1 timeout = %v, want 6s", got)
	}
	for attempt := 2; attempt <= joinAttempts; attempt++ {
		if got := joinAttemptTimeout(attempt); got != 12*time.Second {
			t.Fatalf("attempt %d timeout = %v, want 12s", attempt, got)
		}
	}
}
