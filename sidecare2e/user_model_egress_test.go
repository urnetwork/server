//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MODEL-9: where a person's model calls leave from. Choices are set by the phone's app and by ur, the calls run through
// ur infer and the app's agents, and the company and the provider report the address each one came from. The exits' last
// hop is the fixture's (user_model_plan_fixture_test.go); an enclave's is the product's stream to it.
package sidecare2e

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userModel9Home    = "dana-home"
	userModel9Room    = "dana-room"
	userModel9Local   = "Nothing left the laptop."
	userModel9Default = "default"
)

// Where a choice lets a device's calls leave.
type userModel9Route struct {
	choice sidecar.ModelEgress
	exits  func(device *userPlanDevice) []*userPlanExit
}

// Dana's calls leave by each choice she makes, for every model and then for one provider, whichever device makes them.
// Her server goes off in the middle of an answer and nothing leaves another way; then Ana lets only the team's own
// exits be used.
func TestE2eUserModel9(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := readUserPlanQualification(t, "MODEL-9", 3, "hosted", "store")
	if qualification != nil && qualification.variant == "store" {
		t.Skip("the store variant needs a Community team whose devices share a store indexer, which sidecare2e has no world for")
	}
	executable := buildUserGatewayUr(t)
	local, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Turns: []*computetest.ScriptedTurn{{
		Match: &computetest.ScriptedMatch{Model: userPolicyLocal}, Text: []string{userModel9Local},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	sidecar.UseInferReleaseManifestForTest(t, local.Manifest())
	runDirectComputeCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		plans := newUserPlanWorld(t, ctx, world)
		team := plans.newTeam(t, ctx, "exit-team")
		dana := plans.enroll(t, ctx, team, "dana-exits", 3, local)
		laptop, phone, server := dana.devices[0], dana.devices[1], dana.devices[2]
		ana := team.Owner.Devices()[0]
		plans.nameDevices(t, ctx, team, ana, map[string]*userPlanDevice{"dana-laptop": laptop, "dana-phone": phone, userModel9Home: server})
		room := plans.addEnclave(t, ctx, team, dana, userModel9Room)
		limit := func(egress sidecar.AclComputeModelEgress) {
			t.Helper()
			plans.saveExitPolicy(t, ctx, team, ana, egress, server, laptop, phone)
		}
		limit(sidecar.AclComputeModelEgressAny)
		world.paidLot(ctx, sidecar.Id(team.NetworkId), directFixtureFunding)
		terminal, app := laptop.terminal(t, ctx, executable), phone.app(t, ctx)
		connectUserPlanChatGpt(t, ctx, plans, terminal, plans.companies.name, "connect")
		awaitUserPlan(t, ctx, sidecar.PlanIdChatGpt, sidecar.ConnectionStateActive, laptop, phone, server)
		acknowledgeUserModel9(t, ctx, terminal)
		chat := &userModel9Calls{plans: plans, terminal: terminal, laptop: laptop, phone: phone, app: app, recorded: map[string]int{},
			plan: newUserPlanChat(t, ctx, app, phone, "phone-plan-chat", userPlanChatGptModel)}

		only := func(exits ...*userPlanExit) func(*userPlanDevice) []*userPlanExit {
			return func(*userPlanDevice) []*userPlanExit { return exits }
		}
		device := userModel9Route{choice: sidecar.ModelEgressDevice, exits: func(device *userPlanDevice) []*userPlanExit { return []*userPlanExit{device.leaf.device} }}
		auto := userModel9Route{choice: sidecar.ModelEgressAuto, exits: only(plans.providers...)}
		country := userModel9Route{choice: "auto:ca", exits: only(plans.providersIn("ca")...)}
		home := userModel9Route{choice: "exit:" + userModel9Home, exits: only(server.leaf.device)}
		enclave := userModel9Route{choice: "enclave:" + userModel9Room, exits: only(room.leaf.device)}
		routes := []userModel9Route{home, auto, country, enclave, device}

		// With nothing chosen a plan leaves by this device and a paid call by URnetwork's.
		chat.ask(t, ctx, "with nothing chosen", device, auto)
		// Each choice for every model, on the phone.
		for _, route := range routes {
			setUserModel9OnPhone(t, app, userModel9Default, route.choice)
			awaitUserModel9(t, ctx, map[string]sidecar.ModelEgress{userModel9Default: route.choice}, laptop, phone)
			chat.ask(t, ctx, "with every model by "+string(route.choice), route, route)
		}
		qualification.at(t, ctx, plans, 0, laptop)
		// Each choice for the one plan, at the laptop's terminal, while the rest stay on this device.
		from := "unset"
		for _, route := range routes {
			setUserModel9AtTerminal(t, ctx, terminal, sidecar.PlanIdChatGpt, from, route.choice)
			from = string(route.choice)
			awaitUserModel9(t, ctx, map[string]sidecar.ModelEgress{userModel9Default: device.choice, sidecar.PlanIdChatGpt: route.choice}, laptop, phone)
			chat.ask(t, ctx, "with the plan alone by "+string(route.choice), route, device)
		}
		qualification.at(t, ctx, plans, 1, phone)

		// Everything leaves by Dana's server, which goes off in the middle of an answer.
		setUserModel9AtTerminal(t, ctx, terminal, sidecar.PlanIdChatGpt, from, home.choice)
		setUserModel9OnPhone(t, app, userModel9Default, home.choice)
		chosen := map[string]sidecar.ModelEgress{userModel9Default: home.choice, sidecar.PlanIdChatGpt: home.choice}
		awaitUserModel9(t, ctx, chosen, laptop, phone)
		stall := computetest.NewScriptedStall(1)
		defer stall.Release()
		cut := directFixtureTurn()
		cut.Deltas, cut.Stall = []string{"Half an ", "answer."}, stall
		world.provider.Script(cut)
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
		onLaptop, paid := infer(userPlanChatGptModel), infer(directFixtureModel)
		if reason := chat.plan.failed(t, ctx, "And from the phone?"); !strings.Contains(reason, string(home.choice)) {
			t.Fatalf("the phone's agent with the server off: %s", reason)
		}
		failed("the plan with the server off", onLaptop)
		failed("a paid call with the server off", paid)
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

		// Ana limits the team to its own exits. Dana's server still serves, and her other choices are refused by name.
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
		setUserModel9OnPhone(t, app, userModel9Default, device.choice)
		awaitUserModel9(t, ctx, map[string]sidecar.ModelEgress{userModel9Default: device.choice, sidecar.PlanIdChatGpt: home.choice}, laptop, phone)
		sent = chat.sent(t)
		if output, err := runUserCliWithoutTty(terminal.command(ctx, terminal.executable, "infer", "--model="+directFixtureModel, "By this laptop?")); err == nil ||
			!strings.Contains(string(output), "does not allow the selected exit") {
			t.Fatalf("a choice the team does not allow: %v\n%s", err, output)
		}
		if now := chat.sent(t); now != sent {
			t.Fatalf("%d requests left by a way the team does not allow", now-sent)
		}
		limit(sidecar.AclComputeModelEgressAny)
		chat.ask(t, ctx, "once the team's limit is gone", home, device)

		chat.requireRecorded(t, ctx, dana.vault)
		plans.checkUnnamed(t)
		plans.checkTokens(t, map[string][]byte{"Dana's record": userPlanRecord(t, ctx, laptop, dana.vault)})
		qualification.complete()
	})
}

