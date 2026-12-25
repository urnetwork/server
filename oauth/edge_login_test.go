package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	sidecarmodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// §7.8's edge login (TEAM-M5-01): an origin's grant, its exact callback, the members it signs in, and the
// 60 s ID token of the id- set; and QD-723's origins on tlsedge's other ports, each a client and an audience
// of its own under its own port's grant.

// The test's edge origins: under root.example, each host naming its network, and the endpoint each of its ports'
// grants publishes, if any.
type testEdgeLoginSource struct {
	stateLock sync.Mutex
	// origin host -> network and host
	origins map[string]*EdgeOrigin
	// network, host, port -> endpoint
	endpoints map[string]*EdgeEndpoint
}

func newTestEdgeLoginSource() *testEdgeLoginSource {
	return &testEdgeLoginSource{origins: map[string]*EdgeOrigin{}, endpoints: map[string]*EdgeEndpoint{}}
}

func testEdgeGrantKey(networkId server.Id, host string, port int) string {
	return fmt.Sprintf("%s/%s/%d", networkId, host, port)
}

// A host under the root with its 443 members grant live or not, no other port's granted: its bare origin.
func (self *testEdgeLoginSource) add(originHost string, networkId server.Id, host string, granted bool) string {
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.origins[originHost] = &EdgeOrigin{NetworkId: networkId, Host: host}
	}()
	self.setGranted(networkId, host, 443, granted)
	return "https://" + originHost
}

// A members grant of the port live or not.
func (self *testEdgeLoginSource) setGranted(networkId server.Id, host string, port int, granted bool) {
	var endpoint *EdgeEndpoint
	if granted {
		endpoint = &EdgeEndpoint{Audience: protocol.AclAudience_ACL_AUDIENCE_MEMBERS, VisitorPays: protocol.AclVisitorPays_ACL_VISITOR_PAYS_OFF}
	}
	self.setEndpoint(networkId, host, port, endpoint)
}

// The endpoint the port's grant publishes, nil for none.
func (self *testEdgeLoginSource) setEndpoint(networkId server.Id, host string, port int, endpoint *EdgeEndpoint) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.endpoints[testEdgeGrantKey(networkId, host, port)] = endpoint
}

func (self *testEdgeLoginSource) ResolveOrigin(ctx context.Context, originHost string) (server.Id, string, bool, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	origin := self.origins[originHost]
	if origin == nil {
		return server.Id{}, "", false, nil
	}
	return origin.NetworkId, origin.Host, true, nil
}

func (self *testEdgeLoginSource) EdgeEndpoint(ctx context.Context, networkId server.Id, host string, port int, now time.Time) (*EdgeEndpoint, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	endpoint := self.endpoints[testEdgeGrantKey(networkId, host, port)]
	if endpoint == nil {
		return nil, nil
	}
	copied := *endpoint
	return &copied, nil
}

func installTestEdgeLoginSource(t testing.TB) *testEdgeLoginSource {
	t.Helper()
	source := newTestEdgeLoginSource()
	SetEdgeLoginSource(source)
	t.Cleanup(func() { SetEdgeLoginSource(nil) })
	return source
}

// The address a test's visitor signs in from, a documentation address (RFC 5737), whose /32 a charge grant names.
var testEdgeVisitorAddr = netip.MustParseAddr("198.51.100.7")

// A personal network and its owner, signed in to it.
func testEdgeNetwork(t testing.TB, ctx context.Context) (server.Id, *AuthorizingUser) {
	t.Helper()
	networkId := server.NewId()
	userId := server.NewId()
	model.Testing_CreateNetwork(ctx, networkId, "edge-"+networkId.String(), userId)
	return networkId, &AuthorizingUser{UserId: userId, NetworkId: networkId, NetworkName: "edge", AuthTime: server.NowUtc(), ClientAddr: testEdgeVisitorAddr}
}

func testEdgeRequest(origin string, nonce string) *AuthorizationRequest {
	return &AuthorizationRequest{
		ClientId:            origin,
		RedirectUri:         origin + EdgeCallbackPath,
		ResponseType:        "code",
		Scopes:              []string{EdgeScopeOpenid},
		State:               "opaque-state",
		CodeChallenge:       testCodeChallenge(),
		CodeChallengeMethod: PkceMethodS256,
		Nonce:               nonce,
	}
}

func testEdgeRedeem(ctx context.Context, origin string, code string) (*EdgeTokenResponse, error) {
	return ExchangeEdgeCode(ctx, &ExchangeCodeArgs{
		Code:         code,
		ClientId:     origin,
		RedirectUri:  origin + EdgeCallbackPath,
		CodeVerifier: testCodeVerifier,
	})
}

// The owner signs in at its network's published origin: the code redeems once for an ID token of the id-
// set, aud the origin, its nonce, the network and the owner as sub, for 60 s; another origin, another nonce
// and a replay after 60 s fail verification.
func TestEdgeLoginSignsInTheNetworksOwner(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		keys := installTestSignerKeys(t)
		source := installTestEdgeLoginSource(t)
		networkId, owner := testEdgeNetwork(t, ctx)
		origin := source.add("web.net1.root.example", networkId, "web", true)

		client, err := GetClient(ctx, origin)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, client.ClientType, ClientTypeEdge)
		connect.AssertEqual(t, client.RedirectUris, []string{origin + EdgeCallbackPath})

		code, err := Authorize(ctx, testEdgeRequest(origin, "nonce-1"), owner)
		if err != nil {
			t.Fatal(err)
		}
		response, err := testEdgeRedeem(ctx, origin, code)
		if err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, response.ExpiresIn, 60)
		now := server.NowUtc()
		claims, err := VerifyEdgeIdToken(response.IdToken, origin, "nonce-1", now)
		if err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, claims.Subject, owner.UserId.String())
		connect.AssertEqual(t, claims.NetworkId, networkId)
		connect.AssertEqual(t, claims.Issuer, testIssuer)
		connect.AssertEqual(t, claims.ExpiresAt.Time.Sub(claims.IssuedAt.Time), 60*time.Second)

		_, err = VerifyEdgeIdToken(response.IdToken, "https://other.net1.root.example", "nonce-1", now)
		connect.AssertEqual(t, errors.Is(err, ErrEdgeIdTokenInvalid), true)
		_, err = VerifyEdgeIdToken(response.IdToken, origin, "nonce-2", now)
		connect.AssertEqual(t, errors.Is(err, ErrEdgeIdTokenInvalid), true)
		_, err = VerifyEdgeIdToken(response.IdToken, origin, "nonce-1", now.Add(61*time.Second))
		connect.AssertEqual(t, errors.Is(err, ErrEdgeIdTokenInvalid), true)
		// a token of another set is never one of these
		mcpToken, err := MintIdToken(&MintIdTokenArgs{UserId: owner.UserId, NetworkId: networkId, ClientId: origin, Nonce: "nonce-1"})
		connect.AssertEqual(t, err, nil)
		_, err = VerifyEdgeIdToken(mcpToken, origin, "nonce-1", now)
		connect.AssertEqual(t, errors.Is(err, ErrEdgeIdTokenInvalid), true)

		// the code is spent
		_, err = testEdgeRedeem(ctx, origin, code)
		connect.AssertEqual(t, err != nil, true)

		// the id- set's keys, apart from the mcp set's
		recorder := httptest.NewRecorder()
		EdgeJwksHandler(recorder, httptest.NewRequest(http.MethodGet, "/.well-known/ur/id-jwks.json", nil))
		connect.AssertEqual(t, recorder.Code, http.StatusOK)
		jwks := recorder.Body.String()
		connect.AssertEqual(t, strings.Contains(jwks, keys.id.Kid), true)
		connect.AssertEqual(t, strings.Contains(jwks, keys.mcp.Kid), false)
	})
}

