//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MODEL-9's calls: one by each path from each device, where each came from, and the choices as a person sets them.
package sidecare2e

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The networks' names for these devices, as the Owner saves them: exit:<name> resolves through this table.
func (self *userPlanWorld) nameDevices(t testing.TB, ctx context.Context, team *WorldTeam, owner *sidecart3.T3Device, devices map[string]*userPlanDevice) {
	t.Helper()
	table := &protocol.ConfigNameTable{}
	for _, name := range slices.Sorted(maps.Keys(devices)) {
		table.Names = append(table.Names, &protocol.ConfigName{SidecarId: devices[name].Sidecar().Identity().SidecarId.Bytes(), Name: name})
	}
	encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(table)
	if err != nil {
		t.Fatal(err)
	}
	pin, err := owner.Follower().Client().ConfirmedWriter().SaveHead(ctx, func(head *sidecar.ConfigHead) (*sidecar.ConfigHead, error) {
		return head.WithFile(sidecar.ConfigHeadNamesPath, encoded)
	})
	if err != nil {
		t.Fatalf("save the team's device names: %v", err)
	}
	if err := team.Sync(ctx, pin.GetVersion()); err != nil {
		t.Fatal(err)
	}
}

// A policy: users may leave through exit, and egress is what the network lets its model calls take.
func (self *userPlanWorld) exitPolicy(t testing.TB, egress sidecar.AclComputeModelEgress, exit *userPlanDevice, users ...*userPlanDevice) string {
	t.Helper()
	selector := func(device *userPlanDevice) string {
		return "sidecar:" + device.Sidecar().Identity().SidecarId.String()
	}
	sources := []string{}
	for _, user := range users {
		sources = append(sources, selector(user))
		user.leaf.stateLock.Lock()
		user.leaf.exits[selector(exit)] = exit.leaf.device
		user.leaf.stateLock.Unlock()
	}
	source, err := json.Marshal(map[string]any{
		"grants":  []any{map[string]any{"src": sources, "dst": []string{"autogroup:internet"}, "via": []string{selector(exit)}, "allow": []string{"route"}, "ip": []string{"tcp:443"}}},
		"compute": map[string]any{"egress": egress},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(source)
}

// URnetwork's providers in one country.
func (self *userPlanWorld) providersIn(country string) []*userPlanExit {
	return slices.DeleteFunc(slices.Clone(self.providers), func(exit *userPlanExit) bool { return exit.country != country })
}

// What a paid model of MODEL-9's catalog takes and answers.
const userModel9Window, userModel9Output = 32 * 1024, 500

// Publishes a catalog whose paid models have room for an agent's instructions, which the fixture's own window has not:
// before any device enrolls, since a device keeps the catalog it read.
func (self *userPlanWorld) widenModel9(t testing.TB, ctx context.Context) {
	t.Helper()
	db, err := self.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	store := computeservice.NewComputeCatalogStore(db, self.settings.Broker)
	versions, err := store.Newest(ctx, 1)
	if err != nil || len(versions) != 1 {
		t.Fatalf("read the broker's catalog: %v", err)
	}
	version := versions[0]
	for _, model := range version.Answer.Models {
		model.ContextWindow, model.MaxOutput, model.Tools = userModel9Window, userModel9Output, true
	}
	for _, exposure := range version.Exposures {
		// the costlier model's price in nanodollars a token, for all it may take and answer
		exposure.WorstCaseNanoUsd = max(exposure.WorstCaseNanoUsd, 2*1000*(userModel9Window+userModel9Output))
	}
	version.Version++
	version.PublishedTime = self.clock.Now()
	version.ExposureTime = version.PublishedTime
	version.Answer.Version, version.Answer.PublishedMs = version.Version, version.PublishedTime.UnixMilli()
	if err := store.Publish(ctx, version); err != nil {
		t.Fatal(err)
	}
	if err := self.Restart(worldBlockComputeLedger); err != nil {
		t.Fatal(err)
	}
	self.awaitBroker(ctx)
}

// Waits until each device lists the paid model as MODEL-9's catalog has it, which is where a person picks it.
func awaitUserModel9Listed(t testing.TB, ctx context.Context, devices ...*userPlanDevice) {
	t.Helper()
	for _, device := range devices {
		userRecoveryWait(ctx, t, "the paid model in "+device.Name+"'s list", func() (bool, error) {
			listing, err := device.Sidecar().InferModels(ctx, nil, nil)
			if err != nil {
				return false, err
			}
			listed := slices.ContainsFunc(listing.Entries, func(entry *sidecar.InferModelsEntry) bool {
				return entry.Name == directFixtureModel && entry.ContextWindow == userModel9Window
			})
			return listed, fmt.Errorf("it lists %d models, and of the rest it says %q", len(listing.Entries), listing.RemoteUnavailable)
		})
	}
}

// Dana reads what the paid provider receives and accepts it at her terminal.
func acknowledgeUserModel9(t testing.TB, ctx context.Context, terminal *userGatewayCli) {
	t.Helper()
	acknowledgeUserPlanDisclosure(t, ctx, terminal, directFixtureDisclosure)
}

// The person reads one disclosure at their terminal and accepts it, for all their devices.
func acknowledgeUserPlanDisclosure(t testing.TB, ctx context.Context, terminal *userGatewayCli, disclosureId string) {
	t.Helper()
	transcript, err := terminal.planConverse(t, ctx, []userPlanStep{{
		prompt: fmt.Sprintf("type %q to acknowledge it", sidecar.HarnessDisclosureAcknowledgment), answer: sidecar.HarnessDisclosureAcknowledgment,
	}}, "disclosures", "ack", disclosureId)
	if err != nil {
		t.Fatalf("ur disclosures ack %s: %v\n%s", disclosureId, err, transcript)
	}
}

// Dana's network cannot keep a plan's login: her terminal says so, and the company is asked for nothing.
func requireUserModel9NoPlan(t testing.TB, ctx context.Context, plans *userPlanWorld, terminal *userGatewayCli) {
	t.Helper()
	asked := len(plans.companies.browser.Requests()) + len(plans.companies.chat.Requests())
	transcript, err := terminal.planConverse(t, ctx, []userPlanStep{
		{prompt: fmt.Sprintf("type %q to acknowledge it", sidecar.HarnessDisclosureAcknowledgment), answer: sidecar.HarnessDisclosureAcknowledgment},
		{prompt: "Connect your chatgpt plan?", answer: "y"},
	}, "plan", "connect", "chatgpt")
	if err == nil || !strings.Contains(transcript, sidecar.ErrPlanSigninUnkept.Error()) {
		t.Fatalf("ur plan connect on a store that cannot keep the login: %v\n%s", err, transcript)
	}
	if now := len(plans.companies.browser.Requests()) + len(plans.companies.chat.Requests()); now != asked {
		t.Fatalf("%d requests reached the company for a login the network cannot keep", now-asked)
	}
}

// Sets one choice in the phone's app, whose core runs inside it. An app that drives a daemon names its paired network.
func setUserModel9OnPhone(t testing.TB, models *sdk.SidecarModels, provider string, choice sidecar.ModelEgress) {
	t.Helper()
	change, err := json.Marshal(map[string]any{"egress": map[string]string{"provider": provider, "choice": string(choice)}})
	if err != nil {
		t.Fatal(err)
	}
	if err := models.SetSettings(string(change)); err != nil {
		t.Fatalf("set %s to %s on the phone: %v", provider, choice, err)
	}
}

// Sets one choice with ur models set, which shows the change before it asks.
func setUserModel9AtTerminal(t testing.TB, ctx context.Context, terminal *userGatewayCli, provider, from string, choice sidecar.ModelEgress, extra ...string) {
	t.Helper()
	args := []string{"models", "set", "--egress=" + string(choice)}
	if provider != userModel9Default {
		args = append(args, "--provider="+provider)
	}
	preview := fmt.Sprintf("egress %s: %s -> %s", provider, from, choice)
	transcript, err := terminal.planConverse(t, ctx, []userPlanStep{{prompt: "set the models key?", answer: "y", act: func(shown string) {
		if !strings.Contains(shown, preview) {
			t.Errorf("the terminal asked without showing %q:\n%s", preview, shown)
		}
	}}}, append(args, extra...)...)
	if err != nil {
		t.Fatalf("ur %v: %v\n%s", args, err, transcript)
	}
}

// Dana's saved choices as each device reads them.
func requireUserModel9(t testing.TB, ctx context.Context, want map[string]sidecar.ModelEgress, devices ...*userPlanDevice) {
	t.Helper()
	for _, device := range devices {
		if read, err := device.Sidecar().ModelsKey(ctx); err != nil || read.Unreadable || !maps.Equal(read.Key.Egress, want) {
			t.Fatalf("%s's choices: %+v, %v, want %v", device.Name, read, err, want)
		}
	}
}

// Waits until each device reads Dana's saved choices.
func awaitUserModel9(t testing.TB, ctx context.Context, want map[string]sidecar.ModelEgress, devices ...*userPlanDevice) {
	t.Helper()
	for _, device := range devices {
		userRecoveryWait(ctx, t, device.Name+"'s choices", func() (bool, error) {
			read, err := device.Sidecar().ModelsKey(ctx)
			if err != nil {
				return false, err
			}
			return !read.Unreadable && maps.Equal(read.Key.Egress, want), fmt.Errorf("they read %v, want %v", read.Key.Egress, want)
		})
	}
}

// A request as the company it reached saw it.
type userModel9Request struct {
	source netip.Addr
	body   []byte
}

// One paid answer, and the request it went to once it was served.
func userModel9Turn() (func() userModel9Request, *computetest.FakeInferenceTurn) {
	var stateLock sync.Mutex
	served := userModel9Request{}
	turn := directFixtureTurn()
	turn.OnAccept = func(peer string, body []byte) {
		stateLock.Lock()
		defer stateLock.Unlock()
		if parsed, err := netip.ParseAddrPort(peer); err == nil {
			served = userModel9Request{source: parsed.Addr(), body: body}
		}
	}
	return func() userModel9Request {
		stateLock.Lock()
		defer stateLock.Unlock()
		return served
	}, turn
}

// A call came from one of exits, which is answered.
func requireUserModel9Source(t testing.TB, call string, source netip.Addr, exits []*userPlanExit) *userPlanExit {
	t.Helper()
	index := slices.IndexFunc(exits, func(exit *userPlanExit) bool { return exit.source == source })
	if index < 0 {
		names := []string{}
		for _, exit := range exits {
			names = append(names, fmt.Sprintf("%s (%s)", exit.name, exit.source))
		}
		t.Fatalf("%s came from %s, want one of %v", call, source, names)
	}
	return exits[index]
}

// Dana's calls on both of her devices, by her plan and by the paid provider.
type userModel9Calls struct {
	plans    *userPlanWorld
	terminal *userGatewayCli
	laptop   *userPlanDevice
	phone    *userPlanDevice
	app      *sdk.Sidecar
	// The phone's chats, on the plan's model and on the paid one.
	plan *userPlanChat
	paid *userPlanChat
	// The answered calls the record must hold, by provider and choice.
	recorded map[string]int
}

// How many requests have reached the company and the provider in all.
func (self *userModel9Calls) sent(t testing.TB) int {
	t.Helper()
	companies := self.plans.companies
	return len(companies.browser.Requests()) + len(companies.chat.Requests()) + len(self.plans.provider.Calls()) + len(self.plans.provider.Refusals())
}

// A call of one device in a round, told from the others by its question.
type userModel9Call struct {
	name, model, provider, question, answer string
	device                                  *userPlanDevice
	route                                   userModel9Route
}

// Makes the call as Dana does: in her laptop's terminal, or in the phone's chat with that model.
func (self *userModel9Calls) run(ctx context.Context, call userModel9Call) error {
	if call.device == self.laptop {
		output, err := runUserCliWithoutTty(self.terminal.command(ctx, self.terminal.executable, "infer", "--model="+call.model, call.question))
		if err != nil || strings.TrimSpace(string(output)) != call.answer {
			return fmt.Errorf("%s: %w\n%s", call.name, cmp.Or(err, errors.New("another answer")), output)
		}
		showedPlanAnswer(call.device.Name, string(output), call.answer)
		return nil
	}
	view := self.paid
	if call.provider == sidecar.PlanIdChatGpt {
		view = self.plan
	}
	if err := view.exchange(ctx, call.question, call.answer); err != nil {
		return fmt.Errorf("%s: %w", call.name, err)
	}
	showedPlanAnswer(call.device.Name, call.answer, call.answer)
	return nil
}

// Asks the plan and the paid provider once from each device. The paid calls go side by side, and
// beside them the plan's one after the other, since the first settles the exit that a plan keeps under auto. Each call
// leaves by its route and by nothing else.
func (self *userModel9Calls) ask(t testing.TB, ctx context.Context, when string, plan, direct userModel9Route) {
	t.Helper()
	const planAnswer = "Forty-two."
	chat, provider := self.plans.companies.chat, self.plans.provider
	planned, paid, served := []userModel9Call{}, []userModel9Call{}, []func() userModel9Request{}
	for _, device := range []*userPlanDevice{self.laptop, self.phone} {
		// told apart with no word of the device's name, which a company never learns
		question := "Which way did this go from my phone?"
		if device == self.laptop {
			question = "Which way did this go from my laptop?"
		}
		if err := chat.Script(computetest.FakePlanTurn{Model: "judge", TextDeltas: []string{"Forty", "-two."},
			Usage: computetest.FakeInferenceUsage{InputTokens: 100, OutputTokens: 10}}); err != nil {
			t.Fatal(err)
		}
		planned = append(planned, userModel9Call{name: fmt.Sprintf("%s's plan call %s", device.Name, when), model: userPlanChatGptModel,
			provider: sidecar.PlanIdChatGpt, question: question, answer: planAnswer, device: device, route: plan})
		request, turn := userModel9Turn()
		provider.Script(turn)
		served = append(served, request)
		paid = append(paid, userModel9Call{name: fmt.Sprintf("%s's paid call %s", device.Name, when), model: directFixtureModel,
			provider: userModel9Paid, question: question, answer: directFixtureAnswer, device: device, route: direct})
	}
	planCalls, paidCalls := len(userPlanCalls(t, chat)), len(provider.Calls())
	failures := make(chan error, 1+len(paid))
	go func() {
		for _, call := range planned {
			if err := self.run(ctx, call); err != nil {
				failures <- err
				return
			}
		}
		failures <- nil
	}()
	for _, call := range paid {
		go func() { failures <- self.run(ctx, call) }()
	}
	failed := []error{}
	for range cap(failures) {
		failed = append(failed, <-failures)
	}
	if err := errors.Join(failed...); err != nil {
		t.Fatal(err)
	}

	requests := map[string][]userModel9Request{}
	for _, request := range userPlanCalls(t, chat)[planCalls:] {
		requests[sidecar.PlanIdChatGpt] = append(requests[sidecar.PlanIdChatGpt], userModel9Request{source: request.Peer.Addr(), body: request.Body})
	}
	for _, request := range served {
		requests[userModel9Paid] = append(requests[userModel9Paid], request())
	}
	if count := len(requests[sidecar.PlanIdChatGpt]); count != len(planned) || len(provider.Calls())-paidCalls != len(paid) {
		t.Fatalf("%d plan calls and %d paid ones made %d and %d requests %s", len(planned), len(paid), count, len(provider.Calls())-paidCalls, when)
	}
	kept := map[*userPlanExit]bool{}
	for _, call := range append(planned, paid...) {
		index := slices.IndexFunc(requests[call.provider], func(request userModel9Request) bool {
			return bytes.Contains(request.body, []byte(call.question))
		})
		if index < 0 {
			t.Fatalf("no request asks what %s asked", call.name)
		}
		exit := requireUserModel9Source(t, call.name, requests[call.provider][index].source, call.route.exits(call.device))
		if call.provider == sidecar.PlanIdChatGpt && strings.HasPrefix(string(call.route.choice), string(sidecar.ModelEgressAuto)) {
			kept[exit] = true
		}
		self.recorded[call.provider+" "+string(call.route.choice)]++
	}
	if len(kept) > 1 {
		t.Fatalf("the plan left by %d exits %s", len(kept), when)
	}
}

// Dana's record holds every answered call with the choice it left by, and none for a model on her own device.
func (self *userModel9Calls) requireRecorded(t testing.TB, ctx context.Context, vault sidecar.Id) {
	t.Helper()
	// The laptop's reader sees the phone's entries once they reach the shared record.
	self.phone.modelCalls(t, ctx, vault)
	userRecoveryWait(ctx, t, "both devices' calls in Dana's record", func() (bool, error) {
		held, local := map[string]int{}, 0
		for _, call := range self.laptop.modelCalls(t, ctx, vault) {
			if call.Provider != sidecar.PlanIdChatGpt && call.Provider != userModel9Paid {
				local++
				if call.Exit != "" {
					return false, fmt.Errorf("a local call's exit is %q", call.Exit)
				}
				continue
			}
			if call.Exit == "" {
				return false, errors.New("a call names no exit")
			}
			if 0 < call.OutputTokens {
				held[call.Provider+" "+call.Exit]++
			}
		}
		return local == 1 && maps.Equal(held, self.recorded), fmt.Errorf("it holds %v and %d local calls, want %v and 1", held, local, self.recorded)
	})
}

// Sends text and answers what the app says when no way out serves the run's call. It asks the person what to do, who
// leaves the question, which ends the run.
func (self *userPlanChat) failed(t testing.TB, ctx context.Context, text string) string {
	t.Helper()
	if err := self.view.Prompt(self.id, text); err != nil {
		t.Fatal(err)
	}
	said := ""
	for {
		event, err := self.next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		switch event.Type {
		case sidecar.HarnessEventUiRequest, sidecar.HarnessEventApprovalPending:
			question := event.UiRequest()
			if question == nil || said != "" || question.Method != sidecar.HarnessUiSelect || !strings.Contains(question.Title, string(sidecar.InferErrorEgressUnavailable)) {
				t.Fatalf("%s asked something else with %s: %s", self.name, event.Type, userPlanQuestion(event))
			}
			said = question.Message
			if err := self.view.RespondUi(question.Id, `{"cancelled":true}`); err != nil {
				t.Fatal(err)
			}
		case sidecar.HarnessEventAgentSettled:
			reason, message := "", ""
			event.Decode("stopReason", &reason)
			event.Decode("errorMessage", &message)
			if reason != sidecar.HarnessStopError || said == "" {
				t.Fatalf("%s ended %q (%s), having asked %q", self.name, reason, message, said)
			}
			if err := self.idle(ctx); err != nil {
				t.Fatal(err)
			}
			return said
		}
	}
}

// One terminal over a daemon that holds every one of these devices, each in its own network.
func newUserModel9Terminal(t testing.TB, ctx context.Context, executable string, devices ...*userPlanDevice) *userGatewayCli {
	t.Helper()
	terminal, daemon := newUserModelPolicyDaemon(t, ctx, executable, devices[0].Sidecar(), userPlanMethods(ctx)...)
	for _, device := range devices[1:] {
		if err := daemon.AddSidecar(device.Sidecar().Identity().NetworkId, device.Sidecar()); err != nil {
			t.Fatal(err)
		}
	}
	return terminal
}
