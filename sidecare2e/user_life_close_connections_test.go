//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// LIFE-4's "the connections revoked at their providers". The credentials of a person's connections are on their devices
// alone, so no service of URnetwork's can end one. The app ends them before it asks for the deletion, by the person's own
// Leave of what its confirmation lists (DESIGN 7.5's Delete my account, DESIGN-COMPUTE 25.7).

package sidecare2e

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// past a device's dials and refreshes after its sign-in ended
const life4SignedOutLimit = 2 * time.Minute

// What the app shows before the deletion, by each connection's label: how its tokens would end.
func life4LeavePlan(t testing.TB, app *sdk.Sidecar) (string, map[string]sidecar.ConnectionEndHow) {
	t.Helper()
	shown, err := app.Connections().LeavePlan()
	plan := &sidecar.ConnectionLeavePlan{}
	if err != nil || json.Unmarshal([]byte(shown), plan) != nil {
		t.Fatalf("what the app says the deletion would end: %s, %v", shown, err)
	}
	ends := map[string]sidecar.ConnectionEndHow{}
	for _, connection := range plan.Connections {
		for _, token := range connection.Tokens {
			if how, listed := ends[connection.Label]; listed && how != token.How {
				t.Fatalf("the tokens of %s would end in two ways: %s", connection.Label, shown)
			}
			ends[connection.Label] = token.How
		}
	}
	return shown, ends
}

