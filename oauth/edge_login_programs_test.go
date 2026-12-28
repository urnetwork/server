// Unproved sharing policy must grant no audience, including on a Team network.
package oauth

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

// A wildcard and a syntactically valid hash without current member
// consent do not identify a program host on Community (QD-1984).
func TestEdgeEndpointShareHostNoneWithoutEvidence(t *testing.T) {
	for _, host := range []string{"programs-xzc4wjqf", "programs-short", "programs-xzc4wjqf.design"} {
		if CommunityEdgeEndpoint(host, 443) != nil {
			t.Fatal("issued a default audience for an unproved member host")
		}
	}
}

// The issuer and listener compare the same exact evidence without
// consulting a visitor's account or making any connection.
func testProgramShareEndpoint(t *testing.T, mode protocol.ProgramsShareMode) (*sidecar.ProgramShareEvidence, string) {
	t.Helper()
	member := sidecar.NewId()
	label, err := sidecar.ProgramCommunityShareHost(member, sidecar.StorageStoreRef{Mode: sidecar.StorageModeHosted}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return &sidecar.ProgramShareEvidence{Member: member, Mode: mode}, label
}

// Under anyone the host takes accounts, the widest any of its shares may
// ask, and each sign-in the narrower of that and what its request asks:
// members where it asks none or says any other word. Visitors pay nothing.
func TestEdgeEndpointShareHostTakesAccounts(t *testing.T) {
	evidence, host := testProgramShareEndpoint(t, protocol.ProgramsShareMode_PROGRAMS_SHARE_MODE_ANYONE)
	endpoint := programShareAudience(evidence, host)
	if endpoint == nil || endpoint.Audience != protocol.AclAudience_ACL_AUDIENCE_ACCOUNTS ||
		endpoint.VisitorPays != protocol.AclVisitorPays_ACL_VISITOR_PAYS_OFF || !endpoint.OpenRoutes || endpoint.Local || !endpoint.ProgramShare {
		t.Fatal(endpoint)
	}
	for _, asked := range []string{"", "members", "accounts", "Accounts", " accounts", "accounts,members", "invited", "public"} {
		want := protocol.AclAudience_ACL_AUDIENCE_MEMBERS
		if asked == "accounts" {
			want = protocol.AclAudience_ACL_AUDIENCE_ACCOUNTS
		}
		if signIn := endpoint.withAudience(asked); signIn.Audience != want || !signIn.ProgramShare || !signIn.OpenRoutes {
			t.Errorf("asked %q: %+v", asked, signIn)
		}
	}
	if endpoint.Audience != protocol.AclAudience_ACL_AUDIENCE_ACCOUNTS {
		t.Fatal("a sign-in changed the endpoint it was given")
	}
	if programShareAudience(evidence, host+".design") != nil {
		t.Fatal("a host acquired a scope without a binding")
	}
}

// A Team's scoped host is for members of that Team.
func TestEdgeEndpointShareHostTakesMembersUnderTeam(t *testing.T) {
	evidence, host := testProgramShareEndpoint(t, protocol.ProgramsShareMode_PROGRAMS_SHARE_MODE_TEAM)
	evidence.Scoped = true
	evidence.Scope = sidecar.AclScope{MemberId: evidence.Member, Label: "design"}
	endpoint := programShareAudience(evidence, host+".design")
	if endpoint == nil || endpoint.Audience != protocol.AclAudience_ACL_AUDIENCE_MEMBERS ||
		endpoint.VisitorPays != protocol.AclVisitorPays_ACL_VISITOR_PAYS_OFF {
		t.Fatal(endpoint)
	}
	for _, asked := range []string{"", "members", "accounts"} {
		if signIn := endpoint.withAudience(asked); signIn.Audience != protocol.AclAudience_ACL_AUDIENCE_MEMBERS {
			t.Errorf("asked %q under team: %+v", asked, signIn)
		}
	}
	if programShareAudience(evidence, host) != nil {
		t.Fatal("a scoped host acquired a second audience")
	}
}

// ur_audience is a program share host's alone: at any other endpoint, whoever
// answers it, the sign-in's audience stays the grant's or the local network's.
func TestEdgeEndpointReadsNoAskedAudienceElsewhere(t *testing.T) {
	for _, endpoint := range []*EdgeEndpoint{
		{Audience: protocol.AclAudience_ACL_AUDIENCE_MEMBERS},
		{Audience: protocol.AclAudience_ACL_AUDIENCE_MEMBERS_DEVICE},
		{Audience: protocol.AclAudience_ACL_AUDIENCE_ACCOUNTS, OpenRoutes: true},
		{Audience: protocol.AclAudience_ACL_AUDIENCE_INVITED},
		{Audience: protocol.AclAudience_ACL_AUDIENCE_MEMBERS, Local: true},
	} {
		for _, asked := range []string{"", "members", "accounts", "invited", "public"} {
			if signIn := endpoint.withAudience(asked); signIn != endpoint {
				t.Errorf("asked %q: %+v from %+v", asked, signIn, endpoint)
			}
		}
	}
}

// The share host of the origin's network under mode, as the projection's source answers it.
func testEdgeProgramShareEndpoint(t testing.TB, mode protocol.ProgramsShareMode) *EdgeEndpoint {
	t.Helper()
	member := sidecar.NewId()
	host, err := sidecar.ProgramCommunityShareHost(member, sidecar.StorageStoreRef{Mode: sidecar.StorageModeHosted}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return programShareAudience(&sidecar.ProgramShareEvidence{Member: member, Mode: mode}, host)
}

// request with the audience it asks, through the JSON the consent page posts.
func testEdgeRequestAsking(t testing.TB, origin string, nonce string, asked string) *AuthorizationRequest {
	t.Helper()
	raw, err := json.Marshal(&ConsentRequest{
		ClientId: origin, RedirectUri: origin + EdgeCallbackPath, ResponseType: "code", Scope: EdgeScopeOpenid, State: "opaque-state",
		CodeChallenge: testCodeChallenge(), CodeChallengeMethod: PkceMethodS256, Nonce: nonce, UrAudience: asked,
	})
	if err != nil {
		t.Fatal(err)
	}
	var consent ConsentRequest
	if err := json.Unmarshal(raw, &consent); err != nil {
		t.Fatal(err)
	}
	return consent.authorizationRequest()
}

// At a share host the token is of the narrower of what the request asks and the network's setting, and says so in
// ur_audience: a member asking members gets a membership's, an account asking accounts its own network's, and an account
// asking members, or nothing, is refused. Under team accounts gets no one but a member in, with a membership's token.
func TestEdgeLoginShareHostTakesTheNarrowerAudience(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		installTestSignerKeys(t)
		source := installTestEdgeLoginSource(t)
		networkId, owner := testEdgeNetwork(t, ctx)
		visitorNetworkId, visitor := testEdgeNetwork(t, ctx)
		origin := source.add("programs-abcdefgh.net1.root.example", networkId, "programs-abcdefgh", false)
		anyone, team := protocol.ProgramsShareMode_PROGRAMS_SHARE_MODE_ANYONE, protocol.ProgramsShareMode_PROGRAMS_SHARE_MODE_TEAM

		for _, c := range []struct {
			mode  protocol.ProgramsShareMode
			asked string
			// what the token says for a member and for another account, "" for a refusal
			member  string
			account string
		}{
			{mode: anyone, asked: "accounts", member: "accounts", account: "accounts"},
			{mode: anyone, asked: "members", member: "members"},
			{mode: anyone, asked: "", member: "members"},
			{mode: anyone, asked: "everyone", member: "members"},
			{mode: team, asked: "accounts", member: "members"},
			{mode: team, asked: "members", member: "members"},
			{mode: team, asked: "", member: "members"},
		} {
			source.setEndpoint(networkId, "programs-abcdefgh", 443, testEdgeProgramShareEndpoint(t, c.mode))
			for _, who := range []struct {
				user      *AuthorizingUser
				networkId server.Id
				want      string
			}{{owner, networkId, c.member}, {visitor, visitorNetworkId, c.account}} {
				request := testEdgeRequestAsking(t, origin, "nonce", c.asked)
				if who.want == "" {
					if _, err := Authorize(ctx, request, who.user); !errors.Is(err, ErrEdgeVisitorRefused) {
						t.Errorf("%v asked %q: another account got %v", c.mode, c.asked, err)
					}
					continue
				}
				claims, _ := testEdgeSignIn(t, ctx, origin, request, who.user)
				if claims.UrAudience != who.want || claims.Subject != who.user.UserId.String() || claims.NetworkId != who.networkId ||
					(claims.UrUserId != nil) != (who.want == "members") {
					t.Errorf("%v asked %q: claims %+v, want %s", c.mode, c.asked, claims, who.want)
				}
			}
		}

		source.setEndpoint(networkId, "programs-abcdefgh", 443, testEdgeProgramShareEndpoint(t, protocol.ProgramsShareMode_PROGRAMS_SHARE_MODE_OFF))
		for _, user := range []*AuthorizingUser{owner, visitor} {
			_, err := Authorize(ctx, testEdgeRequestAsking(t, origin, "nonce", "accounts"), user)
			connect.AssertEqual(t, errors.Is(err, ErrEdgeOriginRefused), true)
		}
	})
}

