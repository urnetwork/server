//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// SCRUB-10 (DESIGN-COMPUTE §37.6 to §37.12) with ur.io: the run whose result shows two values no rule finds is open on Dana's
// phone and on ur.io, on the page's own build. TestE2eUserScrub10Phone (user_scrub_redact_test.go) holds what the phone's
// model, its record and an outage come to. That a selected text goes from ur.io's screen to this controller and nowhere else,
// the clipboard among it, is of the page's own components (ur.io's tests/sidecar/app-selected-text.test.mjs), and no device of
// the stack shows a notification.

package sidecare2e

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	redactPageAsk   = "Read the door page"
	redactPageAgain = "Read the page again"
	redactPageTold  = "The door opens from eight."
	redactPageSame  = "The hours are as they were."
	redactDoorPath  = "/studio/door"
	redactAgainPath = "/studio/door/again"
)

// One view of the sdk's that a tab of ur.io holds.
type sitePageView struct {
	page       *sitePage
	tab        string
	controller string
	id         string
}

// Opens a controller's view in tab.
func (self *sitePage) OpenView(ctx context.Context, t testing.TB, tab string, controller string, args map[string]any) *sitePageView {
	t.Helper()
	opened := struct {
		View struct {
			Id string `json:"id"`
		} `json:"view"`
	}{}
	self.Do(ctx, t, tab, "view_open", map[string]any{"controller": controller, "args": args}, &opened)
	if opened.View.Id == "" {
		t.Fatalf("%s opened no view of %s", tab, controller)
	}
	return &sitePageView{page: self, tab: tab, controller: controller, id: opened.View.Id}
}

// Reads the view's whole state into shown, and answers it as it came.
func (self *sitePageView) read(ctx context.Context, t testing.TB, shown any) string {
	t.Helper()
	reply := self.page.Request(ctx, t, self.tab, "view_read", map[string]any{"view": self.id})
	if !reply.Ok {
		t.Fatalf("%s at ur.io: %s\n%s", self.controller, reply.raw, self.page.diagnosis())
	}
	reply.into(t, shown)
	return string(reply.raw)
}

// One act on the view, whose outcome its next state shows.
func (self *sitePageView) act(ctx context.Context, t testing.TB, action string, args map[string]any) {
	t.Helper()
	if reply := self.page.Request(ctx, t, self.tab, "view_act", map[string]any{"view": self.id, "controller": self.controller, "action": action, "args": args}); !reply.Ok {
		t.Fatalf("%s on %s at ur.io: %s\n%s", action, self.controller, reply.raw, self.page.diagnosis())
	}
}

// What ur.io's privacy view of a run shows.
type redactPagePrivacy struct {
	View struct {
		Snapshot struct {
			Version int64             `json:"version"`
			Loading bool              `json:"loading"`
			Busy    bool              `json:"busy"`
			Entries []json.RawMessage `json:"entries"`
			Preview *struct {
				PlaceCount int  `json:"place_count"`
				RunCount   int  `json:"run_count"`
				Complete   bool `json:"complete"`
			} `json:"preview"`
		} `json:"snapshot"`
	} `json:"view"`
}

// Waits until the page's privacy view stands as wanted, and answers it with its text.
func (self *sitePageView) awaitPrivacy(ctx context.Context, t testing.TB, what string, wanted func(shown *redactPagePrivacy) bool) (*redactPagePrivacy, string) {
	t.Helper()
	var shown *redactPagePrivacy
	text := ""
	if err := self.page.awaitWithin(ctx, userRedactShareWait, func() bool {
		shown = &redactPagePrivacy{}
		text = self.read(ctx, t, shown)
		return !shown.View.Snapshot.Loading && !shown.View.Snapshot.Busy && wanted(shown)
	}); err != nil {
		t.Fatalf("%s: ur.io shows %s: %v\n%s", what, text, err, self.page.diagnosis())
	}
	return shown, text
}

// Dana's phone and her laptop's browser in one network, and what both have open.
type redactPageWorld struct {
	*userSite3
	dana *userHumanWorld
	// each open view of a run by where it is, whole as it stands
	open map[string]func() string
}

