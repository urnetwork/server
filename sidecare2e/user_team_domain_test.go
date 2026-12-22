//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// TEAM-7's hosted web path, with the supported CNAME custom host mode.
func TestE2eUserTeam7HostedCustomDomain(t *testing.T) {
	runUserTeamDomainLifecycle(t, false, false)
}

// A restored ownership proof clears a failing run. After a later complete
// lapse, the successor can claim the domain and publish from its own device.
func TestE2eUserTeam7(t *testing.T) {
	runUserTeamDomainLifecycle(t, true, false)
}

func runUserTeamDomainLifecycle(t *testing.T, handoff, mailCompanion bool) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		const domain = "company.team7.example"
		const host = "www." + domain
		settings := defaultDnsCertsSettings()
		settings.NetworkCount = 2
		settings.PebbleNonceRejectPercent = 0
		worldSettings := DefaultWorldSettings()
		worldSettings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockTlsedge}
		if mailCompanion {
			worldSettings.Blocks = append(worldSettings.Blocks, WorldBlockMxedge)
			worldSettings.Dnssec.ParentZones = append(worldSettings.Dnssec.ParentZones, dns.Fqdn(domain))
		}
		stack := newDnsCertsStackForWorld(t, settings, worldSettings)
		world := stack.World
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), settings.PhaseTimeout)
		defer cancel()

		proof := startUserTeamDomainProof(t, model.NetworkDomainChallengeName(domain))
		model.SetNetworkDomainResolver(proof)
		defer model.SetNetworkDomainResolver(nil)

		grants := []string{settings.DnsAclGrant, settings.TlsAclGrant(time.Now().Add(settings.TlsGrantLife))}
		teamGrants := grants
		var successorGrants []string
		if handoff {
			successorGrants = slices.Clone(grants)
		}
		if mailCompanion {
			teamGrants = append(teamGrants, defaultWorldSmokeMailSettings().AclGrants...)
		}
		team := userTeamDomainTeam(t, ctx, world, "ana", teamGrants)
		other := userTeamDomainTeam(t, ctx, world, "bea", successorGrants)
		if handoff {
			checkUserTeamDomainOwner(t, team)
			checkUserTeamDomainOwner(t, other)
		}
		args := &model.NetworkDomainArgs{Domain: domain}
		added := userTeamDomainCall[model.NetworkDomainResult](t, ctx, world, http.MethodPost, "/network/domain-add", team.Owner.Root, args)
		again := userTeamDomainCall[model.NetworkDomainResult](t, ctx, world, http.MethodPost, "/network/domain-add", team.Owner.Root, args)
		if added.Error != nil || added.Domain == nil || added.Domain.Verified || added.Domain.Domain != domain ||
			added.Domain.TxtName != model.NetworkDomainChallengeName(domain) || added.Domain.TxtValue == "" ||
			again.Error != nil || again.Domain == nil || again.Domain.TxtValue != added.Domain.TxtValue {
			t.Fatal("the Team API did not return a stable ownership challenge")
		}
		unverified := userTeamDomainCall[sidecar.NetworkDns](t, ctx, world, http.MethodGet, "/network/dns", team.Owner.Root, nil)
		if len(unverified.CustomDomains) != 0 {
			t.Fatal("the DNS console offered a delegation before domain verification")
		}
		proof.publish(added.Domain.TxtValue)
		verified := userTeamDomainCall[model.NetworkDomainResult](t, ctx, world, http.MethodPost, "/network/domain-verify", team.Owner.Root, args)
		if verified.Error != nil || verified.Domain == nil || !verified.Domain.Verified ||
			verified.Domain.VerifyTime == nil || verified.Domain.CheckTime == nil || verified.Domain.FailTime != nil {
			t.Fatal("the ownership verifier did not accept the signed-in Owner's TXT proof")
		}
		stored := model.GetNetworkDomain(ctx, team.NetworkId, domain)
		if stored == nil || stored.VerifyTime == nil || !stored.VerifyTime.Equal(*verified.Domain.VerifyTime) {
			t.Fatal("the verified claim was missing from the durable domain row")
		}

		// A second Team may prepare its challenge during a migration. Publishing
		// both proof values still leaves the existing verified owner in place.
		candidate := userTeamDomainCall[model.NetworkDomainResult](t, ctx, world, http.MethodPost, "/network/domain-add", other.Owner.Root, args)
		if candidate.Error != nil || candidate.Domain == nil || candidate.Domain.TxtValue == "" || candidate.Domain.TxtValue == added.Domain.TxtValue {
			t.Fatal("the second Team did not get its own pending challenge")
		}
		proof.publish(added.Domain.TxtValue, candidate.Domain.TxtValue)
		collision := userTeamDomainCall[model.NetworkDomainResult](t, ctx, world, http.MethodPost, "/network/domain-verify", other.Owner.Root, args)
		if collision.Error == nil || collision.Error.Message != "Another network has verified this domain." ||
			collision.Domain == nil || collision.Domain.Verified {
			t.Fatal("the incumbent Team's domain was not exclusive")
		}
		withdrawn := userTeamDomainCall[model.NetworkDomainResult](t, ctx, world, http.MethodPost, "/network/domain-remove", other.Owner.Root, args)
		if withdrawn.Error != nil || !withdrawn.Removed {
			t.Fatal("the second Team could not withdraw its own pending claim")
		}
		proof.publish(added.Domain.TxtValue)

		incumbent := publishUserTeamDomainHost(t, ctx, stack, team, domain, host, "ana-host")
		defer incumbent.close()
		incumbent.visit(t, ctx, stack)
		t.Log("The verified Team domain resolved through its CNAME and served the publishing device's Pebble certificate.")

		claim := &userTeamDomainClaim{team: team, domain: domain, checkedAt: *verified.Domain.CheckTime}
		var mail *userTeamDomainMailWitness
		if handoff {
			cleo, invite := checkUserTeamDomainSignIn(t, ctx, world, team, domain, mailCompanion)
			incumbent.visit(t, ctx, stack)
			t.Log("Cleo signed in with the verified Team domain while its Pebble app served the same response and leaf.")
			if mailCompanion {
				mail = checkUserTeamDomainMail(t, ctx, world, team, cleo, invite, domain)
			}
			userTeamDomainRecover(t, ctx, stack, proof, claim, incumbent, added.Domain.TxtValue, candidate.Domain.TxtValue)
		}
		var beforeDrop userTeamDomainAuditCursor
		if mailCompanion {
			checkUserTeamDomainDnsAvailability(t, ctx, stack, proof, claim, incumbent, added.Domain.TxtValue)
			beforeDrop = userTeamDomainAuditSequence(t, ctx, world, team, userTeamDomainAuditCursor{}, false)
		}
		userTeamDomainLapse(t, ctx, world, proof, claim)
		awaitQuotaDowngradeTlsRefusal(t, ctx, world, host, dnsCertsSpkiSha256(incumbent.leaf), []byte(settings.TlsRequest), settings.Tls)
		t.Log("After the seven-day failing run, the domain and host mapping disappeared and the TLS edge refused the host.")
		if mailCompanion {
			checkUserTeamDomainLapseConsequences(t, ctx, world, claim, mail, beforeDrop)
		}
		if handoff {
			userTeamDomainHandoff(t, ctx, stack, proof, claim, other, host, candidate.Domain.TxtValue, incumbent)
		}
	})
}

