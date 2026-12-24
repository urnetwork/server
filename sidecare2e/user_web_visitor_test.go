//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_native_s5

// The private hosted visitor journey uses the published Team and public HTTPS
// endpoints and the actual issuer, config follower, and native publishing CLI.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"google.golang.org/protobuf/proto"
)

// Two members of Dana's Team stay signed in through two separate browser sessions. Dana's
// signed removal reaches the actual room and only the departing visitor loses access.
func TestE2eUserWeb2MemberRemoval(t *testing.T) {
	qualification := readUserWeb2Qualification(t)
	if qualification != nil {
		t.Cleanup(func() { qualification.report(t) })
	}
	runUserWeb2Hosted(t, qualification)
}

// Two visitors, each with a signed membership of their own, use an app that the native daemon publishes at a public and at
// a Team endpoint. The one Dana removes loses it and the other goes on.
func runUserWeb2Hosted(t *testing.T, qualification *userWeb2Qualification) {
	t.Helper()
	binary := os.Getenv(nativePublicTlsBinaryEnv)
	if binary == "" {
		t.Skip("set " + nativePublicTlsBinaryEnv + " to the private fixture's ur binary")
	}
	if !filepath.IsAbs(binary) {
		t.Fatal(nativePublicTlsBinaryEnv + " must be an absolute path")
	}
	requireLoopbackOnly(t, "the hosted visitor fixture")
	hosts, err := sidecar.SidecarHostListV1()
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range hosts.Hosts {
		if !strings.HasSuffix(entry.Host, ".example") {
			t.Fatal("build the test and native ur with the same synthetic .example host table")
		}
	}
	nativeSettings := sidecar.DefaultSidecarSettings()
	if err := hosts.ApplyServiceUrls(nativeSettings); err != nil {
		t.Fatal(err)
	}
	apiOrigin, err := url.Parse(nativeSettings.ApiUrl)
	if err != nil || apiOrigin.Scheme != "https" || !strings.HasPrefix(apiOrigin.Host, "api.") ||
		!strings.HasSuffix(apiOrigin.Host, ".example") || !strings.HasSuffix(nativeSettings.UserRoot, ".example") {
		t.Fatal("the visitor fixture requires synthetic HTTPS origins")
	}
	issuer, err := url.Parse(nativeSettings.AuthUrl)
	if err != nil || issuer.Scheme != "https" || !strings.HasSuffix(issuer.Host, ".example") {
		t.Fatal("the fixture issuer must have a synthetic HTTPS name")
	}

	closing := newCaseClose(t, "WEB-2", defaultPebbleCaseCloseSettings("WEB-2"))
	e2eTestEnv().Run(t, func(t testing.TB) {
		worldSettings := DefaultWorldSettings()
		closing.join(worldSettings)
		worldSettings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockTlsedge}
		worldSettings.Hosts.DnsRoot = nativeSettings.UserRoot + "."
		worldSettings.Hosts.TlsEdgeRoot = nativeSettings.UserRoot
		worldSettings.T3 = sidecart3.DefaultT3WorldSettings()
		worldSettings.T3.Domain = strings.TrimPrefix(apiOrigin.Host, "api.")
		worldSettings.T3.Sidecar.ApiOrigin = nativeSettings.ApiUrl
		worldSettings.T3.Sidecar.AuthOrigin = nativeSettings.AuthUrl
		worldSettings.T3.Sidecar.ServiceOriginFormat = "https://%s." + worldSettings.T3.Domain
		settings := defaultDnsCertsSettings()
		settings.NetworkCount = 1
		settings.PebbleNonceRejectPercent = 0
		stack := newDnsCertsStackForWorld(t, settings, worldSettings)
		world := stack.World
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		defer installUserWebIdSigner(t)()
		issuedTokens := make(chan oauth.EdgeTokenResponse, 1)
		issuerCaPath, issuerRoots := startUserWebIssuer(t, world, issuer, func(response *http.Response) error {
			return observeUserWebIssuerToken(response, issuedTokens)
		})

		teamSettings := DefaultWorldTeamSettings()
		teamSettings.Name = "dana"
		teamSettings.OwnerDeviceCount = 1
		teamSettings.Tags = nil
		team, err := world.AddTeamNetwork(ctx, teamSettings)
		if err != nil {
			t.Fatal(err)
		}
		network := team.WorldNetwork
		owner := network.Owner()
		if err := worldAgeNetwork(ctx, network.NetworkId, settings.NetworkAge); err != nil {
			t.Fatal(err)
		}
		if err := world.VerifyNetwork(ctx, network, false, settings.Tls); err != nil {
			t.Fatal(err)
		}
		vic, _ := admitUserWeb2Visitor(t, ctx, team, owner, "vic")
		vicSession := userWebAccountSession(ctx, t, vic.UserId, vic.PersonalNetworkId)
		var cleo *WorldTeamMember
		var witness *sidecar.ConfigClient
		var invite *WorldTeamInvite
		cleo, invite = admitUserWeb2Visitor(t, ctx, team, owner, "cleo")
		if cleo.MemberId == vic.MemberId || cleo.UserId == vic.UserId || cleo.PersonalNetworkId == vic.PersonalNetworkId {
			t.Fatal("the visitors must have separate Team memberships and separate personal accounts")
		}
		devices, err := team.AddMemberDevices(ctx, cleo, invite, 1)
		if err != nil || len(devices) != 1 {
			t.Fatalf("enroll Cleo's independent Team device: %v", err)
		}
		witness = devices[0].Follower().Client()
		identity := devices[0].Sidecar().Identity()
		if witness == nil || witness == owner.Follower().Client() || identity == nil ||
			!witness.Authority().Consented(identity.SidecarId, cleo.MemberId) {
			t.Fatal("Cleo's independent device did not verify its signed Team admission")
		}

		policy := worldAclPolicy(
			`{"src":["autogroup:member"],"dst":["dns:room","sock:tls/443/room"],"allow":["publish","listen"],"audience":"members","app_mode":"http"}`,
			`{"src":["autogroup:member"],"dst":["dns:landing","sock:tls/443/landing"],"allow":["publish","listen"],"audience":"public","app_mode":"http"}`,
		)
		policyPin, err := world.SaveAclPolicy(ctx, network, owner, policy)
		if err != nil {
			world.FailProgress(t, "save Dana's endpoint audiences", err, nil)
		}
		before, err := witness.WaitFor(ctx, policyPin.GetVersion())
		if err != nil || before == nil || !before.OnChain(policyPin) || before.Member(vic.MemberId) == nil || before.Member(cleo.MemberId) == nil {
			t.Fatalf("Cleo's independent device did not verify Dana's signed policy and both members: %v", err)
		}
		dns, err := owner.Sidecar().Dns()
		if err != nil {
			t.Fatal(err)
		}
		zone, err := dns.Zone(ctx)
		if err != nil || zone.Apex() == "" {
			t.Fatalf("read Dana's DNS zone: %v", err)
		}
		roomName, landingName := worldTlsServerName("room", zone.Apex()), worldTlsServerName("landing", zone.Apex())
		room, landing := "https://"+roomName, "https://"+landingName

		var adminRequests, keyRequests atomic.Int64
		var expected atomic.Pointer[userWebRoomVisitor]
		extraRecovery := qualification != nil && qualification.chaos
		roomContent := "Dana's synthetic private room " + network.NetworkId.String()
		closing.Plant(world.T3().Net().Capture(), "a private room", roomContent)
		originHandler := func(allowRoom, allowLanding bool) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				privateContent := ""
				switch {
				case r.URL.Path == "/.well-known/ur/jwks.json":
					keyRequests.Add(1)
					http.NotFound(w, r)
					return
				case allowRoom && r.Host == roomName && r.URL.Path == "/admin":
					adminRequests.Add(1)
					if !expected.Load().admitted(r, server.NowUtc()) {
						http.Error(w, "room admission failed", http.StatusUnauthorized)
						return
					}
					privateContent = roomContent
				case allowLanding && r.Host == landingName && r.URL.Path == "/health":
				default:
					http.NotFound(w, r)
					return
				}
				_, sessionErr := r.Cookie("__Host-ur-session")
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(&userWebVisitorOriginRequest{
					Path: r.URL.Path, PlainHttp: r.TLS == nil, SawEdgeCookie: sessionErr == nil, SawAuthorization: r.Header.Get("Authorization") != "",
					PublicHeadersPreserved: r.Header.Get("Authorization") == userWebVisitorPublicAuthorization &&
						r.Header.Get("Ur-Example-Visitor") == userWebVisitorPublicMarker,
					PrivateContent: privateContent,
				})
			})
		}
		origin := httptest.NewServer(originHandler(!extraRecovery, true))
		defer origin.Close()
		roomOrigin := origin
		roomHandler := originHandler(true, false)
		if extraRecovery {
			roomOrigin = startUserWeb2RoomOrigin(t, "127.0.0.1:0", roomHandler)
			defer func() { roomOrigin.Close() }()
		}

		cli := startS5NativeUr(t, ctx, binary, world, nativeSettings, "SSL_CERT_FILE="+issuerCaPath)
		defer cli.close()
		if err := cli.waitReady(ctx); err != nil {
			t.Fatal(err)
		}
		ownerSession := userWebAccountSession(ctx, t, network.OwnerUserId, network.NetworkId)
		binding := enrollS5NativeUrAs(t, ctx, cli, world, network, "Bearer "+ownerSession)
		_, _, pin := s5VaultApprover(t, ctx, world, network, binding)
		if err := s5Wait(ctx, func() error { return cli.status(ctx, pin) }); err != nil {
			t.Fatal(err)
		}
		if err := world.T3().SyncGates(ctx, network.NetworkId, pin); err != nil {
			t.Fatalf("publish after the service gates have loaded the signed admission: %v", err)
		}
		if err := s5Wait(ctx, func() error {
			if standing, loaded := stack.apiCertsAbuse.Standing(connect.Id(binding.NetworkId)); loaded && standing.Known() &&
				standing != sidecar.AbuseStandingSuspended {
				return nil
			}
			return errors.New("the certificate API has not loaded Dana's verified standing")
		}); err != nil {
			t.Fatal(err)
		}
		if output, err := cli.run(ctx, "bridge"); err != nil || !strings.Contains(output, "ur bridge: network "+network.NetworkId.String()+" (") {
			t.Fatalf("open Dana's bridge view: %v", err)
		}
		// The service learns its configuration from the fixture publisher and its own
		// listener. Neither the browser nor a forwarded header chooses a key.
		roomService := &sidecar.TlsVisitorService{
			Directory:    filepath.Join(cli.dir, "ur", "s5", "tls", network.NetworkId.String()),
			Name:         "tls/443/room",
			LocalAddress: roomOrigin.Listener.Addr().String(),
			Origin:       room,
		}
		userWebVisitorPublish(t, ctx, cli, binding, roomOrigin.URL, "room", room, sidecar.TlsPublishAudienceMembers)
		userWebVisitorPublish(t, ctx, cli, binding, origin.URL, "landing", landing, sidecar.TlsPublishAudiencePublic)
		checkUserWeb2Endpoints(t, ctx, binding)

		transport := &http.Transport{
			DisableKeepAlives: true,
			DialTLSContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				ctx, cancel := context.WithTimeout(ctx, settings.Tls.VisitTimeout)
				defer cancel()
				switch address {
				case net.JoinHostPort(issuer.Hostname(), "443"):
					dialer := &tls.Dialer{Config: &tls.Config{RootCAs: issuerRoots, ServerName: issuer.Hostname(), MinVersion: tls.VersionTLS12}}
					return dialer.DialContext(ctx, network, address)
				case net.JoinHostPort(roomName, "443"), net.JoinHostPort(landingName, "443"):
					name, _, err := net.SplitHostPort(address)
					if err != nil {
						return nil, err
					}
					conn, err := newS5TlsVisitor(ctx, world, settings.Tls, stack.Pebble.Roots, name)
					if err != nil {
						return nil, err
					}
					if err := conn.HandshakeContext(ctx); err != nil {
						conn.Close()
						return nil, err
					}
					return conn, nil
				default:
					return nil, errors.New("the visitor fixture can only dial the issuer and Dana's two endpoints")
				}
			},
		}
		defer transport.CloseIdleConnections()

		stranger := newUserWebVisitorBrowser(t, transport)
		userWebVisitorHealth(t, ctx, stranger, landing)
		for _, endpoint := range []string{room, landing} {
			response, err := userWebNavigate(ctx, stranger, endpoint+"/.well-known/ur/jwks.json", "none")
			if err != nil {
				t.Fatal(err)
			}
			response.Body.Close()
			if response.StatusCode != http.StatusNotFound || keyRequests.Load() != 0 {
				t.Fatal("the front did not retire the visitor key path locally")
			}
		}
		_ = userWebVisitorLogin(t, ctx, stranger, issuer, room)
		if adminRequests.Load() != 0 {
			t.Fatal("the signed-out visitor reached the Team origin")
		}

		openVisitor := func(visitor *WorldTeamMember, credential string) *http.Client {
			t.Helper()
			browser := newUserWebVisitorBrowser(t, transport)
			login := userWebVisitorLogin(t, ctx, browser, issuer, room)
			callback := userWebAuthorize(ctx, t, browser, issuer, room, login, credential, true)
			redeemed, err := userWebNavigate(ctx, browser, callback.String(), "cross-site")
			if err != nil {
				t.Fatalf("finish %s's Team sign-in: %v", visitor.Name, err)
			}
			redeemed.Body.Close()
			if redeemed.StatusCode != http.StatusFound || redeemed.Header.Get("Location") != "/admin" ||
				!slices.ContainsFunc(redeemed.Cookies(), func(cookie *http.Cookie) bool {
					return cookie.Name == "__Host-ur-session" && cookie.Secure && cookie.HttpOnly &&
						cookie.Path == "/" && cookie.Domain == "" && cookie.SameSite == http.SameSiteLaxMode
				}) {
				t.Fatalf("the issuer did not establish %s's secure Team session, HTTP %d", visitor.Name, redeemed.StatusCode)
			}
			select {
			case token := <-issuedTokens:
				claims := verifyUserWebIssuerToken(t, ctx, browser, issuer, room, login.Query().Get("nonce"), token)
				if claims.Subject != visitor.MemberId.String() || claims.NetworkId != network.NetworkId || claims.NetworkName != team.networkName ||
					claims.UrUserId == nil || *claims.UrUserId != visitor.UserId || claims.UrClientId != nil {
					t.Fatalf("the issuer's ID token did not name %s's admitted Team membership", visitor.Name)
				}
			default:
				t.Fatalf("the private issuer did not hand the front %s's ID token", visitor.Name)
			}
			return browser
		}
		visitAdmin := func(browser *http.Client, visitor *WorldTeamMember, wantRequests int64) []byte {
			t.Helper()
			expected.Store(&userWebRoomVisitor{service: roomService, team: team, userId: visitor.UserId})
			defer expected.Store(nil)
			request, err := http.NewRequestWithContext(ctx, http.MethodGet, room+"/admin", nil)
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Set("Sec-Fetch-Mode", "navigate")
			request.Header.Set("Sec-Fetch-Dest", "document")
			request.Header.Set("Sec-Fetch-Site", "none")
			request.Header.Set("Accept", "text/html")
			request.Header.Set("Authorization", userWebVisitorPublicAuthorization)
			request.Header.Set("Ur-Example-Visitor", userWebVisitorPublicMarker)
			request.Header.Set("Forwarded", "host=visitor.example")
			request.Header.Set("X-Forwarded-Host", "visitor.example")
			request.Header.Set("X-Forwarded-Proto", "http")
			protected, err := browser.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			seen, body := readUserWebVisitorOrigin(t, protected)
			if seen.Path != "/admin" || !seen.PlainHttp || seen.SawEdgeCookie || seen.PrivateContent != roomContent || adminRequests.Load() != wantRequests {
				t.Fatal("the local app did not deliver the expected private room response")
			}
			if !seen.SawAuthorization || seen.PublicHeadersPreserved {
				t.Fatal("the room did not receive the front's visitor credential alone")
			}
			showUserNet(closing, visitor.Name+"'s browser", "Dana's room", string(body), roomContent)
			return body
		}
		vicBrowser := openVisitor(vic, vicSession)
		wantRequests := int64(1)
		visitAdmin(vicBrowser, vic, wantRequests)
		var cleoBrowser *http.Client
		checkRoomRecovery := func(position uint64, checkpoint string) bool {
			if !extraRecovery || qualification.seed%3 != position {
				return false
			}
			t.Helper()
			session := userWeb2RoomSession(t, cleoBrowser, room)
			wantRequests++
			before := visitAdmin(cleoBrowser, cleo, wantRequests)
			address := roomOrigin.Listener.Addr().String()
			witnessUserWeb2RoomOutage(t, ctx, settings.Tls.VisitTimeout, transport, cleoBrowser, room, roomOrigin)
			if adminRequests.Load() != wantRequests {
				t.Fatal("the stopped room target received a private request")
			}
			userWebVisitorHealth(t, ctx, stranger, landing)
			t.Logf("WEB-2 room outage checkpoint=%s listener=refused response=502 origin_requests=0 public_landing=ok", checkpoint)

			roomOrigin = startUserWeb2RoomOrigin(t, address, roomHandler)
			waitUserWeb2RoomServing(t, ctx, transport, roomName)
			wantRequests++
			after := visitAdmin(cleoBrowser, cleo, wantRequests)
			if !bytes.Equal(after, before) || userWeb2RoomSession(t, cleoBrowser, room) != session {
				t.Fatal("Cleo's original browser session did not recover the exact private room response")
			}
			checkUserWeb2Endpoints(t, ctx, binding)
			qualification.faults++
			t.Logf("WEB-2 room recovery checkpoint=%s same_browser=true private_response=exact publisher=unchanged", checkpoint)
			return true
		}
		var revokeEntry chan *sidecar.SidecarAuthorityEntry
		// Both cookie jars arrive from the same fixture visitor address.
		cleoSession := userWebAccountSession(ctx, t, cleo.UserId, cleo.PersonalNetworkId)
		cleoBrowser = openVisitor(cleo, cleoSession)
		wantRequests++
		visitAdmin(cleoBrowser, cleo, wantRequests)
		t.Log("Both independently signed-in member sessions served Dana's private room.")
		checkRoomRecovery(2, "both_members_online")
		revokeEntry = make(chan *sidecar.SidecarAuthorityEntry, 1)
		stop := witness.AddEntryCallback(func(entry *sidecar.SidecarAuthorityEntry) {
			if entry.Signed.GetType() == uint32(bridge.SignedType_SIGNED_MEMBER_REVOKE) {
				select {
				case revokeEntry <- entry:
				default:
				}
			}
		})
		defer stop()

		pinAfterRemoval, err := team.RemoveMember(ctx, team.Owner, owner, vic)
		if err != nil {
			t.Fatalf("remove Vic's Team access through the hosted account API and signed Team log: %v", err)
		}
		var applied *sidecar.SidecarAuthorityEntry
		verifyCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		select {
		case applied = <-revokeEntry:
		case <-verifyCtx.Done():
			t.Fatalf("Cleo's independent device did not receive the signed MemberRevoke: %v", verifyCtx.Err())
		}
		ownerIdentity := owner.Sidecar().Identity()
		const kind = bridge.SignedType_SIGNED_MEMBER_REVOKE
		purpose, known := sidecar.ConfigStatementPurpose(kind)
		revoked := &bridge.MemberRevoke{}
		if !known || !applied.Applied || !proto.Equal(applied.Pin, pinAfterRemoval) ||
			!bytes.Equal(applied.Signed.GetSignerId(), ownerIdentity.SidecarId.Bytes()) ||
			bridge.VerifySigned(applied.Signed, purpose, kind, bridge.SignedKeyAlgDouble, ownerIdentity.IdentityPublicKey) != nil ||
			proto.Unmarshal(applied.Signed.GetBody(), revoked) != nil || !bytes.Equal(revoked.GetMemberId(), vic.MemberId.Bytes()) ||
			!bytes.Equal(revoked.GetHeader().GetNetworkId(), sidecar.Id(network.NetworkId).Bytes()) {
			t.Fatal("the verified removal entry did not carry Dana's signed removal of Vic at the returned log position")
		}
		after, err := witness.WaitFor(verifyCtx, pinAfterRemoval.GetVersion())
		if err != nil || after == nil || !after.OnChain(policyPin) || !after.OnChain(pinAfterRemoval) ||
			after.Member(vic.MemberId) != nil || after.Member(cleo.MemberId) == nil {
			t.Fatalf("the signed removal did not affect only Vic in Cleo's local config: %v", err)
		}
		if model.GetNetworkMember(verifyCtx, server.Id(vic.MemberId)) != nil || model.GetNetworkMember(verifyCtx, server.Id(cleo.MemberId)) == nil {
			t.Fatal("the hosted account memberships did not agree with the signed removal")
		}
		if err := s5Wait(ctx, func() error { return cli.status(ctx, pinAfterRemoval.GetVersion()) }); err != nil {
			t.Fatal(err)
		}
		t.Log("Cleo independently verified the signed MemberRevoke applied by the native publisher.")
		checkRoomRecovery(0, "signed_removal_applied")
		refuseRemovedVisitor := func() {
			t.Helper()
			revoked := userWebVisitorLogin(t, ctx, vicBrowser, issuer, room)
			userWebAuthorize(ctx, t, vicBrowser, issuer, room, revoked, vicSession, false)
			if adminRequests.Load() != wantRequests {
				t.Fatal("Vic's existing browser session reached the Team endpoint after removal")
			}
		}
		refuseRemovedVisitor()
		t.Log("Vic's existing room session required sign-in and the issuer refused fresh consent.")
		checkUserWeb2Endpoints(t, ctx, binding)
		wantRequests++
		visitAdmin(cleoBrowser, cleo, wantRequests)
		if checkRoomRecovery(1, "revoked_browser_refused") {
			refuseRemovedVisitor()
			t.Log("The recovered room still refused Vic's existing session and fresh consent.")
		}
		t.Log("Cleo independently verified Dana's signed removal of Vic and kept using her existing room session.")
		userWebVisitorHealth(t, ctx, vicBrowser, landing)
		t.Log("Verified the issuer's Team ID token, the room's visitor token, public headers and removal of the existing Team session.")
		if qualification != nil {
			qualification.completed = true
		}
		closing.expect(&caseNetwork{
			network: team.T3Network, client: witness, reached: true,
			deviceNames: map[sidecar.Id]string{
				owner.Sidecar().Identity().SidecarId: "Dana's laptop", binding.SidecarId: "Dana's server", identity.SidecarId: "Cleo's laptop",
			},
			// a record's streams are on evs, and what the two read of the room crossed the edge
			draws: map[string]int64{sidecar.QuotaMeterEvs: 1, sidecar.QuotaMeterTls: wantRequests * int64(len(roomContent))},
			statements: []string{
				"repo_create(directory) by Dana's laptop", "member_admit by Dana's laptop", "member_admit by Dana's laptop",
				"sidecar_admit by Dana's laptop", "sidecar_admit by Dana's laptop", "member_revoke by Dana's laptop",
			},
		})
		closing.finish(ctx, t)
	})
}

