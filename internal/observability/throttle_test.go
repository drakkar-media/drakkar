package observability

import (
	"testing"
	"time"
)

func TestThrottleAllowsOncePerWindowAndCountsSuppressed(t *testing.T) {
	clock := time.Unix(0, 0)
	th := NewThrottle(time.Minute)
	th.now = func() time.Time { return clock }
	if ok, _ := th.Allow("k"); !ok {
		t.Fatal("first line must be allowed")
	}
	for i := 0; i < 5; i++ {
		if ok, _ := th.Allow("k"); ok {
			t.Fatal("repeat inside the window must be suppressed")
		}
	}
	if ok, _ := th.Allow("other"); !ok {
		t.Fatal("keys are independent")
	}
	clock = clock.Add(time.Minute)
	ok, n := th.Allow("k")
	if !ok || n != 5 {
		t.Fatalf("after the window: ok=%v suppressed=%d, want true 5", ok, n)
	}
}
