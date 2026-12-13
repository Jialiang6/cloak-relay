package relay

import (
	"testing"
	"time"
)

func TestIPLimiterGlobalAndPerIP(t *testing.T) {
	l := newIPLimiter()
	if !l.acquire("a", 2, 10) || !l.acquire("b", 2, 10) {
		t.Fatal("first two acquisitions should succeed")
	}
	if l.acquire("c", 2, 10) {
		t.Fatal("global limit was not enforced")
	}
	l.release("a")
	if !l.acquire("c", 2, 10) {
		t.Fatal("release did not free a global slot")
	}
	l.release("b")
	l.release("c")

	if !l.acquire("a", 10, 1) {
		t.Fatal("first per-IP acquisition should succeed")
	}
	if l.acquire("a", 10, 1) {
		t.Fatal("per-IP limit was not enforced")
	}
	l.release("a")
	if !l.acquire("a", 10, 1) {
		t.Fatal("release did not free a per-IP slot")
	}
	l.release("a")
}

func TestConnectionRateLimiter(t *testing.T) {
	l := newRateLimiter()
	if !l.allow("a", 100, 100, 2, 2) || !l.allow("a", 100, 100, 2, 2) {
		t.Fatal("per-IP burst should allow two connections")
	}
	if l.allow("a", 100, 100, 2, 2) {
		t.Fatal("per-IP connection rate was not enforced")
	}
	time.Sleep(600 * time.Millisecond)
	if !l.allow("a", 100, 100, 2, 2) {
		t.Fatal("per-IP bucket did not refill")
	}

	g := newRateLimiter()
	if !g.allow("a", 2, 2, 100, 100) || !g.allow("b", 2, 2, 100, 100) {
		t.Fatal("global burst should allow two connections")
	}
	if g.allow("c", 2, 2, 100, 100) {
		t.Fatal("global connection rate was not enforced")
	}

	// An IP that exhausts its own bucket must not consume global tokens.
	s := newRateLimiter()
	if !s.allow("a", 2, 2, 1, 1) {
		t.Fatal("first connection should be allowed")
	}
	if s.allow("a", 2, 2, 1, 1) {
		t.Fatal("per-IP limit should reject the second connection")
	}
	if !s.allow("b", 2, 2, 1, 1) {
		t.Fatal("abusive IP drained the global bucket")
	}
	if s.allow("c", 2, 2, 1, 1) {
		t.Fatal("global limit should now be exhausted")
	}
}

func TestLogRateLimiter(t *testing.T) {
	l := newLogRateLimiter(3, 100*time.Millisecond)
	allowed := 0
	for i := 0; i < 5; i++ {
		if ok, _ := l.take(); ok {
			allowed++
		}
	}
	if allowed != 3 {
		t.Fatalf("allowed = %d, want 3", allowed)
	}
	time.Sleep(150 * time.Millisecond)
	ok, suppressed := l.take()
	if !ok {
		t.Fatal("limiter should allow again after the window")
	}
	if suppressed != 2 {
		t.Fatalf("suppressed = %d, want 2", suppressed)
	}
}

func TestIdleTrackerClosesAfterSilence(t *testing.T) {
	tr := newIdleTracker()
	closed := make(chan struct{})
	tr.watch(200*time.Millisecond, func() { close(closed) })
	defer tr.stop()

	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("idle tracker did not fire")
	}
}

func TestIdleTrackerActivityKeepsTunnelAlive(t *testing.T) {
	tr := newIdleTracker()
	closed := make(chan struct{})
	tr.watch(200*time.Millisecond, func() { close(closed) })
	defer tr.stop()

	stop := make(chan struct{})
	go func() {
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				tr.touch()
			}
		}
	}()

	select {
	case <-closed:
		t.Fatal("idle tracker fired while traffic continued")
	case <-time.After(500 * time.Millisecond):
	}
	close(stop)

	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("idle tracker did not fire after traffic stopped")
	}
}