func checkUserTeamDomainSignIn(t testing.TB, ctx context.Context, world *World, team *WorldTeam, domain string, keepInvite bool) (*WorldTeamMember, *WorldTeamInvite) {
	t.Helper()
	cleo := signUpUserTeamDomainMember(t, ctx, world, domain)
	oidc := newUserTeamIdpForAddress(t, world, "idp."+domain, cleo.Email)
	oidc.registerProvider(ctx, t, team)
	if err := oidc.issuer.AddUser(&computetest.FakeOauthUserArgs{Name: cleo.Name, Email: cleo.Email}); err != nil {
		t.Fatal(err)
	}
	owner := team.Owner.Devices()[0]
	member, invite := oidc.admitInvite(t, ctx, team, owner, cleo)
	if keepInvite {
		t.Cleanup(invite.invite.Erase)
	} else {
		defer invite.invite.Erase()
	}
	if row := owner.Follower().VerifiedState().Member(member.MemberId); row.GetRole() != bridge.MemberRole_MEMBER_ROLE_MEMBER {
		t.Fatal("Ana's device did not verify Cleo's signed Team admission")
	}

	// A returning member starts with only the company address. Discovery
	// selects the provider through the domain claim that serves the app.
	result := oidc.signIn(t, ctx, cleo.Name, "")
	oidc.assertCredential(t, ctx, team, member, result)
	credential := "Bearer " + result.ByJwt
	if result.Linked || credential == member.Root {
		t.Fatal("Cleo's returning sign-in did not establish a fresh session for the linked member")
	}
	var account controller.GetNetworkUserResult
	userTeamIdpApi(t, ctx, world, http.MethodGet, "/network/user", credential, nil, http.StatusOK, &account)
	user := account.NetworkUser
	if account.Error != nil || user == nil || user.UserId != cleo.UserId || user.UserAuth == nil || *user.UserAuth != cleo.Email {
		t.Fatal("Cleo's fresh Team session did not reach the account verified at her company address")
	}
	if keepInvite {
		member.Root = credential
	}
	return member, invite
}

// The signup route sends the real verification code to this private mailbox.
type userTeamDomainSignupMailbox struct {
	address string
	codes   chan string
}

func (self *userTeamDomainSignupMailbox) SendAccountMessageTemplate(recipient string, template controller.Template, _ ...any) error {
	if recipient != self.address {
		return errors.New("the fixture mailbox serves only Cleo")
	}
	if verification, ok := template.(*controller.AuthVerifyTemplate); ok {
		select {
		case self.codes <- verification.VerifyCode:
		default:
			return errors.New("the fixture mailbox already holds the signup code")
		}
	}
	return nil
}

