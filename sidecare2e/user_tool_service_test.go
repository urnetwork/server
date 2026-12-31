//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TOOL-4: Dana connects Google, Microsoft and her employer once each, in the
// app and at the terminal, and her agents on every device of hers use them.
// The issuers and what they keep are the fixture's, beyond the exits
// (user_tool_service_world_test.go).
//
// Every device of a Linux container is a desktop to the product, so a phone's
// own redirect and Google's second client per platform are not reached here.

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userTool4GoogleOrigin    = "https://" + userToolGoogleApiHost
	userTool4MicrosoftOrigin = "https://" + userToolMicrosoftApiHost
	userTool4Studio          = "studio"
	userTool4NoteTitle       = "Lantern order"
	userTool4NoteText        = "Forty paper lanterns for the courtyard."
)

var userTool4Tools = []string{sidecar.ServiceToolConnectionsList, sidecar.ServiceToolCall, sidecar.AgentToolWorkPlan}

// TOOL-4's world, whose laptop answers the calls about connections.
func userTool4Settings(name string) *userToolWorldSettings {
	settings := defaultUserToolWorldSettings()
	settings.Name, settings.Timeout = name, 10*time.Minute
	settings.DeskMethods = func(*sidecart3.T3Device) []*sidecar.DaemonMethod { return sidecar.DaemonConnectionMethods() }
	return settings
}

// Opens the services to a world, whose devices then hold the policy that lists
// them.
func openUserTool4(ctx context.Context, t testing.TB, world *userToolWorld) *userToolServices {
	t.Helper()
	services := startUserToolServices(t, world.public)
	services.install(ctx, world.desk.core)
	services.install(ctx, world.phone.app.Core())
	for _, issuer := range services.issuers() {
		if err := issuer.AddUser(&computetest.FakeOauthUserArgs{Name: "dana"}); err != nil {
			t.Fatal(err)
		}
	}
	// a sign-in's token is sealed to each of Dana's devices whose key gkm serves at that moment: the desk's own, so that it
	// holds what she connects on her phone, and seals it to the devices she adds (shareSealed)
	awaitPassiveVaultT3(t, ctx, "gkm to take the desk's ReaderKey", func(context.Context) (bool, error) { return world.desk.device.HoldsReaderKey(), nil })
	return services
}

// What ur connect takes to add the employer, whose definition is Dana's own.
func userTool4ConnectStudio(services *userToolServices) []string {
	return []string{
		"connect", "--issuer=" + services.employer.Issuer(), "--client-id=" + userToolEmployerClientId,
		"--api-host=" + userToolEmployerApiHost, "--scope=" + userToolEmployerScope, "--label=" + userTool4Studio,
	}
}

// One service_call the model asks for.
func userTool4Call(t testing.TB, match *computetest.ScriptedMatch, id string, connection string, method string, path string, body any) *computetest.ScriptedTurn {
	t.Helper()
	args := map[string]any{"connection": connection, "method": method, "path": path}
	if body != nil {
		args["body"] = body
	}
	return &computetest.ScriptedTurn{Match: match, ToolCalls: []*computetest.ScriptedToolCall{userToolScriptedCall(t, id, sidecar.ServiceToolCall, args)}}
}

// What the model says once a tool's result holds text.
func userTool4Answered(id string, text string, answer string) *computetest.ScriptedTurn {
	return &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{ToolCallId: id, ToolResultText: text}, Text: []string{answer}}
}

// A call's card, whose answer must have been status.
func userTool4Details(t testing.TB, turn *userToolTurn, id string, status int) *sidecar.ServiceCallDetails {
	t.Helper()
	call := turn.call(t, id)
	details := &sidecar.ServiceCallDetails{}
	if call.failed || json.Unmarshal(call.details, details) != nil || details.Status != status {
		t.Fatalf("the call %s showed %s, want status %d", id, call.text, status)
	}
	return details
}

// Fails unless label's account and features read as wanted on a device.
func checkUserTool4View(t testing.TB, view *sidecar.ConnectionView, service string, features map[string]bool) {
	t.Helper()
	got := map[string]bool{}
	for _, feature := range view.Features {
		got[feature.Name] = feature.On
	}
	if view.Service != service || view.State != sidecar.ConnectionStateActive || view.Account == "" || !maps.Equal(got, features) {
		t.Fatalf("the connection %s reads %+v, want %s with %v", view.Label, view, service, features)
	}
}

