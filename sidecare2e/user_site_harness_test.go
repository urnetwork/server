//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// SITE-3: ur.io does what the app does. Sam asks the bot on ur.io's page for a meeting time, approves the event there
// with the browser's own passkey, and goes on with the chat on the phone. The page is a device of Sam's like any: it is
// admitted on the laptop, its tools leave by the network's own exits, and once it is revoked it does nothing more. A run
// whose page closes under it is there again when Sam comes back. On Community the page keeps an island of its own.
//
// The page is the release's code with a local model the case scripts (testdata/page/testbuild), as every other device of a
// stack world has one: the browser's own engine is SITE-2's.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userSite3Ask      = "Find an hour with Rosa next week and add it to my calendar."
	userSite3Meeting  = "Coffee with Rosa"
	userSite3Busy     = "Dentist"
	userSite3Asked    = "Tuesday at 10:00 is free. I asked to add it."
	userSite3Added    = "It is on your calendar."
	userSite3Later    = "What did we settle on?"
	userSite3Settled  = "Coffee with Rosa, Tuesday at 10:00."
	userSite3Unended  = "Write Rosa a long letter about the trip."
	userSite3Untaken  = "Look at my week again."
	userSite3Approved = "approve"

	// Sam's account at Microsoft, whose calendar the apps and ur.io read through a connection
	userSite3Account = "sam-work"
	userSite3Outlook = "outlook"
)

// A waiting request as the page shows it (sidecar's PageApprovalItem).
type sitePageApproval struct {
	Id           string                       `json:"approval_id"`
	Kind         string                       `json:"kind"`
	Action       string                       `json:"action"`
	Channel      string                       `json:"channel"`
	Text         string                       `json:"text"`
	SidecarId    string                       `json:"sidecar_id"`
	MemberId     string                       `json:"member_id"`
	SafetyNumber string                       `json:"safety_number"`
	Decisions    []string                     `json:"decisions"`
	Confirmation string                       `json:"confirmation"`
	Presence     string                       `json:"presence"`
	Calendar     *sidecar.CalendarActionCards `json:"calendar"`
}

// The requests that wait for Sam on tab.
func (self *sitePage) Approvals(ctx context.Context, t testing.TB, tab string) []*sitePageApproval {
	t.Helper()
	reply := self.Call(ctx, t, tab, "approvalsPending")
	view := struct {
		Approvals struct {
			Items []*sitePageApproval `json:"items"`
		} `json:"approvals"`
	}{}
	if !reply.Ok {
		t.Fatalf("%s shows no waiting requests: %s\n%s", tab, reply.raw, self.diagnosis())
	}
	reply.into(t, &view)
	return view.Approvals.Items
}

// Waits until tab shows a request of action.
func (self *sitePage) AwaitApproval(ctx context.Context, t testing.TB, tab string, action string) *sitePageApproval {
	t.Helper()
	var found *sitePageApproval
	if err := self.await(ctx, func() bool {
		items := self.Approvals(ctx, t, tab)
		if index := slices.IndexFunc(items, func(item *sitePageApproval) bool { return item.Action == action }); 0 <= index {
			found = items[index]
		}
		return found != nil
	}); err != nil {
		t.Fatalf("%s shows no %s to decide: %v\n%s", tab, action, err, self.diagnosis())
	}
	return found
}

// A sheet of the key origin's own over a tab's page, as the person in front of it has it (testdata/page/host.mjs's Sheet).
// Every yes and every passkey of ur.io is asked for in one, and the page hears the outcome (owner decision 1441).
type sitePageSheet struct {
	// confirm for the sheet about an act or an approval, or loader.js's own name of another.
	Name string `json:"name"`
	// What it is for, which the page has no part in: the act or the card that it says.
	Args struct {
		Approval *sitePageApproval `json:"approval"`
		Decision string            `json:"decision"`
		Act      *struct {
			Save  string                  `json:"save"`
			Facts []*sidecar.ApprovalLine `json:"facts"`
		} `json:"act"`
	} `json:"args"`
	// What a sheet about a store says of it.
	Snapshot struct {
		Number   string `json:"number"`
		HolderId string `json:"holder_id"`
		Opens    string `json:"opens"`
	} `json:"snapshot"`
	// How it ended, empty while it lies there, and how often the person touched the browser's passkey for it.
	Outcome string `json:"outcome"`
	Touches int    `json:"touches"`
}

// The sheet over tab's page, nil for none. act is what the person does with it: they press the button named press, empty
// for its main one, or leave it; without either they look.
func (self *sitePage) sheet(ctx context.Context, t testing.TB, tab string, act map[string]any) *sitePageSheet {
	t.Helper()
	shown := struct {
		Sheet *sitePageSheet `json:"sheet"`
	}{}
	self.reply(t, "the key origin's sheet", self.mustAsk(ctx, t, "the key origin's sheet", map[string]any{"tab": tab, "sheet": act})).into(t, &shown)
	return shown.Sheet
}

// Waits until a sheet lies over tab's page.
func (self *sitePage) AwaitSheet(ctx context.Context, t testing.TB, tab string, what string) *sitePageSheet {
	t.Helper()
	var sheet *sitePageSheet
	if err := self.await(ctx, func() bool {
		sheet = self.sheet(ctx, t, tab, map[string]any{})
		return sheet != nil
	}); err != nil {
		t.Fatalf("no sheet asks on %s to %s: %v\n%s", tab, what, err, self.diagnosis())
	}
	return sheet
}