// An origin with no grant is no client, and one whose grant ends between the sign-in and the redemption
// redeems nothing; an origin no source resolves is no edge origin at all.
func TestEdgeLoginRefusesAnOriginWithNoGrant(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		installTestSignerKeys(t)
		source := installTestEdgeLoginSource(t)
		networkId, owner := testEdgeNetwork(t, ctx)
		ungranted := source.add("draft.net1.root.example", networkId, "draft", false)
		_, err := GetClient(ctx, ungranted)
		connect.AssertEqual(t, errors.Is(err, ErrEdgeOriginRefused), true)
		_, err = Authorize(ctx, testEdgeRequest(ungranted, "nonce"), owner)
		connect.AssertEqual(t, errors.Is(err, ErrEdgeOriginRefused), true)

		origin := source.add("web.net1.root.example", networkId, "web", true)
		code, err := Authorize(ctx, testEdgeRequest(origin, "nonce"), owner)
		if err != nil {
			t.Fatal(err)
		}
		source.setGranted(networkId, "web", 443, false)
		_, err = testEdgeRedeem(ctx, origin, code)
		connect.AssertEqual(t, errors.Is(err, ErrEdgeOriginRefused), true)

		// no source installed: every edge origin refused, never treated as a client of its own
		SetEdgeLoginSource(nil)
		_, err = AuthorizeEdgeOrigin(ctx, testEdgeRequest(origin, "nonce"), owner)
		connect.AssertEqual(t, err != nil, true)
	})
}

// Only a member of the origin's network signs in: another network's owner, the network's other users and a
// team network's visitors are refused.
func TestEdgeLoginRefusesAnotherNetworksMember(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		installTestSignerKeys(t)
		source := installTestEdgeLoginSource(t)
		networkId, owner := testEdgeNetwork(t, ctx)
		_, otherOwner := testEdgeNetwork(t, ctx)
		origin := source.add("web.net1.root.example", networkId, "web", true)

		_, err := Authorize(ctx, testEdgeRequest(origin, "nonce"), otherOwner)
		connect.AssertEqual(t, errors.Is(err, ErrEdgeVisitorRefused), true)
		stranger := *owner
		stranger.UserId = server.NewId()
		_, err = Authorize(ctx, testEdgeRequest(origin, "nonce"), &stranger)
		connect.AssertEqual(t, errors.Is(err, ErrEdgeVisitorRefused), true)
		guest := *owner
		guest.GuestMode = true
		_, err = Authorize(ctx, testEdgeRequest(origin, "nonce"), &guest)
		connect.AssertEqual(t, errors.Is(err, ErrEdgeVisitorRefused), true)
	})
}

// The callback is exact, and the request is openid with PKCE S256 and a nonce, nothing else.
func TestEdgeLoginRedirectIsExact(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		installTestSignerKeys(t)
		source := installTestEdgeLoginSource(t)
		networkId, owner := testEdgeNetwork(t, ctx)
		origin := source.add("web.net1.root.example", networkId, "web", true)

		for _, redirectUri := range []string{
			origin + "/.well-known/ur/callback/",
			origin + EdgeCallbackPath + "?next=1",
			"https://web.net1.root.example:8443" + EdgeCallbackPath,
			"https://evil.example" + EdgeCallbackPath,
			origin + "/callback",
		} {
			request := testEdgeRequest(origin, "nonce")
			request.RedirectUri = redirectUri
			_, err := Authorize(ctx, request, owner)
			connect.AssertEqual(t, errors.Is(err, ErrInvalidRedirect), true)
		}
		for _, mutate := range []func(request *AuthorizationRequest){
			func(request *AuthorizationRequest) { request.Nonce = "" },
			func(request *AuthorizationRequest) { request.CodeChallenge = "" },
			func(request *AuthorizationRequest) { request.Scopes = []string{EdgeScopeOpenid, "mcp:read"} },
			func(request *AuthorizationRequest) { request.Resource = "https://mcp.example" },
		} {
			request := testEdgeRequest(origin, "nonce")
			mutate(request)
			_, err := Authorize(ctx, request, owner)
			connect.AssertEqual(t, errors.Is(err, ErrInvalidRequest), true)
		}
		// a client_id that is no bare origin is no edge origin
		for _, clientId := range []string{
			origin + "/path", origin + "/", origin + ":8443/", origin + ":8443/path", "http://web.net1.root.example", "http://web.net1.root.example:8443",
			"https://WEB.net1.root.example", "https://WEB.net1.root.example:8443", origin + "?q=1", origin + ":8443?q=1", origin + "#f",
			"https://user@web.net1.root.example:8443", origin + ":port", "https://[::1]:8443",
		} {
			_, isOrigin, _ := resolveEdgeOrigin(ctx, clientId)
			connect.AssertEqual(t, isOrigin, false)
		}
	})
}

// QD-723: a members endpoint on 8443 signs its network's owner in end to end as its own origin, the port
// written in client_id, redirect_uri and aud. The host's 443 endpoint is another client: neither one's code
// redeems as the other, neither one's callback is the other's, and neither one's ID token verifies for the
// other.
func TestEdgeLoginSignsInOnAPortedOrigin(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		installTestSignerKeys(t)
		source := installTestEdgeLoginSource(t)
		networkId, owner := testEdgeNetwork(t, ctx)
		bare := source.add("web.net1.root.example", networkId, "web", true)
		ported := bare + ":8443"
		source.setGranted(networkId, "web", 8443, true)

		client, err := GetClient(ctx, ported)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, client.ClientType, ClientTypeEdge)
		connect.AssertEqual(t, client.ClientId, ported)
		connect.AssertEqual(t, client.RedirectUris, []string{ported + EdgeCallbackPath})
		origin, isOrigin, err := resolveEdgeOrigin(ctx, ported)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, isOrigin, true)
		connect.AssertEqual(t, *origin, EdgeOrigin{Origin: ported, NetworkId: networkId, Host: "web", Port: 8443})
		origin, _, err = resolveEdgeOrigin(ctx, bare)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, *origin, EdgeOrigin{Origin: bare, NetworkId: networkId, Host: "web", Port: 443})

		code, err := Authorize(ctx, testEdgeRequest(ported, "nonce-p"), owner)
		if err != nil {
			t.Fatal(err)
		}
		response, err := testEdgeRedeem(ctx, ported, code)
		if err != nil {
			t.Fatal(err)
		}
		now := server.NowUtc()
		claims, err := VerifyEdgeIdToken(response.IdToken, ported, "nonce-p", now)
		if err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, []string(claims.Audience), []string{ported})
		connect.AssertEqual(t, claims.Subject, owner.UserId.String())
		connect.AssertEqual(t, claims.NetworkId, networkId)
		// 8443's token on 443, and 443's on 8443
		_, err = VerifyEdgeIdToken(response.IdToken, bare, "nonce-p", now)
		connect.AssertEqual(t, errors.Is(err, ErrEdgeIdTokenInvalid), true)
		bareCode, err := Authorize(ctx, testEdgeRequest(bare, "nonce-p"), owner)
		if err != nil {
			t.Fatal(err)
		}
		bareResponse, err := testEdgeRedeem(ctx, bare, bareCode)
		if err != nil {
			t.Fatal(err)
		}
		bareClaims, err := VerifyEdgeIdToken(bareResponse.IdToken, bare, "nonce-p", now)
		if err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, []string(bareClaims.Audience), []string{bare})
		_, err = VerifyEdgeIdToken(bareResponse.IdToken, ported, "nonce-p", now)
		connect.AssertEqual(t, errors.Is(err, ErrEdgeIdTokenInvalid), true)

		// the token route takes the ported origin as it does the bare one (the front's redemption), and
		// refuses 443 written out before it reads the code
		redeemForm := func(clientId string, redirectUri string, code string) (int, string) {
			form := url.Values{
				"grant_type":    {"authorization_code"},
				"client_id":     {clientId},
				"code":          {code},
				"redirect_uri":  {redirectUri},
				"code_verifier": {testCodeVerifier},
			}
			request := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(form.Encode())).WithContext(ctx)
			request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			recorder := httptest.NewRecorder()
			TokenHandler(recorder, request)
			return recorder.Code, recorder.Body.String()
		}
		formCode, err := Authorize(ctx, testEdgeRequest(ported, "nonce-f"), owner)
		if err != nil {
			t.Fatal(err)
		}
		status, body := redeemForm(bare+":443", ported+EdgeCallbackPath, formCode)
		connect.AssertEqual(t, status, http.StatusBadRequest)
		connect.AssertEqual(t, strings.Contains(body, "id_token"), false)
		status, body = redeemForm(ported, ported+EdgeCallbackPath, formCode)
		connect.AssertEqual(t, status, http.StatusOK)
		formResponse := &EdgeTokenResponse{}
		if err := json.Unmarshal([]byte(body), formResponse); err != nil {
			t.Fatal(err)
		}
		formClaims, err := VerifyEdgeIdToken(formResponse.IdToken, ported, "nonce-f", server.NowUtc())
		if err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, []string(formClaims.Audience), []string{ported})

		// each one's callback is its own
		for _, c := range []struct {
			origin      string
			otherOrigin string
		}{{origin: ported, otherOrigin: bare}, {origin: bare, otherOrigin: ported}} {
			request := testEdgeRequest(c.origin, "nonce")
			request.RedirectUri = c.otherOrigin + EdgeCallbackPath
			_, err := Authorize(ctx, request, owner)
			connect.AssertEqual(t, errors.Is(err, ErrInvalidRedirect), true)

			// and its code redeems as itself alone: not as the other origin, with either callback
			code, err := Authorize(ctx, testEdgeRequest(c.origin, "nonce"), owner)
			if err != nil {
				t.Fatal(err)
			}
			_, err = testEdgeRedeem(ctx, c.otherOrigin, code)
			connect.AssertEqual(t, err != nil, true)
			code, err = Authorize(ctx, testEdgeRequest(c.origin, "nonce"), owner)
			if err != nil {
				t.Fatal(err)
			}
			_, err = ExchangeEdgeCode(ctx, &ExchangeCodeArgs{Code: code, ClientId: c.otherOrigin, RedirectUri: c.origin + EdgeCallbackPath, CodeVerifier: testCodeVerifier})
			connect.AssertEqual(t, err != nil, true)
			code, err = Authorize(ctx, testEdgeRequest(c.origin, "nonce"), owner)
			if err != nil {
				t.Fatal(err)
			}
			_, err = ExchangeEdgeCode(ctx, &ExchangeCodeArgs{Code: code, ClientId: c.origin, RedirectUri: c.otherOrigin + EdgeCallbackPath, CodeVerifier: testCodeVerifier})
			connect.AssertEqual(t, errors.Is(err, ErrInvalidRedirect), true)
		}
	})
}

