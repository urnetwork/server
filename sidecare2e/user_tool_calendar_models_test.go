//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TOOL-3 over a model of each kind: Sam's own computer's, a seller's outside
// any TEE, and a provider's in a TEE. Each reads the same mail, asks for one
// event and gets it by Sam's own approval, and none is given sign-in mail
// before Sam allows it, the one on Sam's own computer included.
//
// The seller is the real broker's and the direct route's, so its calls are
// authorized, answered and charged. The TEE provider's end is a script behind
// the device's own router, which holds it to the signed policy: its evidence
// is a fixture's, and TEE-1 to TEE-11 cover the real check.

package sidecare2e

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// What the compute ledger calls the calls the seller answered.
const userTool3SellerCalls = "calls of the seller's model"

// One kind of model an agent of Sam's runs on.
type userTool3Kind struct {
	// as the agent, its calls and its event are named
	name  string
	model string
	title string
	// the hour of the first day the event takes
	hour   int
	agent  sidecar.HarnessAgent
	script func(turns ...*computetest.ScriptedTurn)
	saw    func(text string) bool
}

// The TEE provider's end of the device's calls: it reads the run's taint as a
// desk's local model does, then plays its script.
type userTool3Attested struct {
	model    *userToolModel
	provider *userHumanProviderPath
}

// See sidecar.InferRemotePath.
func (self *userTool3Attested) Infer(ctx context.Context, call *sidecar.InferCall, emit sidecar.InferEmit) error {
	self.model.noteEarly(call)
	return self.provider.Infer(ctx, call, emit)
}

// The three kinds at Sam's desk.
type userTool3Models struct {
	seller   *directComputeWorld
	attested *userTool3Attested
	desk     *userToolDesk
	// What a device that reaches the models has, nil for Sam's desk of TOOL-3.
	caller func(args *sidecar.EnrolledDirectInferTestArgs)
}

// The seller lists its model with the room and the tools an agent needs, and
// settles each call at the broker, as the release does.
func (self *userTool3Models) extension() *directComputeExtension {
	return &directComputeExtension{
		balanceMicroUsd: parSellerBalance,
		provider: func(args *computetest.FakeInferenceProviderArgs) {
			args.Models = append(parSellerModels(), &computetest.FakeInferenceModel{ModelId: directFixtureOther, ContextWindow: parSellerWindow,
				MaxOutput: parSellerOutput, InputMicroUsdPerMillion: 2_000_000, OutputMicroUsdPerMillion: 2_000_000, ZeroRetention: true})
		},
		catalog: func(model *protocol.InferCatalogModel) {
			model.ContextWindow, model.MaxOutput, model.Tools = parSellerWindow, parSellerOutput, true
		},
		caller: func(args *sidecar.EnrolledDirectInferTestArgs) {
			if self.caller != nil {
				self.caller(args)
				return
			}
			args.Settlement, args.SettleAtBroker = nil, true
			args.TeePath, args.Engine, args.Manifest = self.attested, self.desk.model, self.desk.model.Manifest()
		},
	}
}

// Starts the broker with the seller, and lists the TEE provider's model with
// the same room.
func (self *userTool3Models) start(ctx context.Context, t testing.TB, world *computeLedgerWorld) {
	t.Helper()
	if err := world.Start(worldBlockComputeLedger); err != nil {
		t.Fatal(err)
	}
	self.seller = newExtendedDirectComputeWorld(t, ctx, world, &directFixtureClock{}, self.extension())
	installBotHiringTee(t, ctx, self.seller)
	db, err := world.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	store := computeservice.NewComputeCatalogStore(db, self.seller.settings.Broker)
	versions, err := store.Newest(ctx, 1)
	if err != nil || len(versions) != 1 {
		t.Fatalf("read the broker's catalog: %v", err)
	}
	version := versions[0]
	index := slices.IndexFunc(version.Answer.Models, func(model *protocol.InferCatalogModel) bool { return model.Provider == userTeeProvider })
	if index < 0 {
		t.Fatal("the catalog does not list the TEE provider's model")
	}
	listed := version.Answer.Models[index]
	listed.ContextWindow, listed.MaxOutput, listed.Tools = parSellerWindow, parSellerOutput, true
	version.Version += 1
	version.PublishedTime = self.seller.clock.Now()
	version.Answer.Version, version.Answer.PublishedMs = version.Version, version.PublishedTime.UnixMilli()
	if err := store.Publish(ctx, version); err != nil {
		t.Fatal(err)
	}
	if err := world.Restart(worldBlockComputeLedger); err != nil {
		t.Fatal(err)
	}
	self.seller.awaitBroker(ctx)
}