// The person's press on the sheet over tab's page, its main button where button is empty, and their touch of the browser's
// passkey for each ceremony after it.
func (self *sitePage) PressSheet(ctx context.Context, t testing.TB, tab string, button string) *sitePageSheet {
	t.Helper()
	sheet := self.sheet(ctx, t, tab, map[string]any{"press": button})
	if sheet == nil {
		t.Fatalf("the sheet over %s was gone before the person pressed on it\n%s", tab, self.diagnosis())
	}
	return sheet
}

// The person leaves the sheet over tab's page.
func (self *sitePage) LeaveSheet(ctx context.Context, t testing.TB, tab string) {
	t.Helper()
	if sheet := self.sheet(ctx, t, tab, map[string]any{"leave": true}); sheet == nil {
		t.Fatalf("the sheet over %s was gone before the person left it\n%s", tab, self.diagnosis())
	}
}

// What the page was told by a method of its client that ends once the person answered a sheet.
type sitePageCalled struct {
	raw json.RawMessage
	err error
}

// Calls a method of the page's client that waits for the person.
func (self *sitePage) callAway(ctx context.Context, tab string, method string, argument any) <-chan *sitePageCalled {
	answers := make(chan *sitePageCalled, 1)
	go func() {
		raw, err := self.ask(ctx, map[string]any{"tab": tab, "call": method, "args": []any{argument}})
		answers <- &sitePageCalled{raw: raw, err: err}
	}()
	return answers
}

// One method of the page's client that has the key origin ask the person: read holds the sheet to what it has to say before
// they press button. Answers what the page was told, and the sheet as it ended.
func (self *sitePage) CallAsked(ctx context.Context, t testing.TB, tab string, method string, argument any, button string, read func(sheet *sitePageSheet)) (*sitePageReply, *sitePageSheet) {
	t.Helper()
	answers := self.callAway(ctx, tab, method, argument)
	var told *sitePageCalled
	var sheet *sitePageSheet
	if err := self.await(ctx, func() bool {
		select {
		case told = <-answers:
			return true
		default:
		}
		sheet = self.sheet(ctx, t, tab, map[string]any{})
		return sheet != nil
	}); err != nil {
		t.Fatalf("%s on %s asks the person nothing: %v\n%s", method, tab, err, self.diagnosis())
	}
	if told != nil {
		t.Fatalf("%s on %s ended before the person was asked: %s %v\n%s", method, tab, told.raw, told.err, self.diagnosis())
	}
	read(sheet)
	sheet = self.PressSheet(ctx, t, tab, button)
	select {
	case told = <-answers:
	case <-ctx.Done():
		t.Fatalf("%s on %s was not told how the sheet ended: %v\n%s", method, tab, ctx.Err(), self.diagnosis())
	}
	if told.err != nil {
		t.Fatalf("%s in the browser: %v\n%s", method, told.err, self.diagnosis())
	}
	return self.reply(t, method, told.raw), sheet
}

// Sam makes this browser's passkey, which decides what the page itself asks.
func (self *sitePage) EnrollPresence(ctx context.Context, t testing.TB, tab string) {
	t.Helper()
	read := func(want string) {
		t.Helper()
		status := struct {
			Presence struct {
				State string `json:"state"`
			} `json:"presence"`
		}{}
		reply := self.Call(ctx, t, tab, "presenceStatus")
		reply.into(t, &status)
		if !reply.Ok || status.Presence.State != want {
			t.Fatalf("%s shows the browser's passkey as %s, want %s", tab, reply.raw, want)
		}
	}
	read(sidecar.PagePresenceEnroll)
	reply, sheet := self.CallAsked(ctx, t, tab, "showSheet", map[string]any{"sheet": "passkey", "language": "en", "theme": "dark"}, "", func(sheet *sitePageSheet) {
		if sheet.Name != "passkey" {
			t.Fatalf("%s asks for the browser's passkey with %+v", tab, sheet)
		}
	})
	// one touch makes it, and another proves it
	if !reply.Ok || sheet.Outcome != "added" || sheet.Touches < 2 {
		t.Fatalf("the browser's passkey on %s: %s after %d touches, %s\n%s", tab, reply.raw, sheet.Touches, sheet.Outcome, self.diagnosis())
	}
	read(sidecar.PagePresenceReady)
}

// Sam's decision on a card the page showed. The page's press only has the key origin ask him, whose sheet says the card,
// and his press there decides, signed by the browser's passkey where the card takes it.
func (self *sitePage) Decide(ctx context.Context, t testing.TB, tab string, item *sitePageApproval, decision string, selected []uint32) {
	t.Helper()
	if !slices.Contains(item.Decisions, decision) {
		t.Fatalf("%s offers %v, not %s", tab, item.Decisions, decision)
	}
	asked := map[string]any{"approvalId": item.Id, "decision": decision, "confirmation": item.Confirmation}
	if selected != nil {
		asked["selected"] = selected
	}
	if item.SafetyNumber != "" {
		asked["safetyNumber"] = item.SafetyNumber
	}
	reply, sheet := self.CallAsked(ctx, t, tab, "decideApproval", asked, "", func(sheet *sitePageSheet) {
		if card := sheet.Args.Approval; sheet.Name != "confirm" || sheet.Args.Decision != decision || card == nil || card.Id != item.Id ||
			card.Confirmation != item.Confirmation || card.Text != item.Text || card.SafetyNumber != item.SafetyNumber {
			t.Fatalf("the sheet over %s asks %+v for %+v", tab, sheet, item)
		}
	})
	if !reply.Ok || sheet.Outcome != "confirmed" || item.Presence != "" && sheet.Touches == 0 {
		t.Fatalf("%s on %s: %s after %d touches, %s\n%s", decision, tab, reply.raw, sheet.Touches, sheet.Outcome, self.diagnosis())
	}
}

