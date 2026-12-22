//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The shared close (INTEGRATION.md 10.3) of TIER-16 to TIER-20. A tier case reads each charge, lot, invoice, plan and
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
)

// The first thing a tier case makes. In a case of the Stripe fixture only the fixture's child has a world to close:
// its parent gets nil.
func newTierClose(t *testing.T, caseId string, stripeFixture bool) *caseClose {
	t.Helper()
	if stripeFixture && os.Getenv(computeLedgerStripeChildEnv) != strconv.Itoa(os.Getppid()) {
		return nil
	}
	var reporter sidecartest.CaseReporter = t
	if stripeFixture {
		reporter = &tierCloseChildReporter{T: t}
	}
	closing := newCaseCloseFor(t, reporter, caseId, nil)
	closing.leaveOut("the case counts every charge, lot, block and invoice in the step that makes it", sidecartest.CaseCheckOnce, sidecartest.CaseCheckMoney)
	closing.leaveOut("the case's people act on their plans and their money, which no signed log records", sidecartest.CaseCheckRecord)
	closing.leaveOut("the case reads the app, ur and ur.io in the step that changes them", sidecartest.CaseCheckScreen)
	return closing
}

// The fixture's child as its close reports to it. A test that passes prints none of its log here, so the close's receipt
// goes to the child's output, where the parent finds it.
type tierCloseChildReporter struct {
	*testing.T
}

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
// money around it, and the close finds the note nowhere but there.
func (self *caseClose) tierNote(ctx context.Context, t testing.TB, network *WorldNetwork) {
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
}
