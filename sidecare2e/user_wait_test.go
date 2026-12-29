//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
)

// Waits for actual stores or a background follower, with a bound at each step.
func userRecoveryWait(ctx context.Context, t testing.TB, phase string, check func() (bool, error)) {
	t.Helper()
	userRecoveryWaitWithin(ctx, t, 35*time.Second, phase, check)
}

// Waits until device's person can begin a chat: the vault that keeps it is finished. Until then nothing is sealed for it
// (sidecar's record_vault_unfinished.go), and the app answers that the storage is still being set up.
func awaitUserVaultReady(ctx context.Context, t testing.TB, device *sidecar.Sidecar) {
	t.Helper()
	record, err := device.Record()
	if err != nil {
		t.Fatal(err)
	}
	userRecoveryWait(ctx, t, "the person's vault to be finished", func() (bool, error) {
		err := record.VaultReady()
		return err == nil, err
	})
}

// The same wait for a phase whose own delays need longer.
func userRecoveryWaitWithin(ctx context.Context, t testing.TB, limit time.Duration, phase string, check func() (bool, error)) {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, limit)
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
