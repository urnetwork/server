//go:build sidecar_pending

package oauth

// A sign-in that a team's IdP gave, at the origins of the same person's other team (refuseEdgeTeamSignIn, edge_login.go;
// DESIGN.md section 7.6), which needs MG6's tables.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// The team removed the IdP after the sign-in: it still serves that team's origins alone, and does not become the
// person's own, which serves those of every team they are in.
func TestASignInOfARemovedIdpServesItsTeamsOriginsAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, restore := model.Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		personalNetworkId, userId := server.NewId(), server.NewId()
		suffix := strings.ReplaceAll(server.NewId().String(), "-", "")[24:32]
		model.Testing_CreateNetwork(ctx, personalNetworkId, fmt.Sprintf("edge-owner-%s", suffix), userId)
		personal := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: personalNetworkId, UserId: userId})
		create := func(name string) *model.CreateNetworkTeamResult {
			t.Helper()
			created, err := model.Testing_CreateNetworkTeamBeside(&model.CreateNetworkTeamArgs{NetworkName: fmt.Sprintf("%s-%s", name, suffix)}, personal)
			if err != nil || created.Error != nil {
				t.Fatalf("team-create: %v %+v", err, created)
			}
			return created
		}
		// neither team has an IdP by now
		team, other := create("edge-team"), create("edge-other")
		visitor := func(viaIdp bool) *AuthorizingUser {
			credential := session.NewByJwt(*team.NetworkId, userId, "edge-team", false, false)
			credential.MemberId, credential.TeamSso = team.MemberId, viaIdp
			return &AuthorizingUser{UserId: userId, NetworkId: *team.NetworkId, AuthTime: server.NowUtc(), edgeCredential: credential}
		}
		for _, at := range []struct {
			what      string
			networkId server.Id
			viaIdp    bool
			want      error
		}{
			{"the person's own at the team's origin", *team.NetworkId, false, nil},
			{"the person's own at the other team's", *other.NetworkId, false, nil},
			{"the IdP's at the team's origin", *team.NetworkId, true, nil},
			{"the IdP's at the other team's", *other.NetworkId, true, ErrEdgeVisitorRefused},
		} {
			if _, err := edgeMemberSignIn(ctx, at.networkId, visitor(at.viaIdp)); !errors.Is(err, at.want) {
				t.Errorf("%s: %v, want %v", at.what, err, at.want)
			}
		}
	})
}

// The consent page's two approvals of a terminal's sign-in, by the same person: a terminal that they let in once the team
// removed the IdP is still let in as the IdP let them in, and not by a sign-in of the person's own.
func TestATerminalLetInAfterTheIdpWasRemovedIsTheTeamsAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		installUrcliTest(t)
		registerTestSignInRoute()
		SetDeviceAuthorizationStore(NewRedisDeviceAuthorizationStore(DefaultDeviceGrantSettings()))
		defer SetDeviceAuthorizationStore(nil)
		ctx := context.Background()
		_, restore := model.Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		personalNetworkId, userId := server.NewId(), server.NewId()
		suffix := strings.ReplaceAll(server.NewId().String(), "-", "")[24:32]
		model.Testing_CreateNetwork(ctx, personalNetworkId, fmt.Sprintf("terminal-owner-%s", suffix), userId)
		personal := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: personalNetworkId, UserId: userId})
		// the team has no IdP by now
		name := fmt.Sprintf("terminal-team-%s", suffix)
		team, err := model.Testing_CreateNetworkTeamBeside(&model.CreateNetworkTeamArgs{NetworkName: name}, personal)
		if err != nil || team.Error != nil {
			t.Fatalf("team-create: %v %+v", err, team)
		}
		for _, viaIdp := range []bool{false, true} {
			credential := session.NewByJwt(*team.NetworkId, userId, name, false, false)
			credential.MemberId, credential.TeamSso = team.MemberId, viaIdp
			want := UrcliScopeSignIn
			if viaIdp {
				want = model.AdminTokenScopeSignInTeam
			}
			answer := func(handler http.HandlerFunc, body any, answered any) {
				t.Helper()
				encoded, err := json.Marshal(body)
				if err != nil {
					t.Fatal(err)
				}
				r := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(encoded))
				r.Header.Set("Authorization", "Bearer "+credential.Testing_Sign())
				w := httptest.NewRecorder()
				handler(w, r)
				if w.Code != http.StatusOK {
					t.Fatalf("through the IdP %t: the approval is answered %d %s", viaIdp, w.Code, w.Body)
				}
				if err := json.Unmarshal(w.Body.Bytes(), answered); err != nil {
					t.Fatal(err)
				}
			}
			check := func(what string, response *TokenResponse, err error) {
				t.Helper()
				if err != nil {
					t.Fatalf("%s, through the IdP %t: %v", what, viaIdp, err)
				}
				claims, err := VerifyAdminToken(response.AccessToken)
				if err != nil {
					t.Fatal(err)
				}
				if claims.Scope != want {
					t.Errorf("%s, through the IdP %t: the terminal's scope is %s, want %s", what, viaIdp, claims.Scope, want)
				}
			}

			login := newTestUrcliSignIn(t, testSignInCommand())
			described, err := DescribeUrcliConsent(login.request, userId, credential.CreateTime, server.NowUtc())
			if err != nil {
				t.Fatal(err)
			}
			consent := &ConsentRequest{}
			if err := json.Unmarshal(testUrcliConsentBody(t, login.request), consent); err != nil {
				t.Fatal(err)
			}
			consent.ConsentReceipt = described.Receipt
			authorized := &AuthorizeResult{}
			answer(AuthorizeHandler, consent, authorized)
			redirect, err := url.Parse(authorized.RedirectUri)
			if err != nil {
				t.Fatal(err)
			}
			code := redirect.Query().Get("code")
			response, err := login.exchange(ctx, code, []string{login.tokenProof(code)})
			check("this computer's browser", response, err)

			now := server.NowUtc()
			device := startTestDeviceLogin(t, ctx, testSignInCommand(), now)
			described, err = describeDeviceConsentAt(ctx, device.response.UserCode, userId, credential.CreateTime, DefaultDeviceGrantSettings(), now)
			if err != nil {
				t.Fatal(err)
			}
			approved := map[string]bool{}
			answer(DeviceApproveHandler, &DeviceConsentRequest{UserCode: device.response.UserCode, ConsentReceipt: described.Receipt, Approve: true}, &approved)
			if !approved["approved"] {
				t.Fatalf("another device's terminal, through the IdP %t: %v", viaIdp, approved)
			}
			response, err = device.poll(ctx, now.Add(time.Minute), device.proof())
			check("another device", response, err)
		}
	})
}
