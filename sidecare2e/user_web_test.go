//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_native_s5

// WEB-1's hosted HTTPS audience changes through the native daemon and the world's certificate and socket services.
// The Server test and UR_S5_NATIVE_BINARY use the same version-1 .example host table through Go's -overlay. The
// worker resolves the issuer to 127.0.0.1 and lets the fixture bind port 443 inside its loopback-only namespace.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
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

	"github.com/gorilla/websocket"
	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// The real edge presents the publisher's attested certificate. Cleo uses a
// signed-in account, then her enrolled device, as Dana changes the audience.
func TestE2eUserWeb1(t *testing.T) {
	qualification := newUserWeb1Qualification(t)
	if qualification != nil {
		t.Cleanup(func() { qualification.report(t) })
	}
	runUserWeb1HostedVisitor(t, true, nil, qualification)
}

// A protected publish admits its signed-in member and keeps anonymous and unrelated visitors outside. A fresh
// approval makes the same app public, and ending the publish closes the listener.
func TestE2eUserWeb1HostedAudienceChange(t *testing.T) {
	runUserWeb1HostedVisitor(t, false, nil, nil)
}

// Chromium adds a real signed-in authorization page and browser transport
// witness to the existing member, enrolled-device and public audience case.
func TestE2eUserWeb1Chromium(t *testing.T) {
	runUserWeb1HostedVisitor(t, true, requireUserWebChromium(t), nil)
}

