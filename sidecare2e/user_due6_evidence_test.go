//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What a run of DUE-6 to DUE-10 leaves: its signed entries in the person's
// vault, and none of their words at a service.
package sidecare2e

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The person's words no service may hold, and the captures that look for them.
type due6Privacy struct {
	services      *sidecartest.PrivacyCapture
	authorization *sidecartest.PrivacyCapture
}

// Has both captures hear all that the record's store is sent, with hold's reads held back.
func newDue6Privacy(t testing.TB, world *World, hold *due6Hold) *due6Privacy {
	t.Helper()
	privacy := &due6Privacy{services: world.T3().Net().Capture(), authorization: sidecartest.NewPrivacyCapture()}
	captureUserRecordEvs(t, world, privacy.services, privacy.authorization, hold.through)
	return privacy
}

// A word of the person's own.
func (self *due6Privacy) word(label string) string {
	value := self.services.CanaryText(label)
	self.authorization.Forbid(label, []byte(value))
	return value
}

// Fails where a service, its stores or its logs hold one of the person's words.
func (self *due6Privacy) check(t testing.TB, world *World) {
	t.Helper()
	stores, err := sidecart3.CaptureStores(world.T3().Net(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, capture := range []*sidecartest.PrivacyCapture{self.services, self.authorization} {
		for _, finding := range capture.Scan() {
			t.Errorf("a service holds %s in %s as %s", finding.Needle, finding.Class, finding.Form)
		}
	}
	if objects, keys, rows := stores.Counts(); objects == 0 || keys == 0 || rows == 0 || len(stores.Errors()) != 0 {
		t.Fatalf("scanned %d objects, %d keys and %d rows of the hosted stores: %v", objects, keys, rows, stores.Errors())
	}
}

// One bound the record keeps of a run's deadline.
type due6Bound struct {
	Due     time.Duration
	Source  string
	Stopped bool
}

// A run as its signed record tells it.
type due6Record struct {
	// The deadline's bounds in order, without the entries that only moved an estimate.
	bounds []due6Bound
	// Every delivery in order.
	results []sidecar.HarnessPassResult
	// The steers the model read, in order.
	steers []string
	// The checked files each delivery's checkpoint holds, by the checkpoint's id.
	checkpoints map[string]map[string][]byte
}

// Opens the run from the person's vault, on their phone where they have one,
// and reads what it holds. Each entry is live, signed and the laptop's own.
func (self *due6Run) recorded(ctx context.Context, t testing.TB) *due6Record {
	t.Helper()
	desk := self.desk
	if err := flushCaseRecord(ctx, desk.record); err != nil {
		t.Fatalf("publish %s to the person's vault: %v", self.name, err)
	}
	reader := desk.record
	if desk.phone != nil {
		reader = desk.phone.record
	}
	view, err := reader.SessionReader().Open(ctx, desk.vaultId, self.agent.Run().Id())
	if err != nil {
		t.Fatalf("open %s from the person's vault: %v", self.name, err)
	}
	writer := desk.core.Identity().SidecarId
	record := &due6Record{checkpoints: map[string]map[string][]byte{}}
	revision := uint64(0)
	for _, node := range view.Nodes {
		if node.State != sidecar.RecordEntryLive || node.Invalid != nil || node.WriterSidecarId != writer || node.Body == nil {
			t.Fatalf("a node of %s did not verify: state %v, %v", self.name, node.State, node.Invalid)
		}
		entry := &sidecar.HarnessPiEntry{}
		if err := json.Unmarshal(node.Body.GetItem(), entry); err != nil {
			t.Fatal(err)
		}
		var kind string
		if raw := entry.Field("customType"); raw != nil && json.Unmarshal(raw, &kind) != nil {
			t.Fatalf("%s holds a custom entry without its type", self.name)
		}
		switch kind {
		case "ur_deadline":
			var reading sidecar.HarnessDeadline
			if err := json.Unmarshal(entry.Field("data"), &reading); err != nil {
				t.Fatal(err)
			}
			if reading.Revision <= revision || reading.Run != view.RunId {
				t.Fatalf("%s holds deadline revision %d of run %s after %d", self.name, reading.Revision, reading.Run, revision)
			}
			revision = reading.Revision
			next := due6Bound{Source: reading.Source, Stopped: reading.Stopped}
			if !reading.Due.IsZero() {
				next.Due = reading.Due.Sub(reading.Requested)
				if reading.Source == sidecar.HarnessDeadlineProgram {
					// a schedule's window opens at its claim, moments before the run asks
					next.Due = next.Due.Round(time.Minute)
				}
			}
			if last := len(record.bounds) - 1; last < 0 || record.bounds[last] != next {
				record.bounds = append(record.bounds, next)
			}
		case "ur_pass_result":
			var saved struct {
				Result sidecar.HarnessPassResult `json:"result"`
			}
			if err := json.Unmarshal(entry.Field("data"), &saved); err != nil {
				t.Fatal(err)
			}
			record.results = append(record.results, saved.Result)
		case "ur-deadline":
			var steer string
			if err := json.Unmarshal(entry.Field("content"), &steer); err != nil {
				t.Fatal(err)
			}
			record.steers = append(record.steers, steer)
		case "ur_checked_outputs":
			var held struct {
				Files map[string][]byte `json:"files"`
			}
			if err := json.Unmarshal(entry.Field("data"), &held); err != nil {
				t.Fatal(err)
			}
			record.checkpoints[entry.Id()] = held.Files
		}
	}
	return record
}

// Fails unless the record keeps exactly these bounds, in this order.
func (self *due6Record) wantBounds(t testing.TB, name string, want ...due6Bound) {
	t.Helper()
	same := len(self.bounds) == len(want)
	for i := 0; same && i < len(want); i++ {
		same = self.bounds[i] == want[i]
	}
	if !same {
		t.Fatalf("%s's record keeps the deadlines %+v, want %+v", name, self.bounds, want)
	}
}

// Fails unless the record keeps the one deadline the person asked for and count steers that hold reminder.
func (self *due6Record) wantAsked(t testing.TB, name string, due time.Duration, reminder string, count int) {
	t.Helper()
	self.wantBounds(t, name, due6Bound{Due: due, Source: sidecar.HarnessDeadlinePerson})
	held := 0
	for _, steer := range self.steers {
		if strings.Contains(steer, reminder) {
			held++
		}
	}
	if held != count {
		t.Fatalf("%s's record holds %q in %d of its steers, not in %d: %q", name, reminder, held, count, self.steers)
	}
}

// The stage of each delivery, in order.
func (self *due6Record) stages() []string {
	stages := []string{}
	for _, result := range self.results {
		stages = append(stages, result.Stage)
	}
	return stages
}
