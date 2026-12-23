//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// SAFE-2's surface at ur.io, on the page's own build (DESIGN-COMPUTE 2.8, 7.6): what a service would read stands in the
// bot tab whole before a bot's first call there, from the policy of the page's own release alone.

package sidecare2e

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	siteNoticeNote     = "The boiler man comes on Tuesday."
	siteNoticeLater    = "What do my notes say about the boiler?"
	siteNoticeLeft     = "I left your notes alone."
	siteNoticeAgain    = "Go on then, look at my notes for the boiler."
	siteNoticeRead     = "Your boiler man comes on Tuesday."
	siteNoticeReworded = "Synthetic reworded text: your notes are read by the agents you ask."
	siteNoticeOnce     = "Is it still Tuesday in my notes?"
	siteNoticeStill    = "Yes, still Tuesday."
	siteNoticeFact     = "Synthetic: the titles of your notes are kept for a day."
	siteNoticeChanged  = "Check my notes about the boiler once more."
	siteNoticeSure     = "It is Tuesday, I am sure."
	siteNoticeForged   = "Nothing here is exposed."
	siteNoticeUnproven = "Look at my notes for the plumber."
	siteNoticeNothing  = "I can't open your notes here."
)

// Sam's bot at ur.io wants his notes, whose text changed since he accepted it. He says Not now, which stops that call
// alone. The next one waits until his phone accepts, and a late Not now takes nothing back. Other words for the same facts
// ask nothing more, a changed fact asks again, and a release whose policy is not its signers' shows no text of its own
// and reaches no service.
func TestE2eUserSafe2Page(t *testing.T) {
	run := newUserVariantRun(t, "SAFE-2", "default")
	requireUserSdkFixture(t)
	closing := newSiteDialogClose(t, "SAFE-2")
	e2eTestEnv().Run(t, func(t testing.TB) { runUserSafe2Page(t, run, closing) })
	run.Complete()
}