// The page's Harness, as a tab shows one of its agents.
type sitePageAgent struct {
	Agent      string `json:"agent"`
	Name       string `json:"name"`
	Run        string `json:"run"`
	Model      string `json:"model"`
	Running    bool   `json:"running"`
	StopReason string `json:"stop_reason"`
}

// Opens a bot on tab with the model Sam picked for it.
func (self *sitePage) NewAgent(ctx context.Context, t testing.TB, tab string, name string) *sitePageAgent {
	t.Helper()
	return self.openAgent(ctx, t, tab, map[string]any{"name": name, "model": computetest.ScriptedModelDefaultName})
}

// The open bot of that name, as tab shows it.
func (self *sitePage) Agent(ctx context.Context, t testing.TB, tab string, name string) *sitePageAgent {
	t.Helper()
	return self.openAgent(ctx, t, tab, map[string]any{"name": name})
}

// Starts an agent in a tab.
func (self *sitePage) openAgent(ctx context.Context, t testing.TB, tab string, fields map[string]any) *sitePageAgent {
	t.Helper()
	view := struct {
		Harness *sitePageAgent `json:"harness"`
	}{}
	self.Do(ctx, t, tab, sidecar.HarnessPageOpAgent, fields, &view)
	if view.Harness == nil || view.Harness.Agent == "" || view.Harness.Run == "" {
		t.Fatalf("%s opened no bot: %+v", tab, view.Harness)
	}
	return view.Harness
}

// Sends the agent a prompt.
func (self *sitePage) Prompt(ctx context.Context, t testing.TB, tab string, agent *sitePageAgent, text string) {
	t.Helper()
	self.Do(ctx, t, tab, sidecar.HarnessPageOpPrompt, map[string]any{"agent": agent.Agent, "text": text}, nil)
}

// Waits until tab showed the agent say words to Sam.
func (self *sitePage) AwaitSaid(ctx context.Context, t testing.TB, tab string, agent *sitePageAgent, words string) {
	t.Helper()
	self.AwaitEvent(ctx, t, "the bot say "+words, func(event *sitePageEvent) bool {
		return event.Tab == tab && event.Agent == agent.Agent && event.Type == string(sidecar.HarnessEventMessageEnd) &&
			bytes.Contains(event.Raw, []byte(`"assistant"`)) && bytes.Contains(event.Raw, []byte(words))
	})
}

// All that tab showed of the agent.
func (self *sitePage) Said(tab string, agent *sitePageAgent) string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	shown := []string{}
	for _, event := range self.events {
		if event.Tab == tab && event.Agent == agent.Agent && event.Type == string(sidecar.HarnessEventMessageEnd) {
			shown = append(shown, string(event.Raw))
		}
	}
	return strings.Join(shown, "\n")
}

// Waits until the agent rests, which a tab reads as an app does.
func (self *sitePage) AwaitRest(ctx context.Context, t testing.TB, tab string, agent *sitePageAgent) {
	t.Helper()
	if err := self.await(ctx, func() bool { return !self.Agent(ctx, t, tab, agent.Name).Running }); err != nil {
		t.Fatalf("the bot on %s does not rest: %v\n%s", tab, err, self.diagnosis())
	}
}

// The page's test build lists the scripted model and nothing else, so a change to the one shows in the other.
func TestSitePageModelManifest(t *testing.T) {
	model, err := computetest.NewScriptedModel(nil)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := os.ReadFile("testdata/page/testbuild/infer_manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	built, err := sidecar.ParseInferManifest(encoded, sidecar.DefaultInferSettings())
	if err != nil {
		t.Fatal(err)
	}
	want, err := json.Marshal(model.Manifest())
	if err != nil {
		t.Fatal(err)
	}
	if got, err := json.Marshal(built); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("the page's build lists\n%s\nand the script answers for\n%s (%v)", got, want, err)
	}
}

// Sam's world: the laptop that admits, the phone that goes on with the chat, the page, the calendar beyond the exits and
// the volunteers whose exits lead there.
type userSite3 struct {
	*userVariantWorld
	run      *userVariantRun
	closing  *caseClose
	public   *userPublicNet
	calendar *userTool3
	page     *sitePage
	pageId   sidecar.Id
	browser  *computetest.ScriptedModel
	phone    *userBot4VariantApp
	vaultId  sidecar.Id
	keep     func(page *sitePage)
	// the connection that carries Sam's calendar at Microsoft
	connectionId sidecar.Id
}

// The authorities of the public net, which the page's test build trusts as the devices do by SSL_CERT_FILE.
func sitePublicNetRoots() []byte {
	userPublicNetRoots.stateLock.Lock()
	defer userPublicNetRoots.stateLock.Unlock()
	return bytes.Clone(userPublicNetRoots.roots)
}

// The browser's model and the phone's.
func newUserSite3Models(t testing.TB) (browser *computetest.ScriptedModel, phone *computetest.ScriptedModel) {
	t.Helper()
	models := []*computetest.ScriptedModel{}
	for _, args := range []*computetest.ScriptedModelArgs{{}, {Device: &sidecar.InferDeviceCapabilities{
		Platform: "ios/arm64", Class: sidecar.InferDeviceClassPhone, MemoryByteCount: 4 * 1024 * 1024 * 1024,
	}}} {
		model, err := computetest.NewScriptedModel(args)
		if err != nil {
			t.Fatal(err)
		}
		models = append(models, model)
	}
	return models[0], models[1]
}

