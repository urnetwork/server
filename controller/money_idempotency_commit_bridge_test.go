package controller

import (
	"sync"
	"testing"
)

// Holds the first call of hook from now on until release, and lets every
// later call through: entered closes once the first is held. hook is one of
// the Gamma purchase's seams; it is restored when the test ends.
func moneyIdempotencyTestHoldFirst(t testing.TB, hook *func()) (entered <-chan struct{}, release func()) {
	previous := *hook
	enteredC := make(chan struct{})
	releaseC := make(chan struct{})
	release = sync.OnceFunc(func() { close(releaseC) })
	var stateLock sync.Mutex
	calls := 0
	*hook = func() {
		call := func() int {
			stateLock.Lock()
			defer stateLock.Unlock()
			calls += 1
			return calls
		}()
		if call == 1 {
			close(enteredC)
			<-releaseC
		}
	}
	t.Cleanup(func() {
		release()
		*hook = previous
	})
	return enteredC, release
}

// Holds the first Gamma purchase that commits a new intent from now on, after
// its commit and before its answer goes back (gammaIssueAfterCommit), until
// release: as a process that ends there leaves its request, its effect
// committed and its answer never recorded by the gate.
func MoneyIdempotencyTestHoldGammaAfterCommit(t testing.TB) (entered <-chan struct{}, release func()) {
	return moneyIdempotencyTestHoldFirst(t, &gammaIssueAfterCommit)
}

// Holds the first Gamma purchase that reaches its insert from now on, in its
// recording transaction (gammaIssueBeforeInsert), until release: as a process
// that ends there leaves its request, with nothing committed.
func MoneyIdempotencyTestHoldGammaBeforeInsert(t testing.TB) (entered <-chan struct{}, release func()) {
	return moneyIdempotencyTestHoldFirst(t, &gammaIssueBeforeInsert)
}