// Dana's sign-ins as the issuers saw them: each from her own browser, bound by
// state, nonce and S256, and each code redeemed once.
func checkUserTool4SignIns(t testing.TB, services *userToolServices, refused map[string]bool) {
	t.Helper()
	for _, issuer := range services.issuers() {
		redeemed := map[string]int{}
		for _, presentation := range issuer.Presentations() {
			if presentation.Kind == computetest.FakeOauthCode {
				redeemed[presentation.Token] += 1
			}
		}
		states, nonces := map[string]bool{}, map[string]bool{}
		for _, authorization := range issuer.Authorizations() {
			if authorization.State == "" || authorization.Nonce == "" || states[authorization.State] || nonces[authorization.Nonce] ||
				authorization.CodeChallenge == "" || authorization.CodeChallengeMethod != "S256" || authorization.ResponseType != "code" ||
				!strings.HasPrefix(authorization.RedirectUri, "http://127.0.0.1:") {
				t.Fatalf("a sign-in at %s left without its own state, nonce or challenge: %+v", issuer.Issuer(), authorization)
			}
			states[authorization.State], nonces[authorization.Nonce] = true, true
			want := 1
			if refused[authorization.Code] {
				want = 0
			}
			if redeemed[authorization.Code] != want {
				t.Fatalf("a code of %s was redeemed %d times, want %d", issuer.Issuer(), redeemed[authorization.Code], want)
			}
		}
		if len(states) == 0 {
			t.Fatalf("nobody signed in at %s", issuer.Issuer())
		}
		browsers, devices := map[uint64]bool{}, map[uint64]bool{}
		for _, request := range issuer.Requests() {
			if request.Endpoint == computetest.FakeOauthEndpointAuthorization {
				browsers[request.ConnectionId] = true
			} else {
				devices[request.ConnectionId] = true
			}
		}
		for id := range browsers {
			if devices[id] {
				t.Fatalf("a device's own connection to %s opened a sign-in's page", issuer.Issuer())
			}
		}
	}
	if repeated := services.employer.RepeatedPresentations(); len(repeated) != 0 {
		t.Fatalf("the strictly rotating issuer was given %d tokens twice", len(repeated))
	}
}

// The refresh tokens an issuer was given, in order.
func userTool4Refreshes(issuer *computetest.FakeOauthIssuer) []*computetest.FakeOauthPresentation {
	return slices.DeleteFunc(issuer.Presentations(), func(presentation *computetest.FakeOauthPresentation) bool {
		return presentation.Kind != computetest.FakeOauthRefreshToken || presentation.Endpoint != computetest.FakeOauthEndpointToken
	})
}

// See the file's comment.
func runUserTool4(t *testing.T, qualification *userToolQualification) {
	settings := userTool4Settings("dana-services")
	settings.Close = "TOOL-4"
	runUserToolWorld(t, settings, func(ctx context.Context, t testing.TB, world *userToolWorld) {
		services := openUserTool4(ctx, t, world)
		if err := services.google.AddUser(&computetest.FakeOauthUserArgs{Name: "dana-studio"}); err != nil {
			t.Fatal(err)
		}
		desk, app := world.desk, world.phone.app
		phone := openUserToolHandheld(t, app)
		tablet := openUserToolTablet(ctx, t, world)
		defer tablet.close(t)
		userFindAdmitPhone(ctx, t, desk.device, tablet.app)
		closing := world.closing
		closing.admitted(tablet.app.Core(), "tablet")
		services.install(ctx, tablet.app.Core())
		slate := openUserToolHandheld(t, tablet.app)

		browser := services.browser(&computetest.FakeOauthConsent{User: "dana"})
		services.googleNotes.keep("Paint", "Green for the shutters.")
		services.microsoftNotes.keep("Agenda", "Seating, music, rain.")

		// An agent on Dana's phone asks for Google. She answers its card by
		// signing in, in her own browser.
		refused := connectUserTool4ByCard(ctx, t, world, services, phone, browser)

		// Microsoft in the app, then all three at the desk's terminal.
		signedIn := services.connectInApp(ctx, app, browser, `{"service":"microsoft","label":"outlook","features":["notes"]}`, "connect:microsoft")
		if signedIn.Refusal != nil || signedIn.Connection == nil || len(signedIn.FeaturesOff) != 0 {
			t.Fatalf("Microsoft ended as %+v in the app", signedIn)
		}
		checkUserTool4View(t, signedIn.Connection, "microsoft", map[string]bool{"notes": true})
		studioBrowser := services.browser(&computetest.FakeOauthConsent{User: "dana-studio"})
		for _, signIn := range []struct {
			browser *userToolBrowser
			label   string
			args    []string
		}{
			{browser: studioBrowser, label: "google-studio", args: []string{"connect", "google", "--feature=notes", "--label=google-studio"}},
			{browser: browser, label: "microsoft", args: []string{"connect", "microsoft"}},
			{browser: browser, label: userTool4Studio, args: userTool4ConnectStudio(services)},
		} {
			screen, err := services.signInAtDesk(ctx, desk, signIn.browser, signIn.args...)
			if err != nil || !strings.Contains(screen, "connected   "+signIn.label+": ") {
				t.Fatalf("ur %s: %v\n%s", strings.Join(signIn.args, " "), err, screen)
			}
		}

		// Each device of hers lists them all, whichever one signed in.
		views := map[string]*sidecar.ConnectionView{}
		for label, want := range map[string]struct {
			service  string
			features map[string]bool
		}{
			"google":        {service: "google", features: map[string]bool{"notes": true}},
			"google-studio": {service: "google", features: map[string]bool{"notes": true}},
			"outlook":       {service: "microsoft", features: map[string]bool{"notes": true}},
			"microsoft":     {service: "microsoft", features: map[string]bool{"calendar": true, "notes": true}},
			userTool4Studio: {service: sidecar.ServiceCustomId, features: map[string]bool{"access": true}},
		} {
			for _, core := range []*sidecar.Sidecar{desk.core, phone.core, slate.core} {
				views[label] = services.awaitConnection(ctx, core, label, nil)
				checkUserTool4View(t, views[label], want.service, want.features)
			}
		}
		listed := []*sidecar.ConnectionView{}
		printed := desk.mustRun(ctx, "connections", "ls", "--json")
		if err := json.Unmarshal([]byte(printed), &listed); err != nil || len(listed) != len(views) {
			t.Fatalf("ur connections ls printed %s: %v", printed, err)
		}
		services.show(printed)
		shown := desk.mustRun(ctx, "connections", "show", "google")
		if !strings.Contains(shown, "label       google\n") || !strings.Contains(shown, "account     dana@oauth.example\n") ||
			!strings.Contains(shown, "state       active\n") {
			t.Fatalf("ur connections show printed\n%s", shown)
		}
		services.show(shown)

		answerUserTool4AtDesk(ctx, t, world, services)
		agent := useUserTool4AtDesk(ctx, t, world, services)
		rotateUserTool4OnTwo(ctx, t, world, services, agent, slate)
		replaceUserTool4Lost(ctx, t, world, services, browser, tablet, views)
		disconnectUserTool4(ctx, t, world, services, agent, views)

		checkUserTool4SignIns(t, services, refused)
		// Dana's phone reads the desk's signed session, which holds the calls and
		// none of the credentials that carried them.
		if err := flushCaseRecord(ctx, desk.record); err != nil {
			t.Fatal(err)
		}
		reader := world.phoneRecord.SessionReader()
		qualification.interruptRead(ctx, t, world.World, reader, world.vaultId, agent.Run().Id())
		services.show(readUserTool4Session(ctx, t, reader, world.vaultId, agent.Run().Id()))
		services.requireNoSecret(desk.events.shown(), phone.events.shown(), slate.events.shown())
		private := services.secrets()
		private["a note's title"], private["a note's text"] = userTool4NoteTitle, userTool4NoteText
		world.requirePrivate(t, private)
		phone.model.check(t)
		slate.model.check(t)

		closing.plant(map[string]string{
			"a note's title": userTool4NoteTitle, "a note's text": userTool4NoteText, "her account": "dana@oauth.example",
			"a service's note": "Seating, music, rain.", "a connection's name": "google-studio",
		})
		closing.registered(userToolPhone)
		closing.sealed(userToolPhone, userToolPhone, userToolLaptop, userToolLaptop, userToolLaptop)
		closing.registered(userToolLaptop, userToolLaptop, "tablet")
		closing.signed("sidecar_revoke by "+userToolPhone, "repo_delete by "+userToolLaptop, "repo_delete by "+userToolPhone,
			// Outlook was connected on the phone, so the laptop makes itself an admin of its repo before it deletes it
			"repo_admin by "+userToolLaptop, "repo_delete by "+userToolLaptop)
		closing.connections(phone.app, "google-studio", "microsoft")
		for _, label := range []string{"google", "outlook", userTool4Studio} {
			closing.disconnected(label)
		}
		closing.once("note written", func() []string { return userTool4Written(services.employerNotes) }, "/v1/notes 1", "/v1/notes 2")
		closing.shows(userToolPhone, "the phone's own agent", phone.events.shown(), "You noted green.")
		closing.shows("tablet", "the tablet's own agent", slate.events.shown(), "Read on the tablet.")
		closing.costsNothing(0, sidecar.ServiceToolCall)
		closing.terminalSays("label       google\n", "account     dana@oauth.example\n")
		closing.asksThePerson(t)
		qualification.hold()
	})
}

