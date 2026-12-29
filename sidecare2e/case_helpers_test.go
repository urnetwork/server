//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// Small helpers that cases of several journeys share: waiting for a condition, uploading a record whole, and the
// versions and names that the shared close reads.

package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

// Asks check until it holds or ctx ends, whose cause and the last answer it then gives.
func s5Wait(ctx context.Context, check func() error) error {
	return s5WaitEvery(ctx, 250*time.Millisecond, check)
}

// The same wait, asking once in every interval. A last check that ctx's own end cut off says nothing, so the error keeps
// what the one before it found.
func s5WaitEvery(ctx context.Context, every time.Duration, check func() error) error {
	tick := time.NewTicker(every)
	defer tick.Stop()
	var found error
	for last := check(); last != nil; last = check() {
		if found == nil || ctx.Err() == nil || !errors.Is(last, ctx.Err()) {
			found = last
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: %w", context.Cause(ctx), found)
		case <-tick.C:
		}
	}
	return nil
}

// Asks check once in every interval until it holds, for as long as the count it answers goes on growing: timeout is the
// longest that may pass with nothing new. How long the whole takes is then the machine's affair, and a stop is found as
// soon after hundreds as after one. ctx bounds it all, as the case's own bound does.
func s5WaitGrowing(ctx context.Context, every time.Duration, timeout time.Duration, check func(ctx context.Context) (count int, err error)) error {
	wait, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stopped := time.AfterFunc(timeout, func() { cancel(fmt.Errorf("nothing new came for %s", timeout)) })
	defer stopped.Stop()
	most := 0
	return s5WaitEvery(wait, every, func() error {
		count, err := check(wait)
		if most < count {
			most = count
			stopped.Reset(timeout)
		}
		if err != nil {
			return fmt.Errorf("%w (%d had come)", err, most)
		}
		return nil
	})
}

// Uploads record whole. The store answers a push past its write budget 429 with nothing refused, and the device sends
// it again on its own time, which SidecarRecord.Flush does not wait for; any other refusal is the upload's.
func flushCaseRecord(ctx context.Context, record *sidecar.SidecarRecord) error {
	var refused error
	if err := s5Wait(ctx, func() error {
		refused = record.Flush(ctx)
		if code, ok := sidecar.RecordStreamRefusalCode(refused); ok && code == protocol.EvsRefusalCode_EVS_REFUSAL_RESOURCE_EXHAUSTED {
			return refused
		}
		return nil
	}); err != nil {
		return err
	}
	return refused
}

// What one device wrote of a file, a version each, as the shared close reads it.
func featVersions(deviceName string, texts ...string) []*caseFileWrite {
	versions := []*caseFileWrite{}
	for _, text := range texts {
		versions = append(versions, &caseFileWrite{deviceName: deviceName, byteCount: len(text)})
	}
	return versions
}

// The code the person wrote down, which no server may learn. They type it with no echo, so no device shows it.
func (self *caseClose) plantRecoveryCode(words []string) {
	const kind = "recovery code"
	self.settings.Privacy.UnshownKindReasons[kind] = "the person types it from paper, and the terminal does not echo it"
	self.Plant(self.currentCapture(), kind, strings.Join(words, " "))
}

// How the closes of the Team cases name Ana's first device, with test hooks and without.
const userTeam1Ana = "Ana's laptop"
