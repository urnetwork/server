//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// The wait for many things that come one after another (s5WaitGrowing).

package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// BW-1's 106 messages on a machine so slow that each takes nearly the whole bound: the wait ends with the last of them,
// far past the bound. Where they stop at 91 it ends one bound after the 91st and says so, and the case's own bound ends a
// wait whose messages still come.
func TestS5WaitGrowingEndsOnlyWhereNothingNewComes(t *testing.T) {
	const want, stop = 106, 91
	const every, timeout, pace = time.Second, 2 * time.Minute, 100 * time.Second
	// Waits for want messages, one every pace until last of them stand, and answers how long that took.
	wait := func(ctx context.Context, last int) (time.Duration, error) {
		start := time.Now()
		err := s5WaitGrowing(ctx, every, timeout, func(context.Context) (int, error) {
			count := min(int(time.Since(start)/pace), last)
			if count != want {
				return count, fmt.Errorf("it holds %d messages, not %d", count, want)
			}
			return count, nil
		})
		return time.Since(start), err
	}

	synctest.Test(t, func(t *testing.T) {
		if took, err := wait(t.Context(), want); err != nil || took != want*pace {
			t.Errorf("%d messages, one every %s: %v after %s", want, pace, err, took)
		}

		took, err := wait(t.Context(), stop)
		if err == nil || !strings.Contains(err.Error(), "nothing new came for 2m0s") || !strings.Contains(err.Error(), "it holds 91 messages, not 106") {
			t.Errorf("messages that stop at %d of %d: %v", stop, want, err)
		}
		if end := stop*pace + timeout; took < end || end+every < took {
			t.Errorf("messages that stop at %d of %d ended the wait after %s, not %s", stop, want, took, end)
		}

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
		defer cancel()
		if took, err := wait(ctx, want); !errors.Is(err, context.DeadlineExceeded) || took != 5*time.Minute {
			t.Errorf("a case of five minutes whose messages still come: %v after %s", err, took)
		}
	})
}