// QD-723: under a root this server serves, only the four tlsedge ports are origins, 443 bare and never
// written: 443 written out, a port outside the four and a port in another spelling are refused as edge
// origins, never passed on to be fetched as a client metadata document, whatever grants the host holds. Under
// no such root a ported origin is no edge origin at all.
func TestEdgeLoginRefusesAPortOutsideTheFour(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		installTestSignerKeys(t)
		source := installTestEdgeLoginSource(t)
		networkId, owner := testEdgeNetwork(t, ctx)
		bare := source.add("web.net1.root.example", networkId, "web", true)
		for _, port := range []int{80, 8080, 8443, 8883, 5671, 9443, 25, 65535} {
			source.setGranted(networkId, "web", port, true)
		}

		for _, port := range []string{"8443", "8883", "5671"} {
			origin, isOrigin, err := resolveEdgeOrigin(ctx, bare+":"+port)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, isOrigin, true)
			connect.AssertEqual(t, origin.Origin, bare+":"+port)
			connect.AssertEqual(t, fmt.Sprint(origin.Port), port)
			_, err = Authorize(ctx, testEdgeRequest(bare+":"+port, "nonce"), owner)
			connect.AssertEqual(t, err, nil)
		}
		for _, port := range []string{"443", "80", "8080", "9443", "25", "65535", "0", "08443", "0443", "", "99999"} {
			clientId := bare + ":" + port
			origin, isOrigin, err := resolveEdgeOrigin(ctx, clientId)
			connect.AssertEqual(t, origin == nil, true)
			connect.AssertEqual(t, isOrigin, true)
			connect.AssertEqual(t, errors.Is(err, ErrEdgeOriginRefused), true)
			_, err = GetClient(ctx, clientId)
			connect.AssertEqual(t, errors.Is(err, ErrEdgeOriginRefused), true)
			_, err = Authorize(ctx, testEdgeRequest(clientId, "nonce"), owner)
			connect.AssertEqual(t, errors.Is(err, ErrEdgeOriginRefused), true)
			_, err = testEdgeRedeem(ctx, clientId, "code")
			connect.AssertEqual(t, errors.Is(err, ErrEdgeOriginRefused), true)
		}
		// a code of the bare origin never redeems under 443 written out
		code, err := Authorize(ctx, testEdgeRequest(bare, "nonce"), owner)
		if err != nil {
			t.Fatal(err)
		}
		_, err = ExchangeEdgeCode(ctx, &ExchangeCodeArgs{Code: code, ClientId: bare + ":443", RedirectUri: bare + EdgeCallbackPath, CodeVerifier: testCodeVerifier})
		connect.AssertEqual(t, errors.Is(err, ErrEdgeOriginRefused), true)

		// under no root this server serves
		for _, clientId := range []string{"https://web.other.example:8443", "https://web.other.example:9443", "https://web.other.example:443"} {
			_, isOrigin, err := resolveEdgeOrigin(ctx, clientId)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, isOrigin, false)
		}
		// with no source installed nothing under a ported client id is an origin this binary can judge
		SetEdgeLoginSource(nil)
		_, err = AuthorizeEdgeOrigin(ctx, testEdgeRequest(bare+":8443", "nonce"), owner)
		connect.AssertEqual(t, err != nil, true)
	})
}

// QD-723: the grant is the port's own. A host granted on 443 alone refuses its 8443 origin and the reverse,
// and a port's grant ending between the sign-in and the redemption redeems nothing while the other port's
// stands.
func TestEdgeLoginGrantIsPerPort(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		installTestSignerKeys(t)
		source := installTestEdgeLoginSource(t)
		networkId, owner := testEdgeNetwork(t, ctx)
		bare := source.add("web.net1.root.example", networkId, "web", true)
		ported := bare + ":8443"

		_, err := GetClient(ctx, ported)
		connect.AssertEqual(t, errors.Is(err, ErrEdgeOriginRefused), true)
		_, err = Authorize(ctx, testEdgeRequest(ported, "nonce"), owner)
		connect.AssertEqual(t, errors.Is(err, ErrEdgeOriginRefused), true)
		_, err = Authorize(ctx, testEdgeRequest(bare, "nonce"), owner)
		connect.AssertEqual(t, err, nil)

		// 8443 alone
		source.setGranted(networkId, "web", 8443, true)
		source.setGranted(networkId, "web", 443, false)
		_, err = Authorize(ctx, testEdgeRequest(bare, "nonce"), owner)
		connect.AssertEqual(t, errors.Is(err, ErrEdgeOriginRefused), true)
		code, err := Authorize(ctx, testEdgeRequest(ported, "nonce"), owner)
		if err != nil {
			t.Fatal(err)
		}

		// 8443's ends before its code redeems, 443's back
		source.setGranted(networkId, "web", 8443, false)
		source.setGranted(networkId, "web", 443, true)
		_, err = testEdgeRedeem(ctx, ported, code)
		connect.AssertEqual(t, errors.Is(err, ErrEdgeOriginRefused), true)
	})
}

