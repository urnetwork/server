//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// What ur.io's bot tab asks and shows a person, on the page's own build (DESIGN-COMPUTE 2.8, 7.6, 37.15, 43.14): the
// text to read before a service is used, whose acknowledgment there counts on every device of theirs (MODEL-3, SAFE-2);
// ur's own private input dialog, drawn by the key origin's frame, which neither the agent nor ur.io's page can read
// (HUMAN-10); and the release's featured skills (IMP-1). The page reads the policy and the list of a release the case
// signs, as every other device of the world does (testdata/page/testbuild/release_js.go).

package sidecare2e

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"maps"
	"net/http"
	"reflect"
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
	siteDialogDisclosure = "connect:microsoft"
	siteDialogConnection = "outlook"
	siteDialogRevised    = "Synthetic revised text: the notes of the account are read by the agents you ask."
	siteDialogField      = "Alarm code"
	siteDialogStandIn    = "⟦ask:password:" + siteDialogField + "⟧"
	siteDialogAsk        = "Keep the alarm code with my notes."
	siteDialogTitle      = "Alarm"
	siteDialogWaits      = "It waits for you."
	siteDialogKept       = "The code is with your notes."
	siteDialogAskAgain   = "Keep the code of the garden gate too."
	siteDialogLeft       = "I left the gate's code out."
	siteDialogTyped      = "synthetic-alarm-5830-Straße"
	siteDialogDismissed  = "synthetic-alarm-1964-Brücke"

	// the buttons of the key origin's sheets
	siteDialogSubmit  = "Submit"
	siteDialogConfirm = "Confirm with your passkey"
	siteDialogCancel  = "Cancel"

	// what the sheet says once a passkey's prompt was dismissed
	siteDialogPromptAgain = "Your passkey didn’t confirm this. Try again, or cancel."
)

// The release a case signs for the page's test build, which reads it as testPageRelease: the policy with its signature
// and the release's two public keys it stands on, and featured.json with what its names are reserved for.
type sitePageRelease struct {
	Ed25519Key []byte `json:"ed25519_key"`
	MlDsa87Key []byte `json:"ml_dsa_87_key"`
	Policy     []byte `json:"policy"`
	Signature  []byte `json:"signature"`
	// How often the page asks for the policies the case publishes after this one (sitePage.PublishPolicy). Zero never asks.
	FetchIntervalMs int64                                       `json:"fetch_interval_ms"`
	Featured        []byte                                      `json:"featured"`
	Identities      map[string]computetest.FakeFeaturedIdentity `json:"identities"`
	Manifest        *sidecar.InferManifest                      `json:"manifest"`
}

// The window of the page's model in a release of its own. An agent gets the profile's whole set of tools only where a
// quarter of its model's window holds them (DESIGN-COMPUTE 7.4), and neither service_call nor the calendar's tools are in
// the small set that a bot on the script's usual 32k-token model gets.
const sitePageWideWindow = 256 * 1024

// The page's model as a release lists it, with that window.
func newSitePageWideManifest(model *computetest.ScriptedModel) *sidecar.InferManifest {
	manifest := model.Manifest()
	for _, listed := range manifest.Models {
		listed.ContextWindow = sitePageWideWindow
	}
	return manifest
}

// What the page's release holds: the policy with its keys, the models, and the featured packs if there are some.
func newSitePageRelease(model *computetest.ScriptedModel, policies *computetest.FakeComputePolicy, signed *computetest.FakeSignedPolicy, featured *computetest.FakeFeaturedRelease) *sitePageRelease {
	keys := policies.Keys().Release.Public()
	release := &sitePageRelease{Ed25519Key: keys.Ed25519[0], MlDsa87Key: keys.MlDsa87[0].Bytes(), Policy: signed.Document,
		Signature: signed.Signature, Manifest: newSitePageWideManifest(model)}
	if featured != nil {
		release.Featured, release.Identities = featured.Json, featured.Identities
	}
	return release
}

// What an agent asks the person for in private: what the page itself knows of it, by the sdk's view, and what the person
// sees on the key origin's sheet over the page.
type sitePagePrivateInput struct {
	Told *struct {
		RequestId    string `json:"request_id"`
		PendingCount int    `json:"pending_count"`
		Unverified   bool   `json:"unverified"`
	} `json:"private_input"`
	// why the page has no view of the requests, empty where it has one
	Refused string `json:"refused"`
	// how each sheet that the page had laid ended, which is all it hears of one
	Outcomes []string       `json:"outcomes"`
	Shown    *sitePageSheet `json:"front"`
}

// What the person does at the sheet on tab (frame_dom.mjs's act), or nothing: they look. With watch, a language, the page
// opens its view of the requests first, as every page of the app does.
func (self *sitePage) PrivateInput(ctx context.Context, t testing.TB, tab string, act map[string]any) *sitePagePrivateInput {
	t.Helper()
	view := &sitePagePrivateInput{}
	self.reply(t, "private input", self.mustAsk(ctx, t, "private input", map[string]any{"tab": tab, "private_input": act})).into(t, view)
	return view
}