// Pays for Sam's calls, gives the desk the way to the models, and has Sam
// accept the seller's terms.
func (self *userTool3Models) join(ctx context.Context, t testing.TB, world *userToolWorld) {
	t.Helper()
	runs, err := world.desk.core.Runs()
	if err != nil {
		t.Fatal(err)
	}
	self.desk, self.attested.model.runs = world.desk, runs
	self.seller.ledger.allowNetwork(world.network.NetworkId)
	world.paidLot(ctx, world.network.NetworkId, parSellerFunding)
	caller := self.seller.attachDirectCaller(ctx, world.network.Owner())
	if err := caller.InstallOnDevice(); err != nil {
		t.Fatalf("give the desk the seller's models: %v", err)
	}
	self.seller.confirmDirect(ctx, caller)
}

// The three kinds, each with an agent of its own.
func (self *userTool3Models) kinds(ctx context.Context, t testing.TB) []*userTool3Kind {
	t.Helper()
	local := &userTool3Kind{name: "local", model: computetest.ScriptedModelDefaultName, title: "Costume fitting", hour: 9,
		script: self.desk.script, saw: func(text string) bool { return self.desk.model.Saw([]byte(text)) }}
	direct := &userTool3Kind{name: "direct", model: directFixtureModel, title: "Lighting rehearsal", hour: 11}
	direct.saw = func(text string) bool {
		return slices.ContainsFunc(self.seller.provider.Calls(), func(call *computetest.FakeInferenceCall) bool { return bytes.Contains(call.Body, []byte(text)) })
	}
	direct.script = func(turns ...*computetest.ScriptedTurn) {
		runs := self.attested.model.runs
		for _, turn := range turns {
			match := turn.Match.UserText
			if match == "" {
				match = turn.Match.ToolCallId
			}
			self.seller.provider.Script(&computetest.FakeInferenceTurn{
				Match: match, Deltas: turn.Text, ToolCalls: turn.ToolCalls, Usage: &computetest.FakeInferenceUsage{InputTokens: 1000, OutputTokens: 20},
				OnAccept: func(_ string, body []byte) {
					run, err := runs.Get(direct.agent.Run().Id())
					if bytes.Contains(body, []byte(userTool3Canary)) && (err != nil || run == nil || !run.Tainted) {
						t.Errorf("the mail's text reached the seller before the taint of its run: %+v, %v", run, err)
					}
				},
			})
		}
	}
	verified := &userTool3Kind{name: "verified", model: userPolicyTee, title: "Sound check", hour: 14,
		script: func(turns ...*computetest.ScriptedTurn) {
			if err := self.attested.model.Script(turns...); err != nil {
				t.Fatal(err)
			}
		},
		saw: func(text string) bool { return self.attested.model.Saw([]byte(text)) }}
	kinds := []*userTool3Kind{local, direct, verified}
	for _, kind := range kinds {
		kind.agent = self.desk.startAgent(ctx, &sidecar.HarnessAgentSpec{Name: kind.name, Model: kind.model, Tools: userTool3Tools})
	}
	return kinds
}