// The ID token's life is the settings' (QD-702), 60 s by default.
func TestEdgeLoginIdTokenDurationIsASetting(t *testing.T) {
	installTestSignerKeys(t)
	connect.AssertEqual(t, DefaultEdgeLoginSettings().IdTokenDuration, 60*time.Second)
	SetEdgeLoginSettings(&EdgeLoginSettings{IdTokenDuration: 30 * time.Second})
	t.Cleanup(func() { SetEdgeLoginSettings(nil) })
	origin := "https://web.net1.root.example:8443"
	now := time.Now().UTC().Truncate(time.Second)
	userId := server.NewId()
	token, err := MintEdgeIdToken(&EdgeIdTokenArgs{
		Origin:    origin,
		Audience:  EdgeAudienceMembers,
		SubjectId: userId,
		NetworkId: server.NewId(),
		UserId:    &userId,
		Nonce:     "nonce",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	claims, err := VerifyEdgeIdToken(token, origin, "nonce", now.Add(29*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	connect.AssertEqual(t, claims.ExpiresAt.Time.Sub(claims.IssuedAt.Time), 30*time.Second)
	_, err = VerifyEdgeIdToken(token, origin, "nonce", now.Add(31*time.Second))
	connect.AssertEqual(t, errors.Is(err, ErrEdgeIdTokenInvalid), true)
}

// GET /oauth/authorize forwards a visitor to the advertised consent page with the query unchanged.
func TestEdgeAuthorizeRedirectKeepsTheQuery(t *testing.T) {
	installTestIssuer(t)
	recorder := httptest.NewRecorder()
	query := "client_id=https%3A%2F%2Fweb.net1.root.example&scope=openid&state=s&nonce=n"
	AuthorizeRedirectHandler(recorder, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+query, nil))
	connect.AssertEqual(t, recorder.Code, http.StatusFound)
	connect.AssertEqual(t, recorder.Header().Get("Location"), testIssuer+"/authorize?"+query)
}

// A projection's facts for AclEdgeEndpointGrant: one owner member's admitted sidecars.
type testEdgeAclView struct {
	memberId sidecar.Id
	sidecars map[sidecar.Id]*sidecar.AclSidecar
	parked   map[sidecar.Id]bool
}

func (self *testEdgeAclView) Pin() *bridge.AuthPin {
	return &bridge.AuthPin{Version: 1, Chain: make([]byte, 32)}
}
func (self *testEdgeAclView) Genesis() *bridge.Genesis { return nil }
func (self *testEdgeAclView) SidecarIds() []sidecar.Id {
	sidecarIds := []sidecar.Id{}
	for sidecarId := range self.sidecars {
		sidecarIds = append(sidecarIds, sidecarId)
	}
	return sidecarIds
}
func (self *testEdgeAclView) Sidecar(sidecarId sidecar.Id) *sidecar.AclSidecar {
	return self.sidecars[sidecarId]
}
func (self *testEdgeAclView) Member(memberId sidecar.Id) *bridge.MemberRow {
	if memberId != self.memberId {
		return nil
	}
	return &bridge.MemberRow{MemberId: memberId.Bytes(), Role: bridge.MemberRole_MEMBER_ROLE_OWNER}
}
func (self *testEdgeAclView) IsConfigWriter(sidecarId sidecar.Id) bool { return false }
func (self *testEdgeAclView) Parked(sidecarId sidecar.Id) bool         { return self.parked[sidecarId] }
func (self *testEdgeAclView) Sponsor(sidecarId sidecar.Id) (sidecar.Id, bool) {
	return sidecar.Id{}, false
}
func (self *testEdgeAclView) CascadeVoids(signer []byte, at uint64) bool { return false }

// QD-723 and owner decision 811: a projection publishes tls/<port>/<host> to the visitors its grant signs in where
// some admitted sidecar holds AclState.PublishGrant for it, http and of a sign-in audience, members, members-device,
// accounts or invited, with the grant's visitor_pays and open_routes. A rule binding 443's socket grants nothing on
// 8443 and the reverse; a host-only rule takes the port its sidecar may listen on; a public audience, an expired rule,
// a publish with no listen, a parked sidecar, a sidecar the state does not admit and a port outside the four give
// none. Two sidecars whose grants agree give their endpoint, and two that disagree give the closed one, field by
// field: members, visitor_pays off and no open routes.
func TestAclEdgeEndpointGrant(t *testing.T) {
	now := time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC)
	view := &testEdgeAclView{memberId: sidecar.NewId(), sidecars: map[sidecar.Id]*sidecar.AclSidecar{}, parked: map[sidecar.Id]bool{}}
	rows := &protocol.AclRows{HasDocument: true}
	position := uint64(0)
	device := func() (sidecar.Id, []byte) {
		position += 1
		sidecarId := sidecar.NewId()
		view.sidecars[sidecarId] = &sidecar.AclSidecar{
			Row:      &bridge.SidecarRow{SidecarId: sidecarId.Bytes(), AdmittedAt: position},
			MemberId: view.memberId,
		}
		atom := sidecar.NewId().Bytes()
		rows.Atoms = append(rows.Atoms, &protocol.AclAtom{Atom: atom, SidecarIds: [][]byte{sidecarId.Bytes()}})
		return sidecarId, atom
	}
	ruleOf := func(atom []byte, audience protocol.AclAudience, expires int64, actions []protocol.AclAction, names ...string) *protocol.AclRule {
		row := &protocol.AclRule{RuleId: sidecar.NewId().Bytes(), SrcAtoms: [][]byte{atom}, Audience: audience, Expires: expires}
		for _, action := range actions {
			row.Actions = append(row.Actions, uint32(action))
		}
		for _, name := range names {
			row.Targets = append(row.Targets, &protocol.AclTarget{PublicName: name})
		}
		rows.Rules = append(rows.Rules, row)
		return row
	}
	rule := func(atom []byte, audience protocol.AclAudience, expires int64, actions []protocol.AclAction, names ...string) {
		ruleOf(atom, audience, expires, actions, names...)
	}
	signIn := func(atom []byte, audience protocol.AclAudience, visitorPays protocol.AclVisitorPays, openRoutes bool, names ...string) {
		row := ruleOf(atom, audience, 0, []protocol.AclAction{protocol.AclAction_ACL_ACTION_PUBLISH, protocol.AclAction_ACL_ACTION_LISTEN}, names...)
		row.VisitorPays = visitorPays
		row.OpenRoutes = openRoutes
	}
	publish, listen := protocol.AclAction_ACL_ACTION_PUBLISH, protocol.AclAction_ACL_ACTION_LISTEN
	both := []protocol.AclAction{publish, listen}
	members, public := protocol.AclAudience_ACL_AUDIENCE_MEMBERS, protocol.AclAudience_ACL_AUDIENCE_PUBLIC
	accounts, invited := protocol.AclAudience_ACL_AUDIENCE_ACCOUNTS, protocol.AclAudience_ACL_AUDIENCE_INVITED
	membersDevice := protocol.AclAudience_ACL_AUDIENCE_MEMBERS_DEVICE
	off, ask, required := protocol.AclVisitorPays_ACL_VISITOR_PAYS_OFF, protocol.AclVisitorPays_ACL_VISITOR_PAYS_ASK, protocol.AclVisitorPays_ACL_VISITOR_PAYS_REQUIRED

	_, listener := device()
	// bound to one port's socket each
	rule(listener, members, 0, both, "web", "tls/443/web")
	rule(listener, protocol.AclAudience_ACL_AUDIENCE_UNSPECIFIED, 0, both, "api", "tls/8443/api")
	rule(listener, membersDevice, 0, both, "mq", "tls/8883/mq")
	// a host-only publish, its listen from a rule of its own on 8443 alone
	rule(listener, members, 0, []protocol.AclAction{publish}, "split")
	rule(listener, 0, 0, []protocol.AclAction{listen}, "tls/8443/split")
	// a wildcard host on every port's socket
	rule(listener, members, 0, both, "*.docs", "tls/*/*.docs")
	rule(listener, public, 0, both, "public", "tls/443/public", "tls/8443/public")
	rule(listener, members, now.Add(-time.Minute).UnixMilli(), both, "old", "tls/443/old")
	rule(listener, members, 0, []protocol.AclAction{publish}, "no-listen")
	// owner decision 811's audiences, with visitor_pays and open routes
	signIn(listener, accounts, ask, true, "shop", "tls/443/shop")
	signIn(listener, invited, required, false, "club", "tls/443/club")
	signIn(listener, members, ask, false, "team", "tls/443/team")
	// two listeners of one host that agree, and two that disagree on each field
	_, second := device()
	signIn(listener, accounts, required, true, "agree", "tls/443/agree")
	signIn(second, accounts, required, true, "agree", "tls/443/agree")
	signIn(listener, accounts, ask, true, "audiences", "tls/443/audiences")
	signIn(second, invited, ask, true, "audiences", "tls/443/audiences")
	signIn(listener, accounts, ask, true, "pays", "tls/443/pays")
	signIn(second, accounts, required, true, "pays", "tls/443/pays")
	signIn(listener, accounts, off, true, "routes", "tls/443/routes")
	signIn(second, accounts, off, false, "routes", "tls/443/routes")
	// a public listener beside a members one signs in members alone
	signIn(listener, members, off, false, "mixed", "tls/443/mixed")
	rule(second, public, 0, both, "mixed", "tls/443/mixed")
	parkedId, parked := device()
	view.parked[parkedId] = true
	rule(parked, members, 0, both, "parked", "tls/443/parked")
	// a rule of a sidecar the state does not admit
	strangerAtom := sidecar.NewId().Bytes()
	rows.Atoms = append(rows.Atoms, &protocol.AclAtom{Atom: strangerAtom, SidecarIds: [][]byte{sidecar.NewId().Bytes()}})
	rule(strangerAtom, members, 0, both, "stranger", "tls/443/stranger")

	state, err := sidecar.NewAclState(rows, view)
	if err != nil {
		t.Fatal(err)
	}
	source := NewProjectionEdgeLoginSource(&testExchangeGate{
		status:   sidecar.AclGateLoaded,
		snapshot: &sidecar.AclGateSnapshot{Config: &sidecar.ConfigState{}, Acl: state},
	})
	networkId := server.NewId()
	membersOff := &EdgeEndpoint{Audience: members, VisitorPays: off}
	for _, c := range []struct {
		host     string
		port     int
		endpoint *EdgeEndpoint
	}{
		{host: "web", port: 443, endpoint: membersOff},
		{host: "web", port: 8443},
		{host: "web", port: 8883},
		{host: "web", port: 5671},
		{host: "api", port: 8443, endpoint: membersOff},
		{host: "api", port: 443},
		{host: "mq", port: 8883, endpoint: &EdgeEndpoint{Audience: membersDevice, VisitorPays: off}},
		{host: "mq", port: 443},
		{host: "split", port: 8443, endpoint: membersOff},
		{host: "split", port: 443},
		{host: "v2.docs", port: 443, endpoint: membersOff},
		{host: "v2.docs", port: 8443, endpoint: membersOff},
		{host: "v2.docs", port: 5671, endpoint: membersOff},
		{host: "docs", port: 443},
		{host: "public", port: 443},
		{host: "public", port: 8443},
		{host: "old", port: 443},
		{host: "no-listen", port: 443},
		{host: "shop", port: 443, endpoint: &EdgeEndpoint{Audience: accounts, VisitorPays: ask, OpenRoutes: true}},
		{host: "club", port: 443, endpoint: &EdgeEndpoint{Audience: invited, VisitorPays: required}},
		{host: "team", port: 443, endpoint: &EdgeEndpoint{Audience: members, VisitorPays: ask}},
		{host: "agree", port: 443, endpoint: &EdgeEndpoint{Audience: accounts, VisitorPays: required, OpenRoutes: true}},
		{host: "audiences", port: 443, endpoint: &EdgeEndpoint{Audience: members, VisitorPays: ask, OpenRoutes: true}},
		{host: "pays", port: 443, endpoint: &EdgeEndpoint{Audience: accounts, VisitorPays: off, OpenRoutes: true}},
		{host: "routes", port: 443, endpoint: &EdgeEndpoint{Audience: accounts, VisitorPays: off}},
		{host: "mixed", port: 443, endpoint: membersOff},
		{host: "parked", port: 443},
		{host: "stranger", port: 443},
		{host: "other", port: 443},
		// no tlsedge port, whatever the rules take
		{host: "v2.docs", port: 9443},
		{host: "v2.docs", port: 0},
		{host: "v2.docs", port: -443},
		{host: "", port: 443},
		{host: "*.docs", port: 443},
	} {
		endpoint := AclEdgeEndpointGrant(state, c.host, c.port, now)
		if (endpoint == nil) != (c.endpoint == nil) || (endpoint != nil && *endpoint != *c.endpoint) {
			t.Errorf("%s on %d: endpoint %+v, want %+v", c.host, c.port, endpoint, c.endpoint)
		}
		sourced, err := source.EdgeEndpoint(t.Context(), networkId, c.host, c.port, now)
		if err != nil || (sourced == nil) != (c.endpoint == nil) || (sourced != nil && *sourced != *c.endpoint) {
			t.Fatalf("published %s at %d: %+v, %v", c.host, c.port, sourced, err)
		}
	}
	connect.AssertEqual(t, AclEdgeEndpointGrant(nil, "web", 443, now) == nil, true)
}

// Community's edge login (storage-community-edge-login; D-TLS-16, D-TEAM-38, owner decision 816): a network whose log
// is in a local store has no projection or grant at api, so its endpoints are its names alone, and the visitor_pays its
// front's request states; Pro's twin, whose log is api's, still needs its grant, and its front's statement counts for
// nothing.

// The test's origins, resolved from a map as testEdgeLoginSource's are, over the projection source's own endpoints: a
// local network's CommunityEdgeEndpoint, any other's what the gate's verified state publishes.
type testCommunityEdgeLoginSource struct {
	*testEdgeLoginSource
	projection EdgeLoginSource
}

func (self *testCommunityEdgeLoginSource) EdgeEndpoint(ctx context.Context, networkId server.Id, host string, port int, now time.Time) (*EdgeEndpoint, error) {
	return self.projection.EdgeEndpoint(ctx, networkId, host, port, now)
}

func installTestCommunityEdgeLoginSource(t testing.TB, gate ExchangeGate) *testCommunityEdgeLoginSource {
	t.Helper()
	source := &testCommunityEdgeLoginSource{testEdgeLoginSource: newTestEdgeLoginSource(), projection: NewProjectionEdgeLoginSource(gate)}
	SetEdgeLoginSource(source)
	t.Cleanup(func() { SetEdgeLoginSource(nil) })
	return source
}

// A loaded gate whose verified state publishes tls/443/<host> to members with visitorPays for each host.
func testEdgeGrantGate(t testing.TB, visitorPays protocol.AclVisitorPays, hosts ...string) *testExchangeGate {
	t.Helper()
	view := &testEdgeAclView{memberId: sidecar.NewId(), sidecars: map[sidecar.Id]*sidecar.AclSidecar{}, parked: map[sidecar.Id]bool{}}
	sidecarId := sidecar.NewId()
	view.sidecars[sidecarId] = &sidecar.AclSidecar{
		Row:      &bridge.SidecarRow{SidecarId: sidecarId.Bytes(), AdmittedAt: 1},
		MemberId: view.memberId,
	}
	atom := sidecar.NewId().Bytes()
	rows := &protocol.AclRows{
		HasDocument: true,
		Atoms:       []*protocol.AclAtom{{Atom: atom, SidecarIds: [][]byte{sidecarId.Bytes()}}},
	}
	for _, host := range hosts {
		rows.Rules = append(rows.Rules, &protocol.AclRule{
			RuleId:      sidecar.NewId().Bytes(),
			SrcAtoms:    [][]byte{atom},
			Audience:    protocol.AclAudience_ACL_AUDIENCE_MEMBERS,
			Actions:     []uint32{uint32(protocol.AclAction_ACL_ACTION_PUBLISH), uint32(protocol.AclAction_ACL_ACTION_LISTEN)},
			Targets:     []*protocol.AclTarget{{PublicName: host}, {PublicName: "tls/443/" + host}},
			VisitorPays: visitorPays,
		})
	}
	state, err := sidecar.NewAclState(rows, view)
	if err != nil {
		t.Fatal(err)
	}
	return &testExchangeGate{status: sidecar.AclGateLoaded, snapshot: &sidecar.AclGateSnapshot{Config: &sidecar.ConfigState{}, Acl: state}}
}

// Community's rule on for the test (model.NetworkLogLocalSettings.CommunityLocal), with api holding entry 0 of every
// hosted network's log: a Community network's log is then local and a compute plan's api's.
func installTestCommunityLocal(t testing.TB) {
	t.Helper()
	t.Cleanup(model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{CommunityLocal: true}))
	t.Cleanup(model.Testing_SetNetworkLogHasGenesis(func(context.Context, server.Id) (bool, error) {
		return true, nil
	}))
}

// The network put on a compute plan, whose log and store are hosted: the plan and its Pro balance in their window now,
// its entitlement refreshed.
func testEdgeProNetwork(t testing.TB, ctx context.Context, networkId server.Id) {
	t.Helper()
	now := server.NowUtc()
	model.AddTransferBalance(ctx, &model.TransferBalance{
		NetworkId:             networkId,
		StartTime:             now.Add(-time.Hour),
		EndTime:               now.Add(30 * 24 * time.Hour),
		StartBalanceByteCount: 1024,
		BalanceByteCount:      1024,
		Pro:                   true,
	})
	model.Testing_SetNetworkComputePlan(ctx, networkId, sidecarmodel.ComputeTierLevelMini, sidecarmodel.ComputeTierStateActive, now.Add(-time.Hour))
	connect.AssertEqual(t, model.NetworkTierOfFresh(ctx, networkId), model.NetworkTierPro)
}

// A Community endpoint signs in on the network's names alone, whatever any projection holds: a host no grant names and
// the apex sign the owner in, and a platform host, another network's member and a scope host do not. A compute plan's
// twin, under the same verified state, still needs the grant: the host its grant names signs in, and the one it does
// not is no client. With the rule off the Community network takes the projection, as before; and a code minted on a name alone
// redeems nothing once the network's log is api's and no grant names the host.
func TestEdgeLoginCommunityEndpointSignsInOnItsNamesAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		installTestSignerKeys(t)
		source := installTestCommunityEdgeLoginSource(t, testEdgeGrantGate(t, protocol.AclVisitorPays_ACL_VISITOR_PAYS_OFF, "web"))
		installTestCommunityLocal(t)
		communityId, owner := testEdgeNetwork(t, ctx)
		proId, proOwner := testEdgeNetwork(t, ctx)
		testEdgeProNetwork(t, ctx, proId)
		connect.AssertEqual(t, model.NetworkTierOfFresh(ctx, communityId), model.NetworkTierFree)

		communityWeb := source.add("web.comm1.root.example", communityId, "web", false)
		communityBlog := source.add("blog.comm1.root.example", communityId, "blog", false)
		communityApex := source.add("comm1.root.example", communityId, "@", false)
		communityMtaSts := source.add("mta-sts.comm1.root.example", communityId, "mta-sts", false)
		communityMail := source.add("mail.comm1.root.example", communityId, "mail", false)
		communityScope := source.add("web.ops.comm1.root.example", communityId, "web.ops", false)
		proWeb := source.add("web.pro1.root.example", proId, "web", false)
		proBlog := source.add("blog.pro1.root.example", proId, "blog", false)

		signIn := func(origin string, user *AuthorizingUser, nonce string, local bool) *EdgeIdTokenClaims {
			t.Helper()
			client, err := GetClient(ctx, origin)
			if err != nil {
				t.Fatalf("%s is no client: %v", origin, err)
			}
			connect.AssertEqual(t, client.ClientType, ClientTypeEdge)
			code, err := Authorize(ctx, testEdgeRequest(origin, nonce), user)
			if err != nil {
				t.Fatalf("%s: %v", origin, err)
			}
			scopes := []string{EdgeScopeOpenid}
			if local {
				scopes = append(scopes, edgeVisitorPaysScopePrefix)
			}
			connect.AssertEqual(t, testEdgeCodeScopes(t, ctx, code), scopes)
			response, err := testEdgeRedeem(ctx, origin, code)
			if err != nil {
				t.Fatalf("%s: %v", origin, err)
			}
			claims, err := VerifyEdgeIdToken(response.IdToken, origin, nonce, server.NowUtc())
			if err != nil {
				t.Fatal(err)
			}
			if local {
				if claims.NetworkName != "" || claims.UrUserId == nil || *claims.UrUserId != user.UserId {
					t.Fatal("the local token must authorize membership only")
				}
			} else if claims.NetworkName == "" {
				t.Fatal("the hosted token lost its network name")
			}
			connect.AssertEqual(t, response.ChargeGrant, "")
			return claims
		}
		refused := func(origin string, user *AuthorizingUser) {
			t.Helper()
			_, err := GetClient(ctx, origin)
			connect.AssertEqual(t, errors.Is(err, ErrEdgeOriginRefused), true)
			_, err = Authorize(ctx, testEdgeRequest(origin, "nonce"), user)
			connect.AssertEqual(t, errors.Is(err, ErrEdgeOriginRefused), true)
		}

		// the Community network's names, the one the state would grant and the ones it grants nothing
		for _, origin := range []string{communityWeb, communityBlog, communityApex} {
			claims := signIn(origin, owner, "nonce-"+origin, true)
			connect.AssertEqual(t, claims.Subject, owner.UserId.String())
			connect.AssertEqual(t, claims.NetworkId, communityId)
			connect.AssertEqual(t, claims.Audience[0], origin)
		}
		// on 8443 as on 443, each its own origin
		signIn(communityBlog+":8443", owner, "nonce-ported", true)
		// the platform's hosts and a scope host are no names of the network's front
		for _, origin := range []string{communityMtaSts, communityMail, communityScope} {
			refused(origin, owner)
		}
		// members, the closed reading: another network's owner is refused
		_, err := Authorize(ctx, testEdgeRequest(communityBlog, "nonce"), proOwner)
		connect.AssertEqual(t, errors.Is(err, ErrEdgeVisitorRefused), true)

		// Pro's twin: the granted host signs in, the other is no client
		claims := signIn(proWeb, proOwner, "nonce-pro", false)
		connect.AssertEqual(t, claims.NetworkId, proId)
		refused(proBlog, proOwner)

		// the rule off: every network takes its projection, as before
		restore := model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{CommunityLocal: false})
		refused(communityBlog, owner)
		signIn(communityWeb, owner, "nonce-off", false)
		hostedCode, err := Authorize(ctx, testEdgeRequest(communityWeb, "nonce-hosted"), owner)
		if err != nil {
			t.Fatal(err)
		}
		restore()
		if response, err := testEdgeRedeem(ctx, communityWeb, hostedCode); response != nil || !errors.Is(err, ErrInvalidCode) {
			t.Fatal("a hosted code crossed into local policy")
		}

		// a code minted on a name alone, its network then Pro, its log api's: the redemption reads the grant, which
		// names no blog
		code, err := Authorize(ctx, testEdgeRequest(communityBlog, "nonce-upgrade"), owner)
		if err != nil {
			t.Fatal(err)
		}
		localCode, err := Authorize(ctx, testEdgeRequest(communityWeb, "nonce-local"), owner)
		if err != nil {
			t.Fatal(err)
		}
		testEdgeProNetwork(t, ctx, communityId)
		_, err = testEdgeRedeem(ctx, communityBlog, code)
		connect.AssertEqual(t, errors.Is(err, ErrEdgeOriginRefused), true)
		if response, err := testEdgeRedeem(ctx, communityWeb, localCode); response != nil || !errors.Is(err, ErrInvalidCode) {
			t.Fatal("a local code could gain hosted claims")
		}
		signIn(communityWeb, owner, "nonce-upgraded", false)
	})
}