// The run as the phone's own screen has it.
func (self *redactPageWorld) openOnPhone(t testing.TB, api *sdk.Api, agentId string, runId sidecar.Id) {
	t.Helper()
	view := self.Phone.app.OpenSessionThreadViewController(api, agentId, runId.String())
	if view == nil {
		t.Fatal("the phone opened no run")
	}
	userVariantCleanup(t, view.Close)
	view.Start()
	self.open["the phone"] = func() string {
		encoded, err := json.Marshal(view.GetSnapshotSince(0))
		if err != nil {
			t.Fatal(err)
		}
		return string(encoded)
	}
}

// Waits until every open view shows the run as wanted, and answers what each shows then.
func (self *redactPageWorld) awaitOpen(ctx context.Context, t testing.TB, what string, wanted func(shown string) bool) map[string]string {
	t.Helper()
	shown, last := map[string]string{}, ""
	defer func() {
		if t.Failed() {
			t.Logf("%s shows %.6000s", last, shown[last])
		}
	}()
	for where, read := range self.open {
		last = where
		awaitPassiveVaultEveryT3(t, ctx, userRedactShareWait, 250*time.Millisecond, what+" on "+where, func(context.Context) (bool, error) {
			shown[where] = read()
			return wanted(shown[where]), nil
		})
	}
	return shown
}

// See the file's comment.
func TestE2eUserScrub10(t *testing.T) {
	run := newUserVariantRun(t, "SCRUB-10", "default")
	requireUserSdkFixture(t)
	closing := newSiteDialogClose(t, "SCRUB-10")
	closing.leaveOut("the agents read two pages of a site and send nothing", sidecartest.CaseCheckOnce)
	e2eTestEnv().Run(t, func(t testing.TB) { runUserScrub10(t, run, closing) })
	run.Complete()
}

