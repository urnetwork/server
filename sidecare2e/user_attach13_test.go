//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// ATTACH-13 (QD-1584, QD-1699): what cannot work is refused before anybody is asked for anything. Dana adds her
// employer's service while its server speaks plain OAuth alone: ur connect says it must be an OpenID provider and no
// page opens. Once its admin turns OpenID on, the same command connects it on both of her devices. Then Cleo's test
// network makes a top-level client that serves no egress. Without strict expiry it is refused and nothing is made. With
// it the client enrolls past a full session cap, and still takes its place among the network's connected sidecars.

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// where the employer's server stands, whichever protocol it speaks
	attach13EmployerAddress = "203.0.113.100"
	// what Dana calls the connection, which only her devices may read
	attach13Label       = "dana-harbour-studio"
	attach13Connections = "Dana's connection"
	attach13Clients     = "Cleo's client"
	attach13Refused     = "the refused service"
)

// See the file's comment.
func TestE2eUserAttach13(t *testing.T) {
	qualification := qualifyUserReview(t, "ATTACH-13", 2)
	closing := newCaseClose(t, "ATTACH-13", nil)
	closing.leaveOut("the case buys and sends nothing", sidecartest.CaseCheckMoney)
	closing.leaveOut("the connection is the member's own sealed record, which the case reads on both of her devices, and the test network signs no log", sidecartest.CaseCheckRecord)
	settings := userTool4Settings("dana-attach13")
	settings.Timeout, settings.ConfigureWorld = 5*time.Minute, closing.join
	runUserToolWorld(t, settings, func(ctx context.Context, t testing.TB, world *userToolWorld) {
		// every page and token she fetches takes a window or two
		world.public.expectWindowEnds(closing, 8)
		closing.Plant(world.T3().Net().Capture(), "connection label", attach13Label)
		services := openUserTool4(ctx, t, world)
		attach13Issuers(ctx, t, world, services, closing, qualification)
		attach13Declarations(ctx, t, world, closing, qualification)

		services.requireNoSecret()
		qualification.finish(t)
		closing.finish(ctx, t)
	})
}

// Step 1: the employer's server first publishes OAuth metadata alone, then OpenID discovery.
func attach13Issuers(ctx context.Context, t testing.TB, world *userToolWorld, services *userToolServices, closing *caseClose, qualification *userReviewQualification) {
	t.Helper()
	desk, phone := world.desk, world.phone.app
	connect := []string{
		"connect", "--issuer=" + services.employer.Issuer(), "--client-id=" + userToolEmployerClientId,
		"--api-host=" + userToolEmployerApiHost, "--scope=" + userToolEmployerScope, "--label=" + attach13Label,
	}

	// the same address answers for both, so no resolver's answer of the first one is left to wait out
	plain := services.startIssuer(&computetest.FakeOauthIssuerArgs{
		Mode: computetest.FakeOauthIssuerStrict, Host: userToolEmployerHost, Realm: userToolEmployerRealm, OauthOnly: true,
	}, attach13EmployerAddress)
	if plain.Issuer() != services.employer.Issuer() {
		t.Fatalf("the employer's server is %s without OpenID and %s with it", plain.Issuer(), services.employer.Issuer())
	}
	refused := desk.cli.converse(ctx, nil, connect...)
	services.show(refused.output)
	closing.Screens().Showed("laptop", attach13Refused, refused.output)
	closing.Screens().SaysError("laptop", attach13Refused, "lists no openid in scopes_supported", "must be an OpenID provider")
	if refused.err == nil || !strings.Contains(refused.output, "the issuer must be an OpenID provider") {
		t.Errorf("ur connect of a server that speaks OAuth alone: %v\n%s", refused.err, refused.output)
	}
	// it asked nothing of her: no secret, no confirmation, no page
	for _, asked := range []string{"Sign in at:", "The client's secret", "Your browser opens"} {
		if strings.Contains(refused.output, asked) {
			t.Errorf("ur connect said %q before it refused the server:\n%s", asked, refused.output)
		}
	}
	metadata := 0
	for _, request := range plain.Requests() {
		switch {
		case request.Endpoint == computetest.FakeOauthEndpointAuthorization, request.Endpoint == computetest.FakeOauthEndpointToken:
			t.Errorf("the refused server was asked %s %s", request.Method, request.Path)
		case "https://"+request.Host+request.Path == plain.MetadataUrl() && request.Status == http.StatusOK:
			metadata++
		}
	}
	if metadata == 0 {
		t.Errorf("the refusal never read the server's OAuth metadata: %d requests", len(plain.Requests()))
	}
	if len(plain.Authorizations()) != 0 || len(services.employer.Requests()) != 0 {
		t.Errorf("a sign-in began: %d at the refused server, and %d requests to the one with OpenID", len(plain.Authorizations()), len(services.employer.Requests()))
	}
	if view, err := desk.core.ConnectionViewByLabel(ctx, attach13Label); !errors.Is(err, sidecar.ErrConnectionNotFound) {
		t.Errorf("the refused server left the connection %+v, %v", view, err)
	}

	// its admin turns OpenID on
	services.public.serve(userToolEmployerHost, netip.MustParseAddr(attach13EmployerAddress), func(ctx context.Context) (net.Conn, error) {
		return services.employer.DialContext(ctx, "tcp", net.JoinHostPort(userToolEmployerHost, "443"))
	})
	before := len(plain.Requests())
	// her vault took the connection and the answer to it is lost: she has one, by one sign-in
	saved := qualification.disturb(t, world.World, userLostPush(1, world.vaultId))
	screen, err := services.signInAtDesk(ctx, desk, services.browser(&computetest.FakeOauthConsent{User: "dana"}), connect...)
	closing.Screens().Showed("laptop", "the connected service", screen)
	closing.Screens().Says("laptop", "the connected service", "Sign in at:", "connected   "+attach13Label+": ")
	if err != nil || !strings.Contains(screen, "connected   "+attach13Label+": ") {
		t.Fatalf("ur connect of the server with OpenID: %v\n%s", err, screen)
	}
	if signIns := len(services.employer.Authorizations()); signIns != 1 || len(plain.Requests()) != before {
		t.Errorf("the connection took %d sign-ins and %d more requests to the server without OpenID", signIns, len(plain.Requests())-before)
	}
	for device, core := range map[string]*sidecar.Sidecar{"laptop": desk.core, "phone": phone.Core()} {
		view := services.awaitConnection(ctx, core, attach13Label, nil)
		checkUserTool4View(t, view, sidecar.ServiceCustomId, map[string]bool{"access": true})
		closing.Screens().Showed(device, "her connections", view.Label+" "+string(view.State))
		closing.Screens().Says(device, "her connections", attach13Label, string(sidecar.ConnectionStateActive))
	}
	saved()
	closing.Effects().Did(attach13Connections, attach13Label)
	closing.Effects().Read(attach13Connections, func(ctx context.Context) ([]string, error) {
		views, err := sidecar.SettledConnectionRead(ctx, phone.Core(), phone.Core().ConnectionViews)
		if err != nil {
			return nil, err
		}
		labels := []string{}
		for _, view := range views {
			labels = append(labels, view.Label)
		}
		return labels, nil
	})
}

