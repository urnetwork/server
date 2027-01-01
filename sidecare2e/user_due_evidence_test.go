//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What a DUE run leaves behind: its signed entries as the person's other
// device reads them, nothing of its words at a service, and the run's receipt.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The run settings a scheduler gave this process, and the extra faults the run
// added for them. The full cadence stops the record's store once more.
type dueQualification struct {
	name      string
	variant   string
	seed      uint64
	chaos     bool
	faults    int
	completed bool
}

// A case's own tests carry its number: TestE2eUserDue1 and TestE2eUserDue1LocalTime are both DUE-1. The THR cases that
// run at the same desk are named alike: TestE2eUserThr13 is THR-13.
var dueTestName = regexp.MustCompile(`^TestE2eUser(Due|Thr)([1-9][0-9]*)`)

// Reads the scheduler's settings, nil where a developer runs the test by hand.
func readDueQualification(t *testing.T) *dueQualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	name := dueTestName.FindStringSubmatch(t.Name())
	if name == nil {
		name = userHstrTestName.FindStringSubmatch(t.Name())
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if name == nil || leg != "stack" || variant != "default" || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("the DUE cases need the default stack variant, an explicit chaos mode and a canonical decimal seed")
	}
	return &dueQualification{name: strings.ToUpper(name[1]) + "-" + name[2], variant: variant, seed: seed, chaos: chaos == "1"}
}

// Prints the run's receipt after everything of the test has passed.
func (self *dueQualification) report(t *testing.T) {
	t.Helper()
	if self == nil || t.Failed() || t.Skipped() {
		return
	}
	want := 0
	if self.chaos {
		want = 1
	}
	if !self.completed || self.faults != want {
		t.Fatalf("%s completed=%t with %d outages of the record's store, want %d", self.name, self.completed, self.faults, want)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":%q,"leg":"stack","variant":%q,"seed":%q,"chaos":%t,"faults":%d}`,
		self.name, self.variant, strconv.FormatUint(self.seed, 10), self.chaos, self.faults)
}

// The needles no service may hold, and the two captures that look for them.
type duePrivacy struct {
	services      *sidecartest.PrivacyCapture
	authorization *sidecartest.PrivacyCapture
}

// Has both captures hear all that the record's store is sent.
func newDuePrivacy(t testing.TB, world *World) *duePrivacy {
	t.Helper()
	privacy := &duePrivacy{services: world.T3().Net().Capture(), authorization: sidecartest.NewPrivacyCapture()}
	captureUserRecordEvs(t, world, privacy.services, privacy.authorization)
	return privacy
}

// A word of the person's own that must reach no service.
func (self *duePrivacy) word(label string) string {
	value := self.services.CanaryText(label)
	self.authorization.Forbid(label, []byte(value))
	return value
}

// Fails where a service, its stores or its logs hold one of the person's words.
func (self *duePrivacy) check(t testing.TB, world *World) {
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

// Stops the hosted store under Dana's record in a chaos run, until her other device has seen it gone.
func (self *dueStack) outage(ctx context.Context, t testing.TB, reader *sidecar.SidecarRecord, runId sidecar.Id) {
	t.Helper()
	if self.qualification == nil || !self.qualification.chaos || self.qualification.faults != 0 {
		return
	}
	if err := self.world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop the record's store: %v", err)
	}
	readCtx, cancel := context.WithTimeout(ctx, self.settings.TerminalTimeout)
	view, err := reader.SessionReader().Open(readCtx, self.vaultId, runId)
	cancel()
	var refusal *sidecar.RecordStreamRefusal
	if view != nil || !errors.As(err, &refusal) || refusal.Code != protocol.EvsRefusalCode_EVS_REFUSAL_UNAVAILABLE || refusal.Recorded {
		t.Fatalf("the other device read a record whose store is down: %v", err)
	}
	if err := self.world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("start the record's store again: %v", err)
	}
	self.qualification.faults++
}

// Dana's other device opens the run from her vault once its own device has published it.
func (self *dueStack) recorded(ctx context.Context, t testing.TB, writer, reader *sidecar.SidecarRecord, agent sidecar.HarnessAgent) *sidecar.SessionRunView {
	t.Helper()
	runId := agent.Run().Id()
	self.outage(ctx, t, reader, runId)
	if err := flushCaseRecord(ctx, writer); err != nil {
		t.Fatalf("publish the run to Dana's vault: %v", err)
	}
	view, err := reader.SessionReader().Open(ctx, self.vaultId, runId)
	if err != nil {
		t.Fatalf("open the run on Dana's other device: %v", err)
	}
	return view
}

// The run's entries of one kind, in order, each verified as its own device's.
func dueRecordedEntries(t testing.TB, view *sidecar.SessionRunView, writer sidecar.Id, kind string) []json.RawMessage {
	t.Helper()
	var entries []json.RawMessage
	for _, node := range view.Nodes {
		if node.State != sidecar.RecordEntryLive || node.Invalid != nil || node.WriterSidecarId != writer || node.Body == nil {
			t.Fatalf("a node of the run did not verify: state %v, %v", node.State, node.Invalid)
		}
		entry := &sidecar.HarnessPiEntry{}
		if err := json.Unmarshal(node.Body.GetItem(), entry); err != nil {
			t.Fatal(err)
		}
		var custom string
		if entry.Type() != sidecar.HarnessPiEntryCustom || json.Unmarshal(entry.Field("customType"), &custom) != nil || custom != kind {
			continue
		}
		entries = append(entries, entry.Field("data"))
	}
	return entries
}

// One bound of a run's deadline as its record keeps it.
type dueBound struct {
	Due     time.Time
	Source  string
	Stopped bool
}