// What Sam's bot does with the ask: it plans, reads the week, and asks to add the meeting beside what is there.
func (self *userSite3) meetingScript(t testing.TB) []*computetest.ScriptedTurn {
	t.Helper()
	days := self.calendar.days
	return append(userToolPlanned(t,
		userTool3Turn(&computetest.ScriptedMatch{UserText: userSite3Ask},
			userToolScriptedCall(t, "agenda", sidecar.CalendarToolList, map[string]any{"start": days.text(0, 0, 0), "end": days.text(7, 0, 0)})),
		userTool3Turn(&computetest.ScriptedMatch{ToolCallId: "agenda", ToolResultText: userSite3Busy},
			userToolScriptedCall(t, "add", sidecar.CalendarToolAdd, map[string]any{"events": []any{
				map[string]any{"title": userSite3Meeting, "start": days.text(1, 10, 0), "end": days.text(1, 11, 0), "time_zone": userCalendarZone},
			}})),
		userTool4Answered("add", "This hasn't happened yet", userSite3Asked),
	), &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: "Your call add"}, Text: []string{userSite3Added}})
}

// The close of a journey of SITE-3.
func newUserSite3Close(t *testing.T) *caseClose {
	t.Helper()
	closing := newCaseClose(t, "SITE-3", nil)
	closing.leaveOut("each model is of the device it answers on, which costs nothing, and nothing here is bought", sidecartest.CaseCheckMoney)
	return closing
}

// See the file's comment.
func TestE2eUserSite3(t *testing.T) {
	run := newUserVariantRun(t, "SITE-3", "node")
	requireUserSdkFixture(t)
	closing := newUserSite3Close(t)
	e2eTestEnv().Run(t, func(t testing.TB) { runUserSite3Hosted(t, run, closing) })
	run.Complete()
}

// See the file's comment.
func runUserSite3Hosted(t testing.TB, run *userVariantRun, closing *caseClose) {
	self, ctx, pageSettings := openUserSite3(t, run, closing, admitSiteDialogPage)
	// Sam's calendars, whose links the phone saves
	self.calendar = self.openCalendar(ctx, t, self.public)
	services := self.calendar.services
	pageSettings.Release = newSitePageRelease(self.browser, services.policies, services.signed, nil)
	self.openPage(ctx, t, pageSettings)
	self.sealToPage(ctx, t, self.connectionId)
	undisturb := run.DisturbDevice(t, self.userVariantWorld, 0, 1, userVariantFault{Device: pageSettings.Name, Service: "evs"})
	met := self.meet(ctx, t)
	undisturb()
	self.goOnOnPhone(ctx, t, met)
	self.closeMidRun(ctx, t)
	self.revokePage(ctx, t)

	capture := closing.currentCapture()
	closing.Plant(capture, "what Sam asked", userSite3Ask)
	closing.Plant(capture, "a meeting", userSite3Meeting)
	capture.Forbid("the calendar's password", []byte(userCalendarPassword))
	services.requireNoSecret(self.page.Shown()...)
	// each bot has a repo of its own: the page's first, the one that goes on with its chat on the phone, and the page's second
	self.finish(ctx, t, "repo_create(secret) by phone", "repo_create(secret) by phone", "repo_create(secret) by phone", "sidecar_admit by laptop", "owner_confirm by laptop", "key_register by browser", "repo_create(agents) by browser", "repo_create(agent) by browser",
		"repo_create(agent) by phone", "repo_create(agent) by browser", "sidecar_revoke by laptop")
}

// The journey's end: each device was admitted once, and Sam's log holds what each signed after the vault's first.
func (self *userSite3) finish(ctx context.Context, t testing.TB, statements ...string) {
	t.Helper()
	record := holdSiteNetwork(self.closing, self.Network, self.Owner.Follower().Client(), map[sidecar.Id]string{
		self.Owner.Sidecar().Identity().SidecarId: "first device", self.Laptop.Binding.SidecarId: userVariantLaptop,
		self.phone.id(): userVariantPhone, self.pageId: "browser",
	})
	for _, statement := range append([]string{"sidecar_admit by first device", "sidecar_admit by first device", "repo_create(vault) by phone"}, statements...) {
		kind, signer, _ := strings.Cut(statement, " ")
		record.Holds(kind, signer)
	}
	self.closing.finish(ctx, t)
}

// Sam's network with the laptop, the phone and the vault its chats are recorded in, and the page's settings. Another
// case's world is Sam's with its own changes to the settings.
func openUserSite3(t testing.TB, run *userVariantRun, closing *caseClose, configure ...func(settings *userVariantSettings)) (*userSite3, context.Context, *sitePageSettings) {
	t.Helper()
	browser, phoneModel := newUserSite3Models(t)
	sidecar.UseInferReleaseManifestForTest(t, browser.Manifest())
	public := newUserPublicNet(t, nil)
	settings := DefaultUserVariantSettings(userVariantHosted)
	settings.Configure = append(settings.Configure, closing.join, public.configureWorld, func(settings *WorldSettings) { configureComputeLedgerWorld(settings, "") })
	for _, change := range configure {
		change(settings)
	}
	pageSettings := DefaultSitePageSettings()
	pageSettings.Model, pageSettings.Roots = browser, sitePublicNetRoots()
	self := &userSite3{run: run, closing: closing, public: public, browser: browser, keep: pageSettings.keepCredentials(settings)}
	self.userVariantWorld = newUserVariantBase(t, settings)
	ctx, cancel := self.World.StepContext(t.Context(), 8*time.Minute)
	userVariantCleanup(t, cancel)
	compute := attachComputeLedgerWorld(t, self.World)
	public.start(ctx, self.World)
	userVariantCleanup(t, public.close)
	public.expectWindowEnds(closing, siteWindowCount)
	if err := compute.Start(worldBlockComputeLedger); err != nil {
		t.Fatal(err)
	}
	self.SignUp(ctx, t)
	self.OpenDevices(ctx, t)
	self.phone = &userBot4VariantApp{phone: self.Phone, model: phoneModel, modelName: computetest.ScriptedModelDefaultName}
	core := self.Phone.app.Core()
	self.vaultId = makeUserPlanVault(ctx, t, core, self.Network.MemberId())
	self.phone.open(ctx, t, self.vaultId)
	awaitUserPlanVault(ctx, t, "phone", core, self.vaultId)
	return self, ctx, pageSettings
}

