//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// SCRUB-10 between a phone and ur.io, on the page's own build (DESIGN-COMPUTE 37.11, 37.12; DESIGN-UI.md T39): a value no
// rule finds, redacted on one of the two, is gone from the run that the other has open. The page's run view and its Redact
// are drawn from the sdk's controllers in the page's Worker, which the case drives as the screen does (mmm's areas/bot/run).

package sidecare2e

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	siteRedactDoor     = "synthetic-panel-5830-lantern"
	siteRedactGate     = "synthetic-panel-1964-harbour"
	siteRedactAsk      = "What does the panel by the door read?"
	siteRedactAskGate  = "And the panel at the gate?"
	siteRedactAskAgain = "Look at the door's note once more."
	siteRedactAnswered = "The panel by the door reads "
	siteRedactGateSaid = "The one at the gate reads "
	siteRedactSame     = "The door's note is as it was."
)

// Sam's bot at ur.io reads a note with a key that no rule finds, and his run shows it. He redacts it on his phone, whose
// sheet counts where it stands first: the run open at ur.io is drawn again with the marker, his record on the phone holds the
// key no more, and a later result with it reaches the bot as the marker. The key of another note he redacts at ur.io itself,
// and his phone has that decision too.
func TestE2eUserScrub10(t *testing.T) {
	run := newUserVariantRun(t, "SCRUB-10", "default")
	requireUserSdkFixture(t)
	closing := newSiteDialogClose(t, "SCRUB-10")
	e2eTestEnv().Run(t, func(t testing.TB) { runUserScrub10(t, run, closing) })
	run.Complete()
}