// Waits until the person sees on tab what is wanted.
func (self *sitePage) AwaitPrivateInput(ctx context.Context, t testing.TB, tab string, what string, wanted func(view *sitePagePrivateInput) bool) *sitePagePrivateInput {
	t.Helper()
	var view *sitePagePrivateInput
	if err := self.await(ctx, func() bool {
		view = self.PrivateInput(ctx, t, tab, map[string]any{})
		return view.Told != nil && wanted(view)
	}); err != nil {
		t.Fatalf("%s does not come to %s: %+v, %+v (%v)\n%s", tab, what, view, view.Shown, err, self.diagnosis())
	}
	return view
}

// Nothing is asked, and no sheet stands over the page.
func (self *sitePagePrivateInput) isNone() bool {
	return self.Told.RequestId == "" && self.Shown.Words == ""
}

// The page has no view of any request and shows none, as a tab beside the one whose Worker holds the network (D-SDK-18).
func (self *sitePagePrivateInput) isElsewhere() bool {
	return self.Told == nil && self.Refused == "unavailable" && self.Shown.Words == "" && len(self.Outcomes) == 0
}

// The sheet that has the agent's request stands over the page.
func (self *sitePagePrivateInput) isAsking() bool {
	return self.Told.RequestId != "" && slices.Contains(self.Shown.Buttons, siteDialogSubmit)
}

// The sheet after it, which lets what was typed go with the browser's passkey.
func (self *sitePagePrivateInput) isConfirming() bool {
	return slices.Contains(self.Shown.Buttons, siteDialogConfirm)
}

// The dialogs the bot waits on, as tab draws them.
func (self *sitePage) Dialogs(ctx context.Context, t testing.TB, tab string, agent *sitePageAgent) []*sidecar.HarnessUiRequest {
	t.Helper()
	view := struct {
		Harness []struct {
			Agent   string                      `json:"agent"`
			Dialogs []*sidecar.HarnessUiRequest `json:"dialogs"`
		} `json:"harness"`
	}{}
	self.Do(ctx, t, tab, sidecar.HarnessPageOpAgents, nil, &view)
	for _, row := range view.Harness {
		if row.Agent == agent.Agent {
			return row.Dialogs
		}
	}
	t.Fatalf("%s does not list the bot %s", tab, agent.Name)
	return nil
}

// One disclosure as tab shows it whole.
func (self *sitePage) Disclosure(ctx context.Context, t testing.TB, tab string, id string) *sidecar.DisclosurePageListItem {
	t.Helper()
	view := struct {
		Disclosures *sidecar.DisclosurePageList `json:"disclosures"`
	}{}
	reply := self.Call(ctx, t, tab, "disclosures", "en")
	if !reply.Ok {
		t.Fatalf("%s shows no text to read: %s\n%s", tab, reply.raw, self.diagnosis())
	}
	reply.into(t, &view)
	index := slices.IndexFunc(view.Disclosures.Items, func(item *sidecar.DisclosurePageListItem) bool { return item.Id == id })
	if index < 0 {
		t.Fatalf("%s lists no %s among %d texts", tab, id, len(view.Disclosures.Items))
	}
	return view.Disclosures.Items[index]
}

// The close of a journey on the page's dialogs.
func newSiteDialogClose(t *testing.T, name string) *caseClose {
	t.Helper()
	closing := newCaseClose(t, name, nil)
	closing.leaveOut("each model is of the device it answers on, which costs nothing, and nothing here is bought", sidecartest.CaseCheckMoney)
	return closing
}

// The end of a journey on the page's dialogs, over what Sam's devices and the page signed, in its order. The laptop's
// admission of the page confirms it for its owner in the same act. The vault is made by whichever of Sam's devices stands
// first (DESIGN 11.12), which every record may hold.
func (self *userSite3) finishDialogs(ctx context.Context, t testing.TB, statements ...string) {
	t.Helper()
	record := holdSiteNetwork(self.closing, self.Network, self.Owner.Follower().Client(), map[sidecar.Id]string{
		self.Owner.Sidecar().Identity().SidecarId: "first device", self.Laptop.Binding.SidecarId: userVariantLaptop,
		self.phone.id(): userVariantPhone, self.pageId: "browser",
	})
	for _, statement := range append([]string{"sidecar_admit by first device", "sidecar_admit by first device"}, statements...) {
		kind, signer, _ := strings.Cut(statement, " ")
		record.Holds(kind, signer)
	}
	self.closing.finish(ctx, t)
}

// The part of HUMAN-10's audit that is ur.io's, with MODEL-3's and SAFE-2's text read on the page. A new version of the
// text about Sam's notes is out when his bot at ur.io first writes one: the page shows it whole, an answer of the
// dialog's accepts nothing, and what Sam accepts there his phone reads as accepted. The note takes a code only Sam knows.
// The key origin's own sheet asks him for it (T42, D-UI-78): his page knows what the bot wants, his other tab knows of no
// request, and neither hears what he types. The code leaves once his passkey confirms it, reaches the one note and nothing
// else, and a sheet he cancels sends nothing. A passkey sheet he leaves neither: the same request asks him again. With
// chaos evs takes one of the page's calls while his bot works, and its answer is lost.
func TestE2eUserHuman10Page(t *testing.T) {
	run := newUserVariantRun(t, "HUMAN-10", "default")
	requireUserSdkFixture(t)
	closing := newSiteDialogClose(t, "HUMAN-10")
	e2eTestEnv().Run(t, func(t testing.TB) { runUserHuman10Page(t, run, closing) })
	run.Complete()
}