// A Community endpoint's visitor_pays is its front's statement (ur_visitor_pays; QD-1712), which the code carries to
// its redemption: none is off, where accept_charge is malformed; ask asks; required is a condition of entry, and an
// accepted charge's grant names required; and any other word, off spelled out among them, is refused. The consent page
// reads the same statement. Pro's twin reads its grant alone: its off stands whatever its front states, a malformed
// statement included.
func TestEdgeLoginCommunityVisitorPaysIsTheFrontsStatement(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		installTestSignerKeys(t)
		source := installTestCommunityEdgeLoginSource(t, testEdgeGrantGate(t, protocol.AclVisitorPays_ACL_VISITOR_PAYS_OFF, "shop"))
		installTestCommunityLocal(t)
		communityId, owner := testEdgeNetwork(t, ctx)
		proId, proOwner := testEdgeNetwork(t, ctx)
		testEdgeProNetwork(t, ctx, proId)
		community := source.add("shop.comm1.root.example", communityId, "shop", false)
		pro := source.add("shop.pro1.root.example", proId, "shop", false)
		accepted, declined := true, false
		request := func(origin string, stated string, acceptCharge *bool) *AuthorizationRequest {
			request := testEdgeRequest(origin, "nonce")
			request.UrVisitorPays = stated
			request.AcceptCharge = acceptCharge
			return request
		}
		authorize := func(origin string, user *AuthorizingUser, stated string, acceptCharge *bool) (string, error) {
			return Authorize(ctx, request(origin, stated, acceptCharge), user)
		}
		describe := func(stated string) (*ConsentResult, error) {
			resolved, _, err := resolveEdgeOrigin(ctx, community)
			if err != nil {
				t.Fatal(err)
			}
			return describeEdgeConsent(ctx, resolved, request(community, stated, nil), owner, "")
		}

		// the consent page, before any sign-in is remembered
		result, err := describe("ask")
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.VisitorPays, "ask")
		connect.AssertEqual(t, result.EdgeAudience, EdgeAudienceMembers)
		connect.AssertEqual(t, result.AcceptChargeUnavailable, !server.SidecarMg5Linked())
		connect.AssertEqual(t, result.ConsentRequired, server.SidecarMg5Linked())
		result, err = describe("")
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.VisitorPays, "")
		connect.AssertEqual(t, result.ConsentRequired, false)
		result, err = describe("required")
		if !server.SidecarMg5Linked() {
			// a binary that cannot write a grant's row issues none, and a site that requires one signs no one in
			connect.AssertEqual(t, errors.Is(err, ErrEdgeAcceptChargeUnavailable), true)
		} else {
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, result.VisitorPays, "required")
		}

		// none stated: off
		_, err = authorize(community, owner, "", &accepted)
		connect.AssertEqual(t, errors.Is(err, ErrInvalidRequest), true)
		code, err := authorize(community, owner, "", nil)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, testEdgeCodeScopes(t, ctx, code), []string{EdgeScopeOpenid, edgeVisitorPaysScopePrefix})

		// a word outside the front's grammar
		for _, stated := range []string{"off", "Ask", "maybe"} {
			_, err := authorize(community, owner, stated, nil)
			connect.AssertEqual(t, errors.Is(err, ErrInvalidRequest), true)
		}

		// ask: declining signs in with no charge, the code carrying the front's word to the redemption
		code, err = authorize(community, owner, "ask", &declined)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, testEdgeCodeScopes(t, ctx, code), []string{EdgeScopeOpenid, edgeVisitorPaysScopePrefix + "ask"})
		response, err := testEdgeRedeem(ctx, community, code)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, response.ChargeGrant, "")

		// required: no entry without the charge
		for _, acceptCharge := range []*bool{nil, &declined} {
			_, err := authorize(community, owner, "required", acceptCharge)
			connect.AssertEqual(t, errors.Is(err, ErrEdgeAcceptChargeRequired), true)
		}
		code, err = authorize(community, owner, "required", &accepted)
		if !server.SidecarMg5Linked() {
			connect.AssertEqual(t, errors.Is(err, ErrEdgeAcceptChargeUnavailable), true)
		} else {
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, testEdgeCodeScopes(t, ctx, code), []string{EdgeScopeOpenid, edgeVisitorPaysScopePrefix + "required", edgeAcceptChargeScope})
			response, err := testEdgeRedeem(ctx, community, code)
			if err != nil {
				t.Fatal(err)
			}
			claims, err := sidecar.VerifyTlsChargeGrant(response.ChargeGrant, testChargeVerifierKeys(t), server.NowUtc(), nil)
			if err != nil {
				t.Fatal(err)
			}
			connect.AssertEqual(t, claims.VisitorPays, sidecar.TlsChargeVisitorPaysRequired)
			connect.AssertEqual(t, server.Id(claims.EndpointNetworkId), communityId)
			connect.AssertEqual(t, claims.Host, "shop.comm1.root.example")
			connect.AssertEqual(t, model.GetTlsSignIn(ctx, owner.UserId, community).AcceptCharge, true)
		}

		// Pro's twin: its grant's off, whatever its front states
		for _, stated := range []string{"", "ask", "required", "maybe"} {
			_, err := authorize(pro, proOwner, stated, &accepted)
			connect.AssertEqual(t, errors.Is(err, ErrInvalidRequest), true)
			code, err := authorize(pro, proOwner, stated, nil)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, testEdgeCodeScopes(t, ctx, code), []string{EdgeScopeOpenid})
		}
	})
}