func signUpUserTeamDomainMember(t testing.TB, ctx context.Context, world *World, domain string) *WorldPerson {
	t.Helper()
	const name = "cleo"
	address := name + "@" + domain
	mailbox := &userTeamDomainSignupMailbox{address: address, codes: make(chan string, 1)}
	previousSender := controller.GetAWSMessageSender()
	controller.SetMessageSender(mailbox)
	defer controller.SetMessageSender(previousSender)

	networkName := name + strings.ReplaceAll(server.NewId().String(), "-", "")[20:]
	password := "Cl3!" + rand.Text()
	productUpdates := false
	var signup model.NetworkCreateResult
	userTeamIdpApi(t, ctx, world, http.MethodPost, "/auth/network-create", "", &model.NetworkCreateArgs{
		UserName: name, NetworkName: networkName, UserAuth: &address, Password: &password,
		Terms: true, VerifyUseNumeric: true, ProductUpdates: &productUpdates,
	}, http.StatusOK, &signup)
	if signup.Error != nil || signup.Network == nil || signup.Network.ByJwt != nil ||
		signup.VerificationRequired == nil || signup.VerificationRequired.UserAuth != address || signup.VerificationRequired.SendError != nil {
		t.Fatal("Cleo's new account did not await verification at her company address")
	}
	var code string
	select {
	case code = <-mailbox.codes:
	default:
		t.Fatal("Cleo's private mailbox did not receive the signup code")
	}
	if code == "" {
		t.Fatal("Cleo's private mailbox received an empty signup code")
	}
	var verified model.AuthVerifyResult
	userTeamIdpApi(t, ctx, world, http.MethodPost, "/auth/verify", "", &model.AuthVerifyArgs{
		UserAuth: address, VerifyCode: code,
	}, http.StatusOK, &verified)
	if verified.Error != nil || verified.Network == nil || verified.Network.ByJwt == "" {
		t.Fatal("the API did not sign Cleo in after verifying her company address")
	}
	claims, err := session.ParseByJwt(ctx, verified.Network.ByJwt)
	if err != nil || claims == nil || claims.NetworkId != signup.Network.NetworkId ||
		claims.UserId == (server.Id{}) || claims.MemberId != nil || claims.ClientId != nil {
		t.Fatal("Cleo's verification did not issue a session for her new personal account")
	}
	return &WorldPerson{
		Name: name, UserId: claims.UserId, PersonalNetworkId: claims.NetworkId, Email: address,
		PersonalRoot: "Bearer " + verified.Network.ByJwt,
	}
}

func userTeamDomainTeam(t testing.TB, ctx context.Context, world *World, name string, grants []string) *WorldTeam {
	t.Helper()
	settings := DefaultWorldTeamSettings()
	settings.Name = name
	settings.OwnerDeviceCount = 1
	settings.Tags = nil
	settings.Grants = grants
	settings.SidecarLimits["config_bases_per_min"] = 60
	team, err := world.AddTeamNetwork(ctx, settings)
	if err != nil {
		t.Fatal(err)
	}
	return team
}

func checkUserTeamDomainOwner(t testing.TB, team *WorldTeam) {
	t.Helper()
	owner := team.Owner.Devices()[0]
	identity := owner.Sidecar().Identity()
	state := owner.Follower().VerifiedState()
	if identity == nil || state == nil || identity.NetworkId != sidecar.Id(team.NetworkId) {
		t.Fatal("the domain claimant has no verified Team identity")
	}
	genesis, member := state.Genesis(), state.Member(team.Owner.MemberId)
	standing := state.Sidecar(identity.SidecarId)
	if !bytes.Equal(genesis.GetNetworkId(), sidecar.Id(team.NetworkId).Bytes()) ||
		!bytes.Equal(genesis.GetOwnerMemberId(), team.Owner.MemberId.Bytes()) ||
		!bytes.Equal(genesis.GetOwnerSidecarId(), identity.SidecarId.Bytes()) ||
		member.GetRole() != bridge.MemberRole_MEMBER_ROLE_OWNER || standing == nil || standing.MemberId != team.Owner.MemberId ||
		standing.Row.GetRevokedAt() != 0 {
		t.Fatal("the claimant's signed Team state does not bind its active Owner device")
	}
}

type userTeamDomainSite struct {
	host      string
	ownerName string
	publisher *dnsCertsPublisher
	leaf      *x509.Certificate
	close     func()
}

// Publishes the verified claim through the Team's private DNS and its device.
func publishUserTeamDomainHost(t testing.TB, ctx context.Context, stack *dnsCertsStack, team *WorldTeam, domain, host, deviceName string) *userTeamDomainSite {
	t.Helper()
	world, settings := stack.World, stack.settings
	dnsState := userTeamDomainCall[sidecar.NetworkDns](t, ctx, world, http.MethodGet, "/network/dns", team.Owner.Root, nil)
	if dnsState.Apex() == "" || len(dnsState.CustomDomains) != 1 || dnsState.CustomDomains[0].Domain != domain ||
		!strings.HasSuffix(dns.CanonicalName(dnsState.CustomDomains[0].AcmeChallengeTarget), ".acme."+dnsState.Root) {
		t.Fatal("the console did not report the verified domain's delegated DNS-01 target")
	}
	ownerName := dns.CanonicalName(settings.TlsHost + "." + dnsState.Apex())
	mapped := userTeamDomainCall[sidecar.DnsCustomHostAnswer](t, ctx, world, http.MethodPost, "/network/dns/custom-host-add", team.Owner.Root,
		&sidecar.DnsCustomHostAddRequest{Host: host, Owner: ownerName, Mode: sidecar.DnsCustomHostModeWeak, WeakDisclosureAccepted: true})
	if mapped.CustomHost == nil || mapped.CustomHost.Host != host || mapped.CustomHost.Owner != ownerName ||
		mapped.CustomHost.CaaMode != sidecar.DnsCustomHostModeWeak || mapped.CustomHost.State != sidecar.DnsCustomHostStateActive ||
		mapped.Disclosure != sidecar.DnsCustomHostWeakDisclosure {
		t.Fatal("the DNS console did not return the accepted CNAME host mapping")
	}
	stack.Resolver.MapHost(host, ownerName)
	stack.Resolver.Delegate(host, dnsState.CustomDomains[0].AcmeChallengeTarget)

	publisher := userTeamDomainPublisher(t, ctx, stack, team, deviceName)
	userTeamDomainCheckCname(t, ctx, stack, host, ownerName)
	leaf := userTeamDomainOrder(t, ctx, stack, team, publisher, domain, host)
	return serveUserTeamDomainHosts(t, ctx, stack, publisher, ownerName, userTeamDomainLeaf{host: host, leaf: leaf})[0]
}