// Dana has Google, Microsoft and her studio connected when she deletes her account. Her app lists the three first and
// ends them. The studio's issuer is down at that moment, so its sign-in stands and the app says so, with the account
// still open. She tries again and it ends. Microsoft ends no single token, so she is sent to its page. Then the account
// goes, and nothing asks a provider for anything after it.
func TestE2eUserLife4ConnectionsEnd(t *testing.T) {
	run := newUserVariantRun(t, "LIFE-4", userVariantHosted)
	requireLoopbackOnly(t, "the account deletion fixture")
	settings := userTool4Settings("dana-closes")
	settings.Close = "LIFE-4"
	runUserToolWorld(t, settings, func(ctx context.Context, t testing.TB, world *userToolWorld) {
		defer server.Vault.PushSimpleResource("stripe.yml", []byte("api:\n  token: "+userLife4CloseStripeToken+"\n"))()
		closing, desk, app := world.closing, world.desk, world.phone.app
		lifeLeaveOutLife4(closing.caseClose)
		closing.plant(map[string]string{"her account": "dana@oauth.example"})
		services := openUserTool4(ctx, t, world)
		browser := services.browser(&computetest.FakeOauthConsent{User: "dana"})

		// evs takes what one of her devices writes and its answer is lost, so the device sends it again
		disturbed := run.Disturb(t, world.World, 0, 1, userLostPush(1+int(run.Seed%2)))
		if signedIn := services.connectInApp(ctx, app, browser, `{"service":"google"}`, "connect:google"); signedIn.Refusal != nil || signedIn.Connection == nil {
			t.Fatalf("Google ended as %s in the app", signedIn)
		}
		disturbed()
		// a service that Dana defined names its account by the token's subject, since no claim of its issuer's is known
		studioUser, ok := services.employer.User("dana")
		if !ok {
			t.Fatal("the studio's issuer does not know Dana")
		}
		for _, signIn := range []struct {
			label string
			args  []string
			says  string
		}{
			{label: userTool4Studio, args: userTool4ConnectStudio(services), says: ": " + sidecar.ServiceCustomId + " as " + studioUser.Subject},
			{label: "microsoft", args: []string{"connect", "microsoft", "--feature=notes"}, says: ": microsoft as dana@oauth.example"},
		} {
			screen, err := services.signInAtDesk(ctx, desk, browser, signIn.args...)
			if err != nil {
				t.Fatalf("ur %s: %v\n%s", signIn.args[0], err, screen)
			}
			closing.shows(userToolLaptop, userToolTerminalShown, screen, "connected   "+signIn.label+signIn.says)
		}
		for _, label := range []string{"google", "microsoft", userTool4Studio} {
			services.awaitConnection(ctx, app.Core(), label, nil)
		}
		requireGrants := func(when string, issuer *computetest.FakeOauthIssuer, wantRevoked int, wantStanding int) {
			t.Helper()
			if revoked, standing := userTool4Grants(issuer, "dana"); revoked != wantRevoked || standing != wantStanding {
				t.Fatalf("%s, %s holds %d of Dana's grants after %d were revoked, want %d and %d",
					when, issuer.Mode(), standing, revoked, wantStanding, wantRevoked)
			}
		}

		shown, ends := life4LeavePlan(t, app)
		if want := map[string]sidecar.ConnectionEndHow{
			"google": sidecar.ConnectionEndHere, userTool4Studio: sidecar.ConnectionEndHere, "microsoft": sidecar.ConnectionEndPage,
		}; !maps.Equal(ends, want) {
			t.Fatalf("the app says the deletion would end %v, want %v", ends, want)
		}
		for _, issuer := range services.issuers() {
			requireGrants("before Dana said yes", issuer, 0, 1)
		}
		services.employer.FailNext(&computetest.FakeOauthFailure{
			Endpoint: computetest.FakeOauthEndpointRevocation, Status: http.StatusServiceUnavailable,
		})
		answer, err := app.Connections().Leave(shown, false)
		refused := &sidecar.DaemonConnectionRefusalReply{}
		if err != nil || json.Unmarshal([]byte(answer), refused) != nil || refused.Refusal == nil ||
			refused.Refusal.Code != sidecar.DaemonConnectionCodeNotRevoked || refused.Left == nil || len(refused.Left.Connections) != 3 {
			t.Fatalf("ending the connections while the studio's issuer is down: %s, %v", answer, err)
		}
		closing.shows(userToolPhone, "what could not be ended", answer, userTool4Studio, sidecar.DaemonConnectionCodeNotRevoked)
		for _, disconnected := range refused.Left.Connections {
			if disconnected.Deleted != (disconnected.Label != userTool4Studio) {
				t.Errorf("%s was deleted: %t", disconnected.Label, disconnected.Deleted)
			}
			if disconnected.Label == "microsoft" &&
				(len(disconnected.Pages) == 0 || disconnected.Pages[0].Url != "https://"+computetest.FakeMicrosoftLoginHost+"/consent/manage") {
				t.Errorf("the app names no page to remove the app at: %s", answer)
			}
		}
		requireGrants("while the studio's issuer is down", services.google, 1, 0)
		requireGrants("while the studio's issuer is down", services.employer, 0, 1)

		// the account still stands, so she asks once more
		shown, ends = life4LeavePlan(t, app)
		if len(ends) != 1 || ends[userTool4Studio] != sidecar.ConnectionEndHere {
			t.Fatalf("the app asks again for %v, want the studio alone", ends)
		}
		answer, err = app.Connections().Leave(shown, false)
		left := &sidecar.ConnectionLeaving{}
		if err != nil || json.Unmarshal([]byte(answer), left) != nil || len(left.Connections) != 1 || !left.Connections[0].Deleted {
			t.Fatalf("ending the studio's sign-in again: %s, %v", answer, err)
		}
		requireGrants("once Dana's app ended them", services.google, 1, 0)
		requireGrants("once Dana's app ended them", services.employer, 1, 0)
		requireGrants("which ends no single token", services.microsoft, 0, 1)

		asked := map[*computetest.FakeOauthIssuer]int{}
		for _, issuer := range services.issuers() {
			asked[issuer] = len(issuer.Requests())
		}
		phoneId, deskId := app.Core().Identity(), desk.core.Identity()
		expectLife4UnansweredSessions(t, closing.caseClose, "the closed account", phoneId.ClientId, deskId.ClientId)
		network := world.network
		deleteUserLife4ThroughHttp(ctx, t, world.T3().Api(), &WorldPerson{
			Name: network.Name, UserId: network.OwnerUserId, PersonalNetworkId: network.NetworkId,
			PersonalRoot: "Bearer " + userSdkOwnerRoot(network.NetworkId, network.OwnerUserId),
		})
		awaitPassiveVaultWithinT3(t, ctx, life4SignedOutLimit, "Dana's devices to learn that they are signed out", func(context.Context) (bool, error) {
			return app.GetState() == string(sidecar.SidecarStateUnenrolled) &&
				desk.core.Status().State == sidecar.SidecarStateUnenrolled, nil
		})
		signedOut := desk.core.Status()
		closing.shows(userToolLaptop, "status", string(signedOut.State)+" "+string(signedOut.Reason), string(sidecar.SidecarStateUnenrolled))
		for _, issuer := range services.issuers() {
			if count := len(issuer.Requests()); count != asked[issuer] {
				t.Errorf("%s was asked %d times after the account was deleted", issuer.Mode(), count-asked[issuer])
			}
		}

		services.requireNoSecret(shown, answer)
		world.requirePrivate(t, services.secrets())
		run.Complete()
	})
}