func TestEdgeLoginCommunityChargeRequiresFreshConsentAfterUpgrade(t *testing.T) {
	if !server.SidecarMg5Linked() {
		t.Skip("charge-grant rows require sidecar_pending")
	}
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		installTestSignerKeys(t)
		installTestCommunityLocal(t)
		gate := &testExchangeGate{status: sidecar.AclGateLoaded}
		source := installTestCommunityEdgeLoginSource(t, gate)
		accepted := true
		for _, c := range []struct {
			stated string
			paid   protocol.AclVisitorPays
		}{
			{sidecar.TlsChargeVisitorPaysAsk, protocol.AclVisitorPays_ACL_VISITOR_PAYS_REQUIRED},
			{sidecar.TlsChargeVisitorPaysRequired, protocol.AclVisitorPays_ACL_VISITOR_PAYS_ASK},
		} {
			gate.snapshot = testEdgeGrantGate(t, c.paid, "shop").snapshot
			networkId, owner := testEdgeNetwork(t, ctx)
			origin := source.add("shop.comm-"+c.stated+".root.example", networkId, "shop", false)
			request := testEdgeRequest(origin, "nonce")
			request.UrVisitorPays = c.stated
			request.AcceptCharge = &accepted
			code, err := Authorize(ctx, request, owner)
			if err != nil || len(testChargeSeal(t, ctx, code)) == 0 {
				t.Fatalf("authorizing Community %s: %v", c.stated, err)
			}

			testEdgeProNetwork(t, ctx, networkId)
			if response, err := testEdgeRedeem(ctx, origin, code); response != nil || !errors.Is(err, ErrInvalidCode) {
				t.Fatalf("Community %s redeemed under hosted %v", c.stated, c.paid)
			}
			if grants := model.ListTlsChargeGrants(ctx, owner.UserId, networkId, server.NowUtc()); len(grants) != 0 {
				t.Fatalf("stale Community %s consent issued %d grants", c.stated, len(grants))
			}
			if signIn := model.GetTlsSignIn(ctx, owner.UserId, origin); signIn != nil {
				t.Fatal("stale Community consent was remembered")
			}

			request.UrVisitorPays = ""
			code, err = Authorize(ctx, request, owner)
			if err != nil {
				t.Fatal(err)
			}
			response, err := testEdgeRedeem(ctx, origin, code)
			if err != nil {
				t.Fatal(err)
			}
			claims, err := sidecar.VerifyTlsChargeGrant(response.ChargeGrant, testChargeVerifierKeys(t), server.NowUtc(), nil)
			if err != nil {
				t.Fatal(err)
			}
			connect.AssertEqual(t, claims.VisitorPays, (&EdgeEndpoint{VisitorPays: c.paid}).visitorPaysText())
		}
	})
}

