//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MODEL-3 in the browser: the bot tab, its page Worker's requests and events, and Dana's one yes to the provider's
// text.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const userModelLaterPrompt = "Dana comes back to ask when the fixture observatory reopens."

// MODEL-3 in Dana's browser. The bot tab asks before its first remote call and
// cannot accept for her. She reads the whole text there, accepts it once, and
// the browser's turn goes on. She stops an answer there. One that is dropped
// may have been charged, so the tab says so and it is asked again at her yes
// alone, and each answer she got is charged once. She closes the chat, a
// new version of the text comes out, and the saved run she continues asks for
// it before its first call. That one she accepts on her phone.
//
// The page Worker's hosts run here on a native member device, spoken to in the
// JSON the key origin's frame passes. The WebAssembly build's own dialog is
// TestE2eUserSafe2Page's, over a connected service's text.
func TestE2eUserModel3Browser(t *testing.T) {
	stock := newUserVariantRun(t, "MODEL-3", "default")
	closing := newUserModelClose(t, "MODEL-3", userModelReconcile, userModelSaved)
	runUserModelPhoneCase(t, func(ctx context.Context, world *directComputeWorld, space *sdk.NetworkSpace) {
		t := world.t
		phone := openUserModelPhone(ctx, t, world, space, "dana-remote-browser")
		defer phone.close(t)
		world.paidLot(ctx, phone.core.Identity().NetworkId, directFixtureFunding)
		browser := world.attachDirectCaller(ctx, phone.network.Owner())
		if err := browser.InstallOnDevice(); err != nil {
			t.Fatal(err)
		}
		running := browser.device.Sidecar()
		record, err := running.Record()
		if err == nil {
			err = record.BindMemberReplica(browser.device.Follower().Client(), running.EvsClient())
		}
		if err == nil {
			// as the page's record loop does first, so her chat's entries are signed as they are made
			err = record.PrepareDirectWrites(ctx)
		}
		if err != nil {
			t.Fatal(err)
		}
		keeper := browser.settleOnDevice(t, ctx, world)
		settleJob := world.installDirectSettleJob(t)
		spent := int64(0)
		balance := func(held int64) {
			t.Helper()
			if balance := phone.balance(t); balance.BalanceNanoUsd != directFixtureFunding-spent || balance.HeldNanoUsd != held {
				t.Fatalf("the phone shows %+v, want %d charged and %d held", balance, spent, held)
			}
		}

		page := openUserModelPage(ctx, t, running)
		page.shown = func(line string) { closing.Screens().Showed("browser", userModelChatView, line) }
		defer page.host.Close()
		opened := &sidecar.HarnessPageAgentView{}
		page.ask(ctx, t, opened, sidecar.HarnessPageOpAgent, map[string]any{"name": "dana-web-chat", "model": directFixtureModel})
		if opened.Agent == "" || opened.Model != directFixtureModel || !opened.Created {
			t.Fatalf("the bot tab's new chat: %+v", opened)
		}
		page.chat.agent = opened.Agent
		runIds := []sidecar.Id{userModelRunId(t, running, opened.Agent)}
		closing.plant(userModelAsked, userDirectPrompt, userModelLaterPrompt)
		closing.plant(userModelTold, directFixtureAnswer)
		prompt := func(text string) {
			t.Helper()
			page.ask(ctx, t, nil, sidecar.HarnessPageOpPrompt, map[string]any{"agent": page.chat.agent, "text": text})
		}
		answered := func() {
			t.Helper()
			for !strings.Contains(page.chat.await(ctx, t, sidecar.HarnessEventMessageEnd).line, directFixtureAnswer) {
			}
			if settled := page.chat.await(ctx, t, sidecar.HarnessEventAgentSettled); settled.StopReason != sidecar.HarnessStopEnded {
				t.Fatalf("the browser's turn: %s", settled.line)
			}
			if err := keeper.AwaitKept(ctx, 0); err != nil {
				t.Fatal(err)
			}
			spent += userModelPhoneCharge
		}

		// The dialog names the text by id and version, and no answer to the dialog accepts it.
		seen := make(chan string, 1)
		first := directFixtureTurn()
		first.OnAccept = func(peer string, body []byte) {
			if bytes.Contains(body, []byte(userDirectPrompt)) {
				seen <- peer
			}
		}
		world.provider.Script(first)
		prompt(userDirectPrompt)
		asked := page.chat.await(ctx, t, sidecar.HarnessEventUiRequest)
		view := phone.disclosure(t)
		if asked.Method != sidecar.HarnessUiDisclosure || asked.DisclosureId != view.Id || asked.DisclosureVersion != view.Version ||
			view.Summary == "" || len(view.Exposed) == 0 || view.Acknowledged != 0 {
			t.Fatalf("the bot tab was asked for %s, and the phone shows %+v", asked.line, view)
		}
		for _, answer := range []map[string]any{
			{"id": asked.Id, "confirmed": true},
			{"id": asked.Id, "value": sidecar.HarnessDisclosureAcknowledgment},
			{"id": asked.Id, "acknowledged": true},
		} {
			if reply := page.request(ctx, t, sidecar.HarnessPageOpRespondUi, map[string]any{"agent": opened.Agent, "response": answer}); reply.Ok {
				t.Fatalf("the page accepted the text for Dana with %v", answer)
			}
		}
		requireUserDirectCalls(t, world, 0)
		balance(0)

		// The tab shows the whole text, the phone's word for word, and takes her acceptance of exactly that text.
		texts := openUserModelPageTexts(t, running)
		defer texts.Close()
		shown := texts.read(ctx, t, asked.DisclosureId)
		if shown.Version != view.Version || shown.Summary != view.Summary || !slices.Equal(shown.Exposed, view.Exposed) || !slices.Equal(shown.Private, view.Private) {
			t.Fatalf("the bot tab shows %+v, and the phone %+v", shown.ComputeDisclosureView, view)
		}
		closing.Screens().Showed("browser", "the provider's text", strings.Join(append(append([]string{shown.Summary}, shown.Exposed...), shown.Private...), "\n"))
		closing.saysFirstText("browser")
		if reply := texts.accept(ctx, t, shown, strings.Repeat("0", len(shown.Confirmation))); reply.Ok || reply.Code != "changed" {
			t.Fatalf("the tab accepted a text it did not show: %+v", reply)
		}
		requireUserDirectCalls(t, world, 0)
		// a chaos run disturbs the first call's authorization or its settlement
		charged := stock.Disturb(t, world.World, 0, 1, stock.directCallFault())
		if reply := texts.accept(ctx, t, shown, shown.Confirmation); !reply.Ok {
			t.Fatalf("accept the text at the bot tab: %s", reply.Code)
		}
		answered()
		charged()
		balance(0)
		awaitPassiveVaultT3(t, ctx, "the phone to show the text accepted in the browser", func(context.Context) (bool, error) {
			return phone.disclosure(t).Acknowledged == view.Version, nil
		})
		select {
		case peer := <-seen:
			if exit := browser.egress.localAddr.Load(); exit == nil || peer != *exit {
				t.Fatalf("Dana's prompt reached the provider from %s", peer)
			}
		default:
			t.Fatal("the provider did not get Dana's prompt")
		}
		world.checkDirectPrivacy(userDirectPrompt, world.keptDirectCall(browser, 1))

		// She stops the next answer in the tab and asks again.
		stall := computetest.NewScriptedStall(1)
		defer stall.Release()
		stopped := directFixtureTurn()
		stopped.Stall = stall
		world.provider.Script(stopped, directFixtureTurn())
		prompt(userDirectStopPrompt)
		select {
		case <-stall.Reached():
		case <-ctx.Done():
			t.Fatalf("wait for the partial answer: %v", ctx.Err())
		}
		balance(directFixtureHold)
		page.ask(ctx, t, nil, sidecar.HarnessPageOpPrompt, map[string]any{"agent": opened.Agent, "mode": sidecar.HarnessPagePromptModeAbort})
		if settled := page.chat.await(ctx, t, sidecar.HarnessEventAgentSettled); settled.StopReason != sidecar.HarnessStopAborted {
			t.Fatalf("the bot tab's stop: %s", settled.line)
		}
		world.awaitProviderEnd(ctx, world.keptDirectCall(browser, 2).Nonce)
		prompt(userDirectRetryPrompt)
		answered()

		// The connection drops partway through the next one. The provider may have charged it, so nothing is sent again by
		// itself: the tab asks her, says that a second try may cost her once more, and she chooses to try again.
		dropped := directFixtureTurn()
		dropped.Deltas = []string{"This part arrives, ", "and this one is dropped."}
		dropped.CutAfterDeltas = 1
		world.provider.Script(dropped, directFixtureTurn())
		prompt("Say the fixture observatory's hours once more.")
		// the lost answer may have been charged, so only her Retry asks again (owner decision 1246)
		offered := page.chat.await(ctx, t, sidecar.HarnessEventUiRequest)
		if offered.Method != sidecar.HarnessUiSelect || !slices.Contains(offered.Options, sidecar.HarnessFailureRetry) ||
			!strings.Contains(offered.line, sidecar.HarnessUiMaybeChargedText) || !strings.Contains(offered.line, `"maybe_charged":true`) {
			t.Fatalf("the dropped answer offered the bot tab %s", offered.line)
		}
		requireUserDirectCalls(t, world, 4)
		page.ask(ctx, t, nil, sidecar.HarnessPageOpRespondUi, map[string]any{"agent": opened.Agent,
			"response": map[string]any{"id": offered.Id, "value": sidecar.HarnessFailureRetry}})
		answered()
		calls := world.provider.Calls()
		if len(calls) != 5 || calls[3].State != computetest.FakeInferenceCallCut || calls[4].State != computetest.FakeInferenceCallFinished {
			t.Fatalf("the provider answered %d calls, the dropped one %+v", len(calls), calls[len(calls)-1])
		}

		// Dana closes the chat. The text changes before she takes the saved run up again.
		if err := flushCaseRecord(ctx, record); err != nil {
			t.Fatal(err)
		}
		page.ask(ctx, t, nil, sidecar.HarnessPageOpClose, map[string]any{"agent": opened.Agent})
		publishUserDirectDisclosure(t, ctx, world, browser, 2)
		if err := phone.policy.Fetcher.Fetch(ctx); err != nil {
			t.Fatal(err)
		}
		continued := &sidecar.HarnessPageAgentView{}
		page.ask(ctx, t, continued, sidecar.HarnessPageOpContinue, map[string]any{"run": opened.Run, "name": "dana-web-chat-later"})
		if continued.Agent == "" || continued.Agent == opened.Agent || continued.Run == opened.Run || continued.Model != directFixtureModel {
			t.Fatalf("the bot tab's continued chat: %+v, from %+v", continued, opened)
		}
		page.chat.agent = continued.Agent
		runIds = append(runIds, userModelRunId(t, running, continued.Agent))
		carried := make(chan bool, 1)
		later := directFixtureTurn()
		later.OnAccept = func(_ string, body []byte) {
			carried <- bytes.Contains(body, []byte(userDirectPrompt)) && bytes.Contains(body, []byte(userModelLaterPrompt))
		}
		world.provider.Script(later)
		prompt(userModelLaterPrompt)
		renewed := page.chat.await(ctx, t, sidecar.HarnessEventUiRequest)
		view = phone.disclosure(t)
		if renewed.Method != sidecar.HarnessUiDisclosure || renewed.DisclosureId != directFixtureDisclosure || renewed.DisclosureVersion != 2 ||
			view.Version != 2 || view.Acknowledged != 1 || view.Covered {
			t.Fatalf("the continued run was asked for %s, and the phone shows %+v", renewed.line, view)
		}
		requireUserDirectCalls(t, world, len(calls))
		if err := phone.app.AckDisclosure(directFixtureDisclosure); err != nil {
			t.Fatalf("accept the new text on the phone: %v", err)
		}
		answered()
		if !<-carried {
			t.Fatal("the continued run's call does not carry the saved conversation")
		}
		requireUserDirectCalls(t, world, len(calls)+1)

		// The provider charged nothing for the stopped and the dropped answer.
		world.clock.Advance(world.settings.Broker.DirectPendingMaxAge)
		settleJob(ctx)
		settleJob(ctx)
		balance(0)
		logUserModelGaps(t, world.World, browser.device.Name)
		requireUserModelRuns(ctx, t, running, runIds...)
		closing.Screens().Says("browser", userModelChatView, directFixtureAnswer)
		closing.finish(ctx, t)
		stock.Complete()
	})
}