// HUMAN-10's private input on the page. See the file's comment.
func runUserHuman10Page(t testing.TB, run *userVariantRun, closing *caseClose) {
	self, ctx, pageSettings := openUserSite3(t, run, closing, admitSiteDialogPage)
	app, core := self.Phone.app, self.Phone.app.Core()
	services, repoId := self.connectNotes(ctx, t)
	pageSettings.Release = newSitePageRelease(self.browser, services.policies, services.signed, nil)
	self.openPage(ctx, t, pageSettings)
	page, notes := self.page, services.microsoftNotes
	self.sealToPage(ctx, t, repoId)
	page.Open(ctx, t, "beside")
	page.Behind(ctx, t, "beside", true)
	page.PrivateInput(ctx, t, "chat", map[string]any{"watch": "en"})
	page.AwaitPrivateInput(ctx, t, "chat", "no request", (*sitePagePrivateInput).isNone)
	// the Worker of the first tab holds the network, and what it asks is that tab's alone
	if beside := page.PrivateInput(ctx, t, "beside", map[string]any{"watch": "en"}); !beside.isElsewhere() {
		t.Fatalf("Sam's other tab has a view of what his bot asks: %+v, %+v", beside, beside.Shown)
	}

	write := func(id string, match *computetest.ScriptedMatch, title string) *computetest.ScriptedTurn {
		return userTool4Call(t, match, id, siteDialogConnection, http.MethodPost, userTool4MicrosoftOrigin+"/v1/notes",
			map[string]any{"title": title, "text": siteDialogStandIn})
	}
	if err := self.browser.Script(append(userToolPlanned(t,
		write("keep", &computetest.ScriptedMatch{UserText: siteDialogAsk}, siteDialogTitle),
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{ToolCallId: "keep"}, Text: []string{siteDialogWaits}}),
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterUserText: "Your call keep"}, Text: []string{siteDialogKept}},
	)...); err != nil {
		t.Fatal(err)
	}
	bot := page.NewAgent(ctx, t, "chat", "sam-keeps")
	disturbed := run.DisturbFront(t, self.Ingress, 0, 1, userVariantFault{Device: pageSettings.Name, Service: "evs", Method: http.MethodPost, Count: 1})
	page.Prompt(ctx, t, "chat", bot, siteDialogAsk)
	self.readAtUrIo(ctx, t, bot, 2, siteDialogRevised, func() int { return len(notes.taken()) })

	// The key origin's sheet names the call whole, and Sam's tab behind this one shows none.
	asking := page.AwaitPrivateInput(ctx, t, "chat", "the agent's request", (*sitePagePrivateInput).isAsking)
	for _, words := range []string{bot.Name, siteDialogAsk[:len(siteDialogAsk)-1], siteDialogStandIn, userTool4MicrosoftOrigin, siteDialogField,
		"Use for this run", "Save to my vault"} {
		if !strings.Contains(asking.Shown.Words, words) {
			t.Errorf("the sheet leaves out %q:\n%s", words, asking.Shown.Words)
		}
	}
	if fields := asking.Shown.Fields; len(fields) != 3 || !fields[0].Masked || fields[0].Filled || fields[1].Checked || fields[2].Checked {
		t.Fatalf("the sheet's fields are %+v", fields)
	}
	if beside := page.PrivateInput(ctx, t, "beside", map[string]any{}); !beside.isElsewhere() {
		t.Errorf("Sam's other tab shows %q", beside.Shown.Words)
	}
	for _, tab := range []string{"chat", "beside"} {
		for _, operation := range []string{"human_input_view", "human_input_answer", "human_input_decline"} {
			if reply := page.Request(ctx, t, tab, operation, nil); reply.Ok || reply.Code != "unknown_operation" {
				t.Errorf("%s took %s from the page: %s", tab, operation, reply.raw)
			}
		}
	}
	// what answers a request is the frame's alone, whatever a script of ur.io's asks for, by a view of its own too
	script := page.OpenView(ctx, t, "chat", "humanInput", map[string]any{})
	for action, args := range map[string]map[string]any{"enter": {"request_version": 1, "inputs_json": "[]"}, "decline": {"request_version": 1}} {
		for _, operation := range []string{"view_act", "view_frame"} {
			if reply := page.Request(ctx, t, "chat", operation, map[string]any{"view": script.id, "controller": script.controller, "action": action,
				"args": args}); reply.Ok {
				t.Errorf("the page's %s was let %s a request: %s", operation, action, reply.raw)
			}
		}
	}
	if closed := page.Request(ctx, t, "chat", "view_close", map[string]any{"view": script.id}); !closed.Ok {
		t.Errorf("the page can't close its own view of the requests: %s", closed.raw)
	}

	// Sam dismisses his passkey's prompt and leaves the sheet that asks for it, which sends nothing and declines nothing.
	page.PrivateInput(ctx, t, "chat", map[string]any{"type": []string{siteDialogDismissed}, "press": siteDialogSubmit})
	page.AwaitPrivateInput(ctx, t, "chat", "the question for his passkey", (*sitePagePrivateInput).isConfirming)
	page.PrivateInput(ctx, t, "chat", map[string]any{"press": siteDialogConfirm, "dismiss": true})
	page.AwaitPrivateInput(ctx, t, "chat", "the question again", func(view *sitePagePrivateInput) bool {
		return view.isConfirming() && strings.Contains(view.Shown.Words, siteDialogPromptAgain)
	})
	page.PrivateInput(ctx, t, "chat", map[string]any{"press": siteDialogCancel})
	again := page.AwaitPrivateInput(ctx, t, "chat", "the agent's request again", func(view *sitePagePrivateInput) bool {
		return view.isAsking() && view.Told.Unverified
	})
	if fields := again.Shown.Fields; !strings.Contains(again.Shown.Words, "Not confirmed. Nothing was sent. Try again.") ||
		len(fields) != 3 || fields[0].Filled || fields[0].Disabled || len(notes.taken()) != 0 {
		t.Fatalf("after a passkey he dismissed, the service took %d calls and the sheet stands at %+v", len(notes.taken()), again.Shown)
	}

	page.PrivateInput(ctx, t, "chat", map[string]any{"type": []string{siteDialogTyped}, "press": siteDialogSubmit})
	confirming := page.AwaitPrivateInput(ctx, t, "chat", "the question for his passkey", (*sitePagePrivateInput).isConfirming)
	if len(notes.taken()) != 0 || len(confirming.Shown.Fields) != 0 || strings.Contains(confirming.Shown.Words, siteDialogTyped) {
		t.Fatalf("before Sam's passkey the service took %d calls, and the sheet stands at %+v", len(notes.taken()), confirming.Shown)
	}
	page.PrivateInput(ctx, t, "chat", map[string]any{"press": siteDialogConfirm})
	page.AwaitSaid(ctx, t, "chat", bot, siteDialogKept)
	page.AwaitRest(ctx, t, "chat", bot)
	kept := map[string]string{}
	if taken := notes.takenBy(http.MethodPost); len(taken) != 1 || taken[0].Account != "sam" || taken[0].Status != http.StatusCreated ||
		json.Unmarshal([]byte(taken[0].Body), &kept) != nil || !maps.Equal(kept, map[string]string{"title": siteDialogTitle, "text": siteDialogTyped}) {
		t.Fatalf("Sam's notes took %d writes, and not the one with his code", len(taken))
	}

	// Sam cancels the next one, which fails that call alone. It is a prompt of its own, so the bot says what it understood
	// before it writes, as it did for the first.
	if err := self.browser.Script(append(userToolPlanned(t,
		write("gate", &computetest.ScriptedMatch{UserText: siteDialogAskAgain}, "Gate"),
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{ToolCallId: "gate"}, Text: []string{siteDialogWaits}}),
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterUserText: "Your call gate"}, Text: []string{siteDialogLeft}},
	)...); err != nil {
		t.Fatal(err)
	}
	page.Prompt(ctx, t, "chat", bot, siteDialogAskAgain)
	page.AwaitPrivateInput(ctx, t, "chat", "the second request", (*sitePagePrivateInput).isAsking)
	page.PrivateInput(ctx, t, "chat", map[string]any{"press": siteDialogCancel})
	page.AwaitSaid(ctx, t, "chat", bot, siteDialogLeft)
	page.AwaitRest(ctx, t, "chat", bot)
	// the page heard how each sheet of its own ended, and nothing else
	if view := page.AwaitPrivateInput(ctx, t, "chat", "no request", (*sitePagePrivateInput).isNone); !slices.Equal(view.Outcomes, []string{"sent", "sent", "declined"}) {
		t.Errorf("the page heard its sheets end in %q", view.Outcomes)
	}
	page.Behind(ctx, t, "beside", false)
	if beside := page.PrivateInput(ctx, t, "beside", map[string]any{}); !beside.isElsewhere() {
		t.Errorf("Sam's other tab, in front, shows %q and laid sheets that ended in %q", beside.Shown.Words, beside.Outcomes)
	}
	calls := self.browser.Calls()
	if declined, err := json.Marshal(calls[len(calls)-1].Request); err != nil || !strings.Contains(string(declined), "declined") ||
		len(notes.takenBy(http.MethodPost)) != 1 || self.browser.Remaining() != 0 {
		t.Errorf("after Sam cancelled, the bot read %s and the service took %d writes (%v)", declined, len(notes.takenBy(http.MethodPost)), err)
	}
	self.requireCodeUnseen(t, calls)
	disturbed()

	capture, screens := closing.currentCapture(), closing.Screens()
	screens.Showed("browser", "the private input dialog", asking.Shown.Words)
	screens.Says("browser", "the private input dialog", siteDialogField, siteDialogStandIn)
	screens.Showed("browser", "the chat", page.Said("chat", bot))
	screens.Says("browser", "the chat", siteDialogKept, siteDialogLeft)
	closing.Plant(capture, "what Sam asked", siteDialogAsk)
	capture.Forbid("what Sam typed into the dialog", []byte(siteDialogTyped))
	capture.Forbid("what Sam typed before he dismissed his passkey", []byte(siteDialogDismissed))
	page.Do(ctx, t, "chat", sidecar.HarnessPageOpClose, map[string]any{"agent": bot.Agent}, nil)
	if view := safetyRouteView(t, app, siteDialogDisclosure); view.Acknowledged != 2 || !view.Covered || core.Identity().SidecarId == self.pageId {
		t.Errorf("the phone ends with %+v", view)
	}
	self.finishDialogs(ctx, t, "repo_create(secret) by phone", "sidecar_admit by laptop", "owner_confirm by laptop", "key_register by browser",
		"repo_create(agents) by browser", "repo_create(agent) by browser")
}