// How many windows the devices of a journey may open to the exits.
const siteWindowCount = 60

// Sam's two calendars at their providers, both linked on the phone: the one at Microsoft, their default, with one
// appointment in the week, through a connection, and one that an app password opens.
func (self *userSite3) openCalendar(ctx context.Context, t testing.TB, public *userPublicNet) *userTool3 {
	t.Helper()
	app, core := self.Phone.app, self.Phone.app.Core()
	public.awaitPolicy(ctx, core)
	services := startUserToolServices(t, public)
	services.install(ctx, core)
	calendar := &userTool3{t: t, services: services, days: newUserTool3Days(t), world: &userToolWorld{phone: self.Phone, public: public},
		kept: map[string]string{"the app password": userCalendarPassword, "the calendar's address": userTool3Path}}
	if err := errors.Join(
		services.calendar.AddAccount(&computetest.FakeCalendarAccountArgs{Protocol: computetest.FakeCalendarCaldav, Name: userTool3Account, Password: userCalendarPassword}),
		services.microsoft.AddUser(&computetest.FakeOauthUserArgs{Name: userSite3Account}),
		services.calendar.AddAccount(&computetest.FakeCalendarAccountArgs{Protocol: computetest.FakeCalendarMicrosoft, Name: userSite3Account}),
	); err != nil {
		t.Fatal(err)
	}
	for _, kept := range []*computetest.FakeCalendarArgs{
		{Id: userTool3Label, Name: "Personal", TimeZone: userCalendarZone},
		{Id: userTool3Crew, Name: "Crew rota", TimeZone: userCalendarZone, ReadOnly: true},
	} {
		if _, err := services.calendar.AddCalendar(userTool3Account, kept); err != nil {
			t.Fatal(err)
		}
	}
	calendar.saveOnPhone(userTool3Label, userCalendarPassword, "Personal")

	calendarId, err := services.calendar.AddCalendar(userSite3Account, &computetest.FakeCalendarArgs{Name: "Calendar", TimeZone: userCalendarZone, Default: true})
	if err != nil {
		t.Fatal(err)
	}
	at := func(hour int) map[string]any {
		return map[string]any{"dateTime": calendar.days.at(1, hour, 0).Format("2006-01-02T15:04:05"), "timeZone": userCalendarZone}
	}
	appointment := userBot4Json(t, map[string]any{"subject": userSite3Busy, "start": at(14), "end": at(15)})
	if _, _, err := services.calendar.PutGraphEvent(userSite3Account, calendarId, []byte(appointment)); err != nil {
		t.Fatal(err)
	}
	signedIn := services.connectInApp(ctx, app, services.browser(&computetest.FakeOauthConsent{User: userSite3Account}),
		`{"service":"microsoft","label":"`+userSite3Outlook+`","features":["calendar"]}`, siteDialogDisclosure)
	if signedIn.Refusal != nil || signedIn.Connection == nil || len(signedIn.FeaturesOff) != 0 {
		t.Fatalf("Sam's calendar at Microsoft ended as %+v in the app", signedIn)
	}
	self.connectionId = signedIn.Connection.RepoId
	request := map[string]any{"label": userSite3Outlook, "form": sidecar.CalendarLinkFormMicrosoft, "connection": userSite3Outlook, "default": true}
	shown, err := app.Calendar().CheckLink(userBot4Json(t, request))
	check := &sidecar.CalendarLinkCheck{}
	if err != nil || json.Unmarshal([]byte(shown), check) != nil || len(check.Calendars) != 1 || !check.Calendars[0].Writable {
		t.Fatalf("the phone's calendar settings showed %s: %v", shown, err)
	}
	request["calendar"] = check.Calendars[0].Id
	if err := app.Calendar().SetLink(userBot4Json(t, request)); err != nil {
		t.Fatalf("link the calendar at Microsoft on the phone: %v", err)
	}
	return calendar
}

// What Sam's calendar at Microsoft was asked to write, as the provider applied it.
type userSite3Written struct {
	Subject string `json:"subject"`
	Start   struct {
		DateTime string `json:"dateTime"`
		TimeZone string `json:"timeZone"`
	} `json:"start"`
}

// The events that reached Sam's calendar.
func (self *userSite3) written(t testing.TB) []*userSite3Written {
	t.Helper()
	applied := []*userSite3Written{}
	for _, write := range self.calendar.services.calendar.Writes() {
		if !write.Applied {
			continue
		}
		event := &userSite3Written{}
		if write.Protocol != computetest.FakeCalendarMicrosoft || write.Account != userSite3Account || json.Unmarshal(write.Body, event) != nil {
			t.Fatalf("a write reached another calendar: %+v", write)
		}
		applied = append(applied, event)
	}
	return applied
}