// Dana's bot tab: JSON requests to the page Worker's host, and its JSON events.
type userModelPage struct {
	host     *sidecar.HarnessPageHost
	chat     *userModelPhoneChat
	requests int
	post     func(message []byte)
	// takes each event the tab draws, nil for a case that keeps none
	shown func(line string)
}

// One answer of the page Worker to the bot tab.
type userModelPageReply struct {
	Id      string          `json:"id"`
	Ok      bool            `json:"ok"`
	Code    string          `json:"code"`
	Harness json.RawMessage `json:"harness"`
}

// Opens the bot tab on the browser's device, and keeps each event its page is posted.
func openUserModelPage(ctx context.Context, t testing.TB, running *sidecar.Sidecar) *userModelPage {
	t.Helper()
	page := &userModelPage{chat: &userModelPhoneChat{device: running, events: make(chan string, 512)}}
	page.post = func(message []byte) {
		envelope := struct {
			Kind  string          `json:"kind"`
			Event json.RawMessage `json:"event"`
		}{}
		if err := json.Unmarshal(message, &envelope); err != nil || envelope.Kind != "harness_event" {
			t.Errorf("the page Worker posted %q: %v", message, err)
			return
		}
		if page.shown != nil {
			page.shown(string(envelope.Event))
		}
		select {
		case page.chat.events <- string(envelope.Event):
		case <-ctx.Done():
		}
	}
	harness, err := running.Harness()
	if err != nil {
		t.Fatal(err)
	}
	if page.host, err = sidecar.NewHarnessPageHost(&sidecar.HarnessPageHostArgs{Harness: harness, Port: page, Continue: running.SessionContinue,
		Picker: running.InferTaskPicker, SetPick: running.SetInferTaskPick}); err != nil {
		t.Fatal(err)
	}
	return page
}