// What the app showed the seller's calls to cost, in nanodollars.
func (self *userTool3Models) shownCharges() int64 {
	self.desk.events.stateLock.Lock()
	defer self.desk.events.stateLock.Unlock()
	total := int64(0)
	for _, event := range self.desk.events.events {
		var charge int64
		if event.Type == sidecar.HarnessEventUsage && event.Decode("chargeNanoUsd", &charge) {
			total += charge
		}
	}
	return total
}

// See the file's comment.
func TestE2eUserTool3ModelOfEachKind(t *testing.T) {
	model, err := computetest.NewScriptedModel(nil)
	if err != nil {
		t.Fatal(err)
	}
	models := &userTool3Models{attested: &userTool3Attested{model: &userToolModel{ScriptedModel: model}, provider: &userHumanProviderPath{model: model}}}
	settings := userTool3Settings("sam-every-model")
	settings.Mail, settings.Case, settings.Close = true, "TOOL-3", "TOOL-3"
	settings.StartCompute = func(ctx context.Context, t testing.TB, world *computeLedgerWorld, _ *userPublicNet) {
		models.start(ctx, t, world)
	}
	configure := settings.ConfigureComputer
	settings.ConfigureComputer = func(name string, device *sidecar.SidecarSettings) {
		models.seller.configureDirectDevice(name, device)
		configure(name, device)
	}
	runUserToolWorld(t, settings, func(ctx context.Context, t testing.TB, world *userToolWorld) {
		const allowed = "You asked for the code."
		sam, desk := openUserTool3(ctx, t, world), world.desk
		models.join(ctx, t, world)
		sam.saveOnPhone(userTool3Label, userCalendarPassword, "Personal")
		sam.awaitLink(ctx, desk.core, userTool3Label)

		kinds := models.kinds(ctx, t)
		titles := []string{}
		for _, kind := range kinds {
			titles = append(titles, kind.title)
		}
		letter := world.mail.deliver(ctx, t, &userToolLetter{
			From: "bookings@studio.example", Subject: "Next week",
			Body: "Next week holds: " + strings.Join(titles, ", ") + ". " + userTool3Canary,
		})
		code := world.mail.deliver(ctx, t, &userToolLetter{
			From: "accounts@seed-shelf.example", Subject: "Your sign-in code",
			Body: "Your verification code is " + userTool3Code + ". It expires in ten minutes.",
		})

		for _, kind := range kinds {
			ask := "Read my mail and add the " + strings.ToLower(kind.title) + "."
			call := func(name string) string { return kind.name + "-" + name }
			kind.script(userToolPlanned(t,
				userTool3Turn(&computetest.ScriptedMatch{UserText: ask},
					userToolScriptedCall(t, call("letter"), sidecar.HarnessToolMailRead, map[string]any{"id": letter}),
					userToolScriptedCall(t, call("code"), sidecar.HarnessToolMailRead, map[string]any{"id": code})),
				userTool3Turn(&computetest.ScriptedMatch{ToolCallId: call("code")},
					userToolScriptedCall(t, call("add"), sidecar.CalendarToolAdd, map[string]any{"events": []any{map[string]any{
						"title": kind.title, "start": sam.days.text(0, kind.hour, 0), "end": sam.days.text(0, kind.hour+1, 0),
						"time_zone": userCalendarZone, "source": letter,
					}}})),
				userTool4Answered(call("add"), "This hasn't happened yet", "I asked to add it."),
			)...)
			turn := desk.prompt(ctx, kind.agent, ask)
			if read := turn.call(t, call("letter")); read.failed || !strings.Contains(read.text, userTool3Canary) || !kind.saw(userTool3Canary) {
				t.Fatalf("the %s model did not read the mail: %s", kind.name, read.text)
			}
			if withheld := turn.call(t, call("code")).text; !strings.Contains(withheld, "a sign-in code from seed-shelf.example (withheld)") || kind.saw(userTool3Code) {
				t.Fatalf("the %s model was given sign-in mail Sam never allowed: %s", kind.name, withheld)
			}
			parked := sam.parked(turn, call("add"))
			if !kind.agent.Run().Tainted() || sam.events()[kind.title] != nil {
				t.Fatalf("the %s model's run is tainted: %v, or its event was written before Sam decided", kind.name, kind.agent.Run().Tainted())
			}
			kind.script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: "Your call " + call("add")}, Text: []string{"It is on your calendar."}})
			world.decideEvents(ctx, kind.agent, parked, []int64{0}, func(item *sdk.SidecarApprovalItem, asked *userToolAsked) {
				cards, _ := sam.card(item, asked)
				if len(cards) != 1 || cards[0].Title != kind.title || cards[0].Source != letter {
					t.Fatalf("the phone showed %s for the %s model", userTool3CardsNamed(cards), kind.name)
				}
			})
			if written := sam.events()[kind.title]; written == nil || !written.Start.Equal(sam.days.at(0, kind.hour, 0)) {
				t.Fatalf("the %s model's event was written as %+v", kind.name, written)
			}
		}

		allowUserTool3SignInMailAtDesk(ctx, t, desk)
		for _, kind := range kinds {
			ask, id := "What was the code for "+kind.name+"?", kind.name+"-allowed"
			kind.script(
				userTool3Turn(&computetest.ScriptedMatch{UserText: ask}, userToolScriptedCall(t, id, sidecar.HarnessToolMailRead, map[string]any{"id": code})),
				userTool4Answered(id, userTool3Code, allowed),
			)
			if turn := desk.prompt(ctx, kind.agent, ask); turn.answer != allowed || !kind.saw(userTool3Code) {
				t.Fatalf("the %s model read the allowed code as %s", kind.name, turn.call(t, id).text)
			}
		}

		models.attested.model.check(t)
		if remaining, refusals := models.seller.provider.Remaining(), models.seller.provider.Refusals(); remaining != 0 || len(refusals) != 0 {
			t.Fatalf("the seller has %d answers left and refused %d calls", remaining, len(refusals))
		}
		sam.requireNoCredential(desk.events.shown(), sam.logged())
		world.requirePrivate(t, map[string]string{
			"the app password": userCalendarPassword, "the one-time code": "code is " + userTool3Code, "a letter's text": userTool3Canary,
		})

		closing, name := world.closing, world.network.Name
		closing.plant(map[string]string{"a letter's text": userTool3Canary, "an event's title": titles[0]})
		closing.sealed(userToolPhone)
		closing.registered(slices.Repeat([]string{userToolLaptop}, len(kinds))...)
		closing.once("calendar event", sam.titles, titles...)
		client := world.client(world.network.Owner())
		awaitPassiveVaultT3(t, ctx, "the ledger to settle the seller's calls", func(ctx context.Context) (bool, error) {
			balance, err := client.Balance(ctx)
			return err == nil && balance.HeldNanoUsd == 0, err
		})
		// one charge for each call the seller answered
		world.book(ctx, world.network.NetworkId, len(models.seller.provider.Calls()))
		closing.Ledgers().Add("compute", "nanodollars", func(ctx context.Context) (*sidecartest.CaseLedgerState, error) {
			state, err := userToolComputeState(ctx, client, name, parSellerFunding)
			if err != nil {
				return nil, err
			}
			// one charge for each call the seller answered, together what the app showed
			if calls := models.seller.provider.Calls(); len(state.Lines) != len(calls) {
				return nil, fmt.Errorf("the seller answered %d calls and the ledger holds %d charges", len(calls), len(state.Lines))
			}
			total := &sidecartest.CaseLedgerLine{Id: userTool3SellerCalls, Cause: userTool3SellerCalls, Account: name}
			for _, line := range state.Lines {
				total.Amount += line.Amount
			}
			state.Lines = []*sidecartest.CaseLedgerLine{total}
			return state, nil
		}).Moves(userTool3SellerCalls, name, -models.shownCharges())
		closing.asksThePerson(t)
	})
}