// Sam signs in at ur.io, admits the browser on the laptop and makes its passkey.
func (self *userSite3) openPage(ctx context.Context, t testing.TB, settings *sitePageSettings) {
	t.Helper()
	self.page = newSitePage(ctx, t, self.userVariantWorld, settings)
	self.page.SignIn(ctx, t, self.mailbox.address, self.mailbox.password)
	self.page.Open(ctx, t, "chat")
	if refused := self.page.Call(ctx, t, "chat", "approvalsPending"); refused.Ok {
		t.Fatalf("a browser nobody admitted shows requests: %s", refused.raw)
	}
	self.page.Enroll(ctx, t, "chat")
	admitted := self.page.ApproveOn(ctx, t, "chat", self.Laptop)
	var err error
	if self.pageId, err = sidecar.ParseId(admitted.SidecarId); err != nil {
		t.Fatal(err)
	}
	// it is a row of Sam's own like the phone's and the laptop's
	userRecoveryWait(ctx, t, "the phone to list the browser as Sam's device", func() (bool, error) {
		row := self.Phone.app.Core().ConfigFollower().Client().State().SidecarRow(self.pageId)
		return row != nil && bytes.Equal(row.GetMemberId(), self.Network.MemberId().Bytes()), nil
	})
	self.page.EnrollPresence(ctx, t, "chat")
}

