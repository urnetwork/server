//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// What the cases share that count something by the UTC day, on services whose clock is the machine's.
package sidecare2e

import (
	"testing"
	"time"
)

// Waits out the last of a UTC day that has less than remaining left, whose counts would begin again under a case.
func awaitUserUtcDay(t testing.TB, remaining time.Duration) {
	t.Helper()
	now := time.Now().UTC()
	next := now.Truncate(24 * time.Hour).Add(24 * time.Hour)
	if remaining <= next.Sub(now) {
		return
	}
	timer := time.NewTimer(time.Until(next) + time.Second)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-t.Context().Done():
		t.Fatalf("wait for the next UTC day: %v", t.Context().Err())
	}
}
