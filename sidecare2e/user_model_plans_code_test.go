//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MODEL-8: a person's Grok plan, signed in with a code on a machine with no browser. The notice, the disclosure, the
// code and every refusal are what ur and the app show; the company is the fixture's (user_model_plan_fixture_test.go).
package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// What the signed line of these plans has each request to the company say it comes from.
	userPlanGrokReferrer = "urnetwork-test"
	userModel8Tier       = "the company does not let your"
	userModel8Ended      = "your grok login ended: sign in again"
)

// Sam reads the notice and the disclosure at his server, answers the code in a browser elsewhere, signs in on his phone too
// and uses the plan on both. The company then refuses his tier, which asks for no new sign-in, and later ends the server's
// login, which asks once and leaves the phone's. He signs in on ur.io's page, whose login stays there, and again on the
// server. A native device stands in for the page's Worker
// (sidecar.PlanPageHostForTest).
func TestE2eUserModel8(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := readUserPlanQualification(t, "MODEL-8", 3, "default")
	closing := newUserModelClose(t, "MODEL-8", userModelPlanPays, userModelPlanRead)
	executable := buildUserGatewayUr(t)
	runUserReviewCompute(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		plans := newUserPlanWorld(t, ctx, world)
		plans.closing = closing
		sam := plans.enrollAlone(t, ctx, "sam-plan", 3, nil)
		phone, server, browser := sam.devices[0], sam.devices[1], sam.devices[2]
		terminal, app := server.terminal(t, ctx, executable), phone.app(t, ctx)
		page := &userDec10Page{host: browser.Sidecar().PlanPageHostForTest(ctx)}
		defer page.host.Close()
		grok, issuer := plans.companies.grok, plans.companies.code
		approve := func(page, code string) {
			t.Helper()
			if err := plans.answerCode(ctx, page, code, plans.companies.name, "approve"); err != nil {
				t.Fatal(err)
			}
		}

		// Nothing leaves before the notice, the disclosure and Sam's yes (connectUserPlanGrok checks each).
		transcript, err := connectUserPlanGrok(t, ctx, plans, terminal, approve)
		if err != nil || !strings.Contains(transcript, "Connected grok.") {
			t.Fatalf("ur plan connect grok: %v\n%s", err, transcript)
		}
		listed := terminal.planList(t, ctx)
		if len(listed) != 1 || listed[0].Id != sidecar.PlanIdGrok || listed[0].State != sidecar.ConnectionStateActive ||
			listed[0].Exit != sidecar.ModelEgressDevice || !strings.Contains(listed[0].Account, plans.companies.name) {
			t.Fatalf("ur plan ls after signing in: %s", userPlanText(listed))
		}
		awaitUserPlan(t, ctx, sidecar.PlanIdGrok, sidecar.ConnectionStateActive, server)
		plans.requireNoLogin(t, ctx, phone, userPlanLogin(t, ctx, server, sidecar.PlanIdGrok))
		qualification.at(t, ctx, plans, 0, server)

		// Sam signs in on his phone, whose app too shows the notice before anything leaves.
		app.SetConnectHost(&userPlanHost{open: func(page *sidecar.PlanPresentation) (string, error) {
			if page.UserCode == "" {
				return "", errors.New("the app shows no code")
			}
			return "", plans.answerCode(ctx, page.Url, page.UserCode, plans.companies.name, "approve")
		}})
		requireUserPlanSilent(t, plans, "before Sam accepted the notice", func() {
			if app.Plans().GrokNotice() != sidecar.PlanGrokNotice {
				t.Fatalf("the app's notice: %s", app.Plans().GrokNotice())
			}
			if err := app.Plans().Connect(sidecar.PlanIdGrok); err == nil || !strings.Contains(err.Error(), sidecar.PlanGrokNotice) {
				t.Fatalf("a sign-in with the notice unread: %v", err)
			}
		})
		app.Plans().AcceptGrokNotice()
		if err := app.Plans().Connect(sidecar.PlanIdGrok); err != nil {
			t.Fatalf("sign in on the phone: %v", err)
		}
		awaitUserPlan(t, ctx, sidecar.PlanIdGrok, sidecar.ConnectionStateActive, phone, server)

		// The server uses the plan's models, and an agent on the phone reads a file with one.
		answer := func(text string) {
			t.Helper()
			if err := grok.Script(computetest.FakePlanTurn{Model: "judge", TextDeltas: []string{text},
				Usage: computetest.FakeInferenceUsage{InputTokens: 50, OutputTokens: 5}}); err != nil {
				t.Fatal(err)
			}
		}
		infer := func(question string) (string, error) {
			output, err := runUserCliWithoutTty(terminal.command(ctx, terminal.executable, "infer", "--model="+userPlanGrokModel, question))
			terminal.shows([]string{"infer", question}, string(output))
			return strings.TrimSpace(string(output)), err
		}
		answer("The server is well.")
		if output, err := infer("How is the server?"); err != nil || output != "The server is well." {
			t.Fatalf("ur infer on the server: %v\n%s", err, output)
		}
		chat := newUserPlanChat(t, ctx, app, phone, "phone-chat", userPlanGrokModel)
		if err := os.WriteFile(filepath.Join(chat.workspace(t), "cellar.txt"), []byte(userModel7Note), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := grok.Script(computetest.FakePlanTurn{Model: "judge", ToolCalls: []computetest.FakePlanToolCall{{Id: "call_cellar", Name: "read", Arguments: `{"path":"cellar.txt"}`}},
			Usage: computetest.FakeInferenceUsage{InputTokens: 50, OutputTokens: 5}}); err != nil {
			t.Fatal(err)
		}
		answer("Forty-two boxes.")
		if err := chat.exchange(ctx, "How many boxes does the cellar note name?", "Forty-two boxes."); err != nil {
			t.Fatal(err)
		}
		requireUserPlanSources(t, grok, 0, server.leaf.device, phone.leaf.device)

		// The company stops letting the tier in. Each device's renewal says so once, and nothing asks Sam to sign in.
		if err := issuer.SetTierAllowed(plans.companies.name, false); err != nil {
			t.Fatal(err)
		}
		refused := func(when, output string, err error) {
			t.Helper()
			if err == nil || !strings.Contains(output, userModel8Tier) || strings.Contains(output, "sign in again") {
				t.Fatalf("%s: %v\n%s", when, err, output)
			}
		}
		plans.lapsed(func() {
			renewals := userPlanRenewals(issuer)
			output, err := infer("Are you still there?")
			refused("the server once the tier is refused", output, err)
			if count := userPlanRenewals(issuer) - renewals; count != 1 {
				t.Fatalf("the refused tier took %d renewals", count)
			}
			awaitUserPlan(t, ctx, sidecar.PlanIdGrok, sidecar.ConnectionStateOff, server)
			if _, err := phone.ask(ctx, userPlanGrokModel, "Is the phone let in?"); err == nil {
				t.Fatal("the phone's plan was let in")
			}
			if count := userPlanRenewals(issuer) - renewals; count != 2 {
				t.Fatalf("the refused tier took %d renewals on two devices", count)
			}
			awaitUserPlan(t, ctx, sidecar.PlanIdGrok, sidecar.ConnectionStateOff, phone)
			requireUserPlanSilent(t, plans, "with the plan off", func() {
				if _, err := phone.ask(ctx, userPlanGrokModel, "Does the phone still work?"); err == nil {
					t.Fatal("the phone used a plan the company does not let in")
				}
				if output, err := infer("And now?"); err == nil || strings.Contains(output, "sign in again") {
					t.Fatalf("the server with the plan off: %v\n%s", err, output)
				}
			})
		})
		// Signing in anyway is answered the same way, and the login stays as it was.
		output, err := connectUserPlanGrok(t, ctx, plans, terminal, approve)
		refused("a sign-in with the tier refused", output, err)
		if views := terminal.planList(t, ctx); len(views) != 1 || views[0].State != sidecar.ConnectionStateOff {
			t.Fatalf("ur plan ls after the refused sign-in: %s", userPlanText(views))
		}
		qualification.at(t, ctx, plans, 1, server)

		// Sam moves to a tier that is let in and signs in again on both.
		if err := issuer.SetTierAllowed(plans.companies.name, true); err != nil {
			t.Fatal(err)
		}
		plans.signInApp(t, ctx, app, sidecar.PlanIdGrok, plans.companies.name)
		if output, err := connectUserPlanGrok(t, ctx, plans, terminal, approve); err != nil {
			t.Fatalf("sign in again on the server: %v\n%s", err, output)
		}
		awaitUserPlan(t, ctx, sidecar.PlanIdGrok, sidecar.ConnectionStateActive, phone, server)
		answer("Back again.")
		if output, err := infer("Are you back?"); err != nil || output != "Back again." {
			t.Fatalf("the server after the new sign-in: %v\n%s", err, output)
		}

		// The company ends the server's login. The next call there asks Sam to sign in again, and no later one asks or sends
		// anything. The phone's login has nothing to do with it.
		grants := issuer.Oauth().Grants()
		if err := issuer.Oauth().EndGrant(grants[len(grants)-1].RefreshToken); err != nil {
			t.Fatal(err)
		}
		if output, err := infer("Is the login still good?"); err == nil || !strings.Contains(output, userModel8Ended) {
			t.Fatalf("the server once the login ended: %v\n%s", err, output)
		}
		awaitUserPlan(t, ctx, sidecar.PlanIdGrok, sidecar.ConnectionStateRejected, server)
		requireUserPlanSilent(t, plans, "after the login ended", func() {
			if output, err := infer("Once more?"); err == nil || strings.Contains(output, "sign in again") {
				t.Fatalf("the server asked twice: %v\n%s", err, output)
			}
		})
		answer("Still signed in here.")
		if err := chat.exchange(ctx, "And from the phone?", "Still signed in here."); err != nil {
			t.Fatal(err)
		}
		qualification.at(t, ctx, plans, 2, phone)

		// Sam signs in on ur.io, which has no login of his other devices. The page starts nothing before he accepted the notice
		// it shows. The login he makes there serves that page alone, by URnetwork's exits, and the server still waits for his
		// own sign-in there.
		if listedOnPage, _ := page.list(t, ctx); len(listedOnPage) != 0 {
			t.Fatalf("ur.io's plans before he signed in there: %v", listedOnPage)
		}
		requireUserDec10Refused(t, ctx, plans, page)
		signInUserDec10Grok(t, ctx, plans, page)
		awaitUserPlan(t, ctx, sidecar.PlanIdGrok, sidecar.ConnectionStateActive, browser, phone)
		awaitUserPlan(t, ctx, sidecar.PlanIdGrok, sidecar.ConnectionStateRejected, server)
		requireUserDec10Answers(t, ctx, plans, "on ur.io", sidecar.PlanIdGrok, browser)
		if output, err := connectUserPlanGrok(t, ctx, plans, terminal, approve); err != nil {
			t.Fatalf("sign in again on the server: %v\n%s", err, output)
		}
		skip := len(userPlanCalls(t, grok))
		answer("Signed in here too.")
		if output, err := infer("Does the server's own login work?"); err != nil || output != "Signed in here too." {
			t.Fatalf("the server after its own sign-in: %v\n%s", err, output)
		}
		answer("On the phone too.")
		if err := chat.exchange(ctx, "And on the phone?", "On the phone too."); err != nil {
			t.Fatal(err)
		}
		requireUserPlanSources(t, grok, skip, server.leaf.device, phone.leaf.device)
		if views := terminal.planList(t, ctx); len(views) != 1 || views[0].State != sidecar.ConnectionStateActive {
			t.Fatalf("ur plan ls after the server's own sign-in: %s", userPlanText(views))
		}

		if world.authorizeCount.Load() != 0 || len(world.provider.Calls()) != 0 {
			t.Fatal("a plan's call reached the broker")
		}
		if len(issuer.Oauth().RepeatedPresentations()) != 0 {
			t.Fatal("a renewal token was spent twice")
		}
		requireUserPlanReferrer(t, plans)
		plans.checkUnnamed(t)
		plans.checkTokens(t, userPlanRecord(t, ctx, phone, sam.vault), map[string][]byte{
			userPlanContextSource: userPlanContext(t, grok),
			"the terminal":        []byte(transcript),
			"what ur.io was told": page.told.Bytes(),
		})
		plans.finishClose(ctx, t, map[[2]string][]string{{server.Name, userModelTerminalView}: {"Connected grok.", "The server is well.", userModel8Tier}, {phone.Name, userModelChatView}: {"Forty-two boxes.", "On the phone too."}})
		qualification.complete()
	}, closing.join)
}

