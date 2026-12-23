//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

import (
	"context"
	"errors"
	"testing"
	"time"
)

// Waits for actual stores or a background follower, with a bound at each step.
func userRecoveryWait(ctx context.Context, t testing.TB, phase string, check func() (bool, error)) {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	interval := time.NewTicker(150 * time.Millisecond)
	defer interval.Stop()
	for {
		ok, err := check()
		if ok {
			return
		}
		select {
		case <-wait.Done():
			t.Fatalf("waiting for %s: %v", phase, errors.Join(wait.Err(), err))
		case <-interval.C:
		}
	}
}