// Adds one independently signed-in account through Dana's ordinary Team
// invitation, account acceptance, and signed membership admission.
func admitUserWeb2Visitor(t testing.TB, ctx context.Context, team *WorldTeam, owner *sidecart3.T3Device, name string) (*WorldTeamMember, *WorldTeamInvite) {
	t.Helper()
	person, err := worldNewPerson(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	if person.PersonalNetworkId == team.NetworkId {
		t.Fatalf("%s must sign in from a separate personal network", name)
	}
	invite, err := team.Invite(ctx, team.Owner, owner, person.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
	if err != nil {
		t.Fatal(err)
	}
	member, err := team.Accept(ctx, person, invite)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := team.AdmitMember(ctx, owner, member); err != nil {
		t.Fatal(err)
	}
	if err := team.AwaitServerRole(ctx, member, model.NetworkMemberRoleMember); err != nil {
		t.Fatal(err)
	}
	return member, invite
}

// Samples each real listener lease and compares it with the native publisher's
// enrolled binding. An ordinary member removal must leave the services up.
func checkUserWeb2Endpoints(t testing.TB, parent context.Context, publisher *sidecar.SidecarIdentityBinding) {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	store := model.NewSocketStore(nil, nil)
	if err := s5Wait(ctx, func() error {
		for _, name := range []string{"tls/443/room", "tls/443/landing"} {
			leases, err := store.ListListeners(ctx, connect.Id(publisher.NetworkId), []byte(name))
			if err != nil {
				return err
			}
			if len(leases) != 1 {
				return fmt.Errorf("Dana's %s endpoint has %d listener leases, want one", name, len(leases))
			}
			lease := leases[0]
			if lease == nil || lease.SidecarId == nil || *lease.SidecarId != connect.Id(publisher.SidecarId) || lease.Candidate.ListenerClientId != connect.Id(publisher.ClientId) {
				return fmt.Errorf("Dana's %s listener was not held by her enrolled publisher", name)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// The room checks the current private handoff on each request, including
// the first request after an outage. Only the fixture knows which user to expect.
type userWebRoomVisitor struct {
	service *sidecar.TlsVisitorService
	team    *WorldTeam
	userId  server.Id
}

func (self *userWebRoomVisitor) admitted(r *http.Request, now time.Time) bool {
	if self == nil || len(r.Header.Values("Authorization")) != 1 ||
		r.Header.Get("Ur-Example-Visitor") != "" || r.Header.Get("Forwarded") != "" ||
		r.Header.Get("X-Forwarded-Proto") != "https" || r.Header.Get("X-Forwarded-Host") != r.Host {
		return false
	}
	compact, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return false
	}
	claims, err := self.service.VerifyVisitorToken(compact, now)
	return err == nil && claims != nil && claims.Subject == self.userId.String() &&
		claims.Issuer == self.service.Origin && claims.Audience == self.service.Origin &&
		claims.NetworkId == self.team.NetworkId.String() && claims.NetworkName == self.team.networkName &&
		claims.ClientId == "" && claims.Route == "required" && claims.Charge == "none" &&
		claims.JwtId != "" && claims.IssuedAt <= now.Unix() && now.Unix() < claims.ExpireAt &&
		claims.ExpireAt-claims.IssuedAt <= 300
}

// The origin's recorded view contains booleans and the requested route.
type userWebVisitorOriginRequest struct {
	Path                   string
	PlainHttp              bool
	SawEdgeCookie          bool
	SawAuthorization       bool
	PublicHeadersPreserved bool
	PrivateContent         string `json:",omitempty"`
}

const (
	userWebVisitorPublicAuthorization = "Bearer synthetic-public-app-value"
	userWebVisitorPublicMarker        = "synthetic-public-header"
)

func readUserWebVisitorOrigin(t testing.TB, response *http.Response) (*userWebVisitorOriginRequest, []byte) {
	t.Helper()
	defer response.Body.Close()
	observed := &userWebVisitorOriginRequest{}
	if response.StatusCode != http.StatusOK {
		t.Fatalf("the app answered %d", response.StatusCode)
	}
	const maxOriginResponse = 4096
	body, err := io.ReadAll(io.LimitReader(response.Body, maxOriginResponse+1))
	if err != nil || len(body) > maxOriginResponse {
		t.Fatalf("read the app's bounded response: %v", err)
	}
	if err := json.Unmarshal(body, observed); err != nil {
		t.Fatalf("decode the app's observed request: %v", err)
	}
	return observed, body
}

func newUserWebVisitorBrowser(t testing.TB, transport *http.Transport) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{
		Jar: jar, Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func userWebVisitorLogin(t testing.TB, ctx context.Context, browser *http.Client, issuer *url.URL, origin string) *url.URL {
	t.Helper()
	response, err := userWebNavigate(ctx, browser, origin+"/admin", "none")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	location, err := response.Location()
	if err != nil || response.StatusCode != http.StatusFound || location.Scheme != issuer.Scheme ||
		location.Host != issuer.Host || location.Path != "/oauth/authorize" || location.Query().Get("client_id") != origin ||
		location.Query().Get("code_challenge_method") != "S256" {
		t.Fatalf("the Team endpoint did not require its ordinary issuer login: %d", response.StatusCode)
	}
	return location
}

func userWebVisitorHealth(t testing.TB, ctx context.Context, browser *http.Client, origin string) {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+"/health", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", userWebVisitorPublicAuthorization)
	request.Header.Set("Ur-Example-Visitor", userWebVisitorPublicMarker)
	response, err := browser.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	seen, _ := readUserWebVisitorOrigin(t, response)
	if seen.Path != "/health" || !seen.PlainHttp || seen.SawEdgeCookie || !seen.PublicHeadersPreserved || seen.PrivateContent != "" {
		t.Fatal("the public health endpoint did not preserve the synthetic application headers over plain HTTP")
	}
}

// The native foreground command waits for the first certificate. The fixture
// triggers the actual taskworker once its order exists.
func userWebVisitorPublish(t testing.TB, ctx context.Context, cli *s5NativeUr,
	binding *sidecar.SidecarIdentityBinding, localOrigin, host, publishedOrigin, audience string) {
	t.Helper()
	publishCtx, cancel := context.WithCancel(ctx)
	type result struct {
		output string
		err    error
	}
	done := make(chan result, 1)
	exited := make(chan struct{})
	defer func() {
		cancel()
		<-exited
	}()
	go func() {
		defer close(exited)
		output, err := cli.run(publishCtx, "bridge", "public-tls", host+":"+strings.TrimPrefix(localOrigin, "http://"),
			"--audience="+audience, "--expires=1h")
		done <- result{output: output, err: err}
	}()
	certs := model.NewCertsStore(nil)
	var completed *result
	var order *sidecar.TlsCertRecord
	if err := s5Wait(ctx, func() error {
		select {
		case response := <-done:
			completed = &response
			return nil
		default:
		}
		rows, err := certs.ListNetworkCerts(ctx, binding.NetworkId)
		if err != nil {
			return err
		}
		for _, candidate := range rows {
			if candidate.SidecarId == binding.SidecarId && candidate.ClientId == binding.ClientId {
				order = candidate
				return nil
			}
		}
		return errors.New("the native publisher is waiting for its certificate order")
	}); err != nil {
		t.Fatal(err)
	}
	if completed == nil {
		if order.State != sidecar.TlsCertStateIssued {
			if _, err := dnsCertsKick(ctx, "tls_cert_orders"); err != nil {
				t.Fatal(err)
			}
		}
		select {
		case response := <-done:
			completed = &response
		case <-ctx.Done():
			t.Fatalf("waiting for Dana's %s publish: %v", audience, ctx.Err())
		}
	}
	if completed.err != nil || !strings.Contains(completed.output, "published  "+publishedOrigin+"\n") ||
		!strings.Contains(completed.output, "audience   "+audience+"\n") {
		t.Fatalf("publish Dana's %s endpoint: %s (%v)", audience, completed.output, completed.err)
	}
}

// Observes the fixture's real issuer response before the reverse proxy sends
// it to the native front. The token is kept in memory and never printed.
func observeUserWebIssuerToken(response *http.Response, tokens chan<- oauth.EdgeTokenResponse) error {
	if request := response.Request; request == nil || request.URL.Path != "/oauth/token" ||
		request.Method != http.MethodPost || response.StatusCode != http.StatusOK {
		return nil
	}
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil {
		return err
	}
	response.Body = io.NopCloser(bytes.NewReader(body))
	var token oauth.EdgeTokenResponse
	if json.Unmarshal(body, &token) == nil && token.IdToken != "" {
		select {
		case tokens <- token:
		default:
		}
	}
	return nil
}

func verifyUserWebIssuerToken(t testing.TB, ctx context.Context, browser *http.Client, issuer *url.URL,
	origin, nonce string, token oauth.EdgeTokenResponse) *oauth.EdgeIdTokenClaims {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, issuer.ResolveReference(&url.URL{Path: "/.well-known/ur/id-jwks.json"}).String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := browser.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	keys := &oauth.JwkSet{}
	if response.StatusCode != http.StatusOK || json.NewDecoder(response.Body).Decode(keys) != nil {
		t.Fatal("the fixture issuer did not serve its public ID-token keys")
	}
	claims, err := userWebIssuerClaims(keys, issuer.String(), origin, nonce, token, server.NowUtc())
	if err != nil {
		t.Fatal(err)
	}
	return claims
}

// Verify the issuer independently of both its private signer and the room's
// visitor credential. Only the ID set's published pair can satisfy this check.
func userWebIssuerClaims(keys *oauth.JwkSet, issuer, origin, nonce string, token oauth.EdgeTokenResponse, now time.Time) (*oauth.EdgeIdTokenClaims, error) {
	claims := &oauth.EdgeIdTokenClaims{}
	_, err := gojwt.ParseWithClaims(token.IdToken, claims, func(parsed *gojwt.Token) (any, error) {
		kid, _ := parsed.Header["kid"].(string)
		var signer *oauth.SignerPublicKey
		for _, key := range keys.Keys {
			if key == nil || key.Kid != kid {
				continue
			}
			if signer != nil || key.Use != "sig" {
				return nil, errors.New("the issuer key is ambiguous or not a signing key")
			}
			pair, err := key.PairPublicKey()
			if err != nil {
				return nil, err
			}
			thumbprint, err := oauth.SignerPairKid(pair.Rsa, pair.MlDsa)
			if err != nil || kid != oauth.SignerKeySetId.KidPrefix()+thumbprint {
				return nil, errors.New("the issuer key does not match its ID key name")
			}
			signer = pair
		}
		if signer == nil {
			return nil, errors.New("no published ID key matches the issuer's token")
		}
		return signer, nil
	}, gojwt.WithValidMethods([]string{oauth.SignerAlgPair}), gojwt.WithIssuer(issuer),
		gojwt.WithAudience(origin), gojwt.WithIssuedAt(), gojwt.WithExpirationRequired(), gojwt.WithTimeFunc(func() time.Time { return now }))
	if err != nil {
		return nil, errors.New("the actual issuer token did not verify against the published key")
	}
	if claims.IssuedAt == nil || claims.Nonce == "" || claims.Nonce != nonce ||
		!slices.Equal([]string(claims.Audience), []string{origin}) || token.ExpiresIn <= 0 || token.ExpiresIn > 300 {
		return nil, errors.New("the verified ID token did not bind the browser's origin, nonce, and short lifetime")
	}
	if life := claims.ExpiresAt.Time.Sub(claims.IssuedAt.Time); life <= 0 || life > 5*time.Minute {
		return nil, fmt.Errorf("the signed ID token's lifetime was %v", life)
	}
	return claims, nil
}