// See the file's comment.
func runUserScrub10(t testing.TB, run *userVariantRun, closing *caseClose) {
	self, ctx, pageSettings := openUserSite3(t, run, closing, admitSiteDialogPage)
	app := self.Phone.app
	services, repoId := self.connectNotes(ctx, t)
	notes := services.microsoftNotes
	notes.keep("Door", "The panel by the door reads "+siteRedactDoor+" until May.")
	gateId := notes.keep("Gate", "The panel at the gate reads "+siteRedactGate+" until June.")
	pageSettings.Release = newSitePageRelease(self.browser, services.policies, services.signed, nil)
	self.openPage(ctx, t, pageSettings)
	page := self.page
	disturbed := run.DisturbDevice(t, self.userVariantWorld, 0, 1, userVariantFault{Device: pageSettings.Name, Service: "evs"})
	self.sealToPage(ctx, t, repoId)
	disturbed()
	door, gate := newUserRedactForms(t, siteRedactDoor), newUserRedactForms(t, siteRedactGate)

	// 1. the run at ur.io shows the key
	bot := page.NewAgent(ctx, t, "chat", "sam-reads")
	self.askForNotes(ctx, t, bot, "door", siteRedactAsk, siteWaitingTurns("door", siteRedactAnswered+siteRedactDoor)...)
	self.readAtUrIo(ctx, t, bot, 2, siteDialogRevised, func() int { return len(notes.taken()) })
	page.AwaitSaid(ctx, t, "chat", bot, siteRedactAnswered+siteRedactDoor)
	page.AwaitRest(ctx, t, "chat", bot)
	thread := page.OpenView(ctx, t, "chat", "sessionThread", map[string]any{"agent_id": bot.Agent, "run_id": ""})
	before := thread.Await(ctx, t, "the key in the run at ur.io", func(shown string) bool { return strings.Contains(shown, siteRedactAnswered+siteRedactDoor) })

	// 2. Sam selects it on his phone and taps Redact, once the sheet says where it stands
	record, err := app.Core().Record()
	if err != nil {
		t.Fatal(err)
	}
	userRecoveryWait(ctx, t, "the run of ur.io in the record on Sam's phone", func() (bool, error) {
		return len(door.recorded(ctx, t, record, self.vaultId)) == 1, nil
	})
	sheet := self.redactOnPhone(ctx, t, bot, siteRedactDoor)
	t.Logf("the phone's sheet counts %d places in %d runs", sheet.PlaceCount, sheet.RunCount)

	// ur.io draws the open run again, and the record on the phone holds the key no more
	after := thread.Await(ctx, t, "the run at ur.io without the key", func(shown string) bool {
		return len(door.in(shown)) == 0 && strings.Contains(shown, userRedactMarker)
	})
	userRecoveryWait(ctx, t, "the record on Sam's phone without the key", func() (bool, error) {
		return len(door.recorded(ctx, t, record, self.vaultId)) == 0, nil
	})

	// a later result with the key
	self.askForNotes(ctx, t, bot, "again", siteRedactAskAgain, siteReadTurn("again", siteRedactSame))
	page.AwaitSaid(ctx, t, "chat", bot, siteRedactSame)
	page.AwaitRest(ctx, t, "chat", bot)
	calls := self.browser.Calls()
	door.checkMasked(t, "the later result the bot read", userHumanLastMessage(t, calls[len(calls)-1]))
	door.checkMasked(t, "the later run at ur.io", thread.Read(ctx, t))

	// 3. the key at the gate, which Sam redacts in the run at ur.io
	asked := userTool4Call(t, &computetest.ScriptedMatch{UserText: siteRedactAskGate}, "gate", siteDialogConnection, http.MethodGet,
		userTool4MicrosoftOrigin+"/v1/notes/"+gateId, nil)
	if err := self.browser.Script(asked, siteReadTurn("gate", siteRedactGateSaid+siteRedactGate)); err != nil {
		t.Fatal(err)
	}
	page.Prompt(ctx, t, "chat", bot, siteRedactAskGate)
	page.AwaitSaid(ctx, t, "chat", bot, siteRedactGateSaid+siteRedactGate)
	page.AwaitRest(ctx, t, "chat", bot)
	before += thread.Await(ctx, t, "the second key in the run at ur.io", func(shown string) bool { return strings.Contains(shown, siteRedactGateSaid+siteRedactGate) })
	self.redactOnPage(ctx, t, page.Agent(ctx, t, "chat", bot.Name), siteRedactGate)
	after += thread.Await(ctx, t, "the run at ur.io without the second key", func(shown string) bool { return len(gate.in(shown)) == 0 })
	listed := awaitUserRedactList(ctx, t, app, "both keys as redacted, on Sam's phone", func(listed *sidecar.RedactionListView) bool {
		return len(listed.Entries) == 2 && !slices.ContainsFunc(listed.Entries, func(entry *sidecar.RedactionEntry) bool { return entry.State != sidecar.RedactionStateRedact })
	})
	if encoded, err := json.Marshal(listed); err != nil || len(door.in(string(encoded)))+len(gate.in(string(encoded))) != 0 {
		t.Errorf("the list on Sam's phone holds a key: %v", err)
	}
	if self.browser.Remaining() != 0 {
		t.Errorf("%d turns of the script were never asked for", self.browser.Remaining())
	}

	capture, screens := closing.currentCapture(), closing.Screens()
	screens.Showed("browser", "the run", before)
	screens.Showed("browser", "the run, redacted", after)
	screens.Says("browser", "the run, redacted", userRedactMarker)
	closing.Plant(capture, "what Sam asked", siteRedactAsk)
	closing.Plant(capture, "what the panel by the door reads", siteRedactDoor)
	closing.Plant(capture, "what the panel at the gate reads", siteRedactGate)
	page.Do(ctx, t, "chat", sidecar.HarnessPageOpClose, map[string]any{"agent": bot.Agent}, nil)
	// the last is the key that Sam's devices share his redactions by, made with the first one
	self.finishDialogs(ctx, t, "repo_create(secret) by phone", "sidecar_admit by laptop", "owner_confirm by laptop", "key_register by browser",
		"repo_create(agents) by browser", "repo_create(agent) by browser", "repo_create(secret) by phone")
}

// Sam selects value in the bot's run on his phone, reads the sheet over it and taps Redact. It answers what the sheet said.
func (self *userSite3) redactOnPhone(ctx context.Context, t testing.TB, bot *sitePageAgent, value string) *sdk.SidecarPrivacyPreview {
	t.Helper()
	screen := self.Phone.app.OpenRunPrivacyViewController(bot.Run)
	if screen == nil {
		t.Fatal("the phone has no privacy screen")
	}
	defer screen.Close()
	screen.Start()
	userRecoveryWait(ctx, t, "what the phone says of the run's keys", func() (bool, error) {
		shown := screen.GetSnapshot()
		return !shown.Busy && shown.Entries != nil && !shown.ListUnavailable, nil
	})
	if err := screen.Preview(screen.GetSnapshot().Version, []byte(value)); err != nil {
		t.Fatalf("select the key and open its sheet: %v", err)
	}
	sheet := screen.GetSnapshot().Preview
	if sheet == nil || !sheet.Complete || sheet.PlaceCount == 0 || sheet.RunCount != 1 {
		t.Fatalf("the phone's sheet counts %+v, want the places of the one run", sheet)
	}
	if err := screen.ConfirmPreview(sheet.Version, true); err != nil {
		t.Fatalf("tap Redact: %v", err)
	}
	return sheet
}