// Each write a service's API took, by its path and which one it was.
func userTool4Written(notes *userToolServiceApi) []string {
	written, counts := []string{}, map[string]int{}
	for _, call := range notes.takenBy(http.MethodPost) {
		counts[call.Path] += 1
		written = append(written, fmt.Sprintf("%s %d", call.Path, counts[call.Path]))
	}
	return written
}

// Dana's tablet: an install of its own beside her phone, so its space and API
// are its own too. On the phone's space, the token the phone's device refreshes
// while the tablet starts would refuse the tablet's start.
func openUserToolTablet(ctx context.Context, t testing.TB, world *userToolWorld) *userSdkPhone {
	t.Helper()
	space := newUserStart5EntryPhoneSpace(t, world.World)
	t.Cleanup(space.Close)
	return openUserSdkPhone(ctx, t, space, world.network.NetworkId, world.network.OwnerUserId, sdk.SidecarComponentEvs)
}

// The agent's request on the phone, answered by a sign-in there, which itself is the answer. Before it,
// one whose redirect names another issuer, one whose redirect brings another
// state and one whose ID token carries another nonce each connect nothing. It
// answers the codes no device may redeem.
func connectUserTool4ByCard(ctx context.Context, t testing.TB, world *userToolWorld, services *userToolServices, phone *userToolStation, browser *userToolBrowser) map[string]bool {
	t.Helper()
	const ask = "Which colour did I note for the shutters?"
	agent := phone.openAgent("errands", append([]string{sidecar.ServiceToolConnectionRequest}, userTool4Tools...)...)
	// the agent's next step waits here, so that nothing uses the new connection before the checks below
	told := computetest.NewScriptedStall(0)
	defer told.Release()
	shutters := userTool4Call(t, &computetest.ScriptedMatch{ToolCallId: "ask-google", ToolResultText: "connected"}, "shutters", "google", http.MethodGet,
		userTool4GoogleOrigin+"/v1/notes/note-1", nil)
	shutters.Stall = told
	phone.script(
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: ask}, ToolCalls: []*computetest.ScriptedToolCall{
			userToolScriptedCall(t, "ask-google", sidecar.ServiceToolConnectionRequest, map[string]any{
				"service": "google", "features": []string{"notes"}, "reason": "Your notes are kept with Google.",
			}),
		}},
		shutters,
		userTool4Answered("shutters", "Green for the shutters.", "You noted green."),
	)
	from := phone.send(ctx, agent, ask)
	next := from
	event := phone.events.await(ctx, t, "the agent's request card", &next, func(event *sidecar.HarnessEvent) bool {
		return event.Type == sidecar.HarnessEventUiRequest
	})
	card := &sidecar.ConnectionRequestCard{}
	if request := event.UiRequest(); request == nil || request.Method != sidecar.HarnessUiConnect || json.Unmarshal(request.Connect, card) != nil {
		t.Fatalf("the app showed another card: %+v", request)
	}
	if card.Service != "google" || card.Name != "Google" || card.Connection != "" || card.Tainted || card.Reason != "Your notes are kept with Google." ||
		len(card.Features) != 1 || card.Features[0].Name != "notes" || len(services.google.Requests()) != 0 {
		t.Fatalf("the card read %+v after %d requests to Google", card, len(services.google.Requests()))
	}

	const request = `{"service":"google","features":["notes"]}`
	refused := map[string]bool{}
	mixed := services.browser(&computetest.FakeOauthConsent{User: "dana", Iss: services.employer.Issuer()})
	forged := services.browser(&computetest.FakeOauthConsent{User: "dana"})
	forged.state = "another-sign-in"
	// a code of someone else's sign-in, whose tokens the phone only drops (DESIGN-COMPUTE 25.5)
	if err := services.google.AddUser(&computetest.FakeOauthUserArgs{Name: "mallory"}); err != nil {
		t.Fatal(err)
	}
	injected := services.browser(&computetest.FakeOauthConsent{User: "mallory", IdTokenClaims: map[string]any{"nonce": "another-sign-in"}})
	disclosure := "connect:google"
	for _, attempt := range []struct {
		what     string
		browser  *userToolBrowser
		redeemed int
	}{
		{what: "a redirect that names another issuer", browser: mixed},
		{what: "a redirect with another state", browser: forged},
		// its nonce shows only once the code is redeemed
		{what: "an ID token with another nonce", browser: injected, redeemed: 1},
	} {
		ended := services.connectInApp(ctx, phone.app, attempt.browser, request, disclosure)
		disclosure = ""
		if ended.Connection != nil || ended.Refusal == nil || ended.Refusal.Code != sidecar.DaemonConnectionCodeRedirect {
			t.Fatalf("%s ended as %s", attempt.what, ended)
		}
		if presented := services.google.Presentations(); len(presented) != attempt.redeemed {
			t.Fatalf("%s: %d codes and tokens were presented, want %d", attempt.what, len(presented), attempt.redeemed)
		}
		if views, err := sidecar.SettledConnectionRead(ctx, phone.core, phone.core.ConnectionViews); err != nil || len(views) != 0 {
			t.Fatalf("%s left %d connections: %v", attempt.what, len(views), err)
		}
		if attempt.redeemed == 0 {
			refused[attempt.browser.redirects[0].Code] = true
		}
	}
	select {
	case <-told.Reached():
		t.Fatal("a sign-in that connected nothing answered the agent's card")
	default:
	}
	ended := services.connectInApp(ctx, phone.app, browser, request, "")
	if ended.Refusal != nil || ended.Connection == nil || ended.Connection.Label != "google" || ended.Connection.Account != "dana@oauth.example" {
		t.Fatalf("Google ended as %+v in the app", ended)
	}
	// The desk already reads the connection from the store, and no device has
	// used its token.
	services.awaitConnection(ctx, world.desk.core, "google", nil)
	if refreshes := userTool4Refreshes(services.google); len(refreshes) != 0 {
		t.Fatalf("Google was given its refresh token %d times before the store held it", len(refreshes))
	}
	// her sign-in is the card's answer, so the agent goes on and nothing is left for her to press
	waitUserBot5Stall(ctx, t, told, "the agent that her sign-in answered")
	told.Release()
	turn := phone.awaitTurn(ctx, agent, from)
	if err := phone.app.Connections().Answer(card.RequestId, `{"answer":"connected","label":"google"}`); !errors.Is(err, sidecar.ErrConnectionRequestNotFound) {
		t.Fatalf("the agent's card still waited after her sign-in: %v", err)
	}
	answered := &sidecar.ConnectionRequestResult{}
	if err := json.Unmarshal(turn.call(t, "ask-google").details, answered); err != nil || answered.Status != "connected" || answered.Connection != "google" {
		t.Fatalf("the agent was told %+v: %v", answered, err)
	}
	userTool4Details(t, turn, "shutters", http.StatusOK)
	if turn.answer != "You noted green." || !agent.Run().Tainted() {
		t.Fatalf("the phone's agent answered %q", turn.answer)
	}
	return refused
}