// One laptop holds two of Dana's networks. Each keeps its own choice.
func TestE2eUserModel9TwoNetworks(t *testing.T) {
	requireUserSdkFixture(t)
	executable := buildUserGatewayUr(t)
	runDirectComputeCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		plans := newUserPlanWorld(t, ctx, world)
		devices := []*userPlanDevice{}
		for _, name := range []string{"dana-studio", "dana-family"} {
			device := plans.enrollAlone(t, ctx, name, 1, nil).devices[0]
			world.paidLot(ctx, device.Sidecar().Identity().NetworkId, directFixtureFunding)
			acknowledgeUserModel9(t, ctx, device.terminal(t, ctx, executable))
			devices = append(devices, device)
		}
		// One laptop has one address of its own.
		devices[1].leaf.device = devices[0].leaf.device
		terminal := newUserModel9Terminal(t, ctx, executable, devices...)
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
		for i, device := range devices {
			requireUserModel9(t, ctx, map[string]sidecar.ModelEgress{userModel9Default: routes[i].choice}, device)
			source, turn := userModel9Turn()
			world.provider.Script(turn)
			if output := terminal.planRun(t, ctx, "infer", "--model="+directFixtureModel, network(device), "Which way did this go?"); strings.TrimSpace(output) != directFixtureAnswer {
				t.Fatalf("%s: %s", device.Name, output)
			}
			requireUserModel9Source(t, device.Name+"'s call", source(), routes[i].exits(device))
		}
	})
}