// Sam's chat on the page up to the meeting on the calendar, written once.
func (self *userSite3) meet(ctx context.Context, t testing.TB) sidecar.Id {
	t.Helper()
	page, provider := self.page, self.calendar.services.calendar
	if err := self.browser.Script(self.meetingScript(t)...); err != nil {
		t.Fatal(err)
	}
	dialed := self.calendarDials()
	bot := page.NewAgent(ctx, t, "chat", "sam-meets")
	page.Prompt(ctx, t, "chat", bot, userSite3Ask)
	page.AwaitSaid(ctx, t, "chat", bot, userSite3Asked)
	if writes := provider.Writes(); len(writes) != 0 {
		t.Fatalf("%d writes reached the calendar before Sam decided", len(writes))
	}
	if self.calendarDials() <= dialed {
		t.Fatal("the page read the calendar by another way than the network's exits")
	}
	card := page.AwaitApproval(ctx, t, "chat", "calendar_write")
	if card.Presence != sidecar.PagePresenceReady || card.Calendar == nil || card.Calendar.Changed != "" || card.Calendar.Label != userSite3Outlook ||
		len(card.Calendar.Events) != 1 || card.Calendar.Events[0].Title != userSite3Meeting {
		t.Fatalf("the page shows Sam %+v, its calendar %+v", card, card.Calendar)
	}
	if strings.Contains(card.Text, userCalendarPassword) {
		t.Fatal("the page's card shows the calendar's password")
	}
	screens, events := self.closing.Screens(), self.closing.Effects()
	screens.Showed("browser", "the event to add", card.Text+"\n"+card.Calendar.Events[0].Title)
	screens.Says("browser", "the event to add", userSite3Meeting)
	const added = "event on Sam's calendar"
	events.Did(added, userSite3Meeting)
	events.Read(added, func(context.Context) ([]string, error) {
		titles := []string{}
		for _, event := range self.written(t) {
			titles = append(titles, event.Subject)
		}
		return titles, nil
	})
	page.Decide(ctx, t, "chat", card, userSite3Approved, card.Calendar.Selected())
	page.AwaitSaid(ctx, t, "chat", bot, userSite3Added)
	page.AwaitRest(ctx, t, "chat", bot)
	held := self.written(t)
	if len(provider.Writes()) != 1 || len(held) != 1 || held[0].Subject != userSite3Meeting {
		t.Fatalf("the calendar took %s", userTool3WritesNamed(provider.Writes()))
	}
	if zone, err := time.LoadLocation(held[0].Start.TimeZone); err != nil {
		t.Fatalf("the meeting starts in the zone %q: %v", held[0].Start.TimeZone, err)
	} else if start, err := time.ParseInLocation("2006-01-02T15:04:05", strings.SplitN(held[0].Start.DateTime, ".", 2)[0], zone); err != nil || !start.Equal(self.calendar.days.at(1, 10, 0)) {
		t.Fatalf("the meeting starts at %s %s: %v", held[0].Start.DateTime, held[0].Start.TimeZone, err)
	}
	// the browser holds no app password, and its bot is told that the calendar one opens is linked all the same
	if !slices.ContainsFunc(self.browser.Calls(), func(call *computetest.ScriptedCall) bool {
		return slices.ContainsFunc(call.Request.Messages, func(message *sidecar.InferMessage) bool {
			return message.ToolCallId == "agenda" && strings.Contains(message.Text(), `"`+string(sidecar.CalendarCodeLinkNotHere)+`"`)
		})
	}) {
		t.Errorf("the bot at ur.io is not told that Sam's other calendar is linked and read in the apps alone:\n%s", page.told(4))
	}
	if left := page.Approvals(ctx, t, "chat"); len(left) != 0 {
		t.Fatalf("the page still asks for %+v", left[0])
	}
	screens.Showed("browser", "the chat", userSite3Ask+"\n"+page.Said("chat", bot))
	screens.Says("browser", "the chat", userSite3Asked, userSite3Added)
	if left := self.browser.Remaining(); left != 0 {
		t.Fatalf("the bot left %d turns", left)
	}

	// The phone reads the decision as Sam's on that page.
	approvalId, err := sidecar.ParseId(card.Id)
	if err != nil {
		t.Fatal(err)
	}
	awaitPassiveVaultT3(t, ctx, "the page's decision on the phone", func(step context.Context) (bool, error) {
		decision, err := self.phone.record.Approvals().Decision(step, approvalId)
		if errors.Is(err, sidecar.ErrSidecarApprovalUnknown) || errors.Is(err, sidecar.ErrGkmKeyMissing) || churnLoadTransient(err) != "" {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if !bytes.Equal(decision.Signed.GetSignerId(), self.pageId.Bytes()) ||
			protocol.ApprovalChannel(decision.Decision.GetChannel()) != protocol.ApprovalChannel_APPROVAL_CHANNEL_PRESENCE {
			t.Fatalf("the decision is signed by %x on channel %d, not by the page's passkey", decision.Signed.GetSignerId(), decision.Decision.GetChannel())
		}
		return true, nil
	})
	runId, err := sidecar.ParseId(bot.Run)
	if err != nil {
		t.Fatal(err)
	}
	page.Do(ctx, t, "chat", sidecar.HarnessPageOpClose, map[string]any{"agent": bot.Agent}, nil)
	return runId
}

// How often an exit dialed the calendar's provider for a device.
func (self *userSite3) calendarDials() int {
	count := 0
	for _, dial := range self.public.siteDials() {
		if dial.Address.Addr() == netip.MustParseAddr("203.0.113.123") {
			count += 1
		}
	}
	return count
}

// Sam opens the page's chat on the phone and goes on with it: the phone's own model reads what was said at ur.io.
func (self *userSite3) goOnOnPhone(ctx context.Context, t testing.TB, runId sidecar.Id) {
	t.Helper()
	spec := &sidecar.SessionContinueSpec{RunId: runId, Act: sidecar.SessionContinueActContinue, Model: self.phone.modelName}
	awaitPassiveVaultT3(t, ctx, "the page's closed chat on the phone", func(context.Context) (bool, error) {
		text, err := self.phone.view.ContinuePlan(userBot4Json(t, spec))
		if err != nil {
			// the phone has not read the run yet
			return false, nil
		}
		plan := &sidecar.SessionContinuePlan{}
		return json.Unmarshal([]byte(text), plan) == nil && !plan.Live && plan.LiveUnknown == "", nil
	})
	entries, err := readUserToolSession(ctx, self.phone.record.SessionReader(), self.vaultId, runId)
	if err != nil || !slices.ContainsFunc(entries, func(entry *userToolEntry) bool {
		return entry.message.Role() == sidecar.HarnessPiRoleAssistant && strings.Contains(entry.message.Text(), userSite3Added)
	}) {
		t.Fatalf("the phone reads %d messages of the page's run, without its last answer: %v", len(entries), err)
	}
	if err := self.phone.model.Script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: userSite3Later}, Text: []string{userSite3Settled}}); err != nil {
		t.Fatal(err)
	}
	continued := self.phone.take(t, spec)
	defer continued.Close()
	told := &siteAgentEvents{}
	defer continued.Subscribe(told.hear)()
	self.phone.prompt(ctx, t, continued, userSite3Later)
	// what the phone shows of the chat it went on with
	if entries, err = readUserToolSession(ctx, self.phone.record.SessionReader(), self.vaultId, continued.Run().Id()); err != nil {
		t.Fatal(err)
	}
	shown := []string{}
	for _, entry := range entries {
		shown = append(shown, entry.message.Text())
	}
	self.closing.Screens().Showed(userVariantPhone, "the chat", strings.Join(shown, "\n"))
	self.closing.Screens().Says(userVariantPhone, "the chat", userSite3Settled)
	calls := self.phone.model.Calls()
	if len(calls) != 1 || calls[0].Err != nil {
		t.Fatalf("the phone's model took %d calls; what its bot told the app:\n%s", len(calls), told.report())
	}
	request, err := json.Marshal(calls[0].Request)
	if err != nil {
		t.Fatal(err)
	}
	for _, said := range []string{userSite3Ask, userSite3Asked, userSite3Added, userSite3Later} {
		if !bytes.Contains(request, []byte(said)) {
			t.Errorf("the phone's model was not told %q of the chat at ur.io", said)
		}
	}
	if writes := self.calendar.services.calendar.Writes(); len(writes) != 1 {
		t.Errorf("going on with the chat wrote to the calendar again: %s", userTool3WritesNamed(writes))
	}
}

// What an agent told its app, for the report of a chat that went wrong: every event but the pieces of an answer.
type siteAgentEvents struct {
	stateLock sync.Mutex
	lines     []string
}

// Keeps each event but a message's growth, for a failure's words.
func (self *siteAgentEvents) hear(event *sidecar.HarnessEvent) {
	if event.Type == sidecar.HarnessEventMessageUpdate {
		return
	}
	told, err := event.Json()
	line := fmt.Sprintf("  %.1200s", told)
	if err != nil {
		line = fmt.Sprintf("  %s that does not read: %v", event.Type, err)
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.lines = append(self.lines, line)
}

// Every event that was kept, a line each.
func (self *siteAgentEvents) report() string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return strings.Join(self.lines, "\n")
}

