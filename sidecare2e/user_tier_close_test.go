//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The shared close (INTEGRATION.md 10.3) of TIER-16 to TIER-25. A tier case reads each charge, lot, invoice, plan and
// screen in the step that moves it, so that a wrong one names its step. The close judges what no step looks at: a
// private note and the network's keys in all that the services take, keep and log, the rows of metadata_list.yml, the
// alarms and errors nobody caused, what the case leaves behind, its bound and its replay.
package sidecare2e

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server/sidecart3"
)

// The first thing a tier case makes. In a case of the Stripe fixture only the fixture's child has a world to close:
// its parent gets nil.
func newTierClose(t *testing.T, caseId string, stripeFixture bool) *caseClose {
	t.Helper()
	closing := newTierWholeClose(t, caseId, stripeFixture)
	if closing == nil {
		return nil
	}
	closing.leaveOutTierSteps()
	return closing
}

// As newTierClose, for a case whose certificates come from the local ACME server.
func newTierCertsClose(t *testing.T, caseId string) *caseClose {
	t.Helper()
	closing := newCaseCloseFor(t, t, caseId, defaultPebbleCaseCloseSettings(caseId))
	closing.leaveOutTierSteps()
	return closing
}

// Leaves out the four checks a tier case makes itself, each in the step that changes what it reads.
func (self *caseClose) leaveOutTierSteps() {
	self.leaveOut("the case counts every charge, lot, block and invoice in the step that makes it", sidecartest.CaseCheckOnce, sidecartest.CaseCheckMoney)
	self.leaveOut("the case's people act on their plans and their money, which no signed log records", sidecartest.CaseCheckRecord)
	self.leaveOut("the case reads the app, ur and ur.io in the step that changes them", sidecartest.CaseCheckScreen)
}

// As newTierClose, with nothing left out: the case also tells its close what its networks hold at the end (expect). Each
// device was then admitted once and each file landed once, the transfer balance comes to what the meters drew, the
// signed log holds what the devices signed and nothing about money, and the app and ur say what the case came to.
func newTierWholeClose(t *testing.T, caseId string, stripeFixture bool) *caseClose {
	t.Helper()
	if stripeFixture && os.Getenv(computeLedgerStripeChildEnv) != strconv.Itoa(os.Getppid()) {
		return nil
	}
	var reporter sidecartest.CaseReporter = t
	if stripeFixture {
		reporter = &tierCloseChildReporter{T: t}
	}
	return newCaseCloseFor(t, reporter, caseId, nil)
}

// The network's devices by name for its close: the owner's first one is the laptop.
func tierDeviceNames(laptop *sidecart3.T3Device, others map[string]*sidecar.Sidecar) map[sidecar.Id]string {
	names := map[sidecar.Id]string{laptop.Sidecar().Identity().SidecarId: "laptop"}
	for name, device := range others {
		names[device.Identity().SidecarId] = name
	}
	return names
}

// device must say every part of parts at the close, in what ur prints there for args.
func (self *caseClose) tierUrSays(device string, laptop *tierLaptop, args []string, parts ...string) {
	what := "ur " + strings.Join(args, " ")
	self.Screens().Reads(device, what, func(ctx context.Context) (string, error) { return laptop.ur(ctx, args...) })
	self.Screens().Says(device, what, parts...)
}

// device's app must answer every part of parts at the close, in the JSON its view binds.
func (self *caseClose) tierAppSays(device string, what string, read func() (string, error), parts ...string) {
	self.Screens().Reads(device, what, func(context.Context) (string, error) { return read() })
	self.Screens().Says(device, what, parts...)
}

// The fixture's child as its close reports to it. A test that passes prints none of its log here, so the close's receipt
// goes to the child's output, where the parent finds it.
type tierCloseChildReporter struct {
	*testing.T
}

// Prints the case's receipt for the parent process to read as well.
func (self *tierCloseChildReporter) Logf(format string, args ...any) {
	self.T.Helper()
	self.T.Logf(format, args...)
	if line := fmt.Sprintf(format, args...); !self.T.Failed() && strings.HasPrefix(line, sidecartest.CaseReceiptMarker+" ") {
		fmt.Println(line)
	}
}

// The compute stack without the phone's front, closed by closing.
func newTierLedgerWorld(t testing.TB, closing *caseClose) *computeLedgerWorld {
	t.Helper()
	settings := DefaultWorldSettings()
	settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
	closing.join(settings)
	configureComputeLedgerWorld(settings, "")
	world := attachComputeLedgerWorld(t, NewWorld(t, settings))
	if err := world.Start(worldBlockComputeLedger); err != nil {
		world.Close()
		t.Fatalf("start compute: %v", err)
	}
	return world
}

// The network's owner keeps a private note in its store and reads it back on the laptop. The case then moves plans and
// money around it, and the close finds the note nowhere but there. Returns the file, one version of it, for the close.
func (self *caseClose) tierNote(ctx context.Context, t testing.TB, network *WorldNetwork) *caseRepoFile {
	t.Helper()
	repoId, err := network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
	if err != nil {
		t.Fatalf("create the private note's repo: %v", err)
	}
	client, err := network.Owner().EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	repo, text := client.Repo(repoId), self.currentCapture().CanaryText("private note")
	if written, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: "note.txt", Content: strings.NewReader(text), Size: int64(len(text))}); err != nil || written == nil {
		t.Fatalf("write the private note: %+v, %v", written, err)
	}
	content := &strings.Builder{}
	if _, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: "note.txt", Fresh: true}, content); err != nil || content.String() != text {
		t.Fatalf("the private note reads %d bytes of %d: %v", content.Len(), len(text), err)
	}
	self.Screens().Showed("laptop", "private note", content.String())
	self.Screens().Says("laptop", "private note", text)
	return &caseRepoFile{repo: repo, path: "note.txt", versions: []*caseFileWrite{{"laptop", len(text)}}}
}