// Sam connects his notes on the phone, once he has read the text about them there. The text's next version comes out
// afterwards, with no grace, in the policy every device reads from then on.
func (self *userSite3) connectNotes(ctx context.Context, t testing.TB) (*userToolServices, sidecar.Id) {
	t.Helper()
	app, core := self.Phone.app, self.Phone.app.Core()
	self.public.awaitPolicy(ctx, core)
	services := startUserToolServices(t, self.public)
	services.install(ctx, core)
	if err := services.microsoft.AddUser(&computetest.FakeOauthUserArgs{Name: "sam"}); err != nil {
		t.Fatal(err)
	}
	signedIn := services.connectInApp(ctx, app, services.browser(&computetest.FakeOauthConsent{User: "sam"}),
		`{"service":"microsoft","label":"`+siteDialogConnection+`","features":["notes"]}`, siteDialogDisclosure)
	if signedIn.Refusal != nil || signedIn.Connection == nil || len(signedIn.FeaturesOff) != 0 {
		t.Fatalf("Sam's notes ended as %+v in the app", signedIn)
	}
	self.reviseNotes(ctx, t, services, func(text *sidecar.ComputePolicyDisclosure) {
		text.Version, text.Revision, text.GraceDays, text.Locales[0].Summary = 2, 0, 0, siteDialogRevised
	})
	if view := safetyRouteView(t, app, siteDialogDisclosure); view.Version != 2 || view.Acknowledged != 1 || view.Covered || view.Summary != siteDialogRevised {
		t.Fatalf("the phone shows the new text as %+v", view)
	}
	return services, signedIn.Connection.RepoId
}