// A custom host and the certificate issued for it on the publishing device's key.
type userTeamDomainLeaf struct {
	host string
	leaf *x509.Certificate
}

// Serves each host from the publishing device on its issued leaf, at the one owner the hosts map to. Closing any of the
// sites closes the socket they share.
func serveUserTeamDomainHosts(t testing.TB, ctx context.Context, stack *dnsCertsStack, publisher *dnsCertsPublisher, ownerName string, leaves ...userTeamDomainLeaf) []*userTeamDomainSite {
	t.Helper()
	world, settings := stack.World, stack.settings
	spki, err := worldTlsKeySpkiSha256(publisher.Device)
	if err != nil {
		t.Fatal(err)
	}
	hosts := []string{}
	for _, served := range leaves {
		if !bytes.Equal(dnsCertsSpkiSha256(served.leaf), spki) {
			t.Fatalf("the custom certificate of %s did not use the publishing device's key", served.host)
		}
		installed, err := publisher.Device.Sidecar().TlsDeviceCertificate([]string{served.host})
		if err != nil || installed == nil || len(installed.Certificate) == 0 || !bytes.Equal(installed.Certificate[0], served.leaf.Raw) {
			t.Fatalf("the publishing device did not install the issued custom leaf: %v", err)
		}
		hosts = append(hosts, served.host)
	}
	// Publish after issuance so the first socket registration sees the certified hosts.
	if err := world.StartSockets(ctx, publisher.Device); err != nil {
		t.Fatal(err)
	}
	if _, err := world.InstallApprovalGate(ctx, publisher.Device); err != nil {
		t.Fatal(err)
	}
	socketName := "tls/443/" + settings.TlsHost
	listener, err := world.Listen(ctx, publisher.Device, socketName, &sidecar.SocketListenSettings{AppMode: "raw"}, settings.Tls)
	if err != nil {
		t.Fatalf("listen on the mapped owner: %v", err)
	}
	echo := dnsCertsServeTls(publisher.Device, listener, hosts, publisher.answer, settings.Tls)
	closeSites := sync.OnceFunc(func() {
		listener.Close()
		echo.Wait()
	})
	published := false
	defer func() {
		if !published {
			closeSites()
		}
	}()
	if err := listener.UpdateTls(nil, hosts, nil); err != nil {
		t.Fatalf("announce the installed custom leaves on the socket: %v", err)
	}
	sites := []*userTeamDomainSite{}
	for _, served := range leaves {
		userTeamDomainAwaitRegistration(t, ctx, publisher, socketName, served.host, settings.Tls)
		sites = append(sites, &userTeamDomainSite{host: served.host, ownerName: ownerName, publisher: publisher, leaf: served.leaf, close: closeSites})
	}
	published = true
	t.Log("The publishing device installed each issued custom leaf and the socket service accepted the certified name.")
	return sites
}

func (self *userTeamDomainSite) visit(t testing.TB, ctx context.Context, stack *dnsCertsStack) {
	t.Helper()
	request := []byte(stack.settings.TlsRequest)
	want := bytes.TrimSuffix(self.publisher.answer(request), []byte("\n"))
	if _, err := dnsCertsAwaitVerifiedVisit(ctx, stack.World, self.host, stack.Pebble.Roots, request, want, self.leaf.Raw, stack.settings.Tls); err != nil {
		t.Fatalf("verify the enrolled publisher through the real TLS edge: %v", err)
	}
}

func userTeamDomainCall[T any](t testing.TB, ctx context.Context, world *World, method, path, credential string, body any) *T {
	t.Helper()
	status, answer, err := world.T3().Api().Call(ctx, method, path, credential, body)
	if err != nil || status != http.StatusOK {
		t.Fatalf("%s %s returned %d (%v)", method, path, status, err)
	}
	result := new(T)
	if err := json.Unmarshal(answer, result); err != nil {
		t.Fatalf("decode %s %s: %v", method, path, err)
	}
	return result
}

// A private registrar's one changing TXT RRset, carried over the real DNS wire.
type userTeamDomainProof struct {
	resolver    *net.Resolver
	address     string
	lock        sync.Mutex
	values      []string
	unavailable bool
}