// A code nobody answers keeps nothing. Two devices that sign in at once end with a login each. Another account takes the
// login's place on one device only after Sam was shown both names, and the other device keeps the first.
func TestE2eUserModel8Accounts(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := readUserPlanQualification(t, "MODEL-8", 1, "default")
	closing := newUserModelClose(t, "MODEL-8", userModelPlanPays, userModelPlanRead)
	executable := buildUserGatewayUr(t)
	runUserReviewCompute(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		plans := newUserPlanWorld(t, ctx, world)
		plans.closing = closing
		sam := plans.enrollAlone(t, ctx, "sam-accounts", 2, nil)
		phone, server := sam.devices[0], sam.devices[1]
		terminal, app := server.terminal(t, ctx, executable), phone.app(t, ctx)
		grok, issuer := plans.companies.grok, plans.companies.code
		const other = "sam-at-work"
		if err := issuer.AddPerson(other); err != nil {
			t.Fatal(err)
		}

		// The code's life passes at the company while Sam is away.
		const away = 16 * time.Minute
		output, err := connectUserPlanGrok(t, ctx, plans, terminal, func(string, string) { world.clock.Advance(away) })
		world.clock.Advance(-away)
		if err == nil || !strings.Contains(output, sidecar.ErrPlanSigninLapsed.Error()) {
			t.Fatalf("a code that lapsed: %v\n%s", err, output)
		}
		if views := terminal.planList(t, ctx); len(views) != 0 || len(issuer.Oauth().Grants()) != 0 {
			t.Fatalf("a code that lapsed left %s and %d logins at the company", userPlanText(views), len(issuer.Oauth().Grants()))
		}

		// Both devices show a code before Sam answers either one.
		type shown struct{ page, code string }
		onPhone := make(chan shown, 1)
		app.SetConnectHost(&userPlanHost{open: func(page *sidecar.PlanPresentation) (string, error) {
			onPhone <- shown{page: page.Url, code: page.UserCode}
			return "", nil
		}})
		app.Plans().AcceptGrokNotice()
		connected := make(chan error, 1)
		output, err = connectUserPlanGrok(t, ctx, plans, terminal, func(page, code string) {
			go func() { connected <- app.Plans().Connect(sidecar.PlanIdGrok) }()
			var second shown
			select {
			case second = <-onPhone:
			case err := <-connected:
				t.Fatalf("the phone's sign-in ended before its code: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if second.code == code {
				t.Fatal("both devices show one code")
			}
			for _, one := range []shown{{page: page, code: code}, second} {
				if err := plans.answerCode(ctx, one.page, one.code, plans.companies.name, "approve"); err != nil {
					t.Fatal(err)
				}
			}
		})
		if err != nil {
			t.Fatalf("the server's sign-in beside the phone's: %v\n%s", err, output)
		}
		select {
		case err = <-connected:
		case <-ctx.Done():
			err = ctx.Err()
		}
		if err != nil {
			t.Fatalf("the phone's sign-in beside the server's: %v", err)
		}
		if grants := issuer.Oauth().Grants(); len(grants) != 2 {
			t.Fatalf("the company holds %d logins", len(grants))
		}
		awaitUserPlan(t, ctx, sidecar.PlanIdGrok, sidecar.ConnectionStateActive, phone, server)
		if login := userPlanLogin(t, ctx, server, sidecar.PlanIdGrok); login == userPlanLogin(t, ctx, phone, sidecar.PlanIdGrok) {
			t.Fatalf("the devices hold one login, %s", login)
		}
		answerBoth := func(when string) {
			t.Helper()
			if views := userPlanViews(t, app); len(views) != 1 {
				t.Fatalf("%s the phone lists %d logins", when, len(views))
			}
			for _, device := range sam.devices {
				if err := grok.Script(computetest.FakePlanTurn{Model: "judge", TextDeltas: []string{"A login each."},
					Usage: computetest.FakeInferenceUsage{InputTokens: 9, OutputTokens: 3}}); err != nil {
					t.Fatal(err)
				}
				if answer, err := device.ask(ctx, userPlanGrokModel, "Who am I?"); err != nil || answer != "A login each." {
					t.Fatalf("%s %s: %q, %v", device.Name, when, answer, err)
				}
			}
		}
		answerBoth("after both sign-ins")
		qualification.at(t, ctx, plans, 0, server)
		plans.lapsed(func() {
			renewals := userPlanRenewals(issuer)
			answerBoth("once the token lapsed")
			if count := userPlanRenewals(issuer) - renewals; count != 2 {
				t.Fatalf("two logins took %d renewals", count)
			}
		})

		// Sam answers a code as his other account, and says no and then yes to replacing the first.
		for _, one := range []struct {
			answer string
			want   string
		}{{"n", plans.companies.name}, {"y", other}} {
			output, err := connectUserPlanGrok(t, ctx, plans, terminal, func(page, code string) {
				if err := plans.answerCode(ctx, page, code, other, "approve"); err != nil {
					t.Fatal(err)
				}
			}, userPlanStep{prompt: "on this device? [y/N] ", answer: one.answer, act: func(shown string) {
				if _, question, found := strings.Cut(shown, "Replace "); !found || !strings.Contains(question, plans.companies.name) || !strings.Contains(question, other) {
					t.Errorf("the question does not name both accounts:\n%s", shown)
				}
			}})
			if (err == nil) != (one.answer == "y") {
				t.Fatalf("answering %s: %v\n%s", one.answer, err, output)
			}
			if views := userPlanViews(t, app); len(views) != 1 || views[0].State != sidecar.ConnectionStateActive || !strings.Contains(views[0].Account, plans.companies.name) {
				t.Fatalf("the phone's own login after answering %s: %s", one.answer, userPlanText(views))
			}
			if views := terminal.planList(t, ctx); len(views) != 1 || !strings.Contains(views[0].Account, one.want) {
				t.Fatalf("ur plan ls after answering %s: %s", one.answer, userPlanText(views))
			}
			answerBoth("after answering " + one.answer)
		}
		calls := userPlanCalls(t, grok)
		grants := issuer.Oauth().Grants()
		newest := grants[len(grants)-1]
		if newest.User != other || newest.Ended {
			t.Fatalf("the company's newest login: %+v", newest)
		}
		// answerBoth asked on the phone first, then on the server
		for index, want := range []string{plans.companies.name, other} {
			person, _, honored := issuer.Oauth().CheckAccessToken(strings.TrimPrefix(calls[len(calls)-2+index].Header.Get("Authorization"), "Bearer "))
			if !honored || person != want {
				t.Fatalf("%s's call after the change went out as %q, want %q", sam.devices[index].Name, person, want)
			}
		}
		if len(issuer.Oauth().RepeatedPresentations()) != 0 {
			t.Fatal("a renewal token was spent twice")
		}
		requireUserPlanReferrer(t, plans)
		runUserPlanAgent(t, ctx, app, phone, grok, userPlanGrokModel)
		plans.checkTokens(t, userPlanRecord(t, ctx, phone, sam.vault))
		plans.finishClose(ctx, t, map[[2]string][]string{{server.Name, userModelTerminalView}: {sidecar.ErrPlanSigninLapsed.Error(), other}, {phone.Name, userModelChatView}: {"For the record."}})
		qualification.complete()
	}, closing.join)
}

