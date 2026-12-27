//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What the schedule asks of a SAFE case's run: its leg and variant, the seed that replays it, and in a chaos run one
// outage of the store people's devices keep their record in, at the point of the journey the seed picks.
package sidecare2e

import (
	"encoding/json"
	"os"
	"strconv"
	"testing"

	"github.com/urnetwork/sidecar/sidecartest"
)

// One run of a case, in the words the runner reads.
type safeQualification struct {
	Case    string `json:"case"`
	Leg     string `json:"leg"`
	Variant string `json:"variant"`
	Seed    string `json:"seed"`
	Chaos   bool   `json:"chaos"`
	Faults  int    `json:"faults"`

	// how many points the journey passes, and the one a chaos run's outage comes at
	pointCount int
	point      int
}

// The run the environment asks for, of name's case on variant, with an outage at one of pointCount points if chaos. A
// test started by hand has no such words and runs plain.
func newSafeQualification(t testing.TB, name string, variant string, pointCount int) *safeQualification {
	t.Helper()
	self := &safeQualification{Case: name, Leg: "stack", Variant: variant, Seed: os.Getenv(worldBurstSeedEnv), pointCount: pointCount}
	leg, wantVariant, chaos := os.Getenv("SIDECAR_E2E_LEG"), os.Getenv("SIDECAR_E2E_VARIANT"), os.Getenv("SIDECAR_E2E_CHAOS")
	if leg == "" && wantVariant == "" && chaos == "" {
		return self
	}
	seed, err := strconv.ParseUint(self.Seed, 10, 64)
	if err != nil || leg != self.Leg || wantVariant != variant || chaos != "0" && chaos != "1" {
		t.Fatalf("%s runs on the stack's %s variant with a decimal seed, not on %s %s with chaos %q and seed %q", name, variant, leg, wantVariant, chaos, self.Seed)
	}
	self.Chaos, self.point = chaos == "1", int(seed%uint64(pointCount))
	return self
}

// Passes the journey's next point, counted from 0: in a chaos run, at the seed's point, evs stops and starts again on
// the same stores, as a deploy does, and the journey goes on.
func (self *safeQualification) pass(t testing.TB, world *World, point int) {
	t.Helper()
	self.passThrough(t, point, func() {
		before := world.Block(WorldBlockEvs).RunCount()
		if err := world.Restart(WorldBlockEvs); err != nil {
			world.FailProgress(t, "evs starts again", err, nil)
		}
		if after := world.Block(WorldBlockEvs).RunCount(); after != before+1 {
			t.Fatalf("evs ran %d times before its outage and %d after", before, after)
		}
	})
}

// pass with an outage of the case's own, which holds itself that it happened and ended.
func (self *safeQualification) passThrough(t testing.TB, point int, outage func()) {
	t.Helper()
	if point < 0 || self.pointCount <= point {
		t.Fatalf("%s has no point %d", self.Case, point)
	}
	if !self.Chaos || point != self.point {
		return
	}
	outage()
	self.Faults++
}

// Says what the run proved, once every check of the case has passed.
func (self *safeQualification) report(t testing.TB) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	want := 0
	if self.Chaos {
		want = 1
	}
	if self.Faults != want {
		t.Fatalf("%s met %d outages, not %d", self.Case, self.Faults, want)
	}
	stated := *self
	stated.Case = userCaseOf(self.Case)
	payload, err := json.Marshal(&stated)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("SIDECAR_E2E_QUALIFICATION %s", payload)
}

// Why a SAFE case leaves the shared close's privacy and money checks out.
const (
	safeCloseWatched   = "the journey scans its world's traffic, stores and logs for its canaries and every key a device held (watchSafePrivacy)"
	safeCloseSameDesk  = "TestE2eUserSafe1 and TestE2eUserSafe4 scan the same desk's traffic, stores and logs (watchSafePrivacy)"
	safeCloseOwnStore  = "the case holds that no hosted service was asked for the network's content and that api holds no log of it"
	safeCloseUnbought  = "nobody buys anything: the model runs on Dana's own computer, and SAFE-3 has none"
	safeCloseSellerRun = "the case counts the calls that reach the seller; what one costs is PAY's"
)

// The shared close of a SAFE case (INTEGRATION.md 10.3; README.md, "The shared close"), made before its world and
// everything else. privacy and money say why it leaves those two out; the others are the case's own, each with where the
// case makes it.
func newSafeClose(t *testing.T, caseId string, privacy string, money string) *caseClose {
	t.Helper()
	closing := newCaseClose(t, caseId, nil)
	closing.leaveOut(privacy, sidecartest.CaseCheckPrivacy)
	closing.leaveOut(money, sidecartest.CaseCheckMoney)
	closing.leaveOut("the case counts each page, event, comment, message and file where it lands", sidecartest.CaseCheckOnce)
	closing.leaveOut("the case verifies each decision, verdict and statement against the signed vault or log it is in", sidecartest.CaseCheckRecord)
	closing.leaveOut("the case reads what each app and ur show in the step that changes it", sidecartest.CaseCheckScreen)
	return closing
}
