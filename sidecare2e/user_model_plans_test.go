//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MODEL-7: a person's ChatGPT plan on their own devices. The sign-in, the calls and the endings run through ur, the app
// and the Harness on enrolled devices; the company is the fixture's (user_model_plan_fixture_test.go).
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userModel7LocalAnswer = "The local model finished the count."
	userModel7Note        = "The cellar holds forty-two boxes."
	userModel7Answer      = "Forty-two."
	// What ur asks before it opens the company's page.
	userPlanChatGptAsks = "Connect your chatgpt plan on this device?"
)

// One of Dana's devices and how she asks there.
type userModel7Asker struct {
	name string
	ask  func(question string) error
	// The address its calls leave by. Nil where URnetwork picks it at the first call, one of exits, and then keeps it.
	exit  *userPlanExit
	exits []*userPlanExit
}

// Asks model on device as an app's chat does.
func askUserModel7On(ctx context.Context, device *userPlanDevice, model string) func(string) error {
	return func(question string) error {
		answer, err := device.ask(ctx, model, question)
		if err == nil && answer != userModel7Answer {
			err = fmt.Errorf("an unexpected answer: %q", answer)
		}
		return err
	}
}

// Asks model with ur infer.
func askUserModel7AtTerminal(ctx context.Context, terminal *userGatewayCli, model string) func(string) error {
	return func(question string) error {
		output, err := runUserCliWithoutTty(terminal.command(ctx, terminal.executable, "infer", "--model="+model, question))
		if err != nil || strings.TrimSpace(string(output)) != userModel7Answer {
			return fmt.Errorf("ur infer: %v: %s", err, output)
		}
		terminal.shows([]string{"infer", question}, string(output))
		return nil
	}
}

// Dana asks on every device at once and each is answered. The company saw each device's question count times, always
// from that device's one address.
func askUserModel7Together(t testing.TB, chat *computetest.FakePlanApi, when string, count int, askers ...*userModel7Asker) {
	t.Helper()
	question := func(one *userModel7Asker) string {
		return fmt.Sprintf("How many boxes %s, asked from %s?", when, one.name)
	}
	for range askers {
		if err := chat.Script(computetest.FakePlanTurn{Model: "judge", TextDeltas: []string{"Forty", "-two."},
			Usage: computetest.FakeInferenceUsage{InputTokens: 100, OutputTokens: 10}}); err != nil {
			t.Fatal(err)
		}
	}
	skip := len(userPlanCalls(t, chat))
	answers := make(chan error, len(askers))
	for _, one := range askers {
		go func() {
			err := one.ask(question(one))
			if err != nil {
				err = fmt.Errorf("%s: %w", one.name, err)
			}
			answers <- err
		}()
	}
	failures := []error{}
	for range askers {
		failures = append(failures, <-answers)
	}
	if err := errors.Join(failures...); err != nil {
		t.Fatalf("asking %s: %v", when, err)
	}
	calls := userPlanCalls(t, chat)[skip:]
	if len(calls) != count*len(askers) {
		t.Fatalf("%d devices made %d calls %s, want %d each", len(askers), len(calls), when, count)
	}
	for _, one := range askers {
		seen := 0
		for _, call := range calls {
			if !bytes.Contains(call.Body, []byte(question(one))) {
				continue
			}
			seen++
			if one.exit == nil {
				one.exit = requireUserModel9Source(t, one.name+"'s call "+when, call.Peer.Addr(), one.exits)
			}
			requireUserModel9Source(t, one.name+"'s call "+when, call.Peer.Addr(), []*userPlanExit{one.exit})
		}
		if seen != count {
			t.Fatalf("the company saw %s's question %d times %s, want %d", one.name, seen, when, count)
		}
	}
}