func startUserTeamDomainProof(t testing.TB, name string) *userTeamDomainProof {
	t.Helper()
	packet, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := packet.LocalAddr().String()
	self := &userTeamDomainProof{
		address: address,
		resolver: &net.Resolver{
			PreferGo: true,
			Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "udp4", address)
			},
		},
	}
	name = dns.CanonicalName(name)
	ready := make(chan struct{})
	resolver := &dns.Server{PacketConn: packet, NotifyStartedFunc: func() { close(ready) }, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, q *dns.Msg) {
		answer := new(dns.Msg)
		answer.SetReply(q)
		answer.Authoritative = true
		if len(q.Question) != 1 || dns.CanonicalName(q.Question[0].Name) != name || q.Question[0].Qtype != dns.TypeTXT {
			answer.Rcode = dns.RcodeNameError
		} else {
			self.lock.Lock()
			if self.unavailable {
				answer.Rcode = dns.RcodeServerFailure
			} else {
				for _, value := range self.values {
					answer.Answer = append(answer.Answer, &dns.TXT{
						Hdr: dns.RR_Header{Name: name, Rrtype: dns.TypeTXT, Class: dns.ClassINET, Ttl: 1}, Txt: []string{value},
					})
				}
			}
			self.lock.Unlock()
		}
		_ = w.WriteMsg(answer)
	})}
	done := make(chan error, 1)
	go func() { done <- resolver.ActivateAndServe() }()
	select {
	case <-ready:
	case err := <-done:
		packet.Close()
		t.Fatalf("start the private registrar: %v", err)
	case <-t.Context().Done():
		packet.Close()
		t.Fatal(t.Context().Err())
	}
	t.Cleanup(func() {
		if err := resolver.Shutdown(); err != nil {
			t.Errorf("stop the private registrar: %v", err)
		}
		if err := <-done; err != nil {
			t.Errorf("the private registrar stopped: %v", err)
		}
	})
	return self
}

func (self *userTeamDomainProof) LookupTxt(ctx context.Context, name string) ([]string, error) {
	return self.resolver.LookupTXT(ctx, dns.CanonicalName(name))
}

func (self *userTeamDomainProof) publish(values ...string) {
	self.lock.Lock()
	defer self.lock.Unlock()
	self.values = slices.Clone(values)
}

func (self *userTeamDomainProof) setUnavailable(unavailable bool) {
	self.lock.Lock()
	defer self.lock.Unlock()
	self.unavailable = unavailable
}

func userTeamDomainPublisher(t testing.TB, ctx context.Context, stack *dnsCertsStack, team *WorldTeam, name string) *dnsCertsPublisher {
	t.Helper()
	world, settings := stack.World, stack.settings
	if err := worldAgeNetwork(ctx, team.NetworkId, settings.NetworkAge); err != nil {
		t.Fatal(err)
	}
	if err := world.VerifyNetwork(ctx, team.WorldNetwork, false, settings.Tls); err != nil {
		t.Fatal(err)
	}
	devices, err := team.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{Count: 1, Name: name, Settings: func(_ string, settings *sidecar.SidecarSettings) {
		settings.Tls.CertsResource = world.T3().Api().ServiceOrigin("certs")
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := team.AdmitMemberDevices(ctx, team.Owner, nil, devices); err != nil {
		t.Fatal(err)
	}
	return certifyUserTeamDomainPublisher(t, ctx, stack, team.WorldNetwork, devices[0])
}

// Makes an admitted device of network a publisher: its TLS component runs and holds the network's ordinary certificate.
func certifyUserTeamDomainPublisher(t testing.TB, ctx context.Context, stack *dnsCertsStack, network *WorldNetwork, device *sidecart3.T3Device) *dnsCertsPublisher {
	t.Helper()
	world, settings := stack.World, stack.settings
	args, err := device.Sidecar().TlsForegroundComponentArgs()
	if err != nil {
		t.Fatal(err)
	}
	component, err := sidecar.NewTlsComponent(world.T3().Context(), args)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := device.Sidecar().AddComponent(component); err != nil {
		component.Close()
		t.Fatal(err)
	}
	publisher := &dnsCertsPublisher{
		Network: &dnsCertsNetwork{WorldNetwork: network}, Device: device,
		Component: component, SidecarId: device.Sidecar().Identity().SidecarId,
	}
	orderCtx, cancel := context.WithTimeout(ctx, settings.OrderTimeout)
	var order sync.WaitGroup
	defer func() { cancel(); order.Wait() }()
	order.Go(func() { publisher.ordered(dnsCertsEnsureCertificate(orderCtx, device, settings)) })
	awaitOrder := func(publisher *dnsCertsPublisher, rows []*sidecar.TlsCertRecord) bool {
		_, err := publisher.Order()
		return len(rows) != 0 || err != nil
	}
	if err := dnsCertsAwaitRows(orderCtx, []*dnsCertsPublisher{publisher}, settings, awaitOrder); err != nil {
		t.Fatalf("queue the network's ordinary certificate: %v (%s)", err, stack.DescribeCerts())
	}
	if _, err := dnsCertsKick(orderCtx, "tls_cert_orders"); err != nil {
		t.Fatal(err)
	}
	order.Wait()
	if _, err := publisher.Order(); err != nil {
		t.Fatalf("order the network's ordinary certificate: %v (%s)", err, stack.DescribeCerts())
	}
	return publisher
}

func userTeamDomainCheckCname(t testing.TB, ctx context.Context, stack *dnsCertsStack, host, owner string) {
	t.Helper()
	want := dnsCertsLbAddresses(stack.World, dns.TypeA)
	if len(want) == 0 {
		t.Fatal("the private TLS edge has no advertised address")
	}
	err := dnsCertsRetry(ctx, stack.settings.Dns.RetryInterval, func() error {
		cname, err := stack.Resolver.LookupCname(ctx, host)
		if err != nil {
			return err
		}
		if cname != owner {
			return errors.New("the registrar's custom host does not point to the Team's owner name")
		}
		answer, err := stack.Resolver.exchange(ctx, host, dns.TypeA)
		if err != nil {
			return err
		}
		if !slices.Equal(dnsCertsAnswerAddresses(answer, owner, dns.TypeA), want) {
			return errors.New("the owner's A answer does not name the verified fixture edge")
		}
		return stack.Keys.Verify(answer, owner, dns.TypeA, time.Now())
	})
	if err != nil {
		t.Fatalf("read the DNSSEC-verified address through the customer CNAME: %v", err)
	}
}

func userTeamDomainAwaitRegistration(t testing.TB, ctx context.Context, publisher *dnsCertsPublisher, socketName, host string, settings *WorldTlsSettings) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, settings.VisitTimeout)
	defer cancel()
	store := model.NewSocketStore(nil, nil)
	clientId := connect.Id(publisher.Device.Sidecar().Identity().ClientId)
	if err := dnsCertsRetry(ctx, settings.RetryInterval, func() error {
		listeners, err := store.ListListeners(ctx, connect.Id(publisher.Network.NetworkId), []byte(socketName))
		if err != nil {
			return err
		}
		for _, listener := range listeners {
			if listener.Candidate.ListenerClientId == clientId && listener.Candidate.Serving &&
				slices.Contains(listener.Candidate.CertifiedNames, host) {
				return nil
			}
		}
		return errors.New("the serving socket lease does not carry the certified custom name")
	}); err != nil {
		t.Fatalf("wait for the socket service to select the publisher by custom SNI: %v", err)
	}
}