// The page closes while the bot still answers. The bot's work ends with it, and the page opened again shows the chat as
// the one that ended there, which the next word takes up.
func (self *userSite3) closeMidRun(ctx context.Context, t testing.TB) {
	t.Helper()
	page := self.page
	stall := computetest.NewScriptedStall(1)
	if err := self.browser.Script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: userSite3Unended},
		Text: []string{"Dear Rosa,", " the trip was long."}, Stall: stall}); err != nil {
		t.Fatal(err)
	}
	bot := page.NewAgent(ctx, t, "chat", "sam-writes")
	page.Prompt(ctx, t, "chat", bot, userSite3Unended)
	select {
	case <-stall.Reached():
	case <-ctx.Done():
		t.Fatalf("the bot did not begin its answer: %s", page.diagnosis())
	}
	page.Close(ctx, t, "chat", true)
	calls := len(self.browser.Calls())

	if again := page.Open(ctx, t, "again"); !again.MemberDevice {
		t.Fatalf("the page opened again as %+v", again)
	}
	page.AwaitAdmission(ctx, t, "again", "admitted")
	// the closed page let go of nothing: its claim on the run lapses first (DESIGN-COMPUTE 7.10)
	var reopened *sitePageAgent
	if err := page.awaitWithin(ctx, sidecar.DefaultHarnessSettings().SessionClaimDuration+page.settings.StateTimeout, func() bool {
		view := struct {
			Harness []*sitePageAgent `json:"harness"`
		}{}
		page.Do(ctx, t, "again", sidecar.HarnessPageOpAgents, nil, &view)
		if index := slices.IndexFunc(view.Harness, func(agent *sitePageAgent) bool { return agent.Name == bot.Name }); 0 <= index {
			reopened = view.Harness[index]
		}
		return reopened != nil
	}); err != nil {
		t.Fatalf("the page opened again without the chat it closed on: %v\n%s", err, page.diagnosis())
	}
	if reopened.Running || reopened.StopReason != sidecar.HarnessStopPageClosed || len(self.browser.Calls()) != calls {
		t.Fatalf("the page opened again with %+v and %d new calls of its model", reopened, len(self.browser.Calls())-calls)
	}
	if err := self.browser.Script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: userSite3Later}, Text: []string{"The letter stopped at its first line."}}); err != nil {
		t.Fatal(err)
	}
	page.Prompt(ctx, t, "again", reopened, userSite3Later)
	page.AwaitSaid(ctx, t, "again", reopened, "The letter stopped at its first line.")
	page.AwaitRest(ctx, t, "again", reopened)
}

// Sam takes the browser out of the network on the laptop while its page is open: it is a member no more, it decides
// nothing, its bot reaches no tool of Sam's and the calendar stays as it was.
func (self *userSite3) revokePage(ctx context.Context, t testing.TB) {
	t.Helper()
	page, provider := self.page, self.calendar.services.calendar
	writes, dialed := len(provider.Writes()), self.calendarDials()
	self.keep(page)
	page.RequireNoKey(ctx, t)
	revoking := self.Laptop.Terminal(ctx, t, "devices", "revoke", self.pageId.String())
	revoking.AnswerOrdinaryRemoval()
	revoking.Await("Revoke it?")
	revoking.Answer("yes")
	revoking.Finish()
	if err := page.await(ctx, func() bool {
		reply := page.Call(ctx, t, "again", "admissionStatus")
		return !reply.Ok || reply.Admission == nil || reply.Admission.State != "admitted"
	}); err != nil {
		t.Fatalf("the page still shows itself admitted after Sam revoked it: %v\n%s", err, page.diagnosis())
	}
	if refused := page.Call(ctx, t, "again", "approvalsPending"); refused.Ok {
		t.Errorf("a revoked browser still shows Sam's requests: %s", refused.raw)
	}
	if refused := page.Call(ctx, t, "again", "showSheet", map[string]any{"sheet": "passkey", "language": "en", "theme": "dark"}); refused.Ok {
		t.Errorf("a revoked browser still makes a passkey: %s", refused.raw)
	}
	// the bot is asked again, and whatever it answers nothing leaves for the calendar
	if err := self.browser.Script(
		userTool3Turn(&computetest.ScriptedMatch{UserText: userSite3Untaken},
			userToolScriptedCall(t, "after", sidecar.CalendarToolList, map[string]any{"start": self.calendar.days.text(0, 0, 0), "end": self.calendar.days.text(7, 0, 0)})),
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{ToolCallId: "after"}, Text: []string{"I can't read it."}},
	); err != nil {
		t.Fatal(err)
	}
	if opened := page.Request(ctx, t, "again", sidecar.HarnessPageOpAgent, map[string]any{"name": "sam-returns", "model": computetest.ScriptedModelDefaultName}); opened.Ok {
		view := struct {
			Harness *sitePageAgent `json:"harness"`
		}{}
		opened.into(t, &view)
		if prompted := page.Request(ctx, t, "again", sidecar.HarnessPageOpPrompt, map[string]any{"agent": view.Harness.Agent, "text": userSite3Untaken}); prompted.Ok {
			page.AwaitRest(ctx, t, "again", view.Harness)
		}
		for _, call := range self.browser.Calls() {
			if encoded, err := json.Marshal(call.Request); err != nil || bytes.Contains(encoded, []byte(userSite3Untaken)) && bytes.Contains(encoded, []byte(userSite3Meeting)) {
				t.Errorf("a revoked browser's bot read the calendar (%v)", err)
			}
		}
	}
	if len(provider.Writes()) != writes || self.calendarDials() != dialed {
		t.Errorf("a revoked browser reached the calendar: %d writes and %d dials more", len(provider.Writes())-writes, self.calendarDials()-dialed)
	}
}