// Dana signs in on her laptop and on each of her phones, and each uses the plan with a login of its own, which it renews by
// itself. Her enclave, ur.io and a colleague have none. The limit waits for her choice. The login on the phone she lost
// ends where she removes URnetwork at the company, and her others go on. A native device stands in for ur.io's Worker
// (sidecar.PlanPageHostForTest).
func TestE2eUserModel7(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := readUserPlanQualification(t, "MODEL-7", 3, "default")
	closing := newUserModelClose(t, "MODEL-7", userModelPlanPays, userModelPlanRead)
	executable := buildUserGatewayUr(t)
	const task = "Count the boxes the cellar note names."
	local, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Turns: []*computetest.ScriptedTurn{{
		Match: &computetest.ScriptedMatch{Model: userPolicyLocal}, Text: []string{userModel7LocalAnswer},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	sidecar.UseInferReleaseManifestForTest(t, local.Manifest())
	runUserReviewCompute(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		plans := newUserPlanWorld(t, ctx, world)
		plans.closing = closing
		team := plans.newTeam(t, ctx, "cellar-team")
		dana := plans.enroll(t, ctx, team, "dana-plan", 4, local)
		cleo := plans.enroll(t, ctx, team, "cleo-plan", 1, nil)
		laptop, phone, lost, browser, colleague := dana.devices[0], dana.devices[1], dana.devices[2], dana.devices[3], cleo.devices[0]
		room := plans.addEnclave(t, ctx, team, dana, "dana-room")
		page := &userDec10Page{host: browser.Sidecar().PlanPageHostForTest(ctx)}
		defer page.host.Close()
		world.paidLot(ctx, sidecar.Id(team.NetworkId), directFixtureFunding)
		funded, err := world.client(laptop.T3Device).Balance(ctx)
		if err != nil {
			t.Fatal(err)
		}
		chat, issuer := plans.companies.chat, plans.companies.browser

		// Dana reads what ChatGPT would see before anything leaves, then signs in with her browser.
		terminal := laptop.terminal(t, ctx, executable)
		if len(terminal.planList(t, ctx)) != 0 {
			t.Fatal("a new member already has a plan")
		}
		connectUserPlanChatGpt(t, ctx, plans, terminal, plans.companies.name, "connect")
		listed := terminal.planList(t, ctx)
		if len(listed) != 1 || listed[0].Id != sidecar.PlanIdChatGpt || listed[0].State != sidecar.ConnectionStateActive ||
			listed[0].Exit != sidecar.ModelEgressDevice || !strings.Contains(listed[0].Account, plans.companies.name) {
			t.Fatalf("ur plan ls after signing in: %s", userPlanText(listed))
		}
		awaitUserPlan(t, ctx, sidecar.PlanIdChatGpt, sidecar.ConnectionStateActive, laptop)
		login := userPlanLogin(t, ctx, laptop, sidecar.PlanIdChatGpt)
		qualification.at(t, ctx, plans, 0, laptop)

		// Cleo is in the same network and holds none of it.
		colleagueTerminal := colleague.terminal(t, ctx, executable)
		if views := colleagueTerminal.planList(t, ctx); len(views) != 0 {
			t.Fatalf("Cleo's plans: %s", userPlanText(views))
		}
		if models := colleagueTerminal.planRun(t, ctx, "models"); strings.Contains(models, "judge") {
			t.Fatalf("Cleo is offered Dana's models:\n%s", models)
		}
		plans.requireNoLogin(t, ctx, colleague, login)
		// Nor do her own phone, her enclave and ur.io, which starts no sign-in to ChatGPT either.
		plans.requireNoLogin(t, ctx, phone, login)
		plans.requireNoLogin(t, ctx, room, login)
		if onPage, _ := page.list(t, ctx); len(onPage) != 0 {
			t.Fatalf("ur.io's plans: %v", onPage)
		}
		requireUserDec10Refused(t, ctx, plans, page)

		// She signs in on each phone too, with the same account, and each device uses the plan's models by its own address.
		phoneApp, lostApp := phone.app(t, ctx), lost.app(t, ctx)
		plans.signInApp(t, ctx, phoneApp, sidecar.PlanIdChatGpt, plans.companies.name)
		plans.signInApp(t, ctx, lostApp, sidecar.PlanIdChatGpt, plans.companies.name)
		awaitUserPlan(t, ctx, sidecar.PlanIdChatGpt, sidecar.ConnectionStateActive, laptop, phone, lost)
		if views := userPlanViews(t, phoneApp); len(views) != 1 || views[0].Account != listed[0].Account {
			t.Fatalf("the phone's plans: %s", userPlanText(views))
		}
		catalog, err := phoneApp.Models().Catalog()
		if err != nil || !strings.Contains(catalog, userPlanChatGptModel) || strings.Contains(catalog, "withdrawn") {
			t.Fatalf("the phone's models: %v\n%s", err, catalog)
		}
		phoneChat := newUserPlanChat(t, ctx, phoneApp, phone, "phone-chat", userPlanChatGptModel)
		lostChat := newUserPlanChat(t, ctx, lostApp, lost, "old-phone-chat", userPlanChatGptModel)
		inApp := func(chat *userPlanChat) func(string) error {
			return func(question string) error { return chat.exchange(ctx, question, userModel7Answer) }
		}
		atLaptop := &userModel7Asker{name: "the laptop", exit: laptop.leaf.device, ask: askUserModel7AtTerminal(ctx, terminal, userPlanChatGptModel)}
		onPhone := &userModel7Asker{name: "the phone", exit: phone.leaf.device, ask: inApp(phoneChat)}
		onLost := &userModel7Asker{name: "the old phone", exit: lost.leaf.device, ask: inApp(lostChat)}
		askUserModel7Together(t, chat, "in the morning", 1, atLaptop, onPhone, onLost)

		// The tokens lapse and all three call at once: each is refused before any of them can renew. Each renews its own login
		// once and asks again with its new token.
		renewed := userPlanRenewals(issuer)
		plans.lapsed(func() {
			if err := chat.RefuseTogether(3); err != nil {
				t.Fatal(err)
			}
			askUserModel7Together(t, chat, "at night", 2, atLaptop, onPhone, onLost)
		})
		if count := userPlanRenewals(issuer) - renewed; count != 3 || len(issuer.Oauth().RepeatedPresentations()) != 0 {
			t.Fatalf("%d renewals served the three devices, with %d tokens spent twice", count, len(issuer.Oauth().RepeatedPresentations()))
		}
		if grants := issuer.Oauth().Grants(); len(grants) != 3 {
			t.Fatalf("the company made %d logins for three sign-ins", len(grants))
		}
		qualification.at(t, ctx, plans, 1, phone)

		// The limit comes in the middle of a run on the phone. Nothing is called or charged until Dana answers.
		if err := os.WriteFile(filepath.Join(phoneChat.workspace(t), "cellar.txt"), []byte(userModel7Note), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := chat.Script(
			computetest.FakePlanTurn{Model: "judge", ToolCalls: []computetest.FakePlanToolCall{{Id: "call_cellar", Name: "read", Arguments: `{"path":"cellar.txt"}`}},
				Usage: computetest.FakeInferenceUsage{InputTokens: 100, OutputTokens: 10}},
			computetest.FakePlanTurn{Model: "judge", Status: 429},
		); err != nil {
			t.Fatal(err)
		}
		closing.plant(userModelAsked, task)
		closing.plant(userModelTold, userModel7LocalAnswer)
		question := phoneChat.limit(t, ctx, task)
		if !slices.Equal(question.Options, []string{sidecar.PlanLimitWait, sidecar.PlanLimitRetry, sidecar.PlanLimitLocal, sidecar.PlanLimitPaid}) {
			t.Fatalf("the limit offers %v", question.Options)
		}
		atLimit := len(userPlanCalls(t, chat))
		if chat.Remaining() != 0 || len(local.Calls()) != 0 {
			t.Fatalf("the run went on past the limit: %d turns left, %d local calls", chat.Remaining(), len(local.Calls()))
		}
		if limited := userPlanViews(t, phoneApp); len(limited) != 1 || limited[0].State != sidecar.ConnectionStateLimited || limited[0].Limit == nil {
			t.Fatalf("the phone's plans at the limit: %+v", limited)
		}
		if others := terminal.planList(t, ctx); len(others) != 1 || others[0].State != sidecar.ConnectionStateActive {
			t.Fatalf("ur plan ls while the phone is at the limit: %+v", others)
		}
		phoneChat.choose(t, question, sidecar.PlanLimitLocal)
		if err := phoneChat.settled(ctx, userModel7LocalAnswer); err != nil {
			t.Fatal(err)
		}
		calls := local.Calls()
		if len(calls) != 1 || calls[0].Err != nil || len(userPlanCalls(t, chat)) != atLimit {
			t.Fatalf("Dana's local model took %d calls and the company %d more", len(calls), len(userPlanCalls(t, chat))-atLimit)
		}
		// OpenAI names no end of its limit (DESIGN-COMPUTE 30.9), so the phone leaves the login alone until Dana has it try again
		if err := phoneApp.Plans().TryAgain(sidecar.PlanIdChatGpt); err != nil {
			t.Fatalf("have the phone try the plan again: %v", err)
		}
		awaitUserPlan(t, ctx, sidecar.PlanIdChatGpt, sidecar.ConnectionStateActive, phone)

		// She reports the old phone lost. No other device can end the login there, so she removes that sign-in of URnetwork in
		// her account at the company, and the laptop and the phone go on with theirs.
		if _, err := team.RevokeDevice(ctx, laptop.T3Device, lost.T3Device, bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_LOST); err != nil {
			t.Fatal(err)
		}
		for index, grant := range issuer.Oauth().Grants() {
			if grant.Ended {
				t.Fatalf("the company ended login %d when a device was reported lost: %+v", index, grant)
			}
		}
		if err := issuer.Oauth().EndGrant(issuer.Oauth().Grants()[2].RefreshToken); err != nil {
			t.Fatal(err)
		}
		// The company named no reset, so none of the phone's calls leaves for its plan until Dana tries it again
		// (DESIGN-COMPUTE 30.9). The laptop has a login of its own, which no limit holds.
		atLimit = len(userPlanCalls(t, chat))
		var limited *sidecar.InferError
		if _, err := phone.ask(ctx, userPlanChatGptModel, "Is my plan back?"); !errors.As(err, &limited) || limited.Code != sidecar.InferErrorPlanLimit || len(userPlanCalls(t, chat)) != atLimit {
			t.Fatalf("the phone's plan at its limit: %v, after %d more calls to the company", err, len(userPlanCalls(t, chat))-atLimit)
		}
		if err := phoneApp.Plans().TryAgain(sidecar.PlanIdChatGpt); err != nil {
			t.Fatalf("Try again on the phone: %v", err)
		}
		if tried := userPlanViews(t, phoneApp); len(tried) != 1 || tried[0].State != sidecar.ConnectionStateActive {
			t.Fatalf("the phone's plans after Try again: %+v", tried)
		}
		askUserModel7Together(t, chat, "after the old phone went", 1, atLaptop, &userModel7Asker{name: "the phone", exit: phone.leaf.device, ask: askUserModel7On(ctx, phone, userPlanChatGptModel)})
		answered := len(userPlanCalls(t, chat))
		if _, err := lost.ask(ctx, userPlanChatGptModel, "Is the old login still here?"); err == nil {
			t.Fatal("the lost phone still uses the plan")
		}
		for _, call := range userPlanCalls(t, chat)[answered:] {
			// it may ask, and is refused: nothing else it had works either
			if _, _, honored := issuer.Oauth().CheckAccessToken(strings.TrimPrefix(call.Header.Get("Authorization"), "Bearer ")); honored {
				t.Fatal("the lost phone's token still counts at the company")
			}
		}
		if grants := issuer.Oauth().Grants(); len(grants) != 3 || grants[0].Ended || grants[1].Ended || !grants[2].Ended {
			t.Fatalf("the company's logins after the old phone went: %+v", grants)
		}
		qualification.at(t, ctx, plans, 2, laptop)

		// The spend screen counts calls and tokens with no amount, and no balance moved.
		requireUserPlanSpend(t, ctx, terminal, dana.vault, laptop, phone)
		unmoved, err := world.client(laptop.T3Device).Balance(ctx)
		if err != nil || unmoved.BalanceNanoUsd != funded.BalanceNanoUsd || unmoved.HeldNanoUsd != funded.HeldNanoUsd || unmoved.Version != funded.Version {
			t.Fatalf("the plan moved the compute balance from %+v to %+v: %v", funded, unmoved, err)
		}
		if world.authorizeCount.Load() != 0 || len(world.provider.Calls()) != 0 {
			t.Fatalf("a plan's call reached the broker: %d admissions, %d paid calls", world.authorizeCount.Load(), len(world.provider.Calls()))
		}
		if len(issuer.Oauth().RepeatedPresentations()) != 0 {
			t.Fatal("a renewal token was spent twice")
		}
		plans.checkUnnamed(t)
		plans.checkTokens(t, userPlanRecord(t, ctx, laptop, dana.vault), map[string][]byte{"what ur.io was told": page.told.Bytes()})
		plans.finishClose(ctx, t, map[[2]string][]string{{laptop.Name, userModelTerminalView}: {userPlanChatGptAsks, plans.companies.name}, {phone.Name, userModelChatView}: {userModel7Answer, userModel7LocalAnswer}, {lost.Name, userModelChatView}: {userModel7Answer},
			{colleague.Name, userModelTerminalView}: {"$ ur plan ls --json"}})
		qualification.complete()
	}, closing.join)
}

// The answer to the laptop's renewal never arrives: nothing presents the spent token again and the laptop asks Dana to sign
// in, which she does in its app, while her phone goes on with its own login. Then the signed policy turns the plan off, and
// neither device calls the company until it is on again.
func TestE2eUserModel7LostRenewal(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := readUserPlanQualification(t, "MODEL-7", 1, "default")
	closing := newUserModelClose(t, "MODEL-7", userModelPlanPays, userModelPlanRead)
	executable := buildUserGatewayUr(t)
	runUserReviewCompute(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		plans := newUserPlanWorld(t, ctx, world)
		plans.closing = closing
		dana := plans.enrollAlone(t, ctx, "dana-renewal", 2, nil)
		laptop, phone := dana.devices[0], dana.devices[1]
		chat, issuer := plans.companies.chat, plans.companies.browser
		terminal, app := laptop.terminal(t, ctx, executable), phone.app(t, ctx)
		connectUserPlanChatGpt(t, ctx, plans, terminal, plans.companies.name, "connect")
		plans.signInEach(t, ctx, sidecar.PlanIdChatGpt, laptop, phone)

		const ended = "your chatgpt login ended: sign in again"
		plans.lapsed(func() {
			stop := issuer.Oauth().StopAfterApplying(&computetest.FakeOauthStopMatch{GrantType: "refresh_token"})
			defer stop.Release()
			failed := make(chan error, 1)
			go func() {
				_, err := laptop.ask(ctx, userPlanChatGptModel, "Is anyone there?")
				failed <- err
			}()
			select {
			case <-stop.Reached():
			case err := <-failed:
				t.Fatalf("the laptop ended with no renewal: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			stop.Drop()
			if err := <-failed; err == nil || !strings.Contains(err.Error(), ended) {
				t.Fatalf("the laptop after its renewal's answer was lost: %v", err)
			}
			awaitUserPlan(t, ctx, sidecar.PlanIdChatGpt, sidecar.ConnectionStateRejected, laptop)
			awaitUserPlan(t, ctx, sidecar.PlanIdChatGpt, sidecar.ConnectionStateActive, phone)
			renewals, called := userPlanRenewals(issuer), len(userPlanCalls(t, chat))
			if _, err := laptop.ask(ctx, userPlanChatGptModel, "And now?"); err == nil {
				t.Fatal("the laptop used a login that ended")
			}
			if renewals != 1 || userPlanRenewals(issuer) != renewals || len(userPlanCalls(t, chat)) != called || len(issuer.Oauth().RepeatedPresentations()) != 0 {
				t.Fatalf("the laptop presented the spent token again: %d renewals, %d calls", userPlanRenewals(issuer), len(userPlanCalls(t, chat))-called)
			}
		})

		// Dana signs in again on her laptop, in its app. Both devices go on.
		plans.signInApp(t, ctx, laptop.app(t, ctx), sidecar.PlanIdChatGpt, plans.companies.name)
		awaitUserPlan(t, ctx, sidecar.PlanIdChatGpt, sidecar.ConnectionStateActive, laptop, phone)
		answerAll := func(when string) {
			t.Helper()
			for _, device := range dana.devices {
				if err := chat.Script(computetest.FakePlanTurn{Model: "judge", TextDeltas: []string{"Still here."},
					Usage: computetest.FakeInferenceUsage{InputTokens: 9, OutputTokens: 3}}); err != nil {
					t.Fatal(err)
				}
				if answer, err := device.ask(ctx, userPlanChatGptModel, "Is anyone there?"); err != nil || answer != "Still here." {
					t.Fatalf("%s %s: %q, %v", device.Name, when, answer, err)
				}
			}
		}
		answerAll("after the new sign-in")
		qualification.at(t, ctx, plans, 0, laptop)

		// The policy turns the plan off. Its models leave the list and nothing reaches the company.
		requests := len(chat.Requests()) + len(issuer.Requests())
		turn := func(on bool) {
			t.Helper()
			plans.publishPlans(t, ctx, func(line map[string]any) {
				if line["id"] == sidecar.PlanIdChatGpt {
					line["on"] = on
				}
			})
		}
		turn(false)
		for _, device := range dana.devices {
			if _, err := device.ask(ctx, userPlanChatGptModel, "Does the plan still work?"); err == nil {
				t.Fatalf("%s used a plan the policy turned off", device.Name)
			}
		}
		if models := terminal.planRun(t, ctx, "models"); strings.Contains(models, userPlanChatGptModel) {
			t.Fatalf("a plan the policy turned off is offered:\n%s", models)
		}
		if now := len(chat.Requests()) + len(issuer.Requests()); now != requests {
			t.Fatalf("%d requests reached a company the policy turned off", now-requests)
		}
		turn(true)
		answerAll("after the policy turned the plan on")
		if world.authorizeCount.Load() != 0 || len(world.provider.Calls()) != 0 {
			t.Fatal("a plan's call reached the broker")
		}
		runUserPlanAgent(t, ctx, app, phone, chat, userPlanChatGptModel)
		plans.checkTokens(t, userPlanRecord(t, ctx, phone, dana.vault))
		plans.finishClose(ctx, t, map[[2]string][]string{{laptop.Name, userModelTerminalView}: {userPlanChatGptAsks}, {phone.Name, userModelChatView}: {"For the record."}})
		qualification.complete()
	}, closing.join)
}

// Dana leaves by her own act on her laptop, and the company ends the login that was made there. The one on her phone stands
// until she ends it there. Ana removes Cleo, whose devices use their logins no more, and the company hears nothing.
func TestE2eUserModel7Leave(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := readUserPlanQualification(t, "MODEL-7", 1, "default")
	closing := newUserModelClose(t, "MODEL-7", userModelPlanPays, "no model answers in the case, so nobody's record gains a run")
	executable := buildUserGatewayUr(t)
	runUserReviewCompute(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		plans := newUserPlanWorld(t, ctx, world)
		plans.closing = closing
		team := plans.newTeam(t, ctx, "leaving-team")
		dana := plans.enroll(t, ctx, team, "dana-leaves", 2, nil)
		cleo := plans.enroll(t, ctx, team, "cleo-leaves", 2, nil)
		issuer, chat := plans.companies.browser, plans.companies.chat
		const other = "cleo-person"
		if err := issuer.AddPerson(other); err != nil {
			t.Fatal(err)
		}
		for _, one := range []struct {
			person  *userPlanPerson
			account string
		}{{dana, plans.companies.name}, {cleo, other}} {
			connectUserPlanChatGpt(t, ctx, plans, one.person.devices[0].terminal(t, ctx, executable), one.account, "connect")
			plans.signInApp(t, ctx, one.person.devices[1].app(t, ctx), sidecar.PlanIdChatGpt, one.account)
			awaitUserPlan(t, ctx, sidecar.PlanIdChatGpt, sidecar.ConnectionStateActive, one.person.devices...)
		}
		// Dana's laptop and phone, then Cleo's
		grants := issuer.Oauth().Grants()
		if len(grants) != 4 || slices.ContainsFunc(grants, func(grant *computetest.FakeOauthGrant) bool { return grant.Ended }) {
			t.Fatalf("the company's logins: %+v", grants)
		}
		qualification.at(t, ctx, plans, 0, cleo.devices[0])

		// Dana ends her laptop's logins herself before she leaves. The terminal names what goes and what stays, and nothing ends
		// before her yes.
		quiet := len(issuer.Requests()) + len(chat.Requests())
		leaving := plans.heard(dana.devices[0].Name, newUserModelPolicyCli(t, ctx, executable, dana.devices[0].Sidecar(),
			slices.Concat(userPlanMethods(ctx), sidecar.DaemonConnectionMethods())...))
		transcript, err := leaving.planConverse(t, ctx, []userPlanStep{
			{prompt: "End all of these on all your devices, as you leave this network?", answer: "y", act: func(shown string) {
				if !strings.Contains(shown, "chatgpt") {
					t.Errorf("the terminal asked before it named the login:\n%s", shown)
				}
				if now := len(issuer.Requests()) + len(chat.Requests()); now != quiet || issuer.Oauth().Grants()[0].Ended {
					t.Errorf("%d requests reached the company before Dana said yes", now-quiet)
				}
			}},
		}, "disconnect", "--all")
		if err != nil || !strings.Contains(transcript, "Disconnected chatgpt.") ||
			!strings.Contains(transcript, "You are still a member of this network until an Admin removes you.") {
			t.Fatalf("ur disconnect --all: %v\n%s", err, transcript)
		}
		grants = issuer.Oauth().Grants()
		if !grants[0].Ended || grants[0].EndReason != computetest.FakeOauthGrantRevoked || grants[1].Ended || grants[2].Ended || grants[3].Ended {
			t.Fatalf("the company's logins after Dana left on her laptop: %+v", grants)
		}
		if _, err := dana.devices[0].ask(ctx, userPlanChatGptModel, "Is my laptop still signed in?"); err == nil {
			t.Fatal("Dana's laptop used a login she ended")
		}
		phoneApp := dana.devices[1].app(t, ctx)
		if views := userPlanViews(t, phoneApp); len(views) != 1 || views[0].State != sidecar.ConnectionStateActive {
			t.Fatalf("Dana's phone after she left on her laptop: %s", userPlanText(views))
		}
		if err := phoneApp.Plans().Disconnect(sidecar.PlanIdChatGpt); err != nil {
			t.Fatalf("end the phone's login: %v", err)
		}
		if grants = issuer.Oauth().Grants(); !grants[1].Ended || grants[1].EndReason != computetest.FakeOauthGrantRevoked || grants[2].Ended || grants[3].Ended {
			t.Fatalf("the company's logins after Dana's phone too: %+v", grants)
		}
		if views := userPlanViews(t, phoneApp); len(views) != 0 {
			t.Fatalf("Dana's phone without the login: %s", userPlanText(views))
		}

		const asked, refused = "Can I still use it here?", "a question a removed device asks"
		closing.settings.Privacy.UnshownKindReasons[refused] = "the call is refused before any screen draws it"
		closing.plant(refused, asked)
		// Cleo's removal is Ana's act. It ends no login at the company, and Cleo's devices use none from then on.
		// The team's directory ends her clients before Ana's device signs, so each may be refused before there is a signature
		// that says why (DESIGN 5.6, D-CORE-29).
		if err := closing.Surprises().Expect("Cleo's devices are refused before her removal is signed", sidecartest.CaseSurpriseAlarm,
			"^"+string(sidecar.SidecarEventRefused)+"$", 0, len(cleo.devices)); err != nil {
			t.Fatal(err)
		}
		requests := len(issuer.Requests()) + len(chat.Requests())
		if _, err := team.RemoveMember(ctx, team.Owner, team.Owner.Devices()[0], cleo.member); err != nil {
			t.Fatal(err)
		}
		hearUserPlanRemoval(t, ctx, cleo.devices...)
		for _, device := range cleo.devices {
			awaitUserPlanGone(t, ctx, device)
			if _, err := device.ask(ctx, userPlanChatGptModel, asked); err == nil {
				t.Fatalf("%s still uses the login through the team", device.Name)
			}
		}
		grants = issuer.Oauth().Grants()
		if grants[2].Ended || grants[3].Ended || len(issuer.Requests())+len(chat.Requests()) != requests {
			t.Fatalf("Cleo's removal told the company something: %+v, %d requests", grants[2:], len(issuer.Requests())+len(chat.Requests())-requests)
		}
		plans.checkUnnamed(t)
		plans.checkTokens(t)
		plans.finishClose(ctx, t, map[[2]string][]string{{dana.devices[0].Name, userModelTerminalView}: {userPlanChatGptAsks, "Disconnected chatgpt."}, {cleo.devices[0].Name, userModelTerminalView}: {userPlanChatGptAsks}})
		qualification.complete()
	}, closing.join)
}

// Signs in at the terminal: the disclosure read whole before anything leaves, then the company's page answered in the
// person's own browser. verb "another" asks for another account than the one that stands, which the terminal names with the
// new one before it takes its place.
func connectUserPlanChatGpt(t testing.TB, ctx context.Context, plans *userPlanWorld, terminal *userGatewayCli, person, verb string) {
	t.Helper()
	args, after := []string{"plan", "connect", "chatgpt"}, []userPlanStep{}
	if verb == "another" {
		args = append(args, "--another")
		after = append(after, userPlanStep{prompt: "on this device? [y/N] ", answer: "y", act: func(shown string) {
			if _, question, found := strings.Cut(shown, "Replace "); !found || !strings.Contains(question, person) {
				t.Errorf("the question does not name the new account:\n%s", shown)
			}
		}})
	}
	asked := len(plans.companies.browser.Requests()) + len(plans.companies.chat.Requests())
	quiet := func(when string) {
		if now := len(plans.companies.browser.Requests()) + len(plans.companies.chat.Requests()); now != asked {
			t.Errorf("%d requests reached the company %s", now-asked, when)
		}
	}
	transcript, err := terminal.planConverse(t, ctx, append([]userPlanStep{
		{prompt: fmt.Sprintf("type %q to acknowledge it", sidecar.HarnessDisclosureAcknowledgment), answer: sidecar.HarnessDisclosureAcknowledgment, act: func(shown string) {
			if !strings.Contains(shown, "ChatGPT receives the synthetic task, answer and evidence.") {
				t.Errorf("the terminal asked before it showed what the company receives:\n%s", shown)
			}
			quiet("before Dana read what it receives")
		}},
		{prompt: userPlanChatGptAsks, answer: "y", act: func(string) { quiet("before Dana said yes") }},
		{prompt: "Open this page in your browser.", act: func(shown string) {
			if err := plans.approveBrowser(ctx, userPlanShown(t, userPlanPagePattern, shown), person); err != nil {
				t.Errorf("answer the company's page: %v", err)
			}
		}},
	}, after...), args...)
	if err != nil || !strings.Contains(transcript, "Connected chatgpt.") {
		t.Fatalf("ur %v: %v\n%s", args, err, transcript)
	}
}

// How many times a renewal token was presented to the company.
func userPlanRenewals(issuer *computetest.FakePlanIssuer) int {
	count := 0
	for _, presented := range issuer.Oauth().Presentations() {
		if presented.Endpoint == computetest.FakeOauthEndpointToken && presented.Kind == computetest.FakeOauthRefreshToken {
			count++
		}
	}
	return count
}

// The id of the login of planId that device keeps in its own sealed state.
func userPlanLogin(t testing.TB, ctx context.Context, device *userPlanDevice, planId string) sidecar.Id {
	t.Helper()
	store, err := device.Sidecar().PlanStore()
	if err != nil {
		t.Fatal(err)
	}
	entry, err := store.Get(ctx, planId)
	if err != nil {
		t.Fatal(err)
	}
	return entry.RepoId
}

// No repository of the network has the login: device gets no byte of one by that id.
func requireUserPlanUnread(t testing.TB, ctx context.Context, device *userPlanDevice, login sidecar.Id) {
	t.Helper()
	if worldEvsAccess(device.T3Device, login).Rights.Has(sidecar.AclEvsRead) {
		t.Fatalf("%s may read the login", device.Name)
	}
	var body bytes.Buffer
	if _, err := device.Sidecar().EvsClient().Repo(login).ReadHead(ctx, &sidecar.EvsReadArgs{Path: "connection.json", Fresh: true, MaxByteCount: 1024 * 1024}, &body); err == nil || body.Len() != 0 {
		t.Fatalf("%s read %d bytes of the login: %v", device.Name, body.Len(), err)
	}
}

// Every call after the first skip ones left by one of exits, and each of exits carried at least one.
func requireUserPlanSources(t testing.TB, api *computetest.FakePlanApi, skip int, exits ...*userPlanExit) {
	t.Helper()
	carried := map[string]int{}
	for _, call := range userPlanCalls(t, api)[skip:] {
		index := slices.IndexFunc(exits, func(exit *userPlanExit) bool { return exit.source == call.Peer.Addr() })
		if index < 0 {
			t.Fatalf("a call reached the company from %s", call.Peer.Addr())
		}
		carried[exits[index].name]++
	}
	if len(carried) != len(exits) {
		t.Fatalf("the calls left by %v, not by each of %d exits", carried, len(exits))
	}
}

// ur compute spend on device shows the plan's calls and tokens of all the person's devices, as the record holds them, and no
// amount for them.
func requireUserPlanSpend(t testing.TB, ctx context.Context, terminal *userGatewayCli, vault sidecar.Id, device *userPlanDevice, others ...*userPlanDevice) {
	t.Helper()
	for _, other := range others {
		other.modelCalls(t, ctx, vault)
	}
	calls := device.modelCalls(t, ctx, vault)
	record, err := device.Sidecar().Record()
	if err != nil {
		t.Fatal(err)
	}
	writers := map[string]bool{}
	entries, _ := record.Reader().EntriesOfKinds(vault, 0, sidecar.RecordKindModelCall)
	for _, entry := range entries {
		writers[string(entry.Header.Header.GetWriterSidecarId())] = true
	}
	for _, one := range append(others, device) {
		if !writers[string(one.Sidecar().Identity().SidecarId.Bytes())] {
			t.Fatalf("%s reads no model call of %s. %s", device.Name, one.Name, device.recorded(vault, append(others, device)...))
		}
	}
	// a row for each model of the plan, in the order of their names
	want := []*sidecar.PlanUsage{}
	for _, call := range calls {
		if call.Route != sidecar.RecordModelCallRoutePlan {
			continue
		}
		if call.ReportedMicroUsd != 0 || call.Provider != sidecar.PlanIdChatGpt || call.Exit != string(sidecar.ModelEgressDevice) {
			t.Fatalf("a plan's recorded call: %+v", call)
		}
		index, listed := slices.BinarySearchFunc(want, call.Model, func(usage *sidecar.PlanUsage, model string) int { return strings.Compare(usage.Model, model) })
		if !listed {
			want = slices.Insert(want, index, &sidecar.PlanUsage{Plan: sidecar.PlanIdChatGpt, Model: call.Model,
				DayCount: protocol.DefaultComputeSpendSettings().DayCount})
		}
		want[index].AllTime.Calls++
		want[index].AllTime.Tokens += call.InputTokens + call.OutputTokens
		want[index].Recent = want[index].AllTime
	}
	told := []string{}
	for _, usage := range want {
		told = append(told, fmt.Sprintf("%+v", *usage))
		if usage.AllTime.Tokens == 0 {
			t.Fatalf("the record holds %+v of the plan", *usage)
		}
	}
	if len(want) == 0 {
		t.Fatal("the record holds no call of the plan")
	}
	view := &sidecar.ComputeSpendView{}
	raw := terminal.planRun(t, ctx, "compute", "spend", "--json")
	if err := json.Unmarshal([]byte(raw), view); err != nil {
		t.Fatalf("ur compute spend: %v\n%s", err, raw)
	}
	if !slices.EqualFunc(view.Plans, want, func(shown, want *sidecar.PlanUsage) bool { return shown != nil && *shown == *want }) ||
		view.AllTotal.AmountNanoUsd != 0 || view.AllTotal.Count != 0 || view.HeldNanoUsd != 0 {
		t.Fatalf("the spend view, want %v of the plan and no charge:\n%s", told, raw)
	}
	screen := terminal.planRun(t, ctx, "compute", "spend")
	_, personal, found := strings.Cut(screen, "Personal plans, included in your subscription\n")
	if !found {
		t.Fatalf("the spend screen:\n%s", screen)
	}
	for _, usage := range want {
		var line string
		line, personal, _ = strings.Cut(personal, "\n")
		if strings.Contains(line, "$") || !strings.Contains(line, usage.Model) || !strings.Contains(line, fmt.Sprintf("%d calls, %d tokens", usage.AllTime.Calls, usage.AllTime.Tokens)) {
			t.Fatalf("the spend screen says %q of %+v:\n%s", line, *usage, screen)
		}
	}
}

// Runs one agent on the device's app, whose run the person's record keeps; a call with no run leaves none.
func runUserPlanAgent(t testing.TB, ctx context.Context, app *sdk.Sidecar, device *userPlanDevice, api *computetest.FakePlanApi, model string) {
	t.Helper()
	const answer = "For the record."
	if err := api.Script(computetest.FakePlanTurn{Model: "judge", TextDeltas: []string{answer},
		Usage: computetest.FakeInferenceUsage{InputTokens: 9, OutputTokens: 3}}); err != nil {
		t.Fatal(err)
	}
	if err := newUserPlanChat(t, ctx, app, device, "record-chat", model).exchange(ctx, "Say something for the record.", answer); err != nil {
		t.Fatal(err)
	}
}

// How a scan names the person's record: its entries of one kind, whose number follows.
const userPlanRecordSource = "the record's entries of kind "

// What the person's record holds, one body for each kind of entry, as device reads it.
func userPlanRecord(t testing.TB, ctx context.Context, device *userPlanDevice, vault sidecar.Id) map[string][]byte {
	t.Helper()
	device.modelCalls(t, ctx, vault)
	record, err := device.Sidecar().Record()
	if err != nil {
		t.Fatal(err)
	}
	bodies := map[string][]byte{}
	for _, entry := range record.Reader().Entries(vault) {
		name := fmt.Sprintf("%s%d", userPlanRecordSource, entry.Kind())
		bodies[name] = append(append(bodies[name], entry.Body...), '\n')
	}
	if len(bodies) == 0 {
		t.Fatal("the person's record is empty")
	}
	return bodies
}

// A person's chat with one agent in the app on one device.
type userPlanChat struct {
	name   string
	parent string
	view   *sdk.SidecarHarness
	id     string
	events <-chan string
	// The case's close, which is told what was said here. Nil for a case that makes none, or that tells its close itself.
	closing *userModelClose
}

// Opens the chat on a private workspace.
func newUserPlanChat(t testing.TB, ctx context.Context, app *sdk.Sidecar, device *userPlanDevice, name, model string) *userPlanChat {
	t.Helper()
	harness, err := device.Sidecar().Harness()
	if err != nil {
		t.Fatal(err)
	}
	parent := t.TempDir()
	harness.SetHost(userBotFileWorkspace(parent))
	parent = userWorkspaceParent(t, device.Sidecar())
	view, err := app.NewHarness("{}")
	if err != nil {
		t.Fatal(err)
	}
	events, stop := watchUserBotFileEvents(ctx, view)
	t.Cleanup(stop)
	id, err := view.NewAgent(fmt.Sprintf(`{"name":%q,"model":%q,"tools":["read"]}`, name, model))
	if err != nil {
		t.Fatal(err)
	}
	if closing := device.world.closing; closing != nil {
		closing.hearChat(t, device.Name, view)
	}
	return &userPlanChat{name: name, parent: parent, view: view, id: id, events: events, closing: device.world.closing}
}

// The agent's own directory.
func (self *userPlanChat) workspace(t testing.TB) string {
	t.Helper()
	return checkUserBotFileWorkspace(t, self.parent, true)
}

// Sends text and waits for the run to end with answer.
func (self *userPlanChat) exchange(ctx context.Context, text, answer string) error {
	if err := self.view.Prompt(self.id, text); err != nil {
		return fmt.Errorf("%s: %w", self.name, err)
	}
	if self.closing != nil {
		self.closing.plant(userModelAsked, text)
		self.closing.plant(userModelTold, answer)
	}
	return self.settled(ctx, answer)
}

// Waits for the run to end well, having shown answer and asked nothing.
func (self *userPlanChat) settled(ctx context.Context, answer string) error {
	shown := ""
	for {
		event, err := self.next(ctx)
		if err != nil {
			return err
		}
		switch event.Type {
		case sidecar.HarnessEventMessageEnd:
			if message := event.Message(); message != nil && message.Role() == sidecar.HarnessPiRoleAssistant && message.Text() != "" {
				shown = message.Text()
			}
		case sidecar.HarnessEventUiRequest, sidecar.HarnessEventApprovalPending:
			return fmt.Errorf("%s asked something with %s: %s", self.name, event.Type, userPlanQuestion(event))
		case sidecar.HarnessEventAgentSettled:
			reason, message := "", ""
			event.Decode("stopReason", &reason)
			event.Decode("errorMessage", &message)
			if reason != sidecar.HarnessStopEnded || shown != answer {
				return fmt.Errorf("%s ended %q (%s) with %q, want %q", self.name, reason, message, shown, answer)
			}
			return self.idle(ctx)
		}
	}
}

// Waits until the app shows the agent at rest. It takes no new prompt before that, though it has said that it settled.
func (self *userPlanChat) idle(ctx context.Context) error {
	poll := time.NewTicker(20 * time.Millisecond)
	defer poll.Stop()
	for {
		raw, err := self.view.Agents()
		if err != nil {
			return fmt.Errorf("%s: %w", self.name, err)
		}
		agents := []struct {
			Agent   string `json:"agent"`
			Running bool   `json:"running"`
		}{}
		if err := json.Unmarshal([]byte(raw), &agents); err != nil {
			return fmt.Errorf("%s: the app's agents: %w: %s", self.name, err, raw)
		}
		for _, agent := range agents {
			if agent.Agent == self.id && !agent.Running {
				return nil
			}
		}
		select {
		case <-poll.C:
		case <-ctx.Done():
			return fmt.Errorf("%s is not at rest: %w: %s", self.name, ctx.Err(), raw)
		}
	}
}

// Sends text and waits for the plan's limit, first as an event and then as a question to the person.
func (self *userPlanChat) limit(t testing.TB, ctx context.Context, text string) *sidecar.HarnessUiRequest {
	t.Helper()
	if err := self.view.Prompt(self.id, text); err != nil {
		t.Fatal(err)
	}
	told := false
	for {
		event, err := self.next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		switch event.Type {
		case sidecar.HarnessEventPlanLimit:
			told = true
		case sidecar.HarnessEventAgentSettled:
			t.Fatalf("%s ended at the limit without asking", self.name)
		case sidecar.HarnessEventUiRequest:
			request := event.UiRequest()
			if !told || request == nil || request.Method != sidecar.HarnessUiSelect {
				t.Fatalf("%s asked %+v, told of the limit: %t", self.name, request, told)
			}
			return request
		}
	}
}

// Answers a question with one of its options.
func (self *userPlanChat) choose(t testing.TB, question *sidecar.HarnessUiRequest, option string) {
	t.Helper()
	answer, err := json.Marshal(map[string]string{"value": option})
	if err != nil {
		t.Fatal(err)
	}
	if err := self.view.RespondUi(question.Id, string(answer)); err != nil {
		t.Fatal(err)
	}
}

// What the app would show for an event that asks something.
func userPlanQuestion(event *sidecar.HarnessEvent) string {
	request := event.UiRequest()
	if request == nil {
		return "no question"
	}
	return fmt.Sprintf("%s %q %q %q %s %d", request.Method, request.Title, request.Message, request.Options, request.DisclosureId, request.DisclosureVersion)
}

// The next event the app shows in this chat. A view tells of every agent on its device.
func (self *userPlanChat) next(ctx context.Context) (*sidecar.HarnessEvent, error) {
	for {
		select {
		case line := <-self.events:
			event := &sidecar.HarnessEvent{}
			if err := json.Unmarshal([]byte(line), event); err != nil {
				return nil, fmt.Errorf("%s: %w", self.name, err)
			}
			if event.Agent == "" || event.Agent == self.id {
				return event, nil
			}
		case <-ctx.Done():
			return nil, fmt.Errorf("%s: %w", self.name, ctx.Err())
		}
	}
}