// The orderer stores its private ACME account key in the publisher's member
// secret repo via the same EVS calls the native CLI uses.
type userTeamDomainKeyFiles struct {
	client *sidecar.EvsClient
}

func (self userTeamDomainKeyFiles) ReadKeyFile(ctx context.Context, repoId sidecar.Id, domain string) ([]byte, error) {
	var key bytes.Buffer
	if _, err := self.client.Repo(repoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: sidecar.TlsCustomKeyFilePath(domain), Fresh: true}, &key); err != nil {
		return nil, sidecar.ErrTlsCustomKeyUnavailable
	}
	return key.Bytes(), nil
}

func (self userTeamDomainKeyFiles) WriteKeyFile(ctx context.Context, repoId sidecar.Id, domain string, data []byte) error {
	_, err := self.client.Repo(repoId).Write(ctx, &sidecar.EvsWriteArgs{
		Path: sidecar.TlsCustomKeyFilePath(domain), Content: bytes.NewReader(data), Size: int64(len(data)),
	})
	return err
}

func userTeamDomainOrder(t testing.TB, ctx context.Context, stack *dnsCertsStack, team *WorldTeam, publisher *dnsCertsPublisher, domain, host string) *x509.Certificate {
	t.Helper()
	orderer, _ := newUserTeamDomainOrderer(t, ctx, stack, publisher, team.Owner.MemberId, domain)
	return issueUserTeamDomainLeaf(t, ctx, stack, publisher, orderer, host)
}

// The publishing device's orderer and the account it made at Pebble for domain, whose key is in memberId's new secret
// repo.
func newUserTeamDomainOrderer(t testing.TB, ctx context.Context, stack *dnsCertsStack, publisher *dnsCertsPublisher, memberId sidecar.Id, domain string) (*sidecar.TlsCustomDomainOrderer, *sidecar.TlsCustomAccount) {
	t.Helper()
	device := publisher.Device
	evs, err := device.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	repo, err := evs.CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{Kind: protocol.RepoKind_REPO_KIND_SECRET, OwnerMemberId: &memberId, Confirmed: true})
	if err != nil {
		t.Fatalf("create the member's secret repo for the custom domain: %v", err)
	}
	settings := sidecar.DefaultTlsCustomSettings()
	settings.DirectoryUrl = stack.Pebble.DirectoryUrl
	settings.Profile = sidecartest.PebbleProfileTlsServer
	settings.OrderPollInterval = stack.settings.CustomOrderPollInterval
	acme := newDnsCertsAcmeClient(stack.Pebble.DirectoryUrl, stack.desktopAcmeHttp, settings)
	deps, _, err := device.Sidecar().TlsCustomOrdererDeps(ctx, acme, stack.Resolver, userTeamDomainKeyFiles{client: evs})
	if err != nil {
		t.Fatal(err)
	}
	orderer, err := sidecar.NewTlsCustomDomainOrderer(deps, settings)
	if err != nil {
		t.Fatal(err)
	}
	account, err := orderer.CreateAccount(ctx, domain, repo.RepoId(), 0)
	if err != nil {
		t.Fatalf("create the custom domain's account at Pebble: %v", err)
	}
	return orderer, account
}