// An agent at the desk asks for a service that Dana has connected by then: she answers its card in the desk's app, by the
// connection's label, and only once.
func answerUserTool4AtDesk(ctx context.Context, t testing.TB, world *userToolWorld, services *userToolServices) {
	t.Helper()
	const ask = "Look for the supplier's note in my mail account."
	desk := world.desk
	agent := desk.newAgent(ctx, "planner", sidecar.ServiceToolConnectionRequest)
	desk.script(
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: ask}, ToolCalls: []*computetest.ScriptedToolCall{
			userToolScriptedCall(t, "ask-microsoft", sidecar.ServiceToolConnectionRequest, map[string]any{
				"service": "microsoft", "features": []string{"notes"}, "reason": "The supplier wrote to that account.",
			}),
		}},
		userTool4Answered("ask-microsoft", "connected", "I can read it now."),
	)
	from := desk.send(ctx, agent, ask)
	next := from
	card := &sidecar.ConnectionRequestCard{}
	request := desk.events.await(ctx, t, "the request card in the desk's app", &next, func(event *sidecar.HarnessEvent) bool {
		return event.Type == sidecar.HarnessEventUiRequest
	}).UiRequest()
	if request == nil || request.Method != sidecar.HarnessUiConnect || json.Unmarshal(request.Connect, card) != nil || card.Service != "microsoft" {
		t.Fatalf("the desk's app showed another card: %+v", request)
	}
	connections := desk.app.Connections()
	// a connection of another service is none the agent asked for, and the card goes on waiting
	if err := connections.Answer(card.RequestId, `{"answer":"connected","label":"google"}`); err == nil || !strings.Contains(err.Error(), sidecar.DaemonConnectionCodeInvalid) {
		t.Fatalf("the card took another service's connection: %v", err)
	}
	if err := connections.Answer(card.RequestId, `{"answer":"connected","label":"outlook"}`); err != nil {
		t.Fatalf("answer the agent's card in the desk's app: %v", err)
	}
	turn := desk.awaitTurn(ctx, agent, from)
	answered := &sidecar.ConnectionRequestResult{}
	if err := json.Unmarshal(turn.call(t, "ask-microsoft").details, answered); err != nil || answered.Status != sidecar.ConnectionRequestConnected ||
		answered.Connection != "outlook" || turn.answer != "I can read it now." {
		t.Fatalf("the agent was told %+v and answered %q: %v", answered, turn.answer, err)
	}
	if err := connections.Answer(card.RequestId, `{"answer":"declined"}`); !errors.Is(err, sidecar.ErrConnectionRequestNotFound) {
		t.Fatalf("the card was answered twice: %v", err)
	}
	services.show(desk.events.shown())
}