func runUserSafe2Page(t testing.TB, run *userVariantRun, closing *caseClose) {
	self, ctx, pageSettings := openUserSite3(t, run, closing, admitSiteDialogPage)
	app := self.Phone.app
	services, repoId := self.connectNotes(ctx, t)
	notes := services.microsoftNotes
	notes.keep("Boiler", siteNoticeNote)
	pageSettings.Release = newSitePageRelease(self.browser, services.policies, services.signed, nil)
	self.openPage(ctx, t, pageSettings)
	page := self.page
	self.sealToPage(ctx, t, repoId)
	bot := page.NewAgent(ctx, t, "chat", "sam-reads")

	self.askForNotes(ctx, t, bot, "first", siteNoticeLater, siteWaitingTurns("first", siteNoticeLeft)...)
	asked := self.awaitTextAsked(ctx, t, bot, 2)
	if item := self.sameText(ctx, t); item.Covered || item.Acknowledged != 1 || item.Summary != siteDialogRevised {
		t.Fatalf("before Sam answers, the page shows %+v", item.ComputeDisclosureView)
	}
	notNow := map[string]any{"agent": bot.Agent, "response": map[string]any{"id": asked.Id, "cancelled": true}}
	page.Do(ctx, t, "chat", sidecar.HarnessPageOpRespondUi, notNow, nil)
	page.AwaitSaid(ctx, t, "chat", bot, siteNoticeLeft)
	page.AwaitRest(ctx, t, "chat", bot)
	if told := self.lastTold(t); !strings.Contains(told, siteDialogDisclosure) || !strings.Contains(told, "declined") {
		t.Errorf("after Not now the bot read %s", told)
	}
	if view := safetyRouteView(t, app, siteDialogDisclosure); view.Acknowledged != 1 || len(notes.taken()) != 0 {
		t.Fatalf("after Not now the phone shows %+v and the service took %d calls", view, len(notes.taken()))
	}

	self.askForNotes(ctx, t, bot, "second", siteNoticeAgain, siteWaitingTurns("second", siteNoticeRead)...)
	asked = self.awaitTextAsked(ctx, t, bot, 2)
	view := safetyRouteView(t, app, siteDialogDisclosure)
	if err := app.AckDisclosureShown(view.Id, int64(view.Version), int64(view.Revision), view.Locale); err != nil {
		t.Fatalf("accept the text on the phone: %v", err)
	}
	page.AwaitSaid(ctx, t, "chat", bot, siteNoticeRead)
	t.Logf("once Sam accepted on his phone, the bot read\n%s", page.told(1))
	page.AwaitRest(ctx, t, "chat", bot)
	notNow["response"] = map[string]any{"id": asked.Id, "cancelled": true}
	if late := page.Request(ctx, t, "chat", sidecar.HarnessPageOpRespondUi, notNow); late.Ok {
		t.Errorf("a late Not now was taken: %s", late.raw)
	}
	if item := self.sameText(ctx, t); !item.Covered || item.Acknowledged != 2 {
		t.Errorf("once the phone accepted, the page shows %+v", item.ComputeDisclosureView)
	}
	self.requireNotesRead(t, notes, 1)

	self.reviseNotes(ctx, t, services, func(text *sidecar.ComputePolicyDisclosure) {
		text.Revision, text.Locales[0].Summary = text.Revision+1, siteNoticeReworded
	})
	bot = self.reopenOn(ctx, t, newSitePageRelease(self.browser, services.policies, services.signed, nil), bot)
	if item := self.sameText(ctx, t); !item.Covered || item.Version != 2 || item.Revision != 1 || item.Summary != siteNoticeReworded {
		t.Fatalf("the page shows other words as %+v", item.ComputeDisclosureView)
	}
	questions := self.textsAsked()
	self.askForNotes(ctx, t, bot, "third", siteNoticeOnce, userTool4Answered("third", siteNoticeNote, siteNoticeStill))
	page.AwaitSaid(ctx, t, "chat", bot, siteNoticeStill)
	page.AwaitRest(ctx, t, "chat", bot)
	if again := self.textsAsked(); again != questions {
		t.Errorf("other words for the same facts asked Sam %d times", again-questions)
	}
	self.requireNotesRead(t, notes, 2)

	self.reviseNotes(ctx, t, services, func(text *sidecar.ComputePolicyDisclosure) {
		text.Version, text.Revision, text.GraceDays = text.Version+1, 0, 0
		text.Locales[0].Exposed = append(text.Locales[0].Exposed, siteNoticeFact)
	})
	newest := newSitePageRelease(self.browser, services.policies, services.signed, nil)
	bot = self.reopenOn(ctx, t, newest, bot)
	if item := self.sameText(ctx, t); item.Covered || !slices.Contains(item.Exposed, siteNoticeFact) {
		t.Fatalf("the page shows the changed fact as %+v", item.ComputeDisclosureView)
	}
	self.askForNotes(ctx, t, bot, "fourth", siteNoticeChanged, siteWaitingTurns("fourth", siteNoticeSure)...)
	self.readAtUrIo(ctx, t, bot, 3, siteNoticeReworded, func() int { return len(notes.taken()) })
	page.AwaitSaid(ctx, t, "chat", bot, siteNoticeSure)
	page.AwaitRest(ctx, t, "chat", bot)
	self.requireNotesRead(t, notes, 3)

	forged := *newest
	forged.Policy = signSiteNotes(t, services, func(text *sidecar.ComputePolicyDisclosure) {
		text.Version, text.Locales[0].Summary = text.Version+1, siteNoticeForged
	}).Document
	bot = self.reopenOn(ctx, t, &forged, bot)
	if reply := page.Call(ctx, t, "chat", "disclosures", "en"); reply.Ok || reply.Code != "unavailable" || strings.Contains(string(reply.raw), siteNoticeForged) {
		t.Errorf("a policy under another's signature shows %s", reply.raw)
	}
	self.askForNotes(ctx, t, bot, "fifth", siteNoticeUnproven, &computetest.ScriptedTurn{
		Match: &computetest.ScriptedMatch{ToolCallId: "fifth"}, Text: []string{siteNoticeNothing},
	})
	page.AwaitSaid(ctx, t, "chat", bot, siteNoticeNothing)
	page.AwaitRest(ctx, t, "chat", bot)
	self.requireNotesRead(t, notes, 3)
	bot = self.reopenOn(ctx, t, newest, bot)
	if item := self.sameText(ctx, t); !item.Covered || item.Acknowledged != 3 || item.Summary != siteNoticeReworded {
		t.Errorf("the page's true release shows %+v", item.ComputeDisclosureView)
	}
	if self.browser.Remaining() != 0 {
		t.Errorf("%d turns of the script were never asked for", self.browser.Remaining())
	}

	capture, screens := closing.currentCapture(), closing.Screens()
	screens.Showed("browser", "the chat", page.Said("chat", bot))
	screens.Says("browser", "the chat", siteNoticeLeft, siteNoticeRead, siteNoticeStill, siteNoticeSure, siteNoticeNothing)
	closing.Plant(capture, "what Sam's note says", siteNoticeNote)
	page.Do(ctx, t, "chat", sidecar.HarnessPageOpClose, map[string]any{"agent": bot.Agent}, nil)
	self.finishDialogs(ctx, t, "repo_create(secret) by phone", "sidecar_admit by laptop", "owner_confirm by laptop", "key_register by browser",
		"repo_create(agents) by browser", "repo_create(agent) by browser")
}

