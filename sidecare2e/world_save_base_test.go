//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// A save refused because the head, or what the preview showed, changed under it is previewed and saved again, whichever
// of the three refusals says so: the preview's own, the confirmation's, and the writer's where another device's head
// landed last of all, as a turned socket key's does. Any other refusal is the answer at once, and a head that keeps
// moving ends with the wait.
func TestSaveWorldBaseLooksAgainWhereTheHeadMoved(t *testing.T) {
	const timeout = time.Minute
	for _, moved := range []error{sidecar.ErrAclSaveStale, sidecar.ErrAclSaveUnconfirmed, sidecar.ErrConfigHeadConflict} {
		saves := 0
		want := &bridge.AuthPin{Version: 7}
		pin, err := saveWorldBase(t.Context(), timeout, func(ctx context.Context) (*bridge.AuthPin, error) {
			saves += 1
			if saves < 3 {
				return nil, fmt.Errorf("%w: refused in this test", moved)
			}
			return want, nil
		})
		if err != nil || pin != want || saves != 3 {
			t.Errorf("a save refused twice with %q: %v, %v, after %d saves", moved, pin, err, saves)
		}
	}

	refused := errors.New("refused in this test for another reason")
	saves := 0
	if _, err := saveWorldBase(t.Context(), timeout, func(ctx context.Context) (*bridge.AuthPin, error) {
		saves += 1
		return nil, refused
	}); !errors.Is(err, refused) || saves != 1 {
		t.Errorf("a save refused for another reason: %v, after %d saves", err, saves)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	saves = 0
	if _, err := saveWorldBase(ctx, timeout, func(ctx context.Context) (*bridge.AuthPin, error) {
		saves += 1
		if saves == 2 {
			cancel()
		}
		return nil, sidecar.ErrConfigHeadConflict
	}); !errors.Is(err, sidecar.ErrConfigHeadConflict) || saves != 2 {
		t.Errorf("a head that moves until the wait ends: %v, after %d saves", err, saves)
	}
}