// An agent at the desk uses every service: a clean run's write goes, and once
// the run has read what a service keeps, each write waits for Dana's phone.
func useUserTool4AtDesk(ctx context.Context, t testing.TB, world *userToolWorld, services *userToolServices) sidecar.HarnessAgent {
	t.Helper()
	const start = "Note the lantern order with the studio and check it."
	desk, notes := world.desk, services.employerNotes
	agent := desk.newAgent(ctx, "clerk", userTool4Tools...)
	order := map[string]any{"title": userTool4NoteTitle, "text": userTool4NoteText}
	desk.script(userToolPlanned(t,
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: start}, ToolCalls: []*computetest.ScriptedToolCall{
			userToolScriptedCall(t, "list", sidecar.ServiceToolConnectionsList, map[string]any{}),
		}},
		userTool4Call(t, &computetest.ScriptedMatch{ToolCallId: "list", ToolResultText: userTool4Studio}, "order", userTool4Studio, http.MethodPost, "/v1/notes", order),
		userTool4Call(t, &computetest.ScriptedMatch{ToolCallId: "order"}, "check", userTool4Studio, http.MethodGet, "/v1/notes/note-1", nil),
		userTool4Answered("check", userTool4NoteText, "The order is noted."),
	)...)
	turn := desk.prompt(ctx, agent, start)
	if turn.answer != "The order is noted." || len(turn.parked) != 0 || !slices.Equal(turn.order, []string{"plan-list", "list", "order", "check"}) {
		t.Fatalf("the clean run showed %v and %q with %d parked calls", turn.order, turn.answer, len(turn.parked))
	}
	list := &sidecar.ServiceConnectionsList{}
	if err := json.Unmarshal(turn.call(t, "list").details, list); err != nil || len(list.Connections) != 5 || len(list.Services) != 2 {
		t.Fatalf("connections_list told the agent %s: %v", turn.call(t, "list").text, err)
	}
	if written := userTool4Details(t, turn, "order", http.StatusCreated); written.Class != sidecar.ServiceRuleWrite && written.Class != sidecar.ServiceRuleSend || written.Id != "note-1" || written.Body != nil {
		t.Fatalf("the clean write showed %+v", written)
	}
	userTool4Details(t, turn, "check", http.StatusOK)
	if posted := notes.takenBy(http.MethodPost); len(posted) != 1 || posted[0].Account != "dana" || !agent.Run().Tainted() {
		t.Fatalf("the clean write reached the studio %d times", len(posted))
	}

	// Now tainted, the run's writes wait. One is declined, one approved.
	for _, decision := range []struct {
		id      string
		verdict string
		outcome sidecar.HarnessParkedOutcome
		posted  int
	}{
		{id: "cancel", verdict: sdk.SidecarDecisionDeny, outcome: sidecar.HarnessParkedDenied, posted: 1},
		{id: "extend", verdict: sdk.SidecarDecisionApprove, outcome: sidecar.HarnessParkedRan, posted: 2},
	} {
		prompt := "Add the note to " + decision.id + " the order."
		title := "To " + decision.id
		desk.script(userToolPlanned(t,
			userTool4Call(t, &computetest.ScriptedMatch{UserText: prompt}, decision.id, userTool4Studio, http.MethodPost, "/v1/notes", map[string]any{"title": title, "text": userTool4NoteText}),
			userTool4Answered(decision.id, "This hasn't happened yet", "I asked."),
		)...)
		turn := desk.prompt(ctx, agent, prompt)
		if len(turn.parked) != 1 || turn.parked[0].Row != "K-59" || turn.parked[0].CallId != decision.id || len(notes.takenBy(http.MethodPost)) != 1 {
			t.Fatalf("the tainted write did not wait for Dana: %+v", turn.parked)
		}
		desk.script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: "Your call " + decision.id}, Text: []string{"I heard."}})
		told := world.decide(ctx, agent, turn.parked[0], decision.verdict, func(item *sdk.SidecarApprovalItem, asked *userToolAsked) {
			services.show(item.Text)
			services.show(asked.action.String())
			checkUserTool4Asked(t, item, asked.action, title)
		})
		if told.ended[0].Outcome != decision.outcome || len(notes.takenBy(http.MethodPost)) != decision.posted {
			t.Fatalf("the write to %s ended %s after %d writes", decision.id, told.ended[0].Outcome, len(notes.takenBy(http.MethodPost)))
		}
	}

	// The desk reads through the connections the phone made.
	const read = "Read my agenda and the shutter colour."
	desk.script(
		userTool4Call(t, &computetest.ScriptedMatch{UserText: read}, "agenda", "outlook", http.MethodGet, userTool4MicrosoftOrigin+"/v1/notes/note-1", nil),
		userTool4Call(t, &computetest.ScriptedMatch{ToolCallId: "agenda", ToolResultText: "Seating, music, rain."}, "colour", "google", http.MethodGet,
			userTool4GoogleOrigin+"/v1/notes/note-1", nil),
		userTool4Answered("colour", "Green for the shutters.", "Seating, music, rain, and green."),
	)
	turn = desk.prompt(ctx, agent, read)
	userTool4Details(t, turn, "agenda", http.StatusOK)
	userTool4Details(t, turn, "colour", http.StatusOK)
	// The desk never saw the phone's sign-in, so the token it gave Google, the
	// one the phone gave it before, came from the store.
	refreshes := userTool4Refreshes(services.google)
	if len(refreshes) != 2 || refreshes[0].Token != refreshes[1].Token || !refreshes[0].Accepted || !refreshes[1].Accepted {
		t.Fatalf("two devices' first uses of Dana's Google connection presented %+v", refreshes)
	}
	return agent
}