// Runs ur plan connect grok: the notice, the disclosure and the question, with nothing sent before the last yes, then
// answered with the page and code the terminal shows. more follows the company's answer.
func connectUserPlanGrok(t testing.TB, ctx context.Context, plans *userPlanWorld, terminal *userGatewayCli, answered func(page, code string), more ...userPlanStep) (string, error) {
	t.Helper()
	asked := userPlanGrokRequests(plans)
	quiet := func(when string) {
		if now := userPlanGrokRequests(plans); now != asked {
			t.Errorf("%d requests reached the company %s", now-asked, when)
		}
	}
	steps := []userPlanStep{
		{prompt: "Continue? [y/N] ", answer: "y", act: func(shown string) {
			if !strings.Contains(shown, sidecar.PlanGrokNotice) {
				t.Errorf("the terminal did not say whose page it is:\n%s", shown)
			}
			quiet("before Sam read the notice")
		}},
		{prompt: fmt.Sprintf("type %q to acknowledge it", sidecar.HarnessDisclosureAcknowledgment), answer: sidecar.HarnessDisclosureAcknowledgment, act: func(shown string) {
			if !strings.Contains(shown, "Grok receives the synthetic task, answer and evidence.") {
				t.Errorf("the terminal asked before it showed what the company receives:\n%s", shown)
			}
			quiet("before Sam read what it receives")
		}},
		{prompt: "Connect your grok plan on this device? [y/N] ", answer: "y", act: func(string) { quiet("before Sam said yes") }},
		{prompt: "Open this page in your browser.", act: func(shown string) {
			answered(userPlanShown(t, userPlanPagePattern, shown), userPlanShown(t, userPlanCodePattern, shown))
		}},
	}
	return terminal.planConverse(t, ctx, append(steps, more...), "plan", "connect", "grok")
}