// A setting changed between the code and its redemption counts as it stands then: an account's code redeems nothing
// once the network takes members alone or shares nothing, and a member's code stays a member's when it widens.
func TestEdgeLoginShareHostCodeFollowsTheSetting(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		installTestSignerKeys(t)
		source := installTestEdgeLoginSource(t)
		networkId, owner := testEdgeNetwork(t, ctx)
		_, visitor := testEdgeNetwork(t, ctx)
		origin := source.add("programs-abcdefgh.net1.root.example", networkId, "programs-abcdefgh", false)
		set := func(mode protocol.ProgramsShareMode) {
			source.setEndpoint(networkId, "programs-abcdefgh", 443, testEdgeProgramShareEndpoint(t, mode))
		}
		anyone, team, off := protocol.ProgramsShareMode_PROGRAMS_SHARE_MODE_ANYONE, protocol.ProgramsShareMode_PROGRAMS_SHARE_MODE_TEAM, protocol.ProgramsShareMode_PROGRAMS_SHARE_MODE_OFF
		for _, later := range []protocol.ProgramsShareMode{team, off} {
			for _, user := range []*AuthorizingUser{visitor, owner} {
				set(anyone)
				code, err := Authorize(ctx, testEdgeRequestAsking(t, origin, "nonce", "accounts"), user)
				if err != nil {
					t.Fatal(err)
				}
				set(later)
				if response, err := testEdgeRedeem(ctx, origin, code); err == nil || response != nil {
					t.Errorf("an account's code redeemed under %v", later)
				}
			}
		}
		set(team)
		code, err := Authorize(ctx, testEdgeRequestAsking(t, origin, "nonce", "accounts"), owner)
		if err != nil {
			t.Fatal(err)
		}
		set(anyone)
		response, err := testEdgeRedeem(ctx, origin, code)
		if err != nil {
			t.Fatal(err)
		}
		claims, err := VerifyEdgeIdToken(response.IdToken, origin, "nonce", server.NowUtc())
		if err != nil || claims.UrAudience != "members" || claims.UrUserId == nil {
			t.Errorf("a member's code once any account is allowed: %+v, %v", claims, err)
		}
	})
}

