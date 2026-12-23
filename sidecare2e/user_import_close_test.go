//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// How the cases of a review (user_import_words_test.go, user_import_cli_test.go) and of a running import
// (user_import_placed_test.go) end with the shared close (case_close_test.go): what Dana's devices showed, what the case
// did and how often, and what URnetwork's services may not hold of it.

package sidecare2e

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// How many windows one of these cases may open: each read of a source and each launch opens a few.
const userImportWindowCount = 100

// Accounts, in the close of the case that is running, for how the windows of an import's reads and launches end: the
// exits' own ends, and the world's, which may come in the minute an exit still waits for a device that ended a session.
func (self *userPublicNet) expectImportWindows(closing *caseClose) {
	self.t.Helper()
	self.expectImportWindowsOf(closing, userImportWindowCount)
}

// The same for a case that may open windowCount of them.
func (self *userPublicNet) expectImportWindowsOf(closing *caseClose, windowCount int) {
	self.t.Helper()
	self.expectWindowEnds(closing, windowCount)
	ids := func() []string {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		ids := []string{}
		for _, exit := range self.exits {
			ids = append(ids, exit.clientId.String())
		}
		return ids
	}()
	if err := closing.Surprises().Expect("the world ends while an exit waits its minute for a device that ended the session", sidecartest.CaseSurpriseError,
		`\] \[tls\](`+strings.Join(ids, "|")+`) server c=false `+caseRedisId+` completeHandshake failed: context canceled$`, 0, windowCount*len(ids)); err != nil {
		self.t.Fatal(err)
	}
}

// Keeps what Dana's terminal showed as what, which must say each of parts.
func (self *userImportDesk) shows(what string, text string, parts ...string) {
	screens := self.closing.Screens()
	screens.Showed("laptop", what, text)
	if len(parts) != 0 {
		screens.Says("laptop", what, parts...)
	}
}

// URnetwork's services learn neither what Dana read nor where it came from: plants each pack's source, which her terminal
// showed her, and the text of the packs' skills.
func (self *userImportDesk) requireStaysHome(packs ...string) {
	capture := self.closing.currentCapture()
	for _, name := range packs {
		self.closing.Plant(capture, "import's source", self.packs[name].Repo)
	}
	self.closing.Plant(capture, userImportPackText, userImportSkillText)
	self.closing.settings.Privacy.UnshownKindReasons[userImportPackText] = "a review names a pack's files and shows no text of theirs"
}

// The last step of a case at the desk. Its provider opens no room, so what it did is what it filed on Dana's phone: one
// request for each import she said yes to at her terminal.
func (self *userImportDesk) finishClose(ctx context.Context, t testing.TB) {
	t.Helper()
	if self.answered == 0 {
		self.closing.leaveOut("Dana says yes to no import, and requireRequests reads that none was filed", sidecartest.CaseCheckOnce)
	} else {
		self.closing.Effects().Read("import request", func(context.Context) ([]string, error) {
			filed := []string{}
			for _, id := range self.provider.requests() {
				filed = append(filed, id.String())
			}
			return filed, nil
		})
	}
	self.closing.leaveOut("a review and a declined import cost nothing: no room opens and no model is asked", sidecartest.CaseCheckMoney)
	self.closing.leaveOut("the case writes each request and its decision, which the daemon reads back from the signed log before the Get ends",
		sidecartest.CaseCheckRecord)
	self.closing.finish(ctx, t)
}

// Reads an import's page at Dana's terminal, whose source and commit are for her devices alone. Call it while the
// import's room runs.
func (self *userImportRoomWorld) showsImport(ctx context.Context, t testing.TB, closing *caseClose, name string, room *userImportRoom) string {
	t.Helper()
	fields := self.installed(t, name).Reference.Fields
	source, capture := strings.TrimPrefix(fields.Source, userImportForge), closing.currentCapture()
	shown := self.desk.mustRun(ctx, "import", "show", name)
	closing.Plant(capture, "import's source", source)
	closing.Plant(capture, "import's commit", fields.Commit)
	closing.Screens().Showed("laptop", "ur import show "+name, shown)
	closing.Screens().Says("laptop", "ur import show "+name, name, source, fields.Commit)
	self.expectRoomEnds(closing, room)
	return shown
}

// Dana says something to an import, and her phone reads it and the answer in the import's signed history. Both are for
// her devices alone.
func (self *userImportRoomWorld) talks(ctx context.Context, t testing.TB, closing *caseClose, room *userImportRoom) {
	t.Helper()
	capture := closing.currentCapture()
	typed, answer := "What can you do here? "+capture.CanaryText("command Dana typed"), "Read: "+capture.CanaryText("import's answer")
	room.answers(answer)
	runId := self.says(ctx, t, room, typed)
	for _, text := range []string{typed, answer} {
		self.requireHistory(ctx, t, runId, text)
	}
	closing.Screens().Showed("phone", "the import's history", self.historyText(ctx, t, runId))
	closing.Screens().Says("phone", "the import's history", typed, answer)
}

// As get. In a chaos run Dana's terminal goes away while her phone asks her: the daemon finishes the import she said yes
// to, which is asked for once and ends ready.
func (self *userImportRoomWorld) getWithFault(ctx context.Context, t testing.TB, qualification *userToolQualification, name string, source string, flags ...string) *userImportRoom {
	t.Helper()
	if qualification == nil || !qualification.chaos {
		return self.get(ctx, t, name, source, flags...)
	}
	qualification.interrupt(func() {
		self.importsNext(name)
		terminal := openUserImportTerminal(ctx, t, self.desk.cli, append([]string{"import", source}, flags...)...)
		// both notices are read once, before the first import
		if !self.noticesRead {
			for range 2 {
				terminal.expect("or anything else for Not now: ")
				terminal.answer(sidecar.HarnessDisclosureAcknowledgment)
			}
			self.noticesRead = true
		}
		self.whileCardWaits(func() error { return terminal.command.Process.Kill() })
		defer self.whileCardWaits(nil)
		terminal.expect("Import " + name + " into its own enclave? [y/N] ")
		terminal.answer("y")
		awaitPassiveVaultWithinT3(t, ctx, self.settings.GetTimeout, name+" to be ready without the terminal that asked for it", func(step context.Context) (bool, error) {
			raw, err := self.desk.app.Programs().InstalledPacks(name)
			if err != nil {
				// not listed yet
				return false, step.Err()
			}
			rows := *decodeUserImport[[]*sidecar.ProgramImportProgress](t, "the page of "+name, raw, nil)
			if len(rows) != 1 || rows[0].Phase != "ready" {
				return false, nil
			}
			// the Get's last step, after which a terminal would say ready: the room is bound to run the import's turns
			return slices.ContainsFunc(self.everyRoom(), func(room *userImportRoom) bool {
				if room.product != nil && rows[0].Live != nil && rows[0].Live.Talk {
					return room.at().EnclaveId.String() == rows[0].Reference.Enclave
				}
				return room.holds(func() bool { return room.claim.EnclaveId.String() == rows[0].Reference.Enclave && room.runtime != nil })
			}), nil
		})
		if err := terminal.command.Wait(); err == nil {
			t.Fatalf("the terminal outlived the fault:\n%s", terminal.screen())
		}
	})
	return self.roomNamed(t, self.installed(t, name).Reference.Enclave)
}