// See the file's comment.
func runUserScrub10(t testing.TB, run *userVariantRun, closing *caseClose) {
	site, ctx, pageSettings := openUserSite3(t, run, closing, admitSiteDialogPage)
	site.openPage(ctx, t, pageSettings)
	page, phone := site.page, site.Phone.app
	self := &redactPageWorld{userSite3: site, open: map[string]func() string{}, dana: &userHumanWorld{
		closing: closing, world: site.World, space: site.Phone.space, owner: site.Owner, phone: site.Phone, vaultId: site.vaultId,
		privacy: closing.currentCapture(), record: site.phone.record, model: site.phone.model, modelName: site.phone.modelName, harness: site.phone.view,
	}}
	dana := self.dana
	key, code := newUserRedactForms(t, dana.typed("the studio's API key")), newUserRedactForms(t, dana.typed("the back door's code"))
	html := func(title string) string {
		return `<!doctype html><html lang="en"><head><title>` + title + `</title></head><body><main><h1>` + title + `</h1>
<p>The studio's door opens from eight each morning, and the machine beside it reads ` + key.value + ` from the panel. The back
door takes ` + code.value + ` on its keys. Tell the front desk before you change the hours, and keep this page beside the timetable.</p></main></body></html>`
	}
	dana.openWeb(t, map[string]string{redactDoorPath: html("The studio door"), redactAgainPath: html("The studio door, again")})
	read := func(name, task, path, told string) *userHumanAgent {
		t.Helper()
		agent := dana.newAgent(ctx, t, name, []string{sidecar.WebFetchToolName}, []*computetest.ScriptedTurn{
			userHumanToolTurn(&computetest.ScriptedMatch{UserText: task}, name+"-page", sidecar.WebFetchToolName,
				userHumanArguments(t, map[string]any{"url": "https://" + userHumanSiteHost + path})),
			userHumanTextTurn(&computetest.ScriptedMatch{ToolCallId: name + "-page"}, told),
		})
		if err := agent.view.Prompt(agent.agentId, task+" at https://"+userHumanSiteHost+path+" for me."); err != nil {
			t.Fatal(err)
		}
		agent.awaitCalls(ctx, t, 2)
		if err := agent.agent.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}
		userBot4PublishHistory(ctx, t, phone.Core(), site.phone.record)
		return agent
	}

	// the run is open on the phone and at ur.io, and both show both values
	first := read("door", redactPageAsk, redactDoorPath, redactPageTold)
	runId := first.agent.Run().Id()
	self.openOnPhone(t, userSdkAccountApi(ctx, t, site.Phone.space, site.Credential), first.agentId, runId)
	thread := page.OpenView(ctx, t, "chat", "sessionThread", map[string]any{"agent_id": "", "run_id": runId.String()})
	self.open["ur.io"] = func() string { return thread.read(ctx, t, &struct{}{}) }
	self.awaitOpen(ctx, t, "the run with both values", func(shown string) bool {
		return len(key.in(shown)) != 0 && len(code.in(shown)) != 0 && strings.Contains(shown, redactPageTold)
	})
	privacy := page.OpenView(ctx, t, "chat", "runPrivacy", map[string]any{"run": runId.String()})
	privacy.awaitPrivacy(ctx, t, "before any redaction", func(shown *redactPagePrivacy) bool { return shown.View.Snapshot.Version != 0 })

	// 1. the sheet over the text that Dana selected on the phone, and Redact
	recorded := key.recorded(ctx, t, site.phone.record, site.vaultId)
	screen := phone.OpenRunPrivacyViewController(runId.String())
	if screen == nil {
		t.Fatal("the phone has no privacy view of the run")
	}
	userVariantCleanup(t, screen.Close)
	screen.Start()
	userRecoveryWait(ctx, t, "the phone's privacy view", func() (bool, error) {
		shown := screen.GetSnapshot()
		return !shown.Busy && shown.Entries != nil && !shown.ListUnavailable, nil
	})
	if err := screen.Preview(screen.GetSnapshot().Version, []byte(key.value)); err != nil {
		t.Fatalf("select the key and open its sheet: %v", err)
	}
	sheet := screen.GetSnapshot().Preview
	if sheet == nil || !sheet.Complete || sheet.RunCount != 1 || sheet.PlaceCount != recorded[runId.String()] || len(recorded) != 1 {
		t.Fatalf("the phone's sheet counts %+v, want the places %v", sheet, recorded)
	}
	if err := screen.ConfirmPreview(sheet.Version, true); err != nil {
		t.Fatalf("press Redact on the phone: %v", err)
	}
	// the key her devices share her redactions by, from the first one on
	dana.statements = append(dana.statements, "repo_create(secret) by phone")

	// 2. both draw the run again with the marker, and the text beside it stays
	masked := func(told string, forms ...*userRedactForms) func(shown string) bool {
		return func(shown string) bool {
			for _, form := range forms {
				if len(form.in(shown)) != 0 {
					return false
				}
			}
			return strings.Contains(shown, userRedactMarker) && strings.Contains(shown, told)
		}
	}
	for where, shown := range self.awaitOpen(ctx, t, "the run without the key", masked(redactPageTold, key)) {
		if len(code.in(shown)) == 0 {
			t.Errorf("%s lost the text that Dana did not redact: %.4000s", where, shown)
		}
	}
	// the list holds the key by what a later match needs, on both
	listed := userHumanRedactions(t, dana)
	encoded, err := json.Marshal(listed)
	if err != nil {
		t.Fatal(err)
	}
	key.checkListed(t, phone.Core(), listed, string(encoded))
	// ur.io's Privacy page lists what is decided; a run's own view has its open questions alone
	listedAtUrIo := func(what string, count int) string {
		t.Helper()
		_, text := page.OpenView(ctx, t, "chat", "privacy", map[string]any{}).awaitPrivacy(ctx, t, what, func(shown *redactPagePrivacy) bool {
			return len(shown.View.Snapshot.Entries) == count
		})
		return text
	}
	text := listedAtUrIo("after the phone's Redact", 1)
	if held := key.in(text); len(held) != 0 {
		t.Errorf("ur.io's list holds the key %v: %s", held, text)
	}

	// Dana selects the code at ur.io: the same count, and Redact there draws both again
	recorded = code.recorded(ctx, t, site.phone.record, site.vaultId)
	shown, _ := privacy.awaitPrivacy(ctx, t, "before the second redaction", func(shown *redactPagePrivacy) bool { return shown.View.Snapshot.Version != 0 })
	privacy.act(ctx, t, "previewText", map[string]any{"version": shown.View.Snapshot.Version, "text": code.value})
	shown, text = privacy.awaitPrivacy(ctx, t, "the sheet over the code", func(shown *redactPagePrivacy) bool { return shown.View.Snapshot.Preview != nil })
	if sheet := shown.View.Snapshot.Preview; !sheet.Complete || sheet.RunCount != 1 || sheet.PlaceCount != recorded[runId.String()] || len(recorded) != 1 {
		t.Errorf("ur.io's sheet counts %+v, want the places %v", sheet, recorded)
	}
	if held := code.in(text); len(held) != 0 {
		t.Errorf("ur.io's sheet holds the code %v: %s", held, text)
	}
	privacy.act(ctx, t, "confirmPreview", map[string]any{"version": shown.View.Snapshot.Version, "confirm": true})
	redrawn := self.awaitOpen(ctx, t, "the run without both values", masked(redactPageTold, key, code))
	listedAtUrIo("after ur.io's Redact", 2)

	// a later result with both reaches the model, the phone and ur.io as markers
	later := read("again", redactPageAgain, redactAgainPath, redactPageSame)
	told := userHumanLastMessage(t, later.calls()[1])
	key.checkMasked(t, "the later result the model read", told)
	code.checkMasked(t, "the later result the model read", told)
	key.checkMasked(t, "the later run on the phone's screen", strings.Join(later.events(), "\n"))
	code.checkMasked(t, "the later run on the phone's screen", strings.Join(later.events(), "\n"))
	laterThread := page.OpenView(ctx, t, "chat", "sessionThread", map[string]any{"agent_id": "", "run_id": later.agent.Run().Id().String()})
	self.open = map[string]func() string{"ur.io": func() string { return laterThread.read(ctx, t, &struct{}{}) }}
	self.awaitOpen(ctx, t, "the later run", masked(redactPageSame, key, code))

	// no surface shows either once its holders confirm, and neither redaction is done before each has (§37.9's confirms). The
	// computer that set the network up keeps her history too and runs no record yet, as one that is off: the phone waits for it
	// alone. Then its record runs, as its daemon has it, and the history is rewritten on all of them
	computer := dana.owner.Sidecar()
	waiting := awaitUserRedactList(ctx, t, phone, "both redactions on the phone, which wait for the computer alone", func(listed *sidecar.RedactionListView) bool {
		return len(listed.Entries) == 2 && !slices.ContainsFunc(listed.Entries, func(entry *sidecar.RedactionEntry) bool {
			progress := listed.Progress[entry.Id]
			return progress == nil || progress.Done || len(progress.WaitingFor) != 1 || progress.WaitingFor[0].SidecarId != computer.Identity().SidecarId
		})
	})
	dana.reader = prepareUserBotFileRecord(ctx, t, computer)
	if _, err := computer.AddComponent(sidecar.NewRecordComponent(dana.reader)); err != nil {
		t.Fatalf("run the record's component on the computer: %v", err)
	}
	for _, entry := range waiting.Entries {
		awaitUserRedactProgress(ctx, t, phone, "the phone", entry.Id, func(progress *sidecar.RedactionProgress) bool { return progress.Done })
	}
	for where, record := range map[string]*sidecar.SidecarRecord{"the phone": site.phone.record, "the computer": dana.reader} {
		for what, forms := range map[string]*userRedactForms{"the key": key, "the code": code} {
			if left := forms.recorded(ctx, t, record, site.vaultId); len(left) != 0 {
				t.Errorf("%s still reads %s in the record: %v", where, what, left)
			}
		}
	}
	// the run opened anew has markers alone
	page.Close(ctx, t, "chat", false)
	page.Open(ctx, t, "again")
	page.AwaitAdmission(ctx, t, "again", "admitted")
	reopened := page.OpenView(ctx, t, "again", "sessionThread", map[string]any{"agent_id": "", "run_id": runId.String()})
	self.open = map[string]func() string{"ur.io, opened again,": func() string { return reopened.read(ctx, t, &struct{}{}) }}
	self.awaitOpen(ctx, t, "the run", masked(redactPageTold, key, code))

	dana.captureAgent(t, later)
	screens := closing.Screens()
	screens.Showed(userVariantPhone, "the run", redrawn["the phone"])
	screens.Says(userVariantPhone, "the run", userRedactMarker, redactPageTold)
	screens.Showed("browser", "the run", redrawn["ur.io"])
	screens.Says("browser", "the run", userRedactMarker, redactPageTold)
	// the later run's answer is in what captureAgent keeps for the scan, so the first run's is looked for
	closing.Plant(closing.currentCapture(), "what Dana's agent told her", redactPageTold)
	site.finishDialogs(ctx, t, append([]string{"sidecar_admit by laptop", "owner_confirm by laptop", "key_register by browser"}, dana.statements...)...)
}