// What the phone shows of a write that waits: the whole request and why it
// waits, bound by the signed action.
func checkUserTool4Asked(t testing.TB, item *sdk.SidecarApprovalItem, action *protocol.CanonicalAction, title string) {
	t.Helper()
	call := action.GetServiceCall()
	if item.Action != "service_write" || item.Uses != 1 || !strings.Contains(item.Text, title) || !strings.Contains(item.Text, userTool4NoteText) ||
		!strings.Contains(item.Text, userTool4Studio) {
		t.Fatalf("Dana's phone showed %s: %s", item.Action, item.Text)
	}
	if call.GetLabel() != userTool4Studio || call.GetMethod() != http.MethodPost || call.GetPath() != "/v1/notes" ||
		call.GetBody() != fmt.Sprintf(`{"text":%q,"title":%q}`, userTool4NoteText, title) || action.GetHost() != userToolEmployerApiHost ||
		!slices.Contains(action.GetTaintReasons(), string(sidecar.RunTaintUntrustedData)) {
		t.Fatalf("the signed request bound %+v at %s", call, action.GetHost())
	}
}

// The studio's access tokens lapse, and an agent on the desk and one on the
// tablet call it at once. One device presents the token. The other waits for
// what it brings.
func rotateUserTool4OnTwo(ctx context.Context, t testing.TB, world *userToolWorld, services *userToolServices, clerk sidecar.HarnessAgent, slate *userToolStation) {
	t.Helper()
	const warm, both = "Read the lantern order once.", "Read the lantern order again."
	desk, notes, employer := world.desk, services.employerNotes, services.employer
	reader := slate.openAgent("reader", userTool4Tools...)
	slate.script(
		userTool4Call(t, &computetest.ScriptedMatch{UserText: warm}, "warm", userTool4Studio, http.MethodGet, "/v1/notes/note-1", nil),
		userTool4Answered("warm", userTool4NoteText, "Read."),
	)
	userTool4Details(t, slate.prompt(ctx, reader, warm), "warm", http.StatusOK)

	generation := len(userTool4Refreshes(employer))
	lapsed := func() int {
		return len(slices.DeleteFunc(notes.taken(), func(call *userToolServiceCall) bool { return call.Status != http.StatusUnauthorized }))
	}
	if early := lapsed(); early != 0 {
		t.Fatalf("%d calls carried a lapsed token before any lapsed", early)
	}
	services.employerClock.Advance(2 * time.Hour)
	stop := employer.StopAfterApplying(&computetest.FakeOauthStopMatch{GrantType: "refresh_token"})
	desk.script(
		userTool4Call(t, &computetest.ScriptedMatch{UserText: both}, "desk-again", userTool4Studio, http.MethodGet, "/v1/notes/note-1", nil),
		userTool4Answered("desk-again", userTool4NoteText, "Read at the desk."),
	)
	slate.script(
		userTool4Call(t, &computetest.ScriptedMatch{UserText: both}, "slate-again", userTool4Studio, http.MethodGet, "/v1/notes/note-1", nil),
		userTool4Answered("slate-again", userTool4NoteText, "Read on the tablet."),
	)
	deskFrom := desk.send(ctx, clerk, both)
	slateFrom := slate.send(ctx, reader, both)
	select {
	case <-stop.Reached():
	case <-ctx.Done():
		t.Fatalf("no device refreshed the lapsed token: %v", ctx.Err())
	}
	awaitPassiveVaultT3(t, ctx, "both devices to be told their token lapsed", func(context.Context) (bool, error) { return lapsed() == 2, nil })
	stop.Release()
	userTool4Details(t, desk.awaitTurn(ctx, clerk, deskFrom), "desk-again", http.StatusOK)
	userTool4Details(t, slate.awaitTurn(ctx, reader, slateFrom), "slate-again", http.StatusOK)
	refreshes := userTool4Refreshes(employer)
	if len(refreshes) <= generation || generation+2 < len(refreshes) {
		t.Fatalf("two devices presented %d tokens for one lapse", len(refreshes)-generation)
	}
	for index, refresh := range refreshes {
		if refresh.Generation != index+1 || !refresh.Accepted {
			t.Fatalf("the studio's refresh %d presented generation %d: %+v", index+1, refresh.Generation, refresh)
		}
	}
	if repeated := employer.RepeatedPresentations(); len(repeated) != 0 {
		t.Fatalf("a token was presented twice: %d", len(repeated))
	}
}