// The projection source reads the Community rule first, fresh, for each endpoint: a local network's endpoint, through
// a downgrade's grace too, is CommunityEdgeEndpoint's with no projection loaded and none asked for; a read that fails
// answers its error, on which the issuer refuses the origin, never a guessed endpoint; and any other network takes its
// verified state, refused while none is loaded, which asks the cache to load it.
func TestEdgeLoginSourceCommunityAsksNoProjection(t *testing.T) {
	now := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	communityId, graceId, proId, failingId := server.NewId(), server.NewId(), server.NewId(), server.NewId()
	readFailed := errors.New("the tier did not read")
	previous := edgeLoginNetworkLogLocal
	edgeLoginNetworkLogLocal = func(ctx context.Context, networkId server.Id) (bool, bool, error) {
		switch networkId {
		case communityId:
			return true, false, nil
		case graceId:
			return true, true, nil
		case failingId:
			return false, false, readFailed
		default:
			return false, false, nil
		}
	}
	t.Cleanup(func() { edgeLoginNetworkLogLocal = previous })
	gate := &testExchangeGate{status: sidecar.AclGateNotLoaded}
	source := installTestCommunityEdgeLoginSource(t, gate)
	local := EdgeEndpoint{Audience: protocol.AclAudience_ACL_AUDIENCE_MEMBERS, VisitorPays: protocol.AclVisitorPays_ACL_VISITOR_PAYS_OFF, Local: true}

	for _, networkId := range []server.Id{communityId, graceId} {
		endpoint, err := source.EdgeEndpoint(t.Context(), networkId, "web", 443, now)
		if err != nil || endpoint == nil || *endpoint != local {
			t.Fatalf("a local network's endpoint %+v, %v", endpoint, err)
		}
	}
	connect.AssertEqual(t, len(gate.changed), 0)

	_, err := source.EdgeEndpoint(t.Context(), failingId, "web", 443, now)
	connect.AssertEqual(t, errors.Is(err, readFailed), true)
	failing := source.add("web.fail1.root.example", failingId, "web", false)
	_, err = GetClient(t.Context(), failing)
	connect.AssertEqual(t, errors.Is(err, ErrEdgeOriginRefused), true)
	connect.AssertEqual(t, errors.Is(err, readFailed), true)
	connect.AssertEqual(t, len(gate.changed), 0)

	_, err = source.EdgeEndpoint(t.Context(), proId, "web", 443, now)
	connect.AssertEqual(t, errors.Is(err, ErrExchangeUnavailable), true)
	connect.AssertEqual(t, gate.changed, []sidecar.Id{sidecar.Id(proId)})
}

