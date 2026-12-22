package model

// Without the database: the bounds of the waits for the network names.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

func setNetworkNameLoadSettings(t *testing.T, startTimeout time.Duration, checkTimeout time.Duration) {
	previousSettings := networkNameLoadSettings
	t.Cleanup(func() {
		networkNameLoadSettings = previousSettings
	})
	networkNameLoadSettings = &NetworkNameLoadSettings{StartTimeout: startTimeout, CheckTimeout: checkTimeout}
}

// The names do not come. A check ends without an answer, so it lets no name
// through, and raises what the api answers with 503 (server.IsDoneError). It
// does not turn to the database index.
func TestNameCheckIsNotAnsweredWithoutTheNames(t *testing.T) {
	setNetworkNameLoadSettings(t, time.Millisecond, time.Millisecond)
	index := newHeldLoadSearch("harbor-lantem-7")
	defer startNetworkNameSearch(context.Background(), index)()

	answered := false
	r := server.HandleError(func() {
		networkNameNearAnotherNetwork(context.Background(), "harbor-lantem-8", nil)
		answered = true
	})
	if answered || !server.IsDoneError(r) {
		t.Errorf("a check without the names answered %t and raised %v, want a done error", answered, r)
	}
	if searchCount := index.searchCount.Load(); searchCount != 0 {
		t.Errorf("the check searched the database %d times, want 0", searchCount)
	}
}

// A start waits for the names within its bound, and until its process is told
// to end.
func TestWaitForNetworkNamesIsBounded(t *testing.T) {
	setNetworkNameLoadSettings(t, time.Millisecond, time.Hour)
	index := newHeldLoadSearch("harbor-lantem-7")
	defer startNetworkNameSearch(context.Background(), index)()

	if WaitForNetworkNames(context.Background()) {
		t.Errorf("the names are loaded before their load is done")
	}
	networkNameLoadSettings.StartTimeout = time.Hour
	endedCtx, end := context.WithCancel(context.Background())
	end()
	if WaitForNetworkNames(endedCtx) {
		t.Errorf("the names are loaded at a process that ends before their load is done")
	}
	close(index.release)
	if !WaitForNetworkNames(context.Background()) {
		t.Errorf("the names are not loaded after their load is done")
	}
}