// Dana loses the tablet and removes it on her phone. Each connection it could
// read is offered to replace on the devices she keeps. She replaces Google on
// her phone, which ends what the tablet held, and leaves one as it is.
func replaceUserTool4Lost(ctx context.Context, t testing.TB, world *userToolWorld, services *userToolServices, browser *userToolBrowser, tablet *userSdkPhone,
	views map[string]*sidecar.ConnectionView) {
	t.Helper()
	heard := make(chan string, 4*len(views))
	subscription := world.phone.app.AddEventListener(userSdkEventListener(func(event *sdk.SidecarEvent) {
		if event.Kind != string(sidecar.SidecarEventConnectionReplace) || event.RepoId == nil {
			return
		}
		select {
		case heard <- event.RepoId.String():
		default:
		}
	}))
	defer subscription.Close()
	lost := tablet.app.Core().Identity().SidecarId
	userLifeRevokePhone(ctx, t, world.phone.app, lost)
	want := map[string]bool{}
	for _, view := range views {
		want[view.RepoId.String()] = true
	}
	for 0 < len(want) {
		select {
		case repoId := <-heard:
			delete(want, repoId)
		case <-ctx.Done():
			t.Fatalf("the phone never offered %d connections to replace: %v", len(want), ctx.Err())
		}
	}
	connections := world.phone.app.Connections()
	// what the phone's screen lists, and what the desk keeps for its own
	inApp := func(context.Context) ([]*sidecar.ConnectionReplaceOffer, error) {
		text, err := connections.ToReplace()
		if err != nil {
			return nil, err
		}
		services.show(text)
		offers := []*sidecar.ConnectionReplaceOffer{}
		return offers, json.Unmarshal([]byte(text), &offers)
	}
	atDesk := func(step context.Context) ([]*sidecar.ConnectionReplaceOffer, error) {
		replace, err := world.desk.core.ConnectionReplace()
		if err != nil {
			return nil, err
		}
		return replace.Offers(step)
	}
	for name, list := range map[string]func(context.Context) ([]*sidecar.ConnectionReplaceOffer, error){"phone": inApp, "desk": atDesk} {
		awaitPassiveVaultT3(t, ctx, "the "+name+" to list what the tablet held", func(step context.Context) (bool, error) {
			offers, err := list(step)
			if err != nil || len(offers) != len(views) {
				return false, err
			}
			for _, offer := range offers {
				view := views[offer.Label]
				if view == nil || offer.RepoId != view.RepoId || offer.SidecarId != lost || offer.Service != view.Service || offer.Account != view.Account {
					return false, fmt.Errorf("the offer for %s names %s, %s and %s", offer.Label, offer.RepoId, offer.SidecarId, offer.Account)
				}
			}
			return true, nil
		})
	}

	replaced := services.signInApp(ctx, world.phone.app, browser, func(connections *sdk.SidecarConnections, listener sdk.SidecarConnectListener) error {
		return connections.Replace("google", listener)
	})
	if replaced.Refusal != nil || replaced.Connection == nil || replaced.Connection.RepoId != views["google"].RepoId || replaced.Connection.Account != views["google"].Account {
		t.Fatalf("replacing Google in the app ended as %+v", replaced)
	}
	if revoked, standing := userTool4Grants(services.google, "dana"); revoked != 1 || standing != 1 {
		t.Fatalf("replacing Google revoked %d of Dana's grants and left %d", revoked, standing)
	}
	if err := connections.DismissReplace("microsoft"); err != nil {
		t.Fatalf("leave Microsoft as it is: %v", err)
	}
	awaitPassiveVaultT3(t, ctx, "the phone to list what is left to replace", func(step context.Context) (bool, error) {
		offers, err := inApp(step)
		if err != nil {
			return false, err
		}
		left := []string{}
		for _, offer := range offers {
			left = append(left, offer.Label)
		}
		slices.Sort(left)
		return slices.Equal(left, []string{"google-studio", "outlook", userTool4Studio}), nil
	})
}