// The next version of the policy, with the text about Sam's notes as edit leaves the newest one. His phone holds it from
// here on; a page reads it with the release that carries it.
func (self *userSite3) reviseNotes(ctx context.Context, t testing.TB, services *userToolServices, edit func(text *sidecar.ComputePolicyDisclosure)) {
	t.Helper()
	signed := signSiteNotes(t, services, edit)
	services.signed = signed
	services.tickets.Publish(signed)
	services.install(ctx, self.Phone.app.Core())
}

// The policy after services' newest one, signed, with the text about Sam's notes as edit leaves it.
func signSiteNotes(t testing.TB, services *userToolServices, edit func(text *sidecar.ComputePolicyDisclosure)) *computetest.FakeSignedPolicy {
	t.Helper()
	policy := services.policies.NewPolicy(services.signed.Version + 1)
	policy.Services = services.signed.Policy.Services
	held, err := json.Marshal(services.signed.Policy.Disclosures)
	if err != nil {
		t.Fatal(err)
	}
	policy.Disclosures = nil
	if err := json.Unmarshal(held, &policy.Disclosures); err != nil {
		t.Fatal(err)
	}
	text := policy.Disclosure(siteDialogDisclosure)
	if text == nil {
		t.Fatalf("the policy holds no text %s", siteDialogDisclosure)
	}
	edit(text)
	signed, err := services.policies.Sign(policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

// Waits until the phone has sealed the connection's token to the page.
func (self *userSite3) sealToPage(ctx context.Context, t testing.TB, repoId sidecar.Id) {
	t.Helper()
	store, err := self.Phone.app.Core().ConnectionStore()
	if err != nil {
		t.Fatal(err)
	}
	self.awaitSealedToPage(ctx, t, "the token of Sam's notes", repoId, func(step context.Context) (bool, error) {
		entries, err := store.List(step)
		index := slices.IndexFunc(entries, func(entry *sidecar.ConnectionEntry) bool { return entry.RepoId == repoId })
		return 0 <= index && slices.ContainsFunc(entries[index].Connection.Tokens, func(token *sidecar.ConnectionTokenEntry) bool {
			return slices.Contains(token.RefreshToken.Holders(), self.pageId)
		}), err
	})
}

// Waits until the phone has sealed the secret in repoId to the page, which asks for it once it is admitted, as held
// reads the record. Each does so every few minutes: the page's test build every two seconds (testbuild/model_js.go),
// and the phone at once here.
func (self *userSite3) awaitSealedToPage(ctx context.Context, t testing.TB, what string, repoId sidecar.Id, held func(step context.Context) (bool, error)) {
	t.Helper()
	keeper, err := self.Phone.app.Core().DeviceSealKeeper()
	if err != nil {
		t.Fatal(err)
	}
	awaitPassiveVaultT3(t, ctx, what+" sealed to the page", func(step context.Context) (bool, error) {
		_, err := keeper.SyncRepo(step, repoId)
		sealed := false
		if err == nil {
			sealed, err = held(step)
		}
		if err != nil && churnLoadTransient(err) != "" {
			return false, nil
		}
		return sealed, err
	})
}

// Has the page hear what Sam's other devices write as they write it, as where an environment names ur.io's key origin: the
// token his phone seals to it, and the text he accepts on the phone while the page's dialog is open.
func admitSiteDialogPage(settings *userVariantSettings) {
	settings.Configure = append(settings.Configure, admitSitePageOrigin)
}

// Waits until the bot on chat asks Sam to read version of the text about his notes. The dialog names the text and carries
// none of it.
func (self *userSite3) awaitTextAsked(ctx context.Context, t testing.TB, bot *sitePageAgent, version uint32) *sidecar.HarnessUiRequest {
	t.Helper()
	page := self.page
	var asked *sidecar.HarnessUiRequest
	if err := page.await(ctx, func() bool {
		if dialogs := page.Dialogs(ctx, t, "chat", bot); len(dialogs) != 0 {
			asked = dialogs[0]
		}
		return asked != nil
	}); err != nil {
		t.Fatalf("the bot at ur.io asks Sam for nothing: %v\nit said %.3000s\n%s", err, page.Said("chat", bot), page.diagnosis())
	}
	if asked.Method != sidecar.HarnessUiDisclosure || asked.DisclosureId != siteDialogDisclosure || asked.DisclosureVersion != version || asked.Title != "" || asked.Message != "" {
		t.Fatalf("the bot at ur.io asks %+v", asked)
	}
	return asked
}

// The text about Sam's notes as chat shows it, which is his phone's word for word.
func (self *userSite3) sameText(ctx context.Context, t testing.TB) *sidecar.DisclosurePageListItem {
	t.Helper()
	item, phone := self.page.Disclosure(ctx, t, "chat", siteDialogDisclosure), safetyRouteView(t, self.Phone.app, siteDialogDisclosure)
	if item.Version != phone.Version || item.Revision != phone.Revision || item.Acknowledged != phone.Acknowledged || item.Covered != phone.Covered ||
		item.Summary != phone.Summary || len(item.Exposed) == 0 || !slices.Equal(item.Exposed, phone.Exposed) || !slices.Equal(item.Private, phone.Private) {
		t.Fatalf("the page shows %+v, and the phone %+v", item.ComputeDisclosureView, phone)
	}
	return item
}

// Sam reads version of the text his bot waits on at ur.io, whose summary is words, and accepts it there. sent counts the
// calls the service took.
func (self *userSite3) readAtUrIo(ctx context.Context, t testing.TB, bot *sitePageAgent, version uint32, words string, sent func() int) {
	t.Helper()
	page, app := self.page, self.Phone.app
	asked, item, before := self.awaitTextAsked(ctx, t, bot, version), self.sameText(ctx, t), sent()
	if item.Version != version || item.Acknowledged != version-1 || item.Covered || item.Summary != words {
		t.Fatalf("before Sam accepts, the page shows %+v", item.ComputeDisclosureView)
	}
	for _, answer := range []map[string]any{
		{"id": asked.Id, "confirmed": true}, {"id": asked.Id, "acknowledged": true}, {"id": asked.Id, "value": sidecar.HarnessDisclosureAcknowledgment},
	} {
		if reply := page.Request(ctx, t, "chat", sidecar.HarnessPageOpRespondUi, map[string]any{"agent": bot.Agent, "response": answer}); reply.Ok {
			t.Errorf("an answer to the dialog accepted the text: %v", answer)
		}
	}
	shown := map[string]any{"disclosure": item.Id, "locale": item.Locale, "confirmation": item.Confirmation}
	unread := maps.Clone(shown)
	unread["confirmation"], unread["confirmed"] = strings.Repeat("0", len(item.Confirmation)), true
	if reply := page.Request(ctx, t, "chat", sidecar.DisclosurePageOpAck, shown); reply.Ok || reply.Code != "invalid" {
		t.Errorf("the page accepted with no word that Sam did: %s", reply.raw)
	}
	if reply := page.Request(ctx, t, "chat", sidecar.DisclosurePageOpAck, unread); reply.Ok || reply.Code != "changed" {
		t.Errorf("the page accepted another text than it showed: %s", reply.raw)
	}
	if view := safetyRouteView(t, app, siteDialogDisclosure); view.Acknowledged != version-1 || sent() != before {
		t.Fatalf("before Sam accepted, the phone shows %+v and the service took %d calls more", view, sent()-before)
	}
	accepted := maps.Clone(shown)
	accepted["confirmed"] = true
	// later runs go to the service without asking, so the key origin's own sheet takes his passkey for the acceptance and says
	// whose text it is, and the whole of it (owner decision 1186)
	said := page.PressRequest(ctx, t, "chat", sidecar.DisclosurePageOpAck, accepted, []string{siteDialogConfirm})
	if !said.Ok || said.Touches == 0 {
		t.Fatalf("Sam's yes to the text at ur.io: %s\n%s", said.raw, page.diagnosis())
	}
	if _, provider, _ := strings.Cut(item.Id, ":"); !strings.Contains(said.read(), words) || !strings.Contains(strings.ToLower(said.read()), provider) {
		t.Errorf("the sheet that takes Sam's yes to %s says:\n%s", item.Id, said.read())
	}
	userRecoveryWait(ctx, t, "the text Sam accepted at ur.io, on his phone", func() (bool, error) {
		view := safetyRouteView(t, app, siteDialogDisclosure)
		return view.Acknowledged == version && view.Covered, nil
	})
	self.closing.Screens().Showed("browser", "the text to read", item.Summary)
	self.closing.Screens().Says("browser", "the text to read", words)
}

// Whether text holds anything Sam typed into the dialog, as he typed it or as a frame encodes it.
func siteDialogHolds(text string) bool {
	return slices.ContainsFunc([]string{siteDialogTyped, siteDialogDismissed}, func(typed string) bool {
		return strings.Contains(text, typed) || strings.Contains(text, base64.StdEncoding.EncodeToString([]byte(typed)))
	})
}

// What Sam typed is in no message to ur.io's page, no line of the browser's console and no call of the bot's model,
// which read the stand-in, and the page is told of a request what the sdk's view says of it, which has no value.
func (self *userSite3) requireCodeUnseen(t testing.TB, calls []*computetest.ScriptedCall) {
	t.Helper()
	page := self.page
	page.stateLock.Lock()
	shown, console := slices.Clone(page.shown), strings.Join(page.console, "\n")
	page.stateLock.Unlock()
	// what the sdk's view of a request says, which has no field for a value
	says := map[string]json.RawMessage{}
	if view, err := json.Marshal(&sdk.SidecarHumanInputSnapshot{}); err != nil {
		t.Fatal(err)
	} else if err := json.Unmarshal(view, &says); err != nil {
		t.Fatal(err)
	}
	asked := map[string]bool{}
	for _, message := range shown {
		if siteDialogHolds(string(message)) {
			t.Errorf("ur.io's page was sent what Sam typed")
		}
		told := struct {
			View struct {
				Snapshot map[string]json.RawMessage `json:"snapshot"`
			} `json:"view"`
		}{}
		// a message with another kind of view tells nothing of a request
		if json.Unmarshal(message, &told) != nil || told.View.Snapshot["request_id"] == nil || told.View.Snapshot["request_version"] == nil {
			continue
		}
		for name := range told.View.Snapshot {
			if says[name] == nil {
				t.Errorf("ur.io's page was told %q of a request: %.600s", name, message)
			}
		}
		requestId := ""
		if err := json.Unmarshal(told.View.Snapshot["request_id"], &requestId); err != nil {
			t.Fatal(err)
		}
		if requestId != "" {
			asked[requestId] = true
		}
	}
	if len(asked) != 2 {
		t.Errorf("ur.io's page was told of the requests %q, not of the two that the bot made", slices.Sorted(maps.Keys(asked)))
	}
	if siteDialogHolds(console) {
		t.Errorf("the browser's console shows what Sam typed")
	}
	stoodIn := false
	for index, call := range calls {
		request, err := json.Marshal(call.Request)
		if err != nil {
			t.Fatal(err)
		}
		if siteDialogHolds(string(request)) {
			t.Errorf("the bot's model read what Sam typed in call %d", index)
		}
		stoodIn = stoodIn || strings.Contains(string(request), siteDialogField)
	}
	if !stoodIn {
		t.Error("no call of the bot's model holds the stand-in")
	}
}

// IMP-1's list at ur.io: the bot tab shows the release's skills as the phone does, one order for both, by category, and
// without the one the policy pulled. It asks no forge for any, names no price and can get none (DESIGN-COMPUTE 43.14).
func TestE2eUserImp1Page(t *testing.T) {
	run := newUserVariantRun(t, "IMP-1", "default")
	requireUserSdkFixture(t)
	closing := newSiteDialogClose(t, "IMP-1")
	closing.settings.Privacy.NoCanaryReason = "nobody writes anything: Sam reads a list that every release carries in the open"
	skills := []*computetest.FakeFeaturedSkill{}
	for _, name := range append([]string{computetest.FakePackReader}, userImportFeatured...) {
		pack, err := computetest.NewFakePack(name, &computetest.FakePackArgs{Markers: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		skills = append(skills, &computetest.FakeFeaturedSkill{Pack: pack})
	}
	featured, err := computetest.NewFakeFeaturedRelease(&computetest.FakeFeaturedArgs{Release: "0.4.2-1", ReadOn: time.Now().UTC(), Skills: skills})
	if err != nil {
		t.Fatal(err)
	}
	// in the order a release is built in, by category (BuildProgramFeaturedRelease), which a device's list keeps
	slices.SortFunc(featured.Reviews, func(a, b *computetest.FakeFeaturedReview) int {
		return slices.Index(userImportFeatured, a.Pin.Name) - slices.Index(userImportFeatured, b.Pin.Name)
	})
	reviews, err := json.Marshal(featured.Reviews)
	if err != nil {
		t.Fatal(err)
	}
	if featured.Json, err = sidecar.CanonicalJson(reviews); err != nil {
		t.Fatal(err)
	}
	restore, err := featured.Install()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restore)
	e2eTestEnv().Run(t, func(t testing.TB) { runUserImp1Page(t, run, closing, featured) })
	run.Complete()
}

// IMP-1's featured packs on the page. See the file's comment.
func runUserImp1Page(t testing.TB, run *userVariantRun, closing *caseClose, featured *computetest.FakeFeaturedRelease) {
	self, ctx, pageSettings := openUserSite3(t, run, closing)
	// the price list that the phone reads each card's price from sells no computer, so its cards have none, as the page's
	self.compute.publishTierCatalog(ctx)
	app, core := self.Phone.app, self.Phone.app.Core()
	self.public.awaitPolicy(ctx, core)
	policies, err := computetest.NewFakeComputePolicy(&computetest.FakeComputePolicyArgs{Clock: sidecar.RealClock{}, Seed: t.Name()})
	if err != nil {
		t.Fatal(err)
	}
	pulled := featured.Reviews[slices.IndexFunc(featured.Reviews, func(review *computetest.FakeFeaturedReview) bool {
		return review.Pin.Name == computetest.FakePackReader
	})]
	policy := policies.NewPolicy(1)
	if policy.FeaturedDelistings, err = json.Marshal([]*sidecar.ProgramFeaturedDelisting{{Name: pulled.Pin.Name, Commits: []string{pulled.Pin.Commit},
		Code: "security", Reason: "A synthetic problem.", Advice: "Remove it.", Date: time.Now().UTC().Format(time.DateOnly)}}); err != nil {
		t.Fatal(err)
	}
	signed, err := policies.Sign(policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	device, err := policies.NewDevice(&computetest.FakePolicyDeviceArgs{Release: signed, Clock: sidecar.RealClock{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := sidecar.InstallComputePolicyForTest(core, device.Store, device.Gate); err != nil {
		t.Fatal(err)
	}
	pageSettings.Release = newSitePageRelease(self.browser, policies, signed, featured)
	// a call to the vault host fails while the browser joins and first reads the list
	disturbed := run.DisturbDevice(t, self.userVariantWorld, 0, 1, userVariantFault{Device: pageSettings.Name, Service: "evs"})
	self.openPage(ctx, t, pageSettings)
	disturbed()

	page := self.page
	panel := func(fields map[string]any) *sidecar.ProgramPageFeatured {
		t.Helper()
		view := struct {
			Programs *sidecar.ProgramPageFeatured `json:"programs"`
		}{}
		page.Do(ctx, t, "chat", sidecar.ProgramPageOpFeatured, fields, &view)
		if view.Programs == nil || view.Programs.CanGet {
			t.Fatalf("the page's panel reads %+v", view.Programs)
		}
		return view.Programs
	}
	native := func(category string) []sidecar.ProgramImportCard {
		t.Helper()
		answer, err := app.Programs().Featured(category)
		if err != nil {
			t.Fatalf("read the phone's featured skills of %q: %v", category, err)
		}
		cards := []sidecar.ProgramImportCard{}
		if err := json.Unmarshal([]byte(answer), &cards); err != nil {
			t.Fatal(err)
		}
		return cards
	}
	all, listed := panel(nil), native("")
	names := []string{}
	for _, card := range all.Cards {
		names = append(names, card.Skill.Name)
		if card.PricePerHour != 0 || card.Skill.Summary == "" || card.Skill.Detail == "" {
			t.Errorf("the page's card of %s: %+v", card.Skill.Name, card)
		}
	}
	if !slices.Equal(names, userImportFeatured) {
		t.Errorf("the page lists %q", names)
	}
	if !reflect.DeepEqual(all.Cards, listed) {
		t.Errorf("the page's cards are %+v, and the phone's %+v", all.Cards, listed)
	}
	for _, category := range all.Categories {
		if row := panel(map[string]any{"category": category}); !reflect.DeepEqual(row.Cards, native(category)) {
			t.Errorf("the page's row of %s holds %+v", category, row.Cards)
		}
	}
	if reply := page.Request(ctx, t, "chat", sidecar.ProgramPageOpFeatured, map[string]any{"category": "No such row"}); reply.Ok {
		t.Errorf("the page shows a row nobody named: %s", reply.raw)
	}
	for _, name := range self.public.asked() {
		if strings.Contains(name, userImportForgeHost) {
			t.Errorf("showing the list asked for %s", name)
		}
	}
	text, err := json.Marshal(all.Cards)
	if err != nil {
		t.Fatal(err)
	}
	closing.Screens().Showed("browser", "Featured skills", string(text))
	closing.Screens().Says("browser", "Featured skills", userImportFeatured...)
	self.finishDialogs(ctx, t, "sidecar_admit by laptop", "owner_confirm by laptop", "key_register by browser")
}
