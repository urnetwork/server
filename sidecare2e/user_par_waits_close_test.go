//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// How PAR-11 to PAR-14 end with the shared close (INTEGRATION.md 10.3, case_close_test.go). Each of the person's devices
// shows the signed history of every run in the vault, or a busy session's runs as they ended, and no service of
// URnetwork's may hold a word of either.
package sidecare2e

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// What a case of these reads itself, so its close leaves it out.
const (
	parWaitOnceEntries  = "the case reads every entry of both runs from the store, each once and in order"
	parWaitOnceActs     = "the case finds each prompt, steer and follow-up in one request of the model and no other"
	parWaitOnceWaits    = "the case reads each wait's start and end once, and the one approved change by its version"
	parWaitOnceSessions = "the case holds each session's record to the runs it took, each once and in order"

	parWaitSessionPlan   = "each session's own plan pays for its runs, and no model the network pays for is asked"
	parWaitSessionRecord = "the case reads each run's end on the asking phone; ATTACH-9 reads such a run's signed entries"
	parWaitSignedHistory = "the case opens its signed runs itself, and each device's screen here is every one of them"
)

// The shortest text the close looks for.
const parWaitPrivateMinByteCount = 12

// parWaitCase is a test of PAR-11 to PAR-14, with its qualification and its close.
type parWaitCase struct {
	*caseClose
	qualification *userParQualification
}

// Opens a test's close, the first thing it makes. once, money and record say where the case reads those itself.
func openParWaitCase(t *testing.T, caseId string, variants []string, once, money, record string, checkpoints ...string) *parWaitCase {
	t.Helper()
	qualification := userParQualificationFor(t, caseId, variants, checkpoints...)
	// the line follows what the close finds, and is withheld by any of it
	t.Cleanup(func() { qualification.report(t) })
	closing := newCaseClose(t, caseId, nil)
	closing.leaveOut(once, sidecartest.CaseCheckOnce)
	closing.leaveOut(money, sidecartest.CaseCheckMoney)
	closing.leaveOut(record, sidecartest.CaseCheckRecord)
	return &parWaitCase{caseClose: closing, qualification: qualification}
}

// Runs the test on the PAR stack and closes it with what its laptop and its phone read of every run.
func (self *parWaitCase) run(t *testing.T, name string, run func(testing.TB, context.Context, *userParStack), configure ...func(*sidecar.SidecarSettings)) {
	t.Helper()
	withUserParStackWorld(t, name, nil, self.join, func(t testing.TB, ctx context.Context, stack *userParStack) {
		run(t, ctx, stack)
		texts := stack.model.scripted()
		self.plant(texts...)
		records := []struct {
			device string
			record *sidecar.SidecarRecord
		}{{"laptop", stack.writer}, {"phone", stack.phoneRecord}}
		// each device reads what the other wrote, so both have written first
		for _, each := range records {
			userBot4Flush(ctx, t, each.record)
		}
		for _, each := range records {
			self.showRuns(ctx, t, each.device, each.record, stack.vaultId, texts...)
		}
		self.finish(ctx, t)
	}, configure...)
}

// Tells the close what device reads of every signed run in the vault, which must hold each of texts.
func (self *parWaitCase) showRuns(ctx context.Context, t testing.TB, device string, record *sidecar.SidecarRecord, vaultId sidecar.Id, texts ...string) {
	t.Helper()
	self.Screens().Showed(device, parSignedRuns, parWaitWords(parSignedHistory(ctx, t, record, vaultId)))
	self.Screens().Says(device, parSignedRuns, texts...)
}

// Holds every service to have none of texts, each long enough that only it could match.
func (self *parWaitCase) plant(texts ...string) {
	for _, text := range texts {
		if parWaitPrivateMinByteCount <= len(text) {
			self.Plant(self.currentCapture(), open6PrivateKind(text), text)
		}
	}
}

// parWaitRun is a run that a busy desk's session took: the session, its task and its answer.
type parWaitRun struct{ session, task, answer string }

// Closes a test of a busy desk with its runs: the session shows each one's task and answer on the laptop, and the
// phone's list says how each ended.
func (self *parWaitCase) endDesk(ctx context.Context, t testing.TB, desk *userPar12Desk, runs []*parWaitRun) {
	t.Helper()
	answers := []string{}
	for _, run := range runs {
		what := run.session + "'s session"
		self.Screens().Showed("laptop", what, run.task+"\n"+run.answer)
		self.Screens().Says("laptop", what, run.answer)
		self.plant(run.task, run.answer)
		answers = append(answers, run.answer)
	}
	userAttach8Shows(t, desk, self.caseClose, "the finished runs", answers...)
	self.finish(ctx, t)
}

// The words of a signed history as a person reads them: its entries are JSON, which writes some of them escaped.
func parWaitWords(history string) string {
	words := &strings.Builder{}
	var read func(value any)
	read = func(value any) {
		switch value := value.(type) {
		case string:
			words.WriteString(value)
			words.WriteByte('\n')
		case []any:
			for _, item := range value {
				read(item)
			}
		case map[string]any:
			for _, item := range value {
				read(item)
			}
		}
	}
	for line := range strings.Lines(history) {
		var item any
		if json.Unmarshal([]byte(line), &item) != nil {
			words.WriteString(line)
			continue
		}
		read(item)
	}
	return words.String()
}

// The person's and the agents' words the script answers, once each. The Harness's own request for a summary is not one.
func (self *userParModel) scripted() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	texts := slices.DeleteFunc(slices.Clone(self.texts), func(text string) bool { return text == bot4Summarize })
	slices.Sort(texts)
	return slices.Compact(texts)
}