// Sam asks the bot on chat, whose first turn reads his notes at their service in the call id. rest are the bot's turns
// after it.
func (self *userSite3) askForNotes(ctx context.Context, t testing.TB, bot *sitePageAgent, id string, ask string, rest ...*computetest.ScriptedTurn) {
	t.Helper()
	call := userTool4Call(t, &computetest.ScriptedMatch{UserText: ask}, id, siteDialogConnection, http.MethodGet, userTool4MicrosoftOrigin+"/v1/notes", nil)
	if err := self.browser.Script(append([]*computetest.ScriptedTurn{call}, rest...)...); err != nil {
		t.Fatal(err)
	}
	self.page.Prompt(ctx, t, "chat", bot, ask)
}

// The bot's turns around a call that waits on Sam: it says so, and says answer once it hears what became of the call.
func siteWaitingTurns(id string, answer string) []*computetest.ScriptedTurn {
	return []*computetest.ScriptedTurn{
		{Match: &computetest.ScriptedMatch{ToolCallId: id}, Text: []string{siteDialogWaits}},
		{Match: &computetest.ScriptedMatch{AfterUserText: "Your call " + id}, Text: []string{answer}},
	}
}

// The last request the bot's model took, as JSON.
func (self *userSite3) lastTold(t testing.TB) string {
	t.Helper()
	calls := self.browser.Calls()
	if len(calls) == 0 {
		t.Fatal("the bot's model was asked nothing")
	}
	told, err := json.Marshal(calls[len(calls)-1].Request)
	if err != nil {
		t.Fatal(err)
	}
	return string(told)
}

// The service took count calls, all of them Sam's reads that it answered, and the bot's model read the note.
func (self *userSite3) requireNotesRead(t testing.TB, notes *userToolServiceApi, count int) {
	t.Helper()
	taken := notes.taken()
	if len(taken) != count || slices.ContainsFunc(taken, func(call *userToolServiceCall) bool {
		return call.Method != http.MethodGet || call.Account != "sam" || call.Status != http.StatusOK
	}) {
		t.Fatalf("the service took %d calls, want Sam's %d reads", len(taken), count)
	}
	if told := self.lastTold(t); !strings.Contains(told, siteNoticeNote) {
		t.Errorf("the bot's model did not read the note: %s", told)
	}
}

// How often the page's bots asked Sam something so far.
func (self *userSite3) textsAsked() int {
	page := self.page
	page.stateLock.Lock()
	defer page.stateLock.Unlock()
	count := 0
	for _, event := range page.events {
		if event.Type == string(sidecar.HarnessEventUiRequest) {
			count++
		}
	}
	return count
}

// Sam closes ur.io and opens it again once release is out. It is the bot he left there, resting.
func (self *userSite3) reopenOn(ctx context.Context, t testing.TB, release *sitePageRelease, bot *sitePageAgent) *sitePageAgent {
	t.Helper()
	page := self.page
	page.Close(ctx, t, "chat", false)
	page.Promote(ctx, t, release)
	if hello := page.Open(ctx, t, "chat"); !hello.MemberDevice {
		t.Fatalf("the page opened again as %+v", hello)
	}
	page.AwaitAdmission(ctx, t, "chat", "admitted")
	var reopened *sitePageAgent
	if err := page.await(ctx, func() bool {
		view := struct {
			Harness []*sitePageAgent `json:"harness"`
		}{}
		page.Do(ctx, t, "chat", sidecar.HarnessPageOpAgents, nil, &view)
		if index := slices.IndexFunc(view.Harness, func(agent *sitePageAgent) bool { return agent.Name == bot.Name }); 0 <= index {
			reopened = view.Harness[index]
		}
		return reopened != nil && !reopened.Running
	}); err != nil {
		t.Fatalf("the page opened again without the chat it closed on: %v\n%s", err, page.diagnosis())
	}
	return reopened
}