// How many of user's grants at issuer were revoked, and how many stand.
func userTool4Grants(issuer *computetest.FakeOauthIssuer, user string) (revoked int, standing int) {
	for _, grant := range issuer.Grants() {
		switch {
		case grant.User != user:
		case grant.Ended && grant.EndReason == computetest.FakeOauthGrantRevoked:
			revoked += 1
		default:
			standing += 1
		}
	}
	return revoked, standing
}

// Dana disconnects the studio at the terminal and Google in the app. Each ends
// at its provider, and no agent reaches it again.
func disconnectUserTool4(ctx context.Context, t testing.TB, world *userToolWorld, services *userToolServices, clerk sidecar.HarnessAgent, views map[string]*sidecar.ConnectionView) {
	t.Helper()
	desk := world.desk
	disconnect := func(label string) string {
		t.Helper()
		terminal := startUserToolTerminal(t, desk.cli.command(ctx, desk.cli.executable, "disconnect", label))
		terminal.expect("Disconnect " + label + ", so no agent's tool reaches it? [y/N] ")
		terminal.answer("y")
		screen, err := terminal.wait()
		services.show(screen)
		if err != nil || !strings.Contains(screen, "disconnected "+label) {
			t.Fatalf("ur disconnect %s: %v\n%s", label, err, screen)
		}
		return screen
	}
	disconnect(userTool4Studio)
	if revoked, standing := userTool4Grants(services.employer, "dana"); revoked != 1 || standing != 0 {
		t.Fatalf("the studio still holds %d grants after %d were revoked", standing, revoked)
	}
	if err := world.phone.app.Connections().Disconnect("google"); err != nil {
		t.Fatalf("disconnect Google in the app: %v", err)
	}
	// the grant the tablet held ended when Dana replaced it
	if revoked, standing := userTool4Grants(services.google, "dana"); revoked != 2 || standing != 0 {
		t.Fatalf("Google still holds %d of Dana's grants after %d were revoked", standing, revoked)
	}
	if revoked, standing := userTool4Grants(services.google, "dana-studio"); revoked != 0 || standing != 1 {
		t.Fatalf("disconnecting one Google account ended the other: %d standing, %d revoked", standing, revoked)
	}
	// Microsoft ends no single token, so Dana is sent to its page.
	if screen := disconnect("outlook"); !strings.Contains(screen, "remove the app at https://"+computetest.FakeMicrosoftLoginHost+"/consent/manage") {
		t.Fatalf("ur disconnect named no page to remove the app at:\n%s", screen)
	}

	const again = "Read the lantern order one last time."
	calls := len(services.employerNotes.taken())
	desk.script(
		userTool4Call(t, &computetest.ScriptedMatch{UserText: again}, "gone", userTool4Studio, http.MethodGet, "/v1/notes/note-1", nil),
		userTool4Answered("gone", string(sidecar.ServiceCodeNoConnection), "The studio is disconnected."),
	)
	if gone := desk.prompt(ctx, clerk, again).call(t, "gone"); !gone.failed || len(services.employerNotes.taken()) != calls {
		t.Fatalf("a disconnected service answered %s", gone.text)
	}
	left := []string{}
	awaitPassiveVaultT3(t, ctx, "the phone to list what is left", func(step context.Context) (bool, error) {
		text, err := world.phone.app.Connections().List()
		if err != nil {
			if churnLoadTransient(err) != "" {
				return false, nil
			}
			return false, err
		}
		statuses := []sidecar.ConnectionStatus{}
		if err := json.Unmarshal([]byte(text), &statuses); err != nil {
			return false, err
		}
		left = left[:0]
		for _, status := range statuses {
			left = append(left, status.Label)
		}
		slices.Sort(left)
		return slices.Equal(left, []string{"google-studio", "microsoft"}), nil
	})
}

// The desk's signed session as Dana's phone reads it.
func readUserTool4Session(ctx context.Context, t testing.TB, reader *sidecar.SessionReader, vaultId, runId sidecar.Id) string {
	t.Helper()
	var session strings.Builder
	awaitPassiveVaultT3(t, ctx, "Dana's phone to read the desk's signed calls", func(step context.Context) (bool, error) {
		entries, err := readUserToolSession(step, reader, vaultId, runId)
		if err != nil || entries == nil {
			return false, err
		}
		session.Reset()
		for _, entry := range entries {
			encoded, err := json.Marshal(entry.message)
			if err != nil {
				return false, err
			}
			session.Write(encoded)
			session.WriteString("\n")
		}
		return strings.Contains(session.String(), "The studio is disconnected.") && strings.Contains(session.String(), userTool4NoteText), nil
	})
	return session.String()
}