// CommunityEdgeEndpoint answers a host a tls/ registration takes as written, the apex included, on each of the four
// ports: members, visitors paying off until a statement is read, and Local; and none for a scope host, the platform's
// hosts, a wildcard, an empty or uncanonical host and any other port. A Local endpoint takes the front's statement,
// ask, required or none for off, and refuses any other word, never changing the endpoint it was given; an endpoint a
// grant answered reads nothing of a statement.
func TestEdgeEndpointOfACommunityNetwork(t *testing.T) {
	members := protocol.AclAudience_ACL_AUDIENCE_MEMBERS
	off, ask, required := protocol.AclVisitorPays_ACL_VISITOR_PAYS_OFF, protocol.AclVisitorPays_ACL_VISITOR_PAYS_ASK, protocol.AclVisitorPays_ACL_VISITOR_PAYS_REQUIRED
	local := &EdgeEndpoint{Audience: members, VisitorPays: off, Local: true}
	for _, c := range []struct {
		host     string
		port     int
		endpoint *EdgeEndpoint
	}{
		{host: "web", port: 443, endpoint: local},
		{host: "web", port: 8443, endpoint: local},
		{host: "web", port: 8883, endpoint: local},
		{host: "web", port: 5671, endpoint: local},
		{host: "@", port: 443, endpoint: local},
		{host: "shop-2", port: 443, endpoint: local},
		{host: "web", port: 9443},
		{host: "web", port: 80},
		{host: "web", port: 0},
		{host: "web", port: -443},
		{host: "", port: 443},
		{host: "*", port: 443},
		{host: "*.docs", port: 443},
		{host: "v2.docs", port: 443},
		{host: "Web", port: 443},
		{host: "we/b", port: 443},
		{host: "b", port: 443},
		{host: "mx", port: 443},
		{host: "mail", port: 443},
		{host: "mta-sts", port: 443},
	} {
		endpoint := CommunityEdgeEndpoint(c.host, c.port)
		if (endpoint == nil) != (c.endpoint == nil) || (endpoint != nil && *endpoint != *c.endpoint) {
			t.Errorf("%q on %d: endpoint %+v, want %+v", c.host, c.port, endpoint, c.endpoint)
		}
	}

	for _, c := range []struct {
		stated      string
		visitorPays protocol.AclVisitorPays
	}{
		{stated: "", visitorPays: off},
		{stated: sidecar.TlsChargeVisitorPaysAsk, visitorPays: ask},
		{stated: sidecar.TlsChargeVisitorPaysRequired, visitorPays: required},
	} {
		stated, err := local.withStatement(c.stated)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, *stated, EdgeEndpoint{Audience: members, VisitorPays: c.visitorPays, Local: true})
	}
	for _, word := range []string{"off", "ASK", " ask", "required ", "true"} {
		_, err := local.withStatement(word)
		connect.AssertEqual(t, errors.Is(err, ErrInvalidRequest), true)
	}
	connect.AssertEqual(t, *local, EdgeEndpoint{Audience: members, VisitorPays: off, Local: true})

	granted := &EdgeEndpoint{Audience: protocol.AclAudience_ACL_AUDIENCE_ACCOUNTS, VisitorPays: off, OpenRoutes: true}
	for _, word := range []string{"", "ask", "required", "maybe"} {
		stated, err := granted.withStatement(word)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, stated, granted)
	}
}

// The consent page passes the front's ur_visitor_pays through unchanged, as the authorization request's UrVisitorPays,
// and an edge sign-in that carries it is still one.
func TestEdgeConsentRequestCarriesTheCommunityStatement(t *testing.T) {
	origin := "https://shop.comm1.root.example"
	edge := ConsentRequest{
		ClientId:            origin,
		RedirectUri:         origin + EdgeCallbackPath,
		ResponseType:        "code",
		Scope:               EdgeScopeOpenid,
		CodeChallenge:       testCodeChallenge(),
		CodeChallengeMethod: PkceMethodS256,
		Nonce:               "nonce",
		UrVisitorPays:       sidecar.TlsChargeVisitorPaysRequired,
	}
	raw, err := json.Marshal(edge)
	if err != nil {
		t.Fatal(err)
	}
	connect.AssertEqual(t, strings.Contains(string(raw), `"ur_visitor_pays":"required"`), true)
	var reread ConsentRequest
	if err := json.Unmarshal(raw, &reread); err != nil {
		t.Fatal(err)
	}
	connect.AssertEqual(t, reread.authorizationRequest().UrVisitorPays, sidecar.TlsChargeVisitorPaysRequired)
	connect.AssertEqual(t, IsEdgeSignInRequest(httptest.NewRequest(http.MethodPost, "/oauth/authorize", strings.NewReader(string(raw)))), true)

	// none stated is left out
	edge.UrVisitorPays = ""
	raw, err = json.Marshal(edge)
	if err != nil {
		t.Fatal(err)
	}
	connect.AssertEqual(t, strings.Contains(string(raw), "ur_visitor_pays"), false)
}