// Runs orderer's passes until the publishing device holds a leaf for host, issued by the delegated DNS-01 challenge.
func issueUserTeamDomainLeaf(t testing.TB, ctx context.Context, stack *dnsCertsStack, publisher *dnsCertsPublisher, orderer *sidecar.TlsCustomDomainOrderer, host string) *x509.Certificate {
	t.Helper()
	var leaf *x509.Certificate
	if err := dnsCertsRetry(ctx, stack.settings.CustomPassInterval, func() error {
		if err := publisher.Component.CertManager().Sync(ctx); err != nil {
			return err
		}
		if _, err := orderer.RunOnce(ctx); err != nil {
			return err
		}
		rows, err := dnsCertsCustomCerts(ctx, publisher.Network.NetworkId)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if row.CustomHost == host && row.SidecarId == publisher.SidecarId && row.State == sidecar.TlsCertStateCustomIssued {
				leaf, err = dnsCertsVerifyChain(row.Chain, stack.Pebble.Roots, []string{host}, time.Now())
				return err
			}
		}
		return errors.New("the publishing device's custom certificate is still pending")
	}); err != nil {
		t.Fatalf("issue the valid custom leaf with the delegated DNS-01 challenge: %v (%s)", err, stack.DescribeCerts())
	}
	if err := publisher.Component.CertManager().Sync(ctx); err != nil {
		t.Fatal(err)
	}
	return leaf
}

type userTeamDomainClaim struct {
	team      *WorldTeam
	domain    string
	checkedAt time.Time
}

// A temporary registrar change starts a failing run. A restored proof clears
// the failure while the incumbent's verified hostname stays available.
func userTeamDomainRecover(t testing.TB, ctx context.Context, stack *dnsCertsStack, proof *userTeamDomainProof,
	claim *userTeamDomainClaim, incumbent *userTeamDomainSite, currentProof, otherProof string) {
	t.Helper()
	world := stack.World
	settings := model.DefaultNetworkDomainSettings()
	before := model.GetNetworkDomain(ctx, claim.team.NetworkId, claim.domain)
	if before == nil || before.VerifyTime == nil || before.FailTime != nil || currentProof == otherProof {
		t.Fatal("the incumbent did not begin with its own healthy proof")
	}
	firstFailure := claim.checkedAt.Add(settings.RecheckInterval)
	proof.publish(otherProof)
	const failedDays = 3
	for day := range failedDays {
		at := firstFailure.Add(time.Duration(day) * settings.RecheckInterval)
		result := model.RecheckNetworkDomains(ctx, at, nil, settings)
		row := model.GetNetworkDomain(ctx, claim.team.NetworkId, claim.domain)
		if result.After != nil || result.CheckedCount != 1 || result.FailedCount != 1 || result.DroppedCount != 0 ||
			row == nil || row.VerifyTime == nil || !row.VerifyTime.Equal(*before.VerifyTime) ||
			row.FailTime == nil || !row.FailTime.Equal(firstFailure) || row.CheckTime == nil || !row.CheckTime.Equal(at) {
			t.Fatalf("the transient registrar change did not leave a verified incumbent on failing day %d", day+1)
		}
	}
	incumbent.visit(t, ctx, stack)
	proof.publish(currentProof)
	recoveredAt := firstFailure.Add(failedDays * settings.RecheckInterval)
	result := model.RecheckNetworkDomains(ctx, recoveredAt, nil, settings)
	row := model.GetNetworkDomain(ctx, claim.team.NetworkId, claim.domain)
	if result.After != nil || result.CheckedCount != 1 || result.FailedCount != 0 || result.DroppedCount != 0 ||
		row == nil || row.VerifyTime == nil || !row.VerifyTime.Equal(*before.VerifyTime) || row.FailTime != nil ||
		row.CheckTime == nil || !row.CheckTime.Equal(recoveredAt) {
		t.Fatal("the returning proof did not clear the incumbent's failing run")
	}
	dnsState := userTeamDomainCall[sidecar.NetworkDns](t, ctx, world, http.MethodGet, "/network/dns", claim.team.Owner.Root, nil)
	if len(dnsState.CustomDomains) != 1 || dnsState.CustomDomains[0].Domain != claim.domain ||
		len(dnsState.CustomHosts) != 1 || dnsState.CustomHosts[0].Owner != incumbent.ownerName {
		t.Fatal("restoring the proof changed the incumbent's verified DNS mapping")
	}
	claim.checkedAt = recoveredAt
	t.Log("The incumbent served its certified app during a temporary TXT mismatch and restored the same verified claim")
}

