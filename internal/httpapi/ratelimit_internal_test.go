package httpapi

import (
	"testing"
	"time"
)

func TestLoginLimiterBlocksAfterFiveFailures(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	l := newLoginLimiter()
	l.now = func() time.Time { return now }

	for i := 0; i < loginMaxFailures; i++ {
		if !l.allow("ip:127.0.0.1") {
			t.Fatalf("attempt %d blocked early", i+1)
		}
		l.fail("ip:127.0.0.1")
	}
	if l.allow("ip:127.0.0.1") {
		t.Fatal("key still allowed after five failures")
	}
	if !l.allow("ip:10.0.0.1") {
		t.Fatal("unrelated key blocked")
	}
}

func TestLoginLimiterWindowExpiresAndResetClears(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	l := newLoginLimiter()
	l.now = func() time.Time { return now }

	for i := 0; i < loginMaxFailures; i++ {
		l.fail("user:alice")
	}
	if l.allow("user:alice") {
		t.Fatal("key allowed inside the window")
	}
	now = now.Add(loginWindow + time.Second)
	if !l.allow("user:alice") {
		t.Fatal("window did not expire")
	}

	for i := 0; i < loginMaxFailures; i++ {
		l.fail("user:bob")
	}
	l.reset("user:bob")
	if !l.allow("user:bob") {
		t.Fatal("reset did not clear the bucket")
	}
}

func TestLoginLimiterBoundsItsMap(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	l := newLoginLimiter()
	l.now = func() time.Time { return now }

	for i := 0; i < loginMaxBuckets+100; i++ {
		l.fail("user:" + time.Duration(i).String())
	}
	if got := len(l.buckets); got > loginMaxBuckets {
		t.Fatalf("bucket map grew to %d, cap is %d", got, loginMaxBuckets)
	}
}
