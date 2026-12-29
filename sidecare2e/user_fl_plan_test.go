//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What the security page's row "Your own plans" promises, on two of a person's devices: TEE only blocks the route to the
// companies whose plans they connected. Google's plan opens no session in this build (GooglePlanMachine), so its half
// runs against a real process in sidecar's TestGooglePlanAntigravityUnderAFloor.
package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Dana connects ChatGPT and Grok on her laptop and on her phone and uses both. TEE only, turned on at the laptop's
// terminal, refuses both there and in the app on her phone, naming the rule, and neither company is sent a word of what
// she asked. Off again, both answer.
func TestE2eUserFl10Plans(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := readUserPlanQualification(t, "FL-10", 2, "default")
	closing := newUserModelClose(t, "FL-10", userModelPlanPays, userModelPlanRead)
	executable := buildUserGatewayUr(t)
	runUserReviewCompute(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		plans := newUserPlanWorld(t, ctx, world)
		plans.closing = closing
		dana := plans.enrollAlone(t, ctx, "dana-own-plans", 2, nil)
		laptop, phone := dana.devices[0], dana.devices[1]
		terminal, app := laptop.terminal(t, ctx, executable), phone.app(t, ctx)
		companies := []*userFlPlan{
			{id: sidecar.PlanIdChatGpt, model: userPlanChatGptModel, api: plans.companies.chat},
			{id: sidecar.PlanIdGrok, model: userPlanGrokModel, api: plans.companies.grok},
		}
		connectUserPlanChatGpt(t, ctx, plans, terminal, plans.companies.name, "connect")
		transcript, err := connectUserPlanGrok(t, ctx, plans, terminal, func(page, code string) {
			if err := plans.answerCode(ctx, page, code, plans.companies.name, "approve"); err != nil {
				t.Fatal(err)
			}
		})
		if err != nil {
			t.Fatalf("ur plan connect grok: %v\n%s", err, transcript)
		}
		for _, company := range companies {
			// a login stays on the device it was made on (owner decision 1594), so Dana signs in on her phone too
			plans.signInEach(t, ctx, company.id, laptop, phone)
			company.chat = newUserPlanChat(t, ctx, app, phone, "phone-"+company.id, company.model)
		}
		infer := func(company *userFlPlan, question string) (string, error) {
			output, err := runUserCliWithoutTty(terminal.command(ctx, terminal.executable, "infer", "--model="+company.model, question))
			terminal.shows([]string{"infer", question}, string(output))
			return strings.TrimSpace(string(output)), err
		}
		// each company answers a question from the terminal and one from the app, and is sent both
		answered := func(when string) {
			t.Helper()
			for _, company := range companies {
				typed, told := "The "+when+" question of the terminal to "+company.id+"?", "The "+when+" question of the app to "+company.id+"?"
				company.script(t, "To the terminal.")
				if output, err := infer(company, typed); err != nil || output != "To the terminal." {
					t.Fatalf("%s: ur infer with %s: %v\n%s", when, company.model, err, output)
				}
				company.script(t, "To the app.")
				if err := company.chat.exchange(ctx, told, "To the app."); err != nil {
					t.Fatalf("%s: %v", when, err)
				}
				if !company.saw(typed) || !company.saw(told) {
					t.Fatalf("%s: %s was not sent what Dana asked it", when, company.id)
				}
			}
		}
		answered("first")
		qualification.at(t, ctx, plans, 0, laptop)

		setTeeOnly := func(value string, want bool) {
			t.Helper()
			terminal.confirm(t, ctx, "set the models key?", "models", "set", "--tee-only="+value)
			for _, device := range dana.devices {
				userRecoveryWait(ctx, t, device.Name+" with TEE only "+value, func() (bool, error) {
					read, err := device.Sidecar().ModelsKey(ctx)
					return err == nil && !read.Unreadable && read.Key.TeeOnly == want, err
				})
			}
		}
		setTeeOnly("on", true)
		calls := map[string]int{}
		for _, company := range companies {
			calls[company.id] = len(userPlanCalls(t, company.api))
		}
		asked := []string{}
		for _, company := range companies {
			typed, told, direct := "A private question of the terminal to "+company.id, "A private question of the app to "+company.id, "A private question of the phone to "+company.id
			asked = append(asked, typed, told, direct)
			if output, err := infer(company, typed); err == nil || !strings.Contains(output, string(sidecar.ComputeModelRuleTeeOnly)) {
				t.Errorf("under TEE only ur infer with %s: %v\n%s", company.model, err, output)
			}
			if said := company.chat.refused(t, ctx, told); !strings.Contains(said, string(sidecar.ComputeModelRuleTeeOnly)) {
				t.Errorf("under TEE only the app said of %s: %s", company.model, said)
			}
			closing.plant(userModelAsked, typed, told)
			var refused *sidecar.InferError
			if _, err := phone.ask(ctx, company.model, direct); !errors.As(err, &refused) || refused.Reason != string(sidecar.ComputeModelRuleTeeOnly) {
				t.Errorf("under TEE only the phone's router answers %s with %v", company.model, err)
			}
		}
		qualification.at(t, ctx, plans, 1, phone)
		for _, company := range companies {
			if now := len(userPlanCalls(t, company.api)); now != calls[company.id] {
				t.Errorf("%s was sent %d calls under TEE only", company.id, now-calls[company.id])
			}
		}
		for _, question := range asked {
			for name, requests := range map[string][]computetest.FakePlanRequest{
				"ChatGPT's sign-in": plans.companies.browser.Requests(), "ChatGPT": plans.companies.chat.Requests(),
				"Grok's sign-in": plans.companies.code.Requests(), "Grok": plans.companies.grok.Requests(),
			} {
				if userFlPlanSaw(requests, question) {
					t.Errorf("%s was sent %q under TEE only", name, question)
				}
			}
		}

		// what was asked under the rule stays in the app's chats, so the app goes on in new ones
		setTeeOnly("off", false)
		for _, company := range companies {
			company.chat = newUserPlanChat(t, ctx, app, phone, "phone-again-"+company.id, company.model)
		}
		answered("last")

		if world.authorizeCount.Load() != 0 || len(world.provider.Calls()) != 0 {
			t.Fatal("a plan's call reached the broker")
		}
		plans.checkUnnamed(t)
		plans.checkTokens(t, userPlanRecord(t, ctx, phone, dana.vault), map[string][]byte{
			userPlanContextSource: slices.Concat(userPlanContext(t, plans.companies.chat), userPlanContext(t, plans.companies.grok)),
			"the terminal":        []byte(transcript),
		})
		plans.finishClose(ctx, t, map[[2]string][]string{
			{laptop.Name, userModelTerminalView}: {"Connect your chatgpt plan?", "Connected grok.", "To the terminal."},
			{phone.Name, userModelChatView}:      {"To the app."},
		})
		qualification.complete()
	}, closing.join)
}

// One plan of the person's, the company that answers it, and the app's chat with it.
type userFlPlan struct {
	id    string
	model string
	api   *computetest.FakePlanApi
	chat  *userPlanChat
}

// The company's next answer.
func (self *userFlPlan) script(t testing.TB, text string) {
	t.Helper()
	if err := self.api.Script(computetest.FakePlanTurn{Model: "judge", TextDeltas: []string{text},
		Usage: computetest.FakeInferenceUsage{InputTokens: 50, OutputTokens: 5}}); err != nil {
		t.Fatal(err)
	}
}

// Whether the company's API was sent text.
func (self *userFlPlan) saw(text string) bool { return userFlPlanSaw(self.api.Requests(), text) }

// Whether one of requests holds text.
func userFlPlanSaw(requests []computetest.FakePlanRequest, text string) bool {
	return slices.ContainsFunc(requests, func(request computetest.FakePlanRequest) bool { return bytes.Contains(request.Body, []byte(text)) })
}