// The bot tab's reader of the providers' whole texts, through the page Worker's disclosures host.
type userModelPageTexts struct {
	*sidecar.DisclosurePageHost
}

// Opens the page's look at the provider's texts, for as long as the browser is signed in.
func openUserModelPageTexts(t testing.TB, running *sidecar.Sidecar) *userModelPageTexts {
	t.Helper()
	args := running.DisclosurePageHostArgs()
	args.Authorized = func() error {
		if !running.Admitted() {
			return sidecar.ErrEvsUnauthorized
		}
		return nil
	}
	host, err := sidecar.NewDisclosurePageHost(args)
	if err != nil {
		t.Fatal(err)
	}
	return &userModelPageTexts{DisclosurePageHost: host}
}

// The page Worker's answer to a look at the provider's text.
type userModelPageTextsReply struct {
	Ok          bool                        `json:"ok"`
	Code        string                      `json:"code"`
	Disclosures *sidecar.DisclosurePageList `json:"disclosures"`
}

// Asks for the page's texts as the page itself does.
func (self *userModelPageTexts) ask(ctx context.Context, t testing.TB, args map[string]any) *userModelPageTextsReply {
	t.Helper()
	args["id"] = "page-text"
	encoded, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	answer, reply := self.HandleJson(ctx, encoded), &userModelPageTextsReply{}
	if err := json.Unmarshal(answer, reply); err != nil {
		t.Fatalf("the page Worker answered %s to %s: %v", answer, encoded, err)
	}
	return reply
}