// A successor proves a fresh claim after the incumbent's full lapse and
// serves from its own enrolled publisher and certificate key.
func userTeamDomainHandoff(t testing.TB, ctx context.Context, stack *dnsCertsStack, proof *userTeamDomainProof,
	claim *userTeamDomainClaim, successor *WorldTeam, host string, withdrawnProof string, incumbent *userTeamDomainSite) {
	t.Helper()
	world := stack.World
	if model.GetNetworkDomain(ctx, claim.team.NetworkId, claim.domain) != nil ||
		model.GetNetworkDomain(ctx, successor.NetworkId, claim.domain) != nil {
		t.Fatal("the full lapse left a standing or pending claim before the handoff")
	}
	args := &model.NetworkDomainArgs{Domain: claim.domain}
	added := userTeamDomainCall[model.NetworkDomainResult](t, ctx, world, http.MethodPost, "/network/domain-add", successor.Owner.Root, args)
	if added.Error != nil || added.Domain == nil || added.Domain.Verified || added.Domain.TxtValue == "" ||
		added.Domain.TxtValue == withdrawnProof || added.Domain.TxtName != model.NetworkDomainChallengeName(claim.domain) {
		t.Fatal("the successor did not receive a fresh ownership challenge")
	}
	unverified := userTeamDomainCall[sidecar.NetworkDns](t, ctx, world, http.MethodGet, "/network/dns", successor.Owner.Root, nil)
	if len(unverified.CustomDomains) != 0 || len(unverified.CustomHosts) != 0 {
		t.Fatal("the successor's console published an unverified claim")
	}
	proof.publish(added.Domain.TxtValue)
	verified := userTeamDomainCall[model.NetworkDomainResult](t, ctx, world, http.MethodPost, "/network/domain-verify", successor.Owner.Root, args)
	row := model.GetNetworkDomain(ctx, successor.NetworkId, claim.domain)
	if verified.Error != nil || verified.Domain == nil || !verified.Domain.Verified || verified.Domain.VerifyTime == nil ||
		row == nil || row.NetworkId != successor.NetworkId || row.VerifyTime == nil || !row.VerifyTime.Equal(*verified.Domain.VerifyTime) {
		t.Fatal("the successor's fresh proof did not establish durable ownership")
	}
	site := publishUserTeamDomainHost(t, ctx, stack, successor, claim.domain, host, "bea-host")
	defer site.close()
	if site.ownerName == incumbent.ownerName || site.publisher.SidecarId == incumbent.publisher.SidecarId ||
		bytes.Equal(dnsCertsSpkiSha256(site.leaf), dnsCertsSpkiSha256(incumbent.leaf)) {
		t.Fatal("the successor did not publish through its distinct owner, device and certificate key")
	}
	site.visit(t, ctx, stack)
	previous := userTeamDomainCall[sidecar.NetworkDns](t, ctx, world, http.MethodGet, "/network/dns", claim.team.Owner.Root, nil)
	if len(previous.CustomDomains) != 0 || len(previous.CustomHosts) != 0 {
		t.Fatal("the predecessor's console regained an expired claim during the handoff")
	}
	t.Log("The successor's fresh signed-in claim now serves its own app and certificate at the same private hostname")
}

func userTeamDomainLapse(t testing.TB, ctx context.Context, world *World, proof *userTeamDomainProof, claim *userTeamDomainClaim) {
	t.Helper()
	settings := model.DefaultNetworkDomainSettings()
	const day = 24 * time.Hour
	const failingDays = 7
	if settings.RecheckInterval != day || settings.DropAfter != failingDays*day {
		t.Fatal("the domain's published daily and seven-day windows changed")
	}
	check := func(at time.Time, checked, failed, dropped int) {
		t.Helper()
		// The scheduled task calls this same pass with server.NowUtc. Supply
		// the clock here to exercise the full window with the deployed settings.
		result := model.RecheckNetworkDomains(ctx, at, nil, settings)
		if result.After != nil || result.CheckedCount != checked || result.FailedCount != failed || result.DroppedCount != dropped {
			t.Fatalf("the recheck at %s reported checked/failed/dropped %d/%d/%d, want %d/%d/%d", at, result.CheckedCount, result.FailedCount, result.DroppedCount, checked, failed, dropped)
		}
	}
	healthy := claim.checkedAt.Add(day)
	check(healthy.Add(-time.Microsecond), 0, 0, 0)
	check(healthy, 1, 0, 0)
	proof.publish()
	firstFailure := healthy.Add(day)
	for elapsed := range failingDays {
		at := firstFailure.Add(time.Duration(elapsed) * day)
		check(at, 1, 1, 0)
		row := model.GetNetworkDomain(ctx, claim.team.NetworkId, claim.domain)
		if row == nil || row.VerifyTime == nil || row.FailTime == nil || !row.FailTime.Equal(firstFailure) ||
			row.CheckTime == nil || !row.CheckTime.Equal(at) {
			t.Fatalf("the domain did not retain ownership on day %d of the failing run", elapsed)
		}
	}
	dropAt := firstFailure.Add(failingDays * day)
	check(dropAt.Add(-time.Microsecond), 0, 0, 0)
	dnsState := userTeamDomainCall[sidecar.NetworkDns](t, ctx, world, http.MethodGet, "/network/dns", claim.team.Owner.Root, nil)
	if len(dnsState.CustomDomains) != 1 || len(dnsState.CustomHosts) != 1 {
		t.Fatal("the DNS console lost the custom domain or its host before the failing run reached seven days")
	}
	check(dropAt, 1, 1, 1)
	if row := model.GetNetworkDomain(ctx, claim.team.NetworkId, claim.domain); row != nil {
		t.Fatal("the expired domain remained in the durable ownership table")
	}
	dnsState = userTeamDomainCall[sidecar.NetworkDns](t, ctx, world, http.MethodGet, "/network/dns", claim.team.Owner.Root, nil)
	if len(dnsState.CustomDomains) != 0 || len(dnsState.CustomHosts) != 0 {
		t.Fatal("the DNS console still listed the withdrawn custom domain or host")
	}
}