// Step 2: a top-level client that serves no egress, declared without strict expiry and then with it.
func attach13Declarations(ctx context.Context, t testing.TB, world *userToolWorld, closing *caseClose, qualification *userReviewQualification) {
	t.Helper()
	defer session.Testing_SetSessionCreationEnabled(true)()
	network := newMerge5Network(ctx, t, world.World)
	defer network.clients.close()
	apiKey := network.apiKey(ctx, t)
	network.requireSessions(ctx, t, "after the sign-in", 1, 0, 0)
	// her sign-in alone fills the session cap, and one sidecar fills the allowance
	defer merge5SetCap(1)()
	popLimit, err := worldSetNetworkLimit(ctx, network.networkId, "sidecar_clients", 1)
	if err != nil {
		t.Fatal(err)
	}
	defer popLimit()

	// whoever asks, the declaration alone is refused by name, and not for the full cap
	for caller, bearer := range map[string]string{"her sign-in": network.bearer, "her API key": "Bearer " + apiKey} {
		status, body, err := world.T3().Api().Call(ctx, http.MethodPost, "/network/auth-client", bearer,
			&model.AuthNetworkClientArgs{Description: "home", DeviceSpec: "synthetic", DeclaresNoEgress: true})
		if err != nil {
			t.Fatal(err)
		}
		result := &model.AuthNetworkClientResult{}
		if status != http.StatusOK || json.Unmarshal(body, result) != nil || result.Error == nil || !strings.Contains(result.Error.Message, "strict_exp") {
			t.Errorf("no egress without strict expiry, asked by %s, was answered HTTP %d, %+v", caller, status, result.Error)
		}
		if result.ClientId != nil || result.ByClientJwt != nil {
			t.Errorf("the refused declaration, asked by %s, made a client", caller)
		}
	}
	network.requireSessions(ctx, t, "after the refused declarations", 1, 0, 0)
	if connected, err := worldSidecarConnectedCount(ctx, network.networkId); err != nil || connected != 0 {
		t.Errorf("after the refused declarations %d sidecars are connected: %v", connected, err)
	}

	// with strict expiry, as every sidecar's enrollment asks
	home, err := network.clients.start(ctx, "home")
	if err != nil {
		t.Fatal(err)
	}
	if qualification.falls() {
		// refused at the lb while it asks, it has no client and no place, and asks again
		refused := qualification.put(t, world.World, sidecart3.T3ApiFault{Method: http.MethodPost, PathPrefix: "/network/auth-client", Status: http.StatusServiceUnavailable, Count: 1})
		if err := network.enroll(ctx, t, home, false); err == nil {
			t.Error("the client is told that it enrolled, and the lb refused it")
		}
		refused()
		network.requireSessions(ctx, t, "after the refused enrollment", 1, 0, 0)
	}
	if err := network.enroll(ctx, t, home, false); err != nil {
		t.Fatalf("enroll the client that serves no egress, the cap full: %v", err)
	}
	if err := home.AwaitState(ctx, sidecar.SidecarStateOnline); err != nil {
		t.Fatalf("the client that serves no egress never came Online: %v", err)
	}
	network.requireSessions(ctx, t, "with the client that serves no egress", 1, 1, 1)
	if err := controlPlaneAwait(ctx, time.Minute, 100*time.Millisecond, func() (bool, error) {
		connected, err := worldSidecarConnectedCount(ctx, network.networkId)
		return connected == 1, err
	}); err != nil {
		t.Errorf("the client that serves no egress never took its place among the connected sidecars: %v", err)
	}
	second, err := network.clients.start(ctx, "home-second")
	if err != nil {
		t.Fatal(err)
	}
	if err := network.enroll(ctx, t, second, false); !controlPlaneClientsRefusedFull(err, 1) {
		t.Errorf("a second one, past an allowance of one sidecar, was answered %v", err)
	}
	network.requireSessions(ctx, t, "after the second one", 1, 1, 1)

	homeId := home.Sidecar().Identity().SidecarId.String()
	closing.Effects().Did(attach13Clients, homeId)
	closing.Effects().Read(attach13Clients, func(ctx context.Context) ([]string, error) {
		enrolled, err := caseEnrolledSidecars(ctx, network.networkId)
		slices.Sort(enrolled)
		return enrolled, err
	})
}
