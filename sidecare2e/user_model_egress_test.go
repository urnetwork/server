//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MODEL-9: where a person's model calls leave from. Choices are set by the phone's app and by ur, the calls run through
// ur infer and the app's agents, and the company and the provider report the address each one came from. The exits' last
// hop is the fixture's (user_model_plan_fixture_test.go); an enclave's is the product's stream to it.
package sidecare2e

import (
	"context"
	"encoding/json"
	"maps"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userModel9Home    = "dana-home"
	userModel9Room    = "dana-room"
	userModel9Local   = "Nothing left the laptop."
	userModel9Default = "default"
	// The provider of the paid model, as Dana names it
	userModel9Paid = "engy"
)

// Where a choice lets a device's calls leave.
type userModel9Route struct {
	choice sidecar.ModelEgress
	exits  func(device *userPlanDevice) []*userPlanExit
}

// Where MODEL-9 runs: Dana's three devices, and what differs between a team on the hosted store and Dana alone on
// Community, whose store is her own.
type userModel9Place struct {
	plans     *userPlanWorld
	networkId sidecar.Id
	vault     sidecar.Id
	laptop    *userPlanDevice
	phone     *userPlanDevice
	server    *userPlanDevice
	// nil on Community, where this case enrolls no enclave
	room *userPlanDevice
	// Saves the network's policy: her calls may leave through her server, and egress is what model calls may take.
	limit func(egress sidecar.AclComputeModelEgress)
}

