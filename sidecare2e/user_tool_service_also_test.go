//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TOOL-4's Also: a grant for part of what was asked, and a rotation whose answer is lost.

package sidecare2e

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Dana grants Google only part of what the app asked. The rest stays off on
// every device, a call that needs it sends nothing, and adding it later at the
// desk turns it on.
func TestE2eUserTool4PartialGrant(t *testing.T) {
	settings := userTool4Settings("dana-partial")
	settings.Case, settings.Close = "TOOL-4", "TOOL-4"
	runUserToolWorld(t, settings, func(ctx context.Context, t testing.TB, world *userToolWorld) {
		services := openUserTool4(ctx, t, world)
		services.googleNotes.keep("Paint", "Green for the shutters.")
		desk := world.desk
		partial := services.browser(&computetest.FakeOauthConsent{User: "dana", Withheld: []string{userToolGoogleScope}})
		signedIn := services.connectInApp(ctx, world.phone.app, partial, `{"service":"google"}`, "connect:google")
		if signedIn.Refusal != nil || signedIn.Connection == nil || len(signedIn.FeaturesOff) != 1 || signedIn.FeaturesOff[0] != "notes" {
			t.Fatalf("a partial grant ended as %+v", signedIn)
		}
		off := map[string]bool{"calendar": true, "notes": false}
		checkUserTool4View(t, signedIn.Connection, "google", off)
		checkUserTool4View(t, services.awaitConnection(ctx, desk.core, "google", nil), "google", off)

		const colour = "Which colour are the shutters?"
		agent := desk.newAgent(ctx, "painter", userTool4Tools...)
		desk.script(
			userTool4Call(t, &computetest.ScriptedMatch{UserText: colour}, "missing", "google", http.MethodGet, userTool4GoogleOrigin+"/v1/notes/note-1", nil),
			userTool4Answered("missing", string(sidecar.ServiceCodeFeatureMissing), "Google holds no notes for me."),
		)
		missing := desk.prompt(ctx, agent, colour).call(t, "missing")
		if !missing.failed || !strings.Contains(missing.text, "notes") || len(services.googleNotes.taken()) != 0 || len(userTool4Refreshes(services.google)) != 0 {
			t.Fatalf("a call the grant does not cover showed %s after %d requests", missing.text, len(services.googleNotes.taken()))
		}

		full := services.browser(&computetest.FakeOauthConsent{User: "dana"})
		if screen, err := services.signInAtDesk(ctx, desk, full, "connect", "google", "--add=notes"); err != nil {
			t.Fatalf("add the notes: %v\n%s", err, screen)
		}
		on := func(view *sidecar.ConnectionView) bool {
			return len(view.Features) == 2 && view.Features[0].On && view.Features[1].On
		}
		added := services.awaitConnection(ctx, world.phone.app.Core(), "google", on)
		if added.RepoId != signedIn.Connection.RepoId || added.Account != signedIn.Connection.Account {
			t.Fatalf("adding a feature made another connection: %+v", added)
		}
		asked := services.google.Authorizations()
		if last := asked[len(asked)-1]; last.LoginHint != added.Account {
			t.Fatalf("adding a feature asked for the account %q", last.LoginHint)
		}

		const again = "Try the shutters again."
		desk.script(
			userTool4Call(t, &computetest.ScriptedMatch{UserText: again}, "granted", "google", http.MethodGet, userTool4GoogleOrigin+"/v1/notes/note-1", nil),
			userTool4Answered("granted", "Green for the shutters.", "Green."),
		)
		userTool4Details(t, desk.prompt(ctx, agent, again), "granted", http.StatusOK)
		services.requireNoSecret(desk.events.shown())
		world.requirePrivate(t, services.secrets())
		closing := world.closing
		closing.plant(map[string]string{"what she asked": colour, "a service's note": "Green for the shutters."})
		closing.sealed(userToolPhone)
		closing.registered(userToolLaptop)
		closing.connections(world.phone.app, "google")
		closing.costsNothing(0, sidecar.ServiceToolCall)
		closing.asksThePerson(t)
	})
}