func runUserWeb1HostedVisitor(t *testing.T, deviceAudience bool, chromium *userWebChromium, qualification *userWeb1Qualification) {
	t.Helper()
	binary := os.Getenv(nativePublicTlsBinaryEnv)
	if binary == "" {
		t.Skip("set " + nativePublicTlsBinaryEnv + " to the private fixture's ur binary")
	}
	if !filepath.IsAbs(binary) {
		t.Fatal(nativePublicTlsBinaryEnv + " must be an absolute path")
	}
	interfaces, err := net.Interfaces()
	if err != nil || len(interfaces) != 1 || interfaces[0].Flags&net.FlagLoopback == 0 || interfaces[0].Flags&net.FlagUp == 0 {
		t.Fatal("the publish fixture requires a network namespace with only loopback up")
	}
	table, err := sidecar.SidecarHostListV1()
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range table.Hosts {
		if !strings.HasSuffix(entry.Host, ".example") {
			t.Fatal("build the test and ur with the same synthetic .example host table")
		}
	}
	clientSettings := sidecar.DefaultSidecarSettings()
	if err := table.ApplyServiceUrls(clientSettings); err != nil {
		t.Fatal(err)
	}
	apiOrigin, err := url.Parse(clientSettings.ApiUrl)
	if err != nil || !strings.HasPrefix(apiOrigin.Host, "api.") || !strings.HasSuffix(apiOrigin.Host, ".example") ||
		!strings.HasSuffix(clientSettings.UserRoot, ".example") {
		t.Fatal("build the test and ur with the same synthetic .example host table")
	}
	issuer, err := url.Parse(clientSettings.AuthUrl)
	if err != nil || issuer.Scheme != "https" || !strings.HasSuffix(issuer.Host, ".example") {
		t.Fatal("the test issuer must have a synthetic HTTPS name")
	}
	var authorizationPage http.Handler
	if chromium != nil {
		if issuer.String() != userWebChromiumIssuer {
			t.Fatal("the Chromium authorization build requires the matching private WEB1 issuer")
		}
		authorizationPage = chromium.authorizationPage()
	}

	e2eTestEnv().Run(t, func(t testing.TB) {
		worldSettings := DefaultWorldSettings()
		worldSettings.Hosts.DnsRoot = clientSettings.UserRoot + "."
		worldSettings.Hosts.TlsEdgeRoot = clientSettings.UserRoot
		worldSettings.T3 = sidecart3.DefaultT3WorldSettings()
		worldSettings.T3.Domain = strings.TrimPrefix(apiOrigin.Host, "api.")
		worldSettings.T3.Sidecar.ApiOrigin = clientSettings.ApiUrl
		worldSettings.T3.Sidecar.AuthOrigin = clientSettings.AuthUrl
		worldSettings.T3.Sidecar.ServiceOriginFormat = "https://%s." + worldSettings.T3.Domain
		worldSettings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockTlsedge}
		features := strings.Join(sidecar.AuthFeaturesImplemented().Names(), ", ")
		worldSettings.SidecarYamlLines = []string{
			"  auth_features:",
			"    api: [" + features + "]",
			"    evs: [" + features + "]",
			"    gkm: [" + features + "]",
			"    mxedge: [" + features + "]",
		}
		settings := defaultDnsCertsSettings()
		settings.NetworkCount = 1
		stack := newDnsCertsStackForWorld(t, settings, worldSettings)
		world := stack.World
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		defer installUserWebIdSigner(t)()
		issuerCaPath, issuerRoots := startUserWebIssuerWithPage(t, world, issuer, authorizationPage)

		teamSettings := DefaultWorldTeamSettings()
		teamSettings.Name = "dana"
		teamSettings.OwnerDeviceCount = 1
		teamSettings.Tags = nil
		team, err := world.AddTeamNetwork(ctx, teamSettings)
		if err != nil {
			t.Fatal(err)
		}
		network := team.WorldNetwork
		if err := worldAgeNetwork(ctx, network.NetworkId, settings.NetworkAge); err != nil {
			t.Fatal(err)
		}
		if err := world.VerifyNetwork(ctx, network, false, settings.Tls); err != nil {
			t.Fatal(err)
		}
		cleo, err := worldNewPerson(ctx, "cleo")
		if err != nil {
			t.Fatal(err)
		}
		invite, err := team.Invite(ctx, team.Owner, network.Owner(), cleo.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
		if err != nil {
			t.Fatal(err)
		}
		member, err := team.Accept(ctx, cleo, invite)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := team.AdmitMember(ctx, network.Owner(), member); err != nil {
			t.Fatal(err)
		}
		if err := team.AwaitServerRole(ctx, member, model.NetworkMemberRoleMember); err != nil {
			t.Fatal(err)
		}
		var memberDevice *sidecart3.T3Device
		if deviceAudience {
			devices, err := team.AddMemberDevices(ctx, member, invite, 1)
			if err != nil || len(devices) != 1 {
				t.Fatalf("admit Cleo's own device using her invitation: %v", err)
			}
			memberDevice = devices[0]
			identity := memberDevice.Sidecar().Identity()
			if identity == nil || !memberDevice.Follower().Client().Authority().Consented(identity.SidecarId, member.MemberId) {
				t.Fatal("Cleo's device did not verify its own signed admission")
			}
		}
		memberSession := userWebAccountSession(ctx, t, cleo.UserId, cleo.PersonalNetworkId)
		outsider, err := worldNewPerson(ctx, "sam")
		if err != nil {
			t.Fatal(err)
		}
		outsiderSession := userWebAccountSession(ctx, t, outsider.UserId, outsider.PersonalNetworkId)
		const host = "app"
		policy := `{"requests":[{"src":["autogroup:member"],"dst":["dns:app","sock:tls/443/app"],
			"allow":["publish","listen"],"maxExpiry":"24h","approver":["autogroup:self"],"evidence":["device"]}]}`
		if _, err := world.SaveAclPolicy(ctx, network, network.Owner(), policy); err != nil {
			t.Fatal(err)
		}
		dns, err := network.Owner().Sidecar().Dns()
		if err != nil {
			t.Fatal(err)
		}
		zone, err := dns.Zone(ctx)
		if err != nil || zone == nil || zone.Apex() == "" {
			t.Fatalf("read Dana's verified DNS name: %v", err)
		}
		serverName := worldTlsServerName(host, zone.Apex())
		publishedUrl := "https://" + serverName

		cli := startS5NativeUr(t, ctx, binary, world, clientSettings, "SSL_CERT_FILE="+issuerCaPath)
		defer cli.close()
		if err := cli.waitReady(ctx); err != nil {
			t.Fatal(err)
		}
		ownerSession := userWebAccountSession(ctx, t, network.OwnerUserId, network.NetworkId)
		binding := enrollS5NativeUrAs(t, ctx, cli, world, network, "Bearer "+ownerSession)
		approver, vaultId, pin := s5VaultApprover(t, ctx, world, network, binding)
		if err := s5Wait(ctx, func() error { return cli.status(ctx, pin) }); err != nil {
			t.Fatal(err)
		}
		// Open the bridge view so the existing native composition starts its approval gate.
		bridge, err := cli.run(ctx, "bridge")
		if err != nil || !strings.Contains(bridge, "ur bridge: network "+network.NetworkId.String()+" (") {
			t.Fatalf("open Dana's bridge view: %s (%v)", bridge, err)
		}
		t.Setenv("XDG_RUNTIME_DIR", cli.dir)
		desktopSettings := sdk.DefaultSidecarSettings()
		desktopSettings.Instance = "s5"
		desktop, err := sdk.NewSidecarRemote(nil, desktopSettings)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := desktop.CloseAndWait(closeCtx); err != nil {
				t.Errorf("close Dana's desktop app: %v", err)
			}
		}()
		if err := s5Wait(ctx, func() error {
			if id := desktop.GetSidecarId(); id != nil && id.String() == binding.SidecarId.String() {
				return nil
			}
			return errors.New("the desktop app is waiting for its enrolled daemon")
		}); err != nil {
			t.Fatal(err)
		}
		if err := s5Wait(ctx, func() error {
			if standing, loaded := stack.apiCertsAbuse.Standing(connect.Id(binding.NetworkId)); loaded && standing.Known() && standing != sidecar.AbuseStandingSuspended {
				return nil
			}
			return errors.New("the certificate API has not loaded Dana's verified standing")
		}); err != nil {
			t.Fatal(err)
		}

		const path = "/guide.txt"
		const websocketPath = "/announcements"
		const announcement = "Dana's guide is ready"
		guide := bytes.Repeat([]byte("Dana's example guide\n"), 8192)
		if qualification != nil {
			copy(guide, fmt.Sprintf("Dana's example guide for fixture seed %d\n", qualification.seed))
		}
		var downloads atomic.Int64
		var streams atomic.Int64
		var originSawSession atomic.Bool
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				http.NotFound(w, r)
				return
			}
			if _, err := r.Cookie("__Host-ur-session"); err == nil {
				originSawSession.Store(true)
			}
			switch r.URL.Path {
			case path:
				downloads.Add(1)
				w.Write(guide)
			case websocketPath:
				upgrader := websocket.Upgrader{}
				stream, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer stream.Close()
				streams.Add(1)
				stream.SetWriteDeadline(time.Now().Add(settings.Tls.VisitTimeout))
				stream.WriteMessage(websocket.TextMessage, []byte(announcement))
			default:
				http.NotFound(w, r)
			}
		}))
		defer origin.Close()
		originTarget := origin.Listener.Addr().String()
		previousApprovals := map[sidecar.Id]bool{}
		var expectedLeaf atomic.Pointer[x509.Certificate]
		publish := func(target, audience string, audienceKind protocol.AclAudience) {
			t.Helper()
			audienceLabel := strings.ToLower(strings.TrimPrefix(audienceKind.String(), "ACL_AUDIENCE_"))
			renderedAudience := fmt.Sprintf("%d (%s)", audienceKind, audienceLabel)
			publishCtx, cancelPublish := context.WithCancelCause(ctx)
			done := make(chan struct{})
			var output string
			var publishErr error
			go func() {
				defer close(done)
				output, publishErr = cli.run(publishCtx, "bridge", "public-tls", host+":"+target,
					"--audience="+audience, "--expires=1h")
				if publishErr != nil {
					cancelPublish(publishErr)
				}
			}()
			defer func() {
				cancelPublish(nil)
				<-done
			}()
			var approvalId sidecar.Id
			if err := s5Wait(publishCtx, func() error {
				items, err := approver.Pending(publishCtx)
				if err != nil {
					return err
				}
				for _, item := range items {
					if item.LogId == vaultId && !previousApprovals[item.ApprovalId] && item.Render != nil &&
						item.Render.Kind == sidecar.SidecarActionPublish && item.Channel == protocol.ApprovalChannel_APPROVAL_CHANNEL_DEVICE &&
						slices.ContainsFunc(item.Render.Fields, func(field *sidecar.ApprovalRenderField) bool {
							return field.Name == "host" && field.Value == host
						}) && slices.ContainsFunc(item.Render.Fields, func(field *sidecar.ApprovalRenderField) bool {
						return field.Name == "audience" && field.Value == renderedAudience
					}) {
						approvalId = item.ApprovalId
						return nil
					}
				}
				return errors.New("the publish approval has not reached Dana's vault")
			}); err != nil {
				t.Fatalf("wait for the %s publish approval rendered as %q: %v", audience, renderedAudience, err)
			}
			previousApprovals[approvalId] = true
			leases, err := model.NewSocketStore(nil, nil).ListListeners(publishCtx, connect.Id(binding.NetworkId), []byte("tls/443/"+host))
			if err != nil || len(leases) != 0 {
				t.Fatalf("the app has %d leases before its %s approval: %v", len(leases), audience, err)
			}
			if err := approver.Decide(publishCtx, approvalId, &sidecar.SidecarRequestDecision{Decision: sidecar.SidecarDecisionApprove}, sidecar.SidecarActConfirmed, nil); err != nil {
				t.Fatal(err)
			}
			order := awaitS5CertOrder(t, publishCtx, binding)
			if order.State != sidecar.TlsCertStateIssued {
				if _, err := dnsCertsKick(ctx, "tls_cert_orders"); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case <-done:
				if publishErr != nil || !strings.Contains(output, "published  "+publishedUrl+"\n") || !strings.Contains(output, "audience   "+audience+"\n") {
					t.Fatalf("publish the app for %s: %s (%v)", audience, output, publishErr)
				}
			case <-ctx.Done():
				t.Fatalf("publish the app for %s: %v", audience, ctx.Err())
			}
			if deviceAudience {
				expectedLeaf.Store(checkUserWeb1Publisher(t, publishCtx, binding, order.CertId, zone.Apex(), serverName, host, stack.Pebble.Roots))
			}
		}
		stop := func() {
			t.Helper()
			if output, err := cli.run(ctx, "bridge", "public-tls", "--stop", host); err != nil || !strings.Contains(output, "unpublished  "+host) {
				t.Fatalf("end the app's publish: %s (%v)", output, err)
			}
		}

		transport := &http.Transport{
			DisableKeepAlives: true,
			DialTLSContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				ctx, cancel := context.WithTimeout(ctx, settings.Tls.VisitTimeout)
				defer cancel()
				if address == net.JoinHostPort(issuer.Hostname(), "443") {
					dialer := &tls.Dialer{Config: &tls.Config{RootCAs: issuerRoots, ServerName: issuer.Hostname(), MinVersion: tls.VersionTLS12}}
					return dialer.DialContext(ctx, network, address)
				}
				if address != net.JoinHostPort(serverName, "443") {
					return nil, errors.New("the browser can visit only the app and the fixture issuer")
				}
				conn, err := newS5TlsVisitor(ctx, world, settings.Tls, stack.Pebble.Roots, serverName)
				if err != nil {
					return nil, err
				}
				if err := conn.HandshakeContext(ctx); err != nil {
					conn.Close()
					return nil, err
				}
				if deviceAudience {
					peer := conn.ConnectionState()
					expected := expectedLeaf.Load()
					if expected == nil || len(peer.VerifiedChains) == 0 || len(peer.PeerCertificates) == 0 ||
						!bytes.Equal(peer.PeerCertificates[0].Raw, expected.Raw) {
						conn.Close()
						return nil, errors.New("the HTTPS edge presented a leaf other than the approved publisher's attested certificate")
					}
				}
				return conn, nil
			},
		}
		defer transport.CloseIdleConnections()
		newBrowser := func() *http.Client {
			t.Helper()
			jar, err := cookiejar.New(nil)
			if err != nil {
				t.Fatal(err)
			}
			return &http.Client{Jar: jar, Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		}
		visit := func(browser *http.Client, check func(*http.Response) error) {
			t.Helper()
			var response *http.Response
			var cancelVisit context.CancelFunc
			if err := s5Wait(ctx, func() error {
				visitCtx, cancel := context.WithTimeout(ctx, settings.Tls.VisitTimeout)
				cancelVisit = cancel
				var err error
				response, err = userWebNavigate(visitCtx, browser, publishedUrl+path, "none")
				if err != nil {
					cancel()
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			defer cancelVisit()
			defer response.Body.Close()
			if err := check(response); err != nil {
				t.Fatal(err)
			}
		}
		startLogin := func(browser *http.Client) *url.URL {
			t.Helper()
			var login *url.URL
			visit(browser, func(response *http.Response) error {
				location, err := response.Location()
				if err != nil || response.StatusCode != http.StatusFound || location.Scheme != issuer.Scheme || location.Host != issuer.Host ||
					location.Path != "/oauth/authorize" || location.Query().Get("client_id") != publishedUrl || location.Query().Get("code_challenge_method") != "S256" {
					return fmt.Errorf("navigation did not reach the app's sign-in: status %d", response.StatusCode)
				}
				login = location
				return nil
			})
			return login
		}
		checkDownload := func(response *http.Response) error {
			if response.StatusCode != http.StatusOK {
				return fmt.Errorf("app download status %d", response.StatusCode)
			}
			body, err := io.ReadAll(io.LimitReader(response.Body, int64(len(guide)+1)))
			if err != nil || !bytes.Equal(body, guide) {
				return fmt.Errorf("the app did not return its complete file: %v", err)
			}
			return nil
		}

		publish(originTarget, sidecar.TlsPublishAudienceMembers, protocol.AclAudience_ACL_AUDIENCE_MEMBERS)
		startLogin(newBrowser())
		outsiderBrowser := newBrowser()
		userWebAuthorize(ctx, t, outsiderBrowser, issuer, publishedUrl, startLogin(outsiderBrowser), outsiderSession, false)
		if count := downloads.Load(); count != 0 || streams.Load() != 0 {
			t.Fatalf("the protected origin served %d downloads and %d streams before a member signed in", count, streams.Load())
		}
		t.Log("The issuer refused the outside account at consent and authorization.")
		memberBrowser := newBrowser()
		callback := userWebAuthorize(ctx, t, memberBrowser, issuer, publishedUrl, startLogin(memberBrowser), memberSession, true)
		response, err := userWebNavigate(ctx, memberBrowser, callback.String(), "cross-site")
		if err != nil {
			t.Fatalf("return to the app from the issuer: %v", err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusFound || response.Header.Get("Location") != path {
			t.Fatalf("the app's callback did not open the signed-in member's download: status %d", response.StatusCode)
		}
		if !slices.ContainsFunc(response.Cookies(), func(cookie *http.Cookie) bool {
			return cookie.Name == "__Host-ur-session" && cookie.Secure && cookie.HttpOnly &&
				cookie.Path == "/" && cookie.Domain == "" && cookie.SameSite == http.SameSiteLaxMode
		}) {
			t.Fatal("the app did not set a secure edge session for the signed-in member")
		}
		visit(memberBrowser, checkDownload)
		dialer := websocket.Dialer{NetDialTLSContext: transport.DialTLSContext, Jar: memberBrowser.Jar, HandshakeTimeout: settings.Tls.VisitTimeout}
		stream, upgrade, err := dialer.DialContext(ctx, "wss://"+serverName+websocketPath, http.Header{
			"Origin":         {publishedUrl},
			"Sec-Fetch-Site": {"same-origin"},
			"Sec-Fetch-Mode": {"websocket"},
			"Sec-Fetch-Dest": {"websocket"},
		})
		if err != nil {
			if upgrade != nil {
				upgrade.Body.Close()
				t.Fatalf("open the app's WebSocket: status %d (%v)", upgrade.StatusCode, err)
			}
			t.Fatalf("open the app's WebSocket: %v", err)
		}
		stream.SetReadDeadline(time.Now().Add(settings.Tls.VisitTimeout))
		kind, message, err := stream.ReadMessage()
		stream.Close()
		if err != nil || kind != websocket.TextMessage || string(message) != announcement {
			t.Fatalf("read the app's WebSocket announcement: %v", err)
		}
		if downloads.Load() != 1 || streams.Load() != 1 || originSawSession.Load() {
			t.Fatalf("the origin served %d member downloads and %d streams and saw the edge session cookie: %t",
				downloads.Load(), streams.Load(), originSawSession.Load())
		}
		t.Log("Cleo signed in, downloaded the complete file and opened the app's WebSocket.")
		memberDownloads, memberStreams := int64(1), int64(1)
		if chromium != nil {
			chromium.visitMember(t, ctx, world, settings.Tls, transport, issuerCaPath, publishedUrl, issuer,
				cleo.Email, path, guide, websocketPath, announcement)
			memberDownloads++
			memberStreams++
			if downloads.Load() != memberDownloads || streams.Load() != memberStreams || originSawSession.Load() {
				t.Fatalf("the origin served %d downloads and %d streams and saw the edge session cookie: %t",
					downloads.Load(), streams.Load(), originSawSession.Load())
			}
		}
		stop()

		wantDownloads := memberDownloads + 1
		if deviceAudience {
			cleoApp, closeCleoApp := newUserWeb1DeviceApp(t, ctx, memberDevice.Sidecar())
			defer closeCleoApp()
			publish(originTarget, sidecar.TlsPublishAudienceMembersDevice, protocol.AclAudience_ACL_AUDIENCE_MEMBERS_DEVICE)
			callback := userWebAuthorize(ctx, t, memberBrowser, issuer, publishedUrl, startLogin(memberBrowser), memberSession, true)
			finishUserWeb1DeviceLogin(t, ctx, memberBrowser, cleoApp, memberDevice.Sidecar().Identity(), publishedUrl, path, callback)
			if downloads.Load() != memberDownloads || streams.Load() != memberStreams {
				t.Fatal("Cleo's earlier member session reached the origin before the device step completed")
			}
			visit(memberBrowser, checkDownload)
			if downloads.Load() != memberDownloads+1 || originSawSession.Load() {
				t.Fatal("the origin did not serve just the device-authenticated download after sign-in")
			}
			t.Log("The same browser needed Cleo's enrolled device before the publisher admitted its download.")
			stop()
			wantDownloads++
		}

		publicTarget := originTarget
		publicReads := 1
		var proxy *httptest.Server
		if qualification != nil && qualification.chaos {
			proxy = startUserWeb1Proxy(t, "127.0.0.1:0", userWeb1ProxyHandler(t, origin.URL))
			defer proxy.Close()
			publicTarget = proxy.Listener.Addr().String()
			publicReads += int(qualification.seed % 3)
		}
		publish(publicTarget, sidecar.TlsPublishAudiencePublic, protocol.AclAudience_ACL_AUDIENCE_PUBLIC)
		for range publicReads {
			visit(newBrowser(), checkDownload)
		}
		wantDownloads += int64(publicReads - 1)
		t.Logf("Fresh public visitors downloaded the complete guide %d time(s).", publicReads)
		if proxy != nil {
			checkUserWeb1ProxyOutage(t, ctx, settings.Tls.VisitTimeout, transport, serverName, path, proxy)
			if downloads.Load() != wantDownloads {
				t.Fatal("the guide reached the origin while the public target proxy was stopped")
			}
			restarted := startUserWeb1Proxy(t, publicTarget, proxy.Config.Handler)
			defer restarted.Close()
			recoveryClient := newBrowser()
			recoveryTransport := transport.Clone()
			defer recoveryTransport.CloseIdleConnections()
			recoveryClient.Transport = recoveryTransport
			visit(recoveryClient, checkDownload)
			wantDownloads++
			if downloads.Load() != wantDownloads {
				t.Fatal("the restarted public target proxy did not serve exactly one fresh origin download")
			}
			qualification.faults++
			t.Log("A separate HTTPS visitor recovered the complete guide after the proxy restarted.")
		}
		if downloads.Load() != wantDownloads || streams.Load() != memberStreams || originSawSession.Load() {
			t.Fatalf("the origin served %d downloads (want %d), %d streams (want %d) and saw an edge session cookie: %t",
				downloads.Load(), wantDownloads, streams.Load(), memberStreams, originSawSession.Load())
		}
		stop()
		visitCtx, cancelVisit := context.WithTimeout(ctx, settings.Tls.VisitTimeout)
		defer cancelVisit()
		visitor, err := newS5TlsVisitor(visitCtx, world, settings.Tls, stack.Pebble.Roots, serverName)
		if err != nil {
			t.Fatal(err)
		}
		defer visitor.Close()
		err = visitor.HandshakeContext(visitCtx)
		var remote *net.OpError
		if !errors.As(err, &remote) || remote.Op != "remote error" ||
			(remote.Err.Error() != "tls: internal error" && remote.Err.Error() != "tls: unrecognized name") {
			t.Fatalf("a fresh visitor did not receive the edge's refusal after unpublish: %v", err)
		}
		t.Log("A fresh TLS visitor received the edge's refusal for the owned name after unpublish.")
		if qualification != nil {
			qualification.completed = true
		}
	})
}