// Sam selects value in the bot's run at ur.io and presses Redact there, as useRedact.js has it.
func (self *userSite3) redactOnPage(ctx context.Context, t testing.TB, bot *sitePageAgent, value string) {
	t.Helper()
	view := self.page.OpenView(ctx, t, "chat", "runPrivacy", map[string]any{"run": bot.Run})
	read := func(what string, done func(shown *sitePagePrivacy) bool) *sitePagePrivacy {
		t.Helper()
		shown := &sitePagePrivacy{}
		view.Await(ctx, t, what, func(raw string) bool {
			*shown = sitePagePrivacy{}
			return json.Unmarshal([]byte(raw), shown) == nil && !shown.Loading && !shown.Busy && 0 < shown.Version && done(shown)
		})
		return shown
	}
	shown := read("what ur.io says of the run's keys", func(shown *sitePagePrivacy) bool { return !shown.ListUnavailable })
	view.Act(ctx, t, "previewText", map[string]any{"version": shown.Version, "text": value})
	shown = read("ur.io's sheet over the key", func(shown *sitePagePrivacy) bool { return shown.Preview != nil })
	if shown.Preview.PlaceCount == 0 || shown.Preview.RunCount != 1 {
		t.Fatalf("ur.io's sheet counts %+v, want the places of the one run", shown.Preview)
	}
	view.Act(ctx, t, "confirmPreview", map[string]any{"version": shown.Version, "confirm": true})
	read("ur.io's answer to Redact", func(shown *sitePagePrivacy) bool { return shown.Preview == nil && !shown.ListUnavailable })
}

// What the runPrivacy controller tells ur.io's page, as far as Redact on a selected text reads it.
type sitePagePrivacy struct {
	Version         int64 `json:"version"`
	Loading         bool  `json:"loading"`
	Busy            bool  `json:"busy"`
	ListUnavailable bool  `json:"list_unavailable"`
	Preview         *struct {
		PlaceCount int `json:"place_count"`
		RunCount   int `json:"run_count"`
	} `json:"preview"`
}

// One of the sdk's controllers in the page's Worker, open for a screen of tab.
type sitePageView struct {
	page       *sitePage
	tab        string
	controller string
	id         string
}

// What the Worker answers for a view.
type sitePageViewAnswer struct {
	View struct {
		Id       string          `json:"id"`
		Snapshot json.RawMessage `json:"snapshot"`
	} `json:"view"`
}

// Opens a controller for a screen of tab, by its name in the page's table.
func (self *sitePage) OpenView(ctx context.Context, t testing.TB, tab string, controller string, args map[string]any) *sitePageView {
	t.Helper()
	opened := &sitePageViewAnswer{}
	self.Do(ctx, t, tab, "view_open", map[string]any{"controller": controller, "args": args}, opened)
	if opened.View.Id == "" {
		t.Fatalf("%s opened no %s", tab, controller)
	}
	return &sitePageView{page: self, tab: tab, controller: controller, id: opened.View.Id}
}

// One thing the person does on the screen.
func (self *sitePageView) Act(ctx context.Context, t testing.TB, action string, args map[string]any) {
	t.Helper()
	self.page.Do(ctx, t, self.tab, "view_act", map[string]any{"view": self.id, "controller": self.controller, "action": action, "args": args}, nil)
}

// What the screen draws, whole.
func (self *sitePageView) Read(ctx context.Context, t testing.TB) string {
	t.Helper()
	answer := &sitePageViewAnswer{}
	self.page.Do(ctx, t, self.tab, "view_read", map[string]any{"view": self.id}, answer)
	return string(answer.View.Snapshot)
}

// Waits until the screen draws what done looks for, and answers it.
func (self *sitePageView) Await(ctx context.Context, t testing.TB, what string, done func(shown string) bool) string {
	t.Helper()
	shown := ""
	if err := self.page.await(ctx, func() bool {
		shown = self.Read(ctx, t)
		return done(shown)
	}); err != nil {
		t.Fatalf("%s shows no %s: %v\nit shows %.4000s\n%s", self.tab, what, err, shown, self.page.diagnosis())
	}
	return shown
}