// The local model both of Dana's laptops of this case run.
func newUserModel9Local(t *testing.T) *computetest.ScriptedModel {
	t.Helper()
	local, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Turns: []*computetest.ScriptedTurn{{
		Match: &computetest.ScriptedMatch{Model: userPolicyLocal}, Text: []string{userModel9Local},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	sidecar.UseInferReleaseManifestForTest(t, local.Manifest())
	return local
}

// Dana's calls leave by each choice she makes, for every model and then for one provider, whichever device makes them.
// Her server goes off in the middle of an answer and nothing leaves another way; then the network lets only its own
// exits be used.
func TestE2eUserModel9(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := readUserPlanQualification(t, "MODEL-9", 3, "hosted", "store")
	closing := newUserModelClose(t, "MODEL-9", "the case reads what each paid call was charged in the step that makes it, and that a refused one reached no provider", "the case reads each answered call's signed entry in the person's vault, by model and way out (requireRecorded)")
	executable, local := buildUserGatewayUr(t), newUserModel9Local(t)
	if qualification != nil && qualification.variant == "store" {
		runUserModel9Store(t, executable, local, qualification, closing)
		return
	}
	runUserReviewCompute(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		plans := newUserPlanWorld(t, ctx, world)
		plans.closing = closing
		plans.widenModel9(t, ctx)
		team := plans.newTeam(t, ctx, "exit-team")
		dana := plans.enroll(t, ctx, team, "dana-exits", 3, local)
		laptop, phone, server := dana.devices[0], dana.devices[1], dana.devices[2]
		ana := team.Owner.Devices()[0]
		plans.nameDevices(t, ctx, team, ana, map[string]*userPlanDevice{"dana-laptop": laptop, "dana-phone": phone, userModel9Home: server})
		runUserModel9(t, ctx, executable, qualification, &userModel9Place{
			plans: plans, networkId: sidecar.Id(team.NetworkId), vault: dana.vault, laptop: laptop, phone: phone, server: server,
			room: plans.addEnclave(t, ctx, team, dana, userModel9Room),
			limit: func(egress sidecar.AclComputeModelEgress) {
				t.Helper()
				if _, err := team.SaveAclPolicy(ctx, ana, plans.exitPolicy(t, egress, server, laptop, phone)); err != nil {
					t.Fatalf("Ana's saved policy: %v", err)
				}
			},
		})
	}, closing.join)
}

// The whole of MODEL-9 on one store.
func runUserModel9(t testing.TB, ctx context.Context, executable string, qualification *userPlanQualification, place *userModel9Place) {
	t.Helper()
	plans, laptop, phone, server, limit := place.plans, place.laptop, place.phone, place.server, place.limit
	limit(sidecar.AclComputeModelEgressAny)
	plans.paidLot(ctx, place.networkId, directFixtureFunding)
	terminal, app := laptop.terminal(t, ctx, executable), phone.app(t, ctx)
	models := sdk.NewSidecarModelsForTest(t, phone.Sidecar())
	awaitUserModel9Listed(t, ctx, laptop, phone)
	chat := &userModel9Calls{plans: plans, terminal: terminal, laptop: laptop, phone: phone, app: app, recorded: map[string]int{}}
	const one = sidecar.PlanIdChatGpt
	connectUserPlanChatGpt(t, ctx, plans, terminal, plans.companies.name, "connect")
	plans.signInEach(t, ctx, sidecar.PlanIdChatGpt, laptop, phone)
	acknowledgeUserModel9(t, ctx, terminal)
	chat.plan = newUserPlanChat(t, ctx, app, phone, "phone-plan-chat", userPlanChatGptModel)
	chat.paid = newUserPlanChat(t, ctx, app, phone, "phone-paid-chat", directFixtureModel)

	only := func(exits ...*userPlanExit) func(*userPlanDevice) []*userPlanExit {
		return func(*userPlanDevice) []*userPlanExit { return exits }
	}
	device := userModel9Route{choice: sidecar.ModelEgressDevice, exits: func(device *userPlanDevice) []*userPlanExit { return []*userPlanExit{device.leaf.device} }}
	auto := userModel9Route{choice: sidecar.ModelEgressAuto, exits: only(plans.providers...)}
	country := userModel9Route{choice: "auto:ca", exits: only(plans.providersIn("ca")...)}
	home := userModel9Route{choice: "exit:" + userModel9Home, exits: only(server.leaf.device)}
	routes := []userModel9Route{home, auto, country}
	if place.room != nil {
		routes = append(routes, userModel9Route{choice: "enclave:" + userModel9Room, exits: only(place.room.leaf.device)})
	}
	routes = append(routes, device)

	// With nothing chosen a plan leaves by this device and a paid call by URnetwork's.
	chat.ask(t, ctx, "with nothing chosen", device, auto)
	// Each choice for every model, on the phone.
	for _, route := range routes {
		setUserModel9OnPhone(t, models, userModel9Default, route.choice)
		awaitUserModel9(t, ctx, map[string]sidecar.ModelEgress{userModel9Default: route.choice}, laptop, phone)
		chat.ask(t, ctx, "with every model by "+string(route.choice), route, route)
	}
	qualification.at(t, ctx, plans, 0, laptop)
	// Each choice for the one provider, at the laptop's terminal, while the rest stay on this device.
	from := "unset"
	for _, route := range routes {
		setUserModel9AtTerminal(t, ctx, terminal, one, from, route.choice)
		from = string(route.choice)
		awaitUserModel9(t, ctx, map[string]sidecar.ModelEgress{userModel9Default: device.choice, one: route.choice}, laptop, phone)
		chat.ask(t, ctx, "with "+one+" alone by "+string(route.choice), route, device)
	}
	qualification.at(t, ctx, plans, 1, phone)

	// Everything leaves by Dana's server, which goes off in the middle of an answer.
	setUserModel9AtTerminal(t, ctx, terminal, one, from, home.choice)
	setUserModel9OnPhone(t, models, userModel9Default, home.choice)
	chosen := map[string]sidecar.ModelEgress{userModel9Default: home.choice, one: home.choice}
	awaitUserModel9(t, ctx, chosen, laptop, phone)
	stall := computetest.NewScriptedStall(1)
	defer stall.Release()
	cut := directFixtureTurn()
	cut.Deltas, cut.Stall = []string{"Half an ", "answer."}, stall
	plans.provider.Script(cut)
	type ended struct {
		output string
		err    error
	}
	infer := func(model string) <-chan ended {
		done := make(chan ended, 1)
		go func() {
			output, err := runUserCliWithoutTty(terminal.command(ctx, terminal.executable, "infer", "--model="+model, "Is the way out still there?"))
			done <- ended{output: string(output), err: err}
		}()
		return done
	}
	failed := func(when string, done <-chan ended) {
		t.Helper()
		select {
		case one := <-done:
			if one.err == nil || !strings.Contains(one.output, string(home.choice)) {
				t.Fatalf("%s: %v\n%s", when, one.err, one.output)
			}
		case <-ctx.Done():
			t.Fatalf("%s: %v", when, ctx.Err())
		}
	}
	interrupted := infer(directFixtureModel)
	select {
	case <-stall.Reached():
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	server.leaf.device.setAway(true)
	failed("the answer the server left in", interrupted)
	sent := chat.sent(t)
	names := []string{directFixtureModel, userPlanChatGptModel}
	waiting := []<-chan ended{}
	for _, model := range names {
		waiting = append(waiting, infer(model))
	}
	if reason := chat.plan.failed(t, ctx, "And from the phone?"); !strings.Contains(reason, string(home.choice)) {
		t.Fatalf("the phone's agent with the server off: %s", reason)
	}
	for i, model := range names {
		failed(model+" with the server off", waiting[i])
	}
	if now := chat.sent(t); now != sent {
		t.Fatalf("%d requests left another way while the server was off", now-sent)
	}
	requireUserModel9(t, ctx, chosen, laptop, phone)

	// It comes back, and the same choice works again.
	server.leaf.device.setAway(false)
	chat.ask(t, ctx, "with the server back", home, home)
	qualification.at(t, ctx, plans, 2, laptop)

	// A local model needs no way out.
	sent = chat.sent(t)
	if output := terminal.planRun(t, ctx, "infer", "--model="+userPolicyLocal, "Stay here."); strings.TrimSpace(output) != userModel9Local {
		t.Fatalf("the local model: %s", output)
	}
	if now := chat.sent(t); now != sent {
		t.Fatalf("the local model sent %d requests", now-sent)
	}

	// The network is held to its own exits. Dana's server still serves, and her other choices are refused by name.
	limit(sidecar.AclComputeModelEgressExits)
	chat.ask(t, ctx, "with the team held to its exits", home, home)
	offered := struct {
		Choices []sidecar.ModelEgressChoice `json:"choices"`
	}{}
	if err := json.Unmarshal([]byte(app.ModelEgresses()), &offered); err != nil || len(offered.Choices) == 0 {
		t.Fatalf("the phone's choices: %v, %s", err, app.ModelEgresses())
	}
	for _, choice := range offered.Choices {
		if choice.RefusedBy != sidecar.ModelEgressRefusedPolicy {
			t.Fatalf("the phone offers %+v past the team's limit", choice)
		}
	}
	// The paid model now goes by this device, which the limit refuses.
	setUserModel9OnPhone(t, models, userModel9Default, device.choice)
	awaitUserModel9(t, ctx, map[string]sidecar.ModelEgress{userModel9Default: device.choice, one: home.choice}, laptop, phone)
	sent = chat.sent(t)
	if output, err := runUserCliWithoutTty(terminal.command(ctx, terminal.executable, "infer", "--model="+directFixtureModel, "By this laptop?")); err == nil ||
		!strings.Contains(string(output), "does not allow the selected exit") {
		t.Fatalf("a choice the team does not allow: %v\n%s", err, output)
	} else {
		terminal.shows([]string{"infer", "By this laptop?"}, string(output))
	}
	if now := chat.sent(t); now != sent {
		t.Fatalf("%d requests left by a way the team does not allow", now-sent)
	}
	limit(sidecar.AclComputeModelEgressAny)
	chat.ask(t, ctx, "once the team's limit is gone", home, device)

	chat.requireRecorded(t, ctx, place.vault)
	plans.checkUnnamed(t)
	plans.checkTokens(t, userPlanRecord(t, ctx, laptop, place.vault))
	plans.finishClose(ctx, t, map[[2]string][]string{{laptop.Name, userModelTerminalView}: {userPlanChatGptAsks, userModel9Local}, {phone.Name, userModelChatView}: {userModel7Answer, directFixtureAnswer}})
	qualification.complete()
}

// ur.io has no address of its own, so it does not offer this device. Dana signs in to her Grok plan on her laptop and on the
// page, each for itself. A plan she leaves on this device leaves the page by one exit of URnetwork's, beside her laptop's
// calls by its own address, and the country she then picks holds for both.
// Nothing changes a choice without her yes at a terminal. A native device stands in for the page's Worker
// (sidecar.PlanPageHostForTest).
func TestE2eUserModel9Page(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := readUserPlanQualification(t, "MODEL-9", 1, "hosted")
	closing := newUserModelClose(t, "MODEL-9", userModelPlanPays, "a question in a terminal opens no chat, and the case reads what the company received from each device")
	executable := buildUserGatewayUr(t)
	runUserReviewCompute(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		plans := newUserPlanWorld(t, ctx, world)
		plans.closing = closing
		dana := plans.enrollAlone(t, ctx, "dana-web", 2, nil)
		laptop, browser := dana.devices[0], dana.devices[1]
		terminal, chat := laptop.terminal(t, ctx, executable), plans.companies.grok
		page := &userDec10Page{host: browser.Sidecar().PlanPageHostForTest(ctx)}
		defer page.host.Close()
		for device, refused := range map[*userPlanDevice]sidecar.ModelEgressRefusal{laptop: "", browser: sidecar.ModelEgressRefusedPage} {
			choices, err := device.Sidecar().ModelEgresses()
			if err != nil {
				t.Fatal(err)
			}
			offered := map[sidecar.ModelEgress]sidecar.ModelEgressRefusal{}
			for _, choice := range choices {
				offered[choice.Egress] = choice.RefusedBy
			}
			if want := map[sidecar.ModelEgress]sidecar.ModelEgressRefusal{sidecar.ModelEgressDevice: refused, sidecar.ModelEgressAuto: ""}; !maps.Equal(offered, want) {
				t.Fatalf("%s offers %v, want %v", device.Name, offered, want)
			}
		}

		if shown, err := connectUserPlanGrok(t, ctx, plans, terminal, func(page, code string) {
			if err := plans.answerCode(ctx, page, code, plans.companies.name, "approve"); err != nil {
				t.Fatal(err)
			}
		}); err != nil {
			t.Fatalf("ur plan connect grok: %v\n%s", err, shown)
		}
		signInUserDec10Grok(t, ctx, plans, page)
		awaitUserPlan(t, ctx, sidecar.PlanIdGrok, sidecar.ConnectionStateActive, laptop, browser)
		atLaptop := &userModel7Asker{name: "the laptop", exit: laptop.leaf.device, ask: askUserModel7AtTerminal(ctx, terminal, userPlanGrokModel)}
		onUrIo := &userModel7Asker{name: "ur.io", exits: plans.providers, ask: askUserModel7On(ctx, browser, userPlanGrokModel)}
		askUserModel7Together(t, chat, "with nothing chosen", 1, atLaptop, onUrIo)
		// She names this device herself. It means the laptop's own address there, and ur.io keeps the exit it had.
		setUserModel9AtTerminal(t, ctx, terminal, userModel9Default, "unset", sidecar.ModelEgressDevice)
		chosen := map[string]sidecar.ModelEgress{userModel9Default: sidecar.ModelEgressDevice}
		awaitUserModel9(t, ctx, chosen, laptop, browser)
		askUserModel7Together(t, chat, "with this device chosen", 1, atLaptop, onUrIo)
		// list checks that the page says why it does not offer this device
		if listed, _ := page.list(t, ctx); listed[sidecar.PlanIdGrok] == nil || listed[sidecar.PlanIdGrok]["exit"] != string(sidecar.ModelEgressAuto) {
			t.Fatalf("ur.io's plans with this device chosen: %v", listed)
		}
		qualification.at(t, ctx, plans, 0, laptop)

		// An agent's command has no terminal to say yes at.
		if output, err := runUserCliWithoutTty(terminal.command(ctx, terminal.executable, "models", "set", "--egress=auto:ca")); err == nil || !strings.Contains(string(output), "nothing changed") {
			t.Fatalf("ur models set with no terminal: %v\n%s", err, output)
		}
		requireUserModel9(t, ctx, chosen, laptop, browser)

		setUserModel9AtTerminal(t, ctx, terminal, sidecar.PlanIdGrok, "unset", "auto:ca")
		chosen[sidecar.PlanIdGrok] = "auto:ca"
		awaitUserModel9(t, ctx, chosen, laptop, browser)
		atLaptop.exit, atLaptop.exits = nil, plans.providersIn("ca")
		askUserModel7Together(t, chat, "from Canada", 1, atLaptop)
		onUrIo.exit = atLaptop.exit
		askUserModel7Together(t, chat, "from Canada on both", 1, atLaptop, onUrIo)

		if world.authorizeCount.Load() != 0 || len(world.provider.Calls()) != 0 {
			t.Fatal("a plan's call reached the broker")
		}
		plans.checkUnnamed(t)
		plans.checkTokens(t, map[string][]byte{"what ur.io was told": page.told.Bytes()})
		closing.plant(userModelTold, userModel7Answer)
		plans.finishClose(ctx, t, map[[2]string][]string{{laptop.Name, userModelTerminalView}: {"Connected grok.", userModel7Answer, "auto:ca"}})
		qualification.complete()
	}, closing.join)
}

// One laptop holds two of Dana's networks. Each keeps its own choice.
func TestE2eUserModel9TwoNetworks(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := readUserPlanQualification(t, "MODEL-9", 1, "hosted")
	closing := newUserModelClose(t, "MODEL-9", "each network's one call is its own, and the case reads which provider account and which way out took it", "a question in a terminal opens no chat, and the case reads which way each call left")
	executable := buildUserGatewayUr(t)
	runUserReviewCompute(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		plans := newUserPlanWorld(t, ctx, world)
		plans.closing = closing
		devices := []*userPlanDevice{}
		for _, name := range []string{"dana-studio", "dana-family"} {
			device := plans.enrollAlone(t, ctx, name, 1, nil).devices[0]
			world.paidLot(ctx, device.Sidecar().Identity().NetworkId, directFixtureFunding)
			acknowledgeUserModel9(t, ctx, device.terminal(t, ctx, executable))
			devices = append(devices, device)
		}
		// One laptop has one address of its own.
		devices[1].leaf.device = devices[0].leaf.device
		const laptop = "laptop"
		terminal := plans.heard(laptop, newUserModel9Terminal(t, ctx, executable, devices...))
		if output, err := runUserCliWithoutTty(terminal.command(ctx, terminal.executable, "infer", "--model="+directFixtureModel, "Which network?")); err == nil {
			t.Fatalf("a call that names neither network went out: %s", output)
		}
		routes := []userModel9Route{
			{choice: sidecar.ModelEgressDevice, exits: func(device *userPlanDevice) []*userPlanExit { return []*userPlanExit{device.leaf.device} }},
			{choice: "auto:ca", exits: func(*userPlanDevice) []*userPlanExit { return plans.providersIn("ca") }},
		}
		network := func(device *userPlanDevice) string {
			return "--network=" + device.Sidecar().Identity().NetworkId.String()
		}
		for i, device := range devices {
			setUserModel9AtTerminal(t, ctx, terminal, userModel9Default, "unset", routes[i].choice, network(device))
		}
		qualification.at(t, ctx, plans, 0, devices[0])
		for i, device := range devices {
			requireUserModel9(t, ctx, map[string]sidecar.ModelEgress{userModel9Default: routes[i].choice}, device)
			source, turn := userModel9Turn()
			world.provider.Script(turn)
			if output := terminal.planRun(t, ctx, "infer", "--model="+directFixtureModel, network(device), "Which way did this go?"); strings.TrimSpace(output) != directFixtureAnswer {
				t.Fatalf("%s: %s", device.Name, output)
			}
			requireUserModel9Source(t, device.Name+"'s call", source().source, routes[i].exits(device))
		}
		plans.checkSecrets(t, nil)
		closing.plant(userModelTold, directFixtureAnswer)
		// each network's own device showed the provider's text and took the acknowledgment of it
		read := []string{"Synthetic test text for " + directFixtureDisclosure + ", version 1.", "acknowledged " + directFixtureDisclosure + " version 1"}
		plans.finishClose(ctx, t, map[[2]string][]string{{laptop, userModelTerminalView}: {directFixtureAnswer, "auto:ca"},
			{devices[0].Name, userModelTerminalView}: read, {devices[1].Name, userModelTerminalView}: read})
		qualification.complete()
	}, closing.join)
}