// The bounds the run had, in order, without the entries that only moved its estimates.
// Each revision stands in the record once.
func dueRecordedBounds(t testing.TB, view *sidecar.SessionRunView, writer sidecar.Id) []dueBound {
	t.Helper()
	var bounds []dueBound
	revision := uint64(0)
	for _, data := range dueRecordedEntries(t, view, writer, "ur_deadline") {
		var reading sidecar.HarnessDeadline
		if err := json.Unmarshal(data, &reading); err != nil {
			t.Fatal(err)
		}
		if reading.Revision <= revision || reading.Run != view.RunId {
			t.Fatalf("the record holds deadline revision %d of run %s after %d", reading.Revision, reading.Run, revision)
		}
		revision = reading.Revision
		next := dueBound{Due: reading.Due, Source: reading.Source, Stopped: reading.Stopped}
		if last := len(bounds) - 1; last < 0 || !bounds[last].Due.Equal(next.Due) || bounds[last].Source != next.Source || bounds[last].Stopped != next.Stopped {
			bounds = append(bounds, next)
		}
	}
	return bounds
}

// Fails unless the record kept exactly these bounds, in this order.
func dueWantBounds(t testing.TB, view *sidecar.SessionRunView, writer sidecar.Id, want ...dueBound) {
	t.Helper()
	got := dueRecordedBounds(t, view, writer)
	same := len(got) == len(want)
	for i := 0; same && i < len(want); i++ {
		same = got[i].Due.Equal(want[i].Due) && got[i].Source == want[i].Source && got[i].Stopped == want[i].Stopped
	}
	if !same {
		t.Fatalf("the record keeps the deadlines %+v, want %+v", got, want)
	}
}

// The first pass and the later items as the run's record keeps them, in order.
func dueRecordedPasses(t testing.TB, view *sidecar.SessionRunView, writer sidecar.Id) []sidecar.HarnessPassResult {
	t.Helper()
	var results []sidecar.HarnessPassResult
	for _, data := range dueRecordedEntries(t, view, writer, "ur_pass_result") {
		var pass struct {
			Result sidecar.HarnessPassResult `json:"result"`
		}
		if err := json.Unmarshal(data, &pass); err != nil {
			t.Fatal(err)
		}
		results = append(results, pass.Result)
	}
	return results
}

// Fails unless the record kept each result's checkpoint before the result that names it.
func dueWantCheckpointsFirst(t testing.TB, view *sidecar.SessionRunView, results []sidecar.HarnessPassResult) {
	t.Helper()
	kept := map[string]bool{}
	for _, node := range view.Nodes {
		entry := &sidecar.HarnessPiEntry{}
		if err := json.Unmarshal(node.Body.GetItem(), entry); err != nil {
			t.Fatal(err)
		}
		var custom string
		if entry.Type() != sidecar.HarnessPiEntryCustom || json.Unmarshal(entry.Field("customType"), &custom) != nil {
			continue
		}
		switch custom {
		case "ur_checked_outputs":
			kept[entry.Id()] = true
		case "ur_pass_result":
			if !kept[results[0].Checkpoint] {
				t.Fatalf("the record tells of %s before its checkpoint", results[0].Stage)
			}
			results = results[1:]
		}
	}
}

// Fails unless the record holds results of exactly these stages, each with its checkpoint kept before it, and returns
// them.
func dueWantPasses(t testing.TB, view *sidecar.SessionRunView, writer sidecar.Id, stages ...string) []sidecar.HarnessPassResult {
	t.Helper()
	results := dueRecordedPasses(t, view, writer)
	same := len(results) == len(stages)
	for i := 0; same && i < len(stages); i++ {
		same = results[i].Stage == stages[i] && results[i].Checkpoint != ""
	}
	if !same {
		t.Fatalf("the record keeps the results %+v, want %v", results, stages)
	}
	dueWantCheckpointsFirst(t, view, results)
	return results
}

// Fails unless the record's one result is what a stopped run leaves of an open first pass: the files of the steps that
// passed, with the titles of the others as missing. It has no review and no notice of its own.
func dueWantPartial(t testing.TB, view *sidecar.SessionRunView, writer sidecar.Id, missing []string, files map[string]string) {
	t.Helper()
	result := dueWantPasses(t, view, writer, "partial")[0]
	if result.Checks != "passed" || !slices.Equal(result.Missing, missing) || result.Review != "" || result.Notice {
		t.Fatalf("the stopped run delivered %+v, want %q missing", result, missing)
	}
	checkpoints := dueRecordedCheckpoints(t, view, writer)
	if len(checkpoints) != 1 {
		t.Fatalf("the stopped run has %d checkpoints", len(checkpoints))
	}
	checkpoints[0].want(t, files)
}

// One checked state of a run's outputs, as its record keeps it.
type dueCheckpoint struct {
	Branch string            `json:"branch"`
	Files  map[string][]byte `json:"files"`
}

// The run's checked states in order.
func dueRecordedCheckpoints(t testing.TB, view *sidecar.SessionRunView, writer sidecar.Id) []dueCheckpoint {
	t.Helper()
	var checkpoints []dueCheckpoint
	for _, data := range dueRecordedEntries(t, view, writer, "ur_checked_outputs") {
		var checkpoint dueCheckpoint
		if err := json.Unmarshal(data, &checkpoint); err != nil {
			t.Fatal(err)
		}
		checkpoints = append(checkpoints, checkpoint)
	}
	return checkpoints
}

// Fails unless the checkpoint holds exactly these files.
func (self dueCheckpoint) want(t testing.TB, files map[string]string) {
	t.Helper()
	same := len(self.Files) == len(files)
	for name, text := range files {
		same = same && string(self.Files[name]) == text
	}
	if !same {
		t.Fatalf("the checkpoint on %s holds %q, want %q", self.Branch, self.Files, files)
	}
}
