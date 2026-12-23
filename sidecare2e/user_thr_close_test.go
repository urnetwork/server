//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// How THR-1 to THR-5 end with the shared close (INTEGRATION.md 10.3, case_close_test.go): each thread a case leaves
// stands once, each of the person's devices shows what became of it, evs bills what crossed it, and what the person
// wrote is in nothing a service holds.
package sidecare2e

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	// what lands once: a question a run filed, by its words and its run, and a leftover that stands at the end
	thrCloseQuestion = "question filed"
	thrCloseStands   = "thread left standing"
	// the devices, as their reviewers name them, and what each shows
	thrCloseLaptop   = "the laptop"
	thrClosePhone    = "the phone"
	thrCloseReview   = "what is left open"
	thrCloseRuns     = "the app's view of the runs"
	thrCloseTerminal = "terminal"
)

// The close of a THR case at the due6 desk, made after its qualification and before its world. The desk ends it.
func newThrClose(t *testing.T, caseId string) *caseClose {
	t.Helper()
	closing := newCaseClose(t, caseId, nil)
	closing.leaveOut("the case reads who closed each thread, by what evidence and when, in the signed record as each step ends (thrReviewClosed)", sidecartest.CaseCheckRecord)
	return closing
}

// Keeps what a device showed for the close of the case that is running, which holds it to each of parts. A case with no
// close keeps nothing.
func thrShowed(device, what, text string, parts ...string) {
	closing := caseCloseRunning.Load()
	if closing == nil {
		return
	}
	closing.Screens().Showed(device, what, text)
	if 0 < len(parts) {
		closing.Screens().Says(device, what, parts...)
	}
}

// Runs one ur command as due6Desk.ur does, and keeps what it showed.
func (self *due6Desk) thrUr(ctx context.Context, t testing.TB, answer string, args ...string) string {
	t.Helper()
	shown := self.ur(ctx, t, answer, args...)
	thrShowed(thrCloseLaptop, thrCloseTerminal, "$ ur "+strings.Join(args, " ")+"\n"+shown)
	return shown
}

// Ends a run that filed each of questions and no other. What the desktop app showed of it is kept.
func (self *due6Run) closeThr(t testing.TB, questions ...string) {
	t.Helper()
	text := &strings.Builder{}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		for _, event := range self.events {
			data, err := json.Marshal(event)
			if err != nil {
				t.Fatal(err)
			}
			text.Write(data)
			text.WriteByte('\n')
		}
	}()
	thrShowed(thrCloseLaptop, thrCloseRuns, text.String())
	if closing := caseCloseRunning.Load(); closing != nil {
		for _, question := range questions {
			closing.Effects().Did(thrCloseQuestion, thrCloseKey(question, self.agent.Run().Id()))
		}
	}
	self.close(t)
}

func thrCloseKey(title string, runId sidecar.Id) string {
	return title + " of the run " + runId.String()
}

// What a THR case tells its close last: where its questions are read, that evs billed the network for what crossed it,
// and what each device must have shown by now.
func (self *due6Desk) endThr(ctx context.Context, t testing.TB, deviceParts map[string][]string) {
	t.Helper()
	closing := self.settings.Close
	closing.Effects().Read(thrCloseQuestion, func(ctx context.Context) ([]string, error) {
		keys := []string{}
		for _, version := range self.recordedThreads(ctx, t) {
			if thread := version.Thread; thread.Kind == sidecar.ThreadKindQuestion && thread.Source.RunId != nil {
				keys = append(keys, thrCloseKey(thread.Title, *thread.Source.RunId))
			}
		}
		return keys, nil
	})
	ledger := closing.transferLedger(self.network.T3Network)
	ledger.DrawsAtLeast(sidecar.QuotaMeterEvs+" "+self.network.Name, self.network.Name, 1)
	for device, parts := range deviceParts {
		closing.Screens().Says(device, thrCloseReview, parts...)
	}
}

// Readies the close of a THR case at the DUE desk: each thread it leaves stands once, both devices list the same ones,
// what the person wrote was on a device's screen and in no service, and evs billed the network for what crossed it.
func (self *dueDesk) closesThr(ctx context.Context, t testing.TB, closing *caseClose, written map[string]string) {
	t.Helper()
	if err := self.laptopRecord.Flush(ctx); err != nil {
		t.Fatalf("send the vault what the laptop wrote last: %v", err)
	}
	rows := func(review *sidecar.ThreadReview) []string {
		rows := []string{}
		for _, group := range review.Groups {
			for _, row := range group.Rows {
				rows = append(rows, row.Id+" "+row.State+" "+row.Title)
			}
		}
		slices.Sort(rows)
		return rows
	}
	kept := rows(thrLeftOf(t, self.app))
	if len(kept) == 0 {
		t.Fatal("the case left no thread for its close to read")
	}
	awaitThrLeft(ctx, t, self.phone, "what the laptop lists", func(review *sidecar.ThreadReview) bool { return slices.Equal(rows(review), kept) })
	for _, key := range kept {
		closing.Effects().Did(thrCloseStands, key)
	}
	closing.Effects().Read(thrCloseStands, func(context.Context) ([]string, error) { return rows(thrLeftOf(t, self.phone)), nil })
	for device, app := range map[string]*sdk.Sidecar{thrCloseLaptop: self.app, thrClosePhone: self.phone} {
		listed, err := app.Threads().List()
		if err != nil {
			t.Fatalf("read the open threads on %s: %v", device, err)
		}
		closing.Screens().Showed(device, thrCloseReview, listed)
		for _, value := range written {
			closing.Screens().Says(device, thrCloseReview, value)
		}
	}
	for kind, value := range written {
		closing.Plant(closing.currentCapture(), "planted: "+kind, value)
	}
	closing.transferLedger(self.network.T3Network).DrawsAtLeast(sidecar.QuotaMeterEvs+" "+self.network.Name, self.network.Name, 1)
}