// The text id as the tab shows it.
func (self *userModelPageTexts) read(ctx context.Context, t testing.TB, id string) *sidecar.DisclosurePageListItem {
	t.Helper()
	reply := self.ask(ctx, t, map[string]any{"op": sidecar.DisclosurePageOpList})
	if !reply.Ok || reply.Disclosures == nil {
		t.Fatalf("the bot tab lists no texts: %+v", reply)
	}
	index := slices.IndexFunc(reply.Disclosures.Items, func(item *sidecar.DisclosurePageListItem) bool { return item.Id == id })
	if index < 0 {
		t.Fatalf("the bot tab does not show %s", id)
	}
	return reply.Disclosures.Items[index]
}

// Dana's acceptance of item, naming the text by confirmation.
func (self *userModelPageTexts) accept(ctx context.Context, t testing.TB, item *sidecar.DisclosurePageListItem, confirmation string) *userModelPageTextsReply {
	t.Helper()
	return self.ask(ctx, t, map[string]any{"op": sidecar.DisclosurePageOpAck, "disclosure": item.Id, "locale": item.Locale,
		"confirmation": confirmation, "confirmed": true})
}

// See HarnessPagePort.
func (self *userModelPage) Post(message []byte) {
	self.post(message)
}

// One request of the page's, and the Worker's answer.
func (self *userModelPage) request(ctx context.Context, t testing.TB, operation string, args map[string]any) *userModelPageReply {
	t.Helper()
	self.requests += 1
	message := map[string]any{"id": fmt.Sprintf("page-%d", self.requests), "op": operation}
	for name, value := range args {
		message[name] = value
	}
	encoded, err := json.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}
	answer := self.host.HandleJson(ctx, encoded)
	reply := &userModelPageReply{}
	if err := json.Unmarshal(answer, reply); err != nil || reply.Id != message["id"] {
		t.Fatalf("the page Worker answered %s to %s: %v", answer, encoded, err)
	}
	return reply
}

// A request the page Worker must take, its answer read into view.
func (self *userModelPage) ask(ctx context.Context, t testing.TB, view any, operation string, args map[string]any) {
	t.Helper()
	reply := self.request(ctx, t, operation, args)
	if !reply.Ok {
		t.Fatalf("the page Worker refused %s: %s", operation, reply.Code)
	}
	if view != nil {
		if err := json.Unmarshal(reply.Harness, view); err != nil {
			t.Fatalf("the page Worker's %s: %v, %s", operation, err, reply.Harness)
		}
	}
}