// The studio applies a rotation and its answer is lost. No device presents the
// spent token again. The connection reads rejected on each of them, and Dana
// connects it again as the same account.
func TestE2eUserTool4RotationAnswerLost(t *testing.T) {
	settings := userTool4Settings("dana-lost-answer")
	settings.Case, settings.Close = "TOOL-4", "TOOL-4"
	runUserToolWorld(t, settings, func(ctx context.Context, t testing.TB, world *userToolWorld) {
		services := openUserTool4(ctx, t, world)
		if err := services.employer.AddUser(&computetest.FakeOauthUserArgs{Name: "someone-else"}); err != nil {
			t.Fatal(err)
		}
		services.employerNotes.keep(userTool4NoteTitle, userTool4NoteText)
		services.microsoftNotes.keep("Agenda", "Seating, music, rain.")
		desk, phone := world.desk, openUserToolHandheld(t, world.phone.app)
		browser := services.browser(&computetest.FakeOauthConsent{User: "dana"})
		for _, args := range [][]string{userTool4ConnectStudio(services), {"connect", "microsoft", "--feature=notes"}} {
			if screen, err := services.signInAtDesk(ctx, desk, browser, args...); err != nil {
				t.Fatalf("ur %s: %v\n%s", args[0], err, screen)
			}
		}
		made := services.awaitConnection(ctx, phone.core, userTool4Studio, nil)
		services.awaitConnection(ctx, phone.core, "microsoft", nil)
		reader := phone.openAgent("reader", userTool4Tools...)
		clerk := desk.newAgent(ctx, "clerk", userTool4Tools...)

		// one device's read of a note, whose refresh the provider may cut off
		read := func(station *userToolStation, agent sidecar.HarnessAgent, id string, connection string, path string, issuer *computetest.FakeOauthIssuer, want string) *userToolCall {
			t.Helper()
			prompt := "Read the note for " + id + "."
			// an agent that only reads files no plan, so the Harness's reminder to may follow either message
			station.script(
				userTool4Call(t, &computetest.ScriptedMatch{AfterUserText: prompt}, id, connection, http.MethodGet, path, nil),
				&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterToolCallId: id}, Text: []string{"I looked."}},
			)
			var stop *computetest.FakeOauthStop
			if issuer != nil {
				stop = issuer.StopAfterApplying(&computetest.FakeOauthStopMatch{GrantType: "refresh_token"})
			}
			from := station.send(ctx, agent, prompt)
			if stop != nil {
				select {
				case <-stop.Reached():
					stop.Drop()
				case <-ctx.Done():
					t.Fatalf("no refresh reached the provider: %v", ctx.Err())
				}
			}
			call := station.awaitTurn(ctx, agent, from).call(t, id)
			if !strings.Contains(call.text, want) {
				t.Fatalf("the read for %s showed the agent %s, want %q", id, call.text, want)
			}
			return call
		}
		const note = "/v1/notes/note-1"
		lost := read(phone, reader, "lost", userTool4Studio, note, services.employer, string(sidecar.ServiceCodeConnectionRejected))
		if !lost.failed || len(services.employerNotes.taken()) != 0 {
			t.Fatalf("a call whose token was lost showed %s", lost.text)
		}
		rejected := func(view *sidecar.ConnectionView) bool {
			return view.State == sidecar.ConnectionStateRejected && view.Reason == sidecar.ConnectionReasonRefreshLost
		}
		for _, core := range []*sidecar.Sidecar{phone.core, desk.core} {
			services.awaitConnection(ctx, core, userTool4Studio, rejected)
		}
		if after := read(desk.userToolStation, clerk, "after", userTool4Studio, note, nil, string(sidecar.ServiceCodeConnectionRejected)); !after.failed {
			t.Fatalf("the desk used a rejected connection: %s", after.text)
		}
		if refreshes := userTool4Refreshes(services.employer); len(refreshes) != 1 {
			t.Fatalf("a spent token was presented %d times", len(refreshes))
		}

		// Another account may not take the connection's place.
		if screen, err := services.signInAtDesk(ctx, desk, services.browser(&computetest.FakeOauthConsent{User: "someone-else"}), "connect", userTool4Studio, "--here"); err == nil ||
			!strings.Contains(screen, string(sidecar.ServiceCodeAccountMismatch)) {
			t.Fatalf("another account took the studio's place: %v\n%s", err, screen)
		}
		if screen, err := services.signInAtDesk(ctx, desk, browser, "connect", userTool4Studio, "--here"); err != nil {
			t.Fatalf("connect the studio again: %v\n%s", err, screen)
		}
		again := services.awaitConnection(ctx, phone.core, userTool4Studio, func(view *sidecar.ConnectionView) bool { return view.State == sidecar.ConnectionStateActive })
		if again.RepoId != made.RepoId || again.Account != made.Account {
			t.Fatalf("connecting again made another connection: %+v", again)
		}
		for _, use := range []struct {
			station *userToolStation
			agent   sidecar.HarnessAgent
			id      string
		}{{phone, reader, "phone-again"}, {desk.userToolStation, clerk, "desk-again"}} {
			if call := read(use.station, use.agent, use.id, userTool4Studio, note, nil, userTool4NoteText); call.failed {
				t.Fatalf("%s after connecting again: %s", use.id, call.text)
			}
		}
		if repeated := services.employer.RepeatedPresentations(); len(repeated) != 0 {
			t.Fatalf("the strictly rotating issuer was given %d tokens twice", len(repeated))
		}

		// Microsoft keeps the old token good, so its lost answer costs one call
		// at most and never the connection.
		const agenda = userTool4MicrosoftOrigin + note
		read(phone, reader, "cut", "microsoft", agenda, services.microsoft, "")
		if call := read(phone, reader, "kept", "microsoft", agenda, nil, "Seating, music, rain."); call.failed {
			t.Fatalf("a rotating provider's lost answer ended the connection: %s", call.text)
		}
		if view := services.awaitConnection(ctx, desk.core, "microsoft", nil); view.State != sidecar.ConnectionStateActive {
			t.Fatalf("Microsoft reads %s after a lost answer", view.State)
		}
		services.requireNoSecret(desk.events.shown(), phone.events.shown())
		world.requirePrivate(t, services.secrets())
		phone.model.check(t)
		closing := world.closing
		closing.plant(map[string]string{"a note's text": userTool4NoteText, "a service's note": "Seating, music, rain."})
		closing.sealed(userToolLaptop, userToolLaptop)
		closing.registered(userToolPhone, userToolLaptop)
		closing.connections(phone.app, userTool4Studio, "microsoft")
		closing.shows(userToolPhone, "the phone's own agent", phone.events.shown(), string(sidecar.ServiceCodeConnectionRejected))
		closing.costsNothing(0, sidecar.ServiceToolCall)
		closing.asksThePerson(t)
	})
}