// A request for any other origin that states ur_audience signs in exactly as one without it, and its token names no
// audience: a members site stays closed to another account, and an accounts site's own member signs in as an account.
func TestEdgeLoginAskedAudienceChangesNoOtherOrigin(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		installTestSignerKeys(t)
		source := installTestEdgeLoginSource(t)
		networkId, owner := testEdgeNetwork(t, ctx)
		_, visitor := testEdgeNetwork(t, ctx)
		members := source.add("web.net1.root.example", networkId, "web", true)
		accounts := source.add("shop.net1.root.example", networkId, "shop", false)
		source.setEndpoint(networkId, "shop", 443, testEdgeEndpoint(protocol.AclAudience_ACL_AUDIENCE_ACCOUNTS, protocol.AclVisitorPays_ACL_VISITOR_PAYS_OFF))
		for _, asked := range []string{"", "members", "accounts", "public"} {
			if _, err := Authorize(ctx, testEdgeRequestAsking(t, members, "nonce", asked), visitor); !errors.Is(err, ErrEdgeVisitorRefused) {
				t.Errorf("asked %q, another account at a members site: %v", asked, err)
			}
			claims, idToken := testEdgeSignIn(t, ctx, members, testEdgeRequestAsking(t, members, "nonce", asked), owner)
			if _, named := testEdgeTokenKeys(t, idToken)["ur_audience"]; named || claims.UrUserId == nil {
				t.Errorf("asked %q, a member at a members site: %+v", asked, claims)
			}
			for _, user := range []*AuthorizingUser{owner, visitor} {
				claims, idToken := testEdgeSignIn(t, ctx, accounts, testEdgeRequestAsking(t, accounts, "nonce", asked), user)
				if _, named := testEdgeTokenKeys(t, idToken)["ur_audience"]; named || claims.UrUserId != nil || claims.NetworkId != user.NetworkId {
					t.Errorf("asked %q, an account at an accounts site: %+v", asked, claims)
				}
			}
		}
	})
}

// No host under a disabled or unknown policy, even with the right hash.
func TestEdgeEndpointShareHostNoneUnderOff(t *testing.T) {
	evidence, host := testProgramShareEndpoint(t, protocol.ProgramsShareMode_PROGRAMS_SHARE_MODE_OFF)
	if programShareAudience(evidence, host) != nil {
		t.Fatal("issued under off")
	}
	evidence.Mode = protocol.ProgramsShareMode(99)
	if programShareAudience(evidence, host) != nil || programShareAudience(nil, host) != nil {
		t.Fatal("issued without known policy and current evidence")
	}
}