// How many requests the company has taken, its page and its API together.
func userPlanGrokRequests(plans *userPlanWorld) int {
	return len(plans.companies.code.Requests()) + len(plans.companies.grok.Requests())
}

// Nothing reaches the company while act runs.
func requireUserPlanSilent(t testing.TB, plans *userPlanWorld, when string, act func()) {
	t.Helper()
	before := userPlanGrokRequests(plans)
	act()
	if now := userPlanGrokRequests(plans); now != before {
		t.Fatalf("%d requests reached the company %s", now-before, when)
	}
}

// Every request a device made says it comes from URnetwork. Only the person's own answers on the page do not.
func requireUserPlanReferrer(t testing.TB, plans *userPlanWorld) {
	t.Helper()
	devices, answers := 0, 0
	for _, requests := range [][]computetest.FakePlanRequest{plans.companies.code.Requests(), plans.companies.grok.Requests()} {
		for _, request := range requests {
			form, err := url.ParseQuery(string(request.Body))
			if err == nil && request.Method == http.MethodPost && form.Get("user_code") != "" && form.Get("decision") != "" {
				answers++
				continue
			}
			devices++
			if request.Header.Get("Referer") != userPlanGrokReferrer {
				t.Errorf("%s %s%s says it comes from %q", request.Method, request.Host, request.Path, request.Header.Get("Referer"))
			}
		}
	}
	if devices == 0 || answers == 0 {
		t.Fatalf("the company took %d requests of devices and %d answers of the person", devices, answers)
	}
}

// How a scan names what the plan's models were sent.
const userPlanContextSource = "the agents' context"

// Everything the plan's models were sent: the agents' whole context.
func userPlanContext(t testing.TB, api *computetest.FakePlanApi) []byte {
	t.Helper()
	var context bytes.Buffer
	for _, call := range userPlanCalls(t, api) {
		context.Write(call.Body)
		context.WriteByte('\n')
	}
	if context.Len() == 0 {
		t.Fatal("the plan's models were sent nothing")
	}
	return context.Bytes()
}
