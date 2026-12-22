//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// A running daemon's connection to the git host (world_git_host_test.go), through the device's own service egress: the
// host and its issuer are names private to the network, as a person's own git host is (DESIGN-COMPUTE §25.4, §25.8), so
// their keys are pinned and no test authority enters the daemon's trust.

package sidecare2e

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// One signed-in connection of a device to a git host.
type worldGitConnection struct {
	definition *sidecar.ServiceDefinition
	session    *sidecar.ServiceEgressSession
	// what the issuer granted the person's consent
	accessToken string
	// takes the overlay off the device
	remove func()
}

// Ends the connection's session and takes the host's names off the device, before the device itself closes.
func (self *worldGitConnection) close() {
	self.session.Close()
	self.remove()
}

// Connects a device to host as login: the overlay installed, each host's key read and pinned, the issuer's endpoints
// discovered, and the code login's consent gives exchanged, each through the device's egress. The browser alone is the
// test's. host was made with the issuer's CheckAccessToken, and login is a user of both.
func connectWorldGitHost(ctx context.Context, t testing.TB, core *sidecar.Sidecar, host *computetest.FakeGitHost, issuer *computetest.FakeOauthIssuer, login string, scopes []string) *worldGitConnection {
	t.Helper()
	if err := host.ServeIssuer(issuer); err != nil {
		t.Fatal(err)
	}
	remove, err := core.InstallServiceEgressOverlay(host.Overlay())
	if err != nil {
		t.Fatal(err)
	}
	egress, err := core.ServiceEgress()
	if err != nil {
		t.Fatal(err)
	}
	hosts, private := []*sidecar.ServiceEgressHost{}, []*sidecar.ServicePrivateHost{}
	for _, name := range append(issuer.Hosts(), computetest.FakeGitHostName) {
		pin, err := egress.PrivateKeyPin(ctx, name, 443)
		if err != nil {
			t.Fatal(name, err)
		}
		hosts = append(hosts, &sidecar.ServiceEgressHost{Name: name, Port: 443, Private: true, PinnedSpkiSha256: pin})
		private = append(private, &sidecar.ServicePrivateHost{Host: name, SpkiSha256: hex.EncodeToString(pin)})
	}
	policy, err := core.ComputePolicy()
	if err != nil {
		t.Fatal(err)
	}
	if !policy.AllowsService(sidecar.ServiceCustomId) || !policy.Connect().Custom {
		t.Fatal("the network's policy allows no issuer of a person's own")
	}
	route := policy.Connect().ComputeRoutePolicy
	session, err := egress.Session(&sidecar.ServiceEgressSessionArgs{Hosts: hosts, Policy: &route})
	if err != nil {
		t.Fatal(err)
	}
	const clientId = "git-host-desktop"
	definition, err := sidecar.ServiceDefinitionDiscover(ctx, &sidecar.ServiceDefinitionDiscoverArgs{
		Issuer: issuer.Issuer(), ClientId: clientId, ApiHosts: []string{computetest.FakeGitHostName}, Scopes: scopes, PrivateHosts: private,
		Fetch: sidecar.ServiceDiscoveryFetch(session, "git-host", sidecar.DefaultOauthSettings()),
	})
	if err != nil {
		t.Fatal(err)
	}
	client := definition.Client(sidecar.ServicePlatformDesktop)
	if client == nil || client.Redirect == nil {
		t.Fatal("the discovered issuer has no desktop client")
	}
	redirectUri := "http://127.0.0.1" + client.Redirect.Path
	if err := issuer.AddClient(&computetest.FakeOauthClientArgs{Id: clientId, Platform: computetest.FakeOauthPlatformDesktop, RedirectUris: []string{redirectUri}}); err != nil {
		t.Fatal(err)
	}
	asked, err := definition.Scopes([]string{definition.Features[0].Name})
	if err != nil {
		t.Fatal(err)
	}
	const verifier = "git-host-fixture-verifier-of-a-length-the-issuer-takes"
	challenge := sha256.Sum256([]byte(verifier))
	query := url.Values{
		"client_id": {clientId}, "redirect_uri": {redirectUri}, "response_type": {"code"}, "scope": {strings.Join(asked, " ")},
		"state": {"git-host-state"}, "nonce": {"git-host-nonce"}, "code_challenge_method": {"S256"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(challenge[:])},
	}
	redirect, err := issuer.SignIn(ctx, definition.Issuer.Endpoints.Authorization+"?"+query.Encode(), &computetest.FakeOauthConsent{User: login})
	if err != nil || redirect.Code == "" {
		t.Fatal("the person's consent gave no code:", err)
	}
	exchange := url.Values{
		"client_id": {clientId}, "redirect_uri": {redirectUri}, "code": {redirect.Code}, "code_verifier": {verifier},
		"grant_type": {computetest.FakeOauthGrantAuthorizationCode},
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, definition.Issuer.Endpoints.Token, strings.NewReader(exchange.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := session.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	granted := struct {
		AccessToken string `json:"access_token"`
	}{}
	if err := json.NewDecoder(response.Body).Decode(&granted); err != nil || response.StatusCode != http.StatusOK || granted.AccessToken == "" {
		t.Fatal("the code's exchange gave no access token:", response.StatusCode, err)
	}
	return &worldGitConnection{definition: definition, session: session, accessToken: granted.AccessToken, remove: remove}
}

// Calls the host's API as the connection, answering the status.
func (self *worldGitConnection) call(ctx context.Context, t testing.TB, method string, address string, body string) int {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, method, address, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+self.accessToken)
	response, err := self.session.Do(request)
	if err != nil {
		t.Fatal(method, address, err)
	}
	defer response.Body.Close()
	return response.StatusCode
}

// A daemon connected to the host opens a pull request, which the host logs as that connection's and nobody else's; a
// host the connection doesn't list is never dialed, and the host refuses it once the grant ends.
func TestE2eWorldGitHostConnection(t *testing.T) {
	requireLoopbackOnly(t, "the git host's connection")
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.NetworkCount = 0
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), world.HostsSettings().CaseTimeout)
		defer cancel()
		network, err := world.AddNetwork(ctx, "git-host-connection", 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		scopes := []string{"contents:write", "pull_requests:write"}
		issuer, err := computetest.NewFakeOauthIssuer(&computetest.FakeOauthIssuerArgs{
			Mode: computetest.FakeOauthIssuerStrict, Clock: sidecar.RealClock{}, Scopes: append([]string{"openid", "offline_access"}, scopes...),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer issuer.Close()
		if err := issuer.AddUser(&computetest.FakeOauthUserArgs{Name: "dana"}); err != nil {
			t.Fatal(err)
		}
		host := newWorldGitHost(t, &computetest.FakeGitHostArgs{TokenCheck: issuer.CheckAccessToken}, "dana")
		if err := host.AddRepository(ctx, &computetest.FakeGitRepositoryArgs{Owner: "dana", Name: "app", Private: true, Files: map[string]string{"a": "a\n"}}); err != nil {
			t.Fatal(err)
		}
		if _, err := host.Commit(ctx, &computetest.FakeGitCommitArgs{Repository: "dana/app", Branch: "work", Message: "Work", Files: map[string]string{"b": "b\n"}}); err != nil {
			t.Fatal(err)
		}
		connection := connectWorldGitHost(ctx, t, network.Owner().Sidecar(), host, issuer, "dana", scopes)
		defer connection.close()
		const pulls = "https://" + computetest.FakeGitHostName + "/api/v1/repos/dana/app/pulls"
		if status := connection.call(ctx, t, http.MethodPost, pulls, `{"title":"Work","head":"work","base":"main"}`); status != http.StatusCreated {
			t.Fatal(status)
		}
		if writes := host.Writes(); len(writes) != 1 || writes[0].Operation != "pulls.create" || writes[0].Login != "dana" || writes[0].Token != "dana's connection" {
			t.Fatalf("%+v", writes)
		}
		if pull, err := host.Pull("dana/app", 1); err != nil || pull.Author != "dana" || !pull.Open {
			t.Fatalf("%+v %v", pull, err)
		}
		elsewhere, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+computetest.FakeGitGithubApiHost+"/repos/dana/app", nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := connection.session.Do(elsewhere); err == nil {
			t.Fatal("the connection reached a host it doesn't list")
		}
		listed := append(issuer.Hosts(), computetest.FakeGitHostName)
		for _, dial := range host.Dials() {
			name, port, _ := strings.Cut(dial.Address, ":")
			if dial.By != "overlay" || dial.Refused || port != "443" || !slices.Contains(listed, name) {
				t.Fatalf("%+v", dial)
			}
		}
		if err := issuer.EndGrant(connection.accessToken); err != nil {
			t.Fatal(err)
		}
		if status := connection.call(ctx, t, http.MethodGet, pulls, ""); status != http.StatusUnauthorized {
			t.Fatal(status)
		}
	})
}
