//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// A Team's direct mail endpoints use real SMTP receivers, DNS, encrypted EVS and probe recording.
// Only the public address bindings are translated to private loopback ports.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/smtp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/api/handlers"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/dnsservice"
	"github.com/urnetwork/sidecar/mxedgeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"golang.org/x/net/dns/dnsmessage"
)

// The strict custom-MX claim in the native reader's displayed TLS statement.
const userMail8StrictClaimText = "could not redirect a DANE-validating sender's mail"

// MAIL-8's two authorized direct receivers, strict refusal on the old edge route, and sender retry during an outage.
func TestE2eUserMailDirectMxFailover(t *testing.T) {
	runUserMail8DirectFailover(t, nil)
}

func runUserMail8DirectFailover(t *testing.T, run *userMail8Qualification) {
	t.Helper()
	e2eTestEnv().Run(t, func(t testing.TB) {
		const customerDomain = "studio.customer.example"
		const customerMxHost = "mx." + customerDomain
		worldSettings := DefaultWorldSettings()
		worldSettings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockMxedge, WorldBlockDns, WorldBlockDnsedge}
		worldSettings.Dnssec = defaultWorldDnssecSettings()
		worldSettings.Dnssec.ParentZones = append(worldSettings.Dnssec.ParentZones, dns.Fqdn(customerDomain))
		world := NewWorld(t, worldSettings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 7*time.Minute)
		defer cancel()
		teamSettings := DefaultWorldTeamSettings()
		teamSettings.Name = "studio-mx"
		teamSettings.OwnerDeviceCount = 2
		teamSettings.Grants = defaultWorldSmokeMailSettings().AclGrants
		teamSettings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, teamSettings)
		if err != nil {
			t.Fatal(err)
		}
		if err := worldAgeNetwork(ctx, team.NetworkId, defaultWorldSmokeMailSettings().SenderNetworkAge); err != nil {
			t.Fatal(err)
		}
		devices := team.Owner.Devices()
		owner := devices[0]
		mailSettings := DefaultWorldMailSettings()
		mailClients := make([]*sidecar.MailClient, 0, len(devices))
		for _, device := range devices {
			if _, err := world.InstallDeviceGate(ctx, device, sidecar.SidecarActionAliasCreate); err != nil {
				t.Fatal(err)
			}
			client, err := world.StartMail(ctx, device, false, mailSettings)
			if err != nil {
				t.Fatal(err)
			}
			mailClients = append(mailClients, client)
		}
		ownerMail := mailClients[0]
		if _, err := world.EnableMail(ctx, owner, ownerMail, mailSettings); err != nil {
			t.Fatal(err)
		}
		alias, err := ownerMail.CreateAlias(ctx, &sidecar.MailAliasCreateArgs{LocalPart: "bookings"})
		if err != nil || alias == nil || !alias.Known {
			t.Fatalf("creating the bookings address: %v", err)
		}
		_, domain, _ := strings.Cut(alias.Address, "@")
		mxHost := "mx." + domain
		// These addresses are fixture DNS data. Every internet sender and probe dials the loopback map below.
		publicAddresses := []netip.Addr{netip.MustParseAddr("11.22.33.4"), netip.MustParseAddr("11.22.33.5")}
		endpoints := map[netip.Addr]*userDirectMxEndpoint{}
		var keys [][]byte
		var assignments []*handlers.MailDirectMxReceiverArgs
		mailbox := &mailMailbox{Network: &mailNetwork{WorldNetwork: team.WorldNetwork}, Name: alias.Address, RepoId: alias.MailboxRepoId}
		for index, device := range devices {
			if err := awaitMailAliases(ctx, device, mailClients[index], []string{alias.Address}, mailSettings); err != nil {
				t.Fatal(err)
			}
			if err := awaitMailDepositRight(ctx, device, mailbox, mailSettings); err != nil {
				t.Fatal(err)
			}
			endpoint, digest := newUserDirectMxEndpoint(ctx, t, world, device, mailClients[index], mxHost, customerDomain, mailSettings)
			address := publicAddresses[index]
			endpoints[address] = endpoint
			keys = append(keys, digest)
			assignments = append(assignments, &handlers.MailDirectMxReceiverArgs{
				ReceiverSidecarId: server.Id(device.Sidecar().Identity().SidecarId), Address: address.String(),
			})
		}
		edgeDns, err := world.AwaitMailDns(ctx, domain, keys, nil)
		if err != nil {
			t.Fatal(err)
		}
		const from = "customer@sender.example"
		delivery := func(subject, messageId, address string, route *WorldMailDns) *WorldMailDelivery {
			return &WorldMailDelivery{Dns: route, From: from, To: []string{address},
				Message: worldMailMessageBytes(from, address, subject, messageId, "Can I book a rehearsal?")}
		}
		const edgeSubject = "Bookings before strict mode"
		deliverOfflineMailBeforeDataRetries(t, ctx, world, delivery(edgeSubject, "before@sender.example", alias.Address, edgeDns), mailSettings)
		if _, err := world.AwaitMailMessage(ctx, owner, ownerMail, edgeSubject, nil, mailSettings); err != nil {
			t.Fatal(err)
		}
		strict := true
		filed, err := owner.Sidecar().SaveServiceSettings(ctx, &sidecar.ServiceSettingsChange{MailStrict: &strict}, sidecar.SidecarActConfirmed)
		if err != nil || filed == nil || !filed.MailStrict {
			t.Fatalf("Ana could not turn on signed strict mode: %+v, %v", filed, err)
		}
		if err := team.Sync(ctx, owner.Follower().Client().Pin().GetVersion()); err != nil {
			t.Fatal(err)
		}
		for _, device := range devices {
			serviceSettings, known := device.Follower().VerifiedState().HeadSettings()
			if !known || !sidecar.MailStrictSetting(serviceSettings) {
				t.Fatalf("%s did not follow the signed strict setting", device.Name)
			}
		}
		const refusedSubject = "Spliced mail refused in strict mode"
		refused := world.DeliverMail(ctx, delivery(refusedSubject, "blocked@sender.example", alias.Address, edgeDns), mailSettings)
		if refused == nil || !strings.HasPrefix(refused.Error(), "STARTTLS:") || !strings.Contains(refused.Error(), "handshake failure") {
			t.Fatalf("the existing URnetwork-zone SMTP splice did not refuse its TLS handshake under strict mode: %v", refused)
		}

		status, response, err := world.T3().Api().Call(ctx, http.MethodPost, "/mail/direct-mx", team.Owner.Root,
			&handlers.MailDirectMxArgs{Receivers: assignments})
		var pending handlers.MailDirectMxResult
		if err != nil || status != http.StatusOK || json.Unmarshal(response, &pending) != nil || len(pending.Receivers) != len(assignments) {
			t.Fatalf("Ana's direct mail settings returned HTTP %d: %v (%s)", status, err, response)
		}
		for _, row := range pending.Receivers {
			if row.State != string(model.MailDirectMxStatePending) || row.VerifyTime != 0 {
				t.Fatalf("a server was advertised before its probe: %+v", row)
			}
		}
		edgeRoute := model.MailRouteName(world.HostsSettings().DnsRoot, mxHost)
		if route, err := model.GetMailRoute(ctx, edgeRoute); err != nil || route == nil || route.NetworkId != team.NetworkId {
			t.Fatalf("the existing route disappeared before either direct receiver passed a probe: %+v, %v", route, err)
		}
		dial := func(ctx context.Context, address netip.AddrPort) (net.Conn, error) {
			endpoint := endpoints[address.Addr()]
			if endpoint == nil || address.Port() != worldMailPort {
				return nil, fmt.Errorf("SMTP address %s is outside the private fixture", address)
			}
			return (&net.Dialer{}).DialContext(ctx, "tcp4", endpoint.address)
		}
		probeSource, endProbeSource, err := world.edgeClientSource("mxedge", 1)
		if err != nil {
			t.Fatal(err)
		}
		defer endProbeSource()
		probeSettings := mxedgeservice.DefaultMxDirectMxSettings()
		probeSettings.EhloName = world.HostsSettings().SmtpHeloName
		prober, err := mxedgeservice.NewMxDirectMxProber(&mxedgeservice.MxDirectMxProberArgs{
			Store: model.NewMxDirectMxStore(world.HostsSettings().DnsRoot, probeSource), Dial: dial,
			PublicAddress: func(address netip.Addr) bool {
				return dnsservice.ValidateDirectMxAddresses([]netip.Addr{address}, nil) == nil
			},
			Settings: probeSettings,
		})
		if err != nil {
			t.Fatal(err)
		}
		probeRoot := world.HostsSettings().DnsRoot
		beforeProbes, err := dnsCertsRootSerial(ctx, probeRoot)
		if err != nil {
			t.Fatal(err)
		}
		prober.ProbeAll(ctx)
		checkUserDirectMxRows(t, ctx, team.NetworkId, publicAddresses, model.MailDirectMxStateVerified)
		if route, err := model.GetMailRoute(ctx, edgeRoute); err != nil || route != nil {
			t.Fatalf("the Team's verified direct MX still has an edge route: %+v, %v", route, err)
		}
		journal, err := dnsCertsJournal(ctx, probeRoot, beforeProbes, 32)
		if err != nil {
			t.Fatal(err)
		}
		var published []string
		for _, row := range journal {
			for _, rrset := range row.Upserts {
				if dns.CanonicalName(rrset.Owner) == dns.CanonicalName(mxHost) && rrset.Type == dns.TypeA && rrset.Kind == dnsservice.DnsRecordKindDirect {
					published = rrset.Rdata
				}
			}
		}
		if len(published) != len(publicAddresses) || !slices.Contains(published, publicAddresses[0].String()) || !slices.Contains(published, publicAddresses[1].String()) {
			t.Fatalf("two probes verified but the committed DNS journal advertised %v for %s", published, mxHost)
		}
		if answer, err := world.AwaitDnsAnswer(ctx, mxHost, dns.TypeA, func(answer *dns.Msg) bool {
			var addresses []netip.Addr
			for _, rr := range answer.Answer {
				if a, ok := rr.(*dns.A); ok {
					address, _ := netip.AddrFromSlice(a.A.To4())
					addresses = append(addresses, address)
				}
			}
			return dnsAnswerSigned(answer, dns.TypeA) && len(addresses) == len(publicAddresses) && slices.Contains(addresses, publicAddresses[0]) && slices.Contains(addresses, publicAddresses[1])
		}, nil); err != nil {
			t.Fatalf("the direct DNS RRset did not reach the edge: %v (%v)", err, answer)
		}
		publishUserDirectMxCustomerDomain(ctx, t, world, team, customerDomain, customerMxHost, publicAddresses, keys)
		if route, err := model.GetMailRoute(ctx, model.MailRouteName(world.HostsSettings().DnsRoot, customerMxHost)); err != nil || route != nil {
			t.Fatalf("the customer's MX unexpectedly points to an edge route: %+v, %v", route, err)
		}
		anchors, err := world.dnssec.Anchors()
		if err != nil {
			t.Fatal(err)
		}
		resolver := sidecar.NewSmtpMxDnsResolver(world.dnssec, anchors, nil, sidecar.RealClock{})
		mx, err := resolver.LookupMx(ctx, customerDomain)
		if err != nil || !mx.Secure || len(mx.Hosts) != 1 || mx.Hosts[0].Host != customerMxHost {
			t.Fatalf("the sender's authenticated MX lookup: %+v, %v", mx, err)
		}
		addresses, err := resolver.LookupAddresses(ctx, customerMxHost)
		if err != nil || len(addresses) != len(publicAddresses) || !slices.Contains(addresses, publicAddresses[0]) || !slices.Contains(addresses, publicAddresses[1]) {
			t.Fatalf("the sender's authenticated addresses for the direct MX: %v, %v", addresses, err)
		}
		tlsa, err := resolver.LookupTlsa(ctx, customerMxHost)
		if err != nil || !tlsa.Secure {
			t.Fatalf("the sender's authenticated TLSA lookup: %+v, %v", tlsa, err)
		}
		dane := sidecar.NewSmtpDane(anchors, nil, nil)
		chain := append(bytes.Clone(mx.Chain), tlsa.Chain...)
		checkPeer := func(state tls.ConnectionState) error {
			outcome, err := dane.Authenticate(customerDomain, customerMxHost, chain, state.PeerCertificates)
			if err != nil || outcome.Status != sidecar.SmtpDaneStatusAuthenticated {
				return fmt.Errorf("the direct receiver did not match the DNSSEC-authenticated TLSA: %v", err)
			}
			return nil
		}
		local, _, _ := strings.Cut(alias.Address, "@")
		customerAddress := local + "@" + customerDomain
		readDirect := func(subject, messageId string) *WorldMailMessage {
			t.Helper()
			message, err := world.AwaitMailMessage(ctx, owner, ownerMail, subject, nil, mailSettings)
			if err != nil {
				t.Fatal(err)
			}
			read := message.Read
			if strings.TrimSpace(read.Text) != "Can I book a rehearsal?" || read.Entry.GetMessageId() != messageId || read.Entry.GetAddress() != customerAddress {
				t.Fatalf("the direct message changed: %+v", read)
			}
			if read.LabelStatement == "" || read.Entry.GetTlsBasis().GetStrictCustomMx() || strings.Contains(read.LabelStatement, userMail8StrictClaimText) {
				t.Fatalf("the direct message did not display an ordinary TLS statement: %q", read.LabelStatement)
			}
			return message
		}
		directDns := &WorldMailDns{Domain: customerDomain, MxHost: customerMxHost, Addresses: addresses}
		deliver := func(subject, messageId string) (netip.Addr, error) {
			t.Helper()
			return sendUserDirectMail(ctx, dial, addresses, delivery(subject, messageId, customerAddress, directDns), checkPeer)
		}
		const firstSubject = "Bookings on the direct MX"
		const firstId = "first@sender.example"
		first, err := deliver(firstSubject, firstId)
		if err != nil || first != addresses[0] {
			t.Fatalf("the sender did not reach its first direct receiver: %v, %v", first, err)
		}
		readDirect(firstSubject, firstId)
		if err := endpoints[first].stop(); err != nil {
			t.Fatal(err)
		}
		const backupSubject = "Bookings on the backup MX"
		const backupId = "backup@sender.example"
		backup, err := deliver(backupSubject, backupId)
		if err != nil || backup != addresses[1] {
			t.Fatalf("the sender did not fail over to its second direct receiver: %v, %v", backup, err)
		}
		backupMessage := readDirect(backupSubject, backupId)
		if run.at(userMail8AfterBackup) {
			run.checkRecovery(t, ctx, world, owner, alias.MailboxRepoId, backupMessage)
		}
		if err := endpoints[backup].stop(); err != nil {
			t.Fatal(err)
		}
		prober.ProbeAll(ctx)
		checkUserDirectMxRows(t, ctx, team.NetworkId, publicAddresses, model.MailDirectMxStateFailing)
		const retrySubject = "Bookings after both MXs were offline"
		const retryId = "retry@sender.example"
		if receivedAt, err := deliver(retrySubject, retryId); receivedAt.IsValid() || !errors.Is(err, errUserDirectMxUnavailable) {
			t.Fatalf("both unavailable endpoints did not leave the message for retry: %v, %v", receivedAt, err)
		}
		if route, err := model.GetMailRoute(ctx, edgeRoute); err != nil || route != nil {
			t.Fatalf("the direct MX outage restored an edge route: %+v, %v", route, err)
		}
		endpoints[backup].start(ctx, t)
		if receivedAt, err := deliver(retrySubject, retryId); err != nil || receivedAt != backup {
			t.Fatalf("the queued sender retry did not reach the recovered receiver: %v, %v", receivedAt, err)
		}
		retriedMessage := readDirect(retrySubject, retryId)
		requireOfflineMailCount(t, ctx, ownerMail, 4)
		if run.at(userMail8AfterRetry) {
			run.checkRecovery(t, ctx, world, owner, alias.MailboxRepoId, retriedMessage)
		}
		if run != nil {
			run.journeys++
		}
	})
}

// Publishes external customer DNS with an independent signing key and proves the DNS name through the Owner API.
func publishUserDirectMxCustomerDomain(ctx context.Context, t testing.TB, world *World, team *WorldTeam, domain, mxHost string, addresses []netip.Addr, digests [][]byte) {
	t.Helper()
	args := &model.NetworkDomainArgs{Domain: domain}
	call := func(path string) *model.NetworkDomainState {
		t.Helper()
		status, reply, err := world.T3().Api().Call(ctx, http.MethodPost, path, team.Owner.Root, args)
		var result model.NetworkDomainResult
		if err != nil || status != http.StatusOK || json.Unmarshal(reply, &result) != nil || result.Domain == nil || result.Error != nil {
			t.Fatalf("the Owner's domain request %s returned HTTP %d: %v (%s)", path, status, err, reply)
		}
		return result.Domain
	}
	challenge := call("/network/domain-add")
	if challenge.Verified || challenge.TxtName != model.NetworkDomainChallengeName(domain) || challenge.TxtValue == "" {
		t.Fatalf("the Owner did not receive a DNS challenge: %+v", challenge)
	}
	hdr := func(name string, rrtype uint16) dns.RR_Header {
		return dns.RR_Header{Name: dns.Fqdn(name), Rrtype: rrtype, Class: dns.ClassINET, Ttl: world.dnssec.settings.Ttl}
	}
	rrs := []dns.RR{
		&dns.TXT{Hdr: hdr(challenge.TxtName, dns.TypeTXT), Txt: []string{challenge.TxtValue}},
		&dns.MX{Hdr: hdr(domain, dns.TypeMX), Preference: 10, Mx: dns.Fqdn(mxHost)},
	}
	for _, address := range addresses {
		rrs = append(rrs, &dns.A{Hdr: hdr(mxHost, dns.TypeA), A: net.IP(address.AsSlice())})
	}
	for _, digest := range digests {
		rrs = append(rrs, &dns.TLSA{Hdr: hdr("_25._tcp."+mxHost, dns.TypeTLSA), Usage: 3, Selector: 1, MatchingType: 1, Certificate: hex.EncodeToString(digest)})
	}
	if err := world.dnssec.serve(world.dnssec.zones[dns.Fqdn(domain)], rrs); err != nil {
		t.Fatal(err)
	}
	model.SetNetworkDomainResolver(&userDirectMxTxtResolver{dnssec: world.dnssec})
	defer model.SetNetworkDomainResolver(nil)
	if verified := call("/network/domain-verify"); !verified.Verified || verified.Domain != domain {
		t.Fatalf("the Owner did not verify the customer-signed domain: %+v", verified)
	}
}

// Reaches the private customer zone in place of the system DNS resolver for the hosted domain proof.
type userDirectMxTxtResolver struct {
	dnssec *worldDnssec
}

// Returns the TXT values actually published at the challenge owner.
func (self *userDirectMxTxtResolver) LookupTxt(ctx context.Context, name string) ([]string, error) {
	response, ok := self.dnssec.Forward(ctx, dnsmessage.TypeTXT, name)
	if !ok {
		return nil, fmt.Errorf("the private DNS lookup at %s failed", name)
	}
	var message dns.Msg
	if err := message.Unpack(response); err != nil {
		return nil, err
	}
	var values []string
	for _, rr := range message.Answer {
		if txt, ok := rr.(*dns.TXT); ok && dns.CanonicalName(txt.Hdr.Name) == dns.CanonicalName(name) {
			values = append(values, strings.Join(txt.Txt, ""))
		}
	}
	return values, nil
}

// The public identity of a receiver stays stable as the fixture stops and restarts its private TCP listener.
type userDirectMxEndpoint struct {
	direct  *sidecar.MailDirectListener
	address string
	cancel  context.CancelFunc
	done    chan error
}

// Opens the receiver's actual SMTP service on a private local socket.
func (self *userDirectMxEndpoint) start(ctx context.Context, t testing.TB) {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	serveCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	self.address, self.cancel, self.done = listener.Addr().String(), cancel, done
	go func() { done <- self.direct.Serve(serveCtx, listener) }()
	t.Cleanup(func() {
		if err := self.stop(); err != nil {
			t.Errorf("closing the direct receiver: %v", err)
		}
	})
}

// Closes even existing connections on this address and joins the listener before a sender retries.
func (self *userDirectMxEndpoint) stop() error {
	if self.cancel == nil {
		return nil
	}
	self.cancel()
	self.cancel = nil
	return <-self.done
}

// Runs the native session and receiver with the enrolled device's API, signed config, keys and real EVS.
func newUserDirectMxEndpoint(ctx context.Context, t testing.TB, world *World, device *sidecart3.T3Device, mail *sidecar.MailClient, mxHost, customerDomain string, settings *WorldMailSettings) (*userDirectMxEndpoint, []byte) {
	t.Helper()
	running := device.Sidecar()
	dnsClient, err := running.Dns()
	if err != nil {
		t.Fatal(err)
	}
	zone, err := dnsClient.Zone(ctx)
	if err != nil {
		t.Fatal(err)
	}
	root := strings.TrimSuffix(zone.Root, ".")
	api, err := controlPlaneDeviceApi(ctx, device)
	if err != nil {
		t.Fatal(err)
	}
	strict := sidecar.NewMailStrictPolicy(&sidecar.MailStrictPolicyArgs{
		Strict: func() bool {
			settings, known := device.Follower().VerifiedState().HeadSettings()
			return known && sidecar.MailStrictSetting(settings)
		},
		Root: func() string { return root },
	})
	depositor, err := sidecar.NewMailDepositor(&sidecar.MailDepositorArgs{Repo: running.EvsClient().Repo, ReceiverSidecarId: running.Identity().SidecarId})
	if err != nil {
		t.Fatal(err)
	}
	spool := sidecartest.NewFakeStore().Root()
	checks := sidecar.DefaultMailAuthSettings()
	sessionSettings := sidecar.DefaultMailSessionSettings()
	sessions, err := sidecar.NewMailSessionServer(&sidecar.MailSessionArgs{
		ReceiverSidecarId: running.Identity().SidecarId,
		Resolve: func(ctx context.Context, address string) (*sidecar.MailSessionRecipient, error) {
			lookup := address
			if local, domain, ok := strings.Cut(address, "@"); ok && domain == customerDomain {
				status, err := api.MailStatus(ctx)
				if err != nil {
					return nil, err
				}
				if !slices.Contains(status.VerifiedDomains, domain) {
					return &sidecar.MailSessionRecipient{}, nil
				}
				lookup = local + "@" + zone.Label + "." + root
			}
			aliases, err := mail.Aliases(ctx)
			if err != nil {
				return nil, err
			}
			for _, alias := range aliases {
				if alias.Address == lookup && alias.Known {
					return &sidecar.MailSessionRecipient{Known: true, Address: address, RepoId: alias.MailboxRepoId}, nil
				}
			}
			return &sidecar.MailSessionRecipient{}, nil
		},
		Status: api.MailStatus, Limits: api.Limits, Depositor: depositor, SpoolStore: spool,
		Checker: sidecar.NewMailAuthChecker(sidecar.NewMailDnsStub(world.dnssec, nil, checks), nil, checks),
		Slots:   sidecar.NewMailAuthSlots(checks), StrictChain: strict.StrictChain, Settings: sessionSettings,
	})
	if err != nil {
		t.Fatal(err)
	}
	receiverSettings := sidecar.DefaultMailReceiverSettings()
	receiverSettings.TlsaTtl = settings.TlsaTtl
	receiverSettings.TlsaLiveTtlCount = settings.TlsaLiveTtlCount
	receiverSettings.PublishRetryInterval = settings.ReceiverRetryInterval
	receiver, err := sidecar.NewMailReceiver(&sidecar.MailReceiverArgs{
		Host: "mx", Keys: running.MailReceiverKeys(), Settings: receiverSettings,
		Listen: func(ctx context.Context, address string, settings *sidecar.SocketListenSettings) (sidecar.MailReceiverListener, error) {
			return world.Listen(ctx, device, address, settings, nil)
		},
		Names: func(ctx context.Context) ([]string, error) {
			var aliases []string
			if zone.Alias != "" {
				aliases = append(aliases, zone.Alias)
			}
			return sidecar.TlsIdentifierSet(root, zone.Label, "", aliases)
		},
		Publisher: &userDirectMxKeyPublisher{world: world, device: running},
		Serve:     sessions.Serve,
		Admit: func(ctx context.Context, metadata, digest []byte) bool {
			return strict.AdmitMetadata(ctx, metadata, sessionSettings.IngressMaxByteCount, digest)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := receiver.Start(ctx); err != nil {
		t.Fatal(err)
	}
	wait, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	for {
		status := receiver.Status()
		if status.Serving {
			direct, err := sidecar.NewMailDirectListener(&sidecar.MailDirectListenerArgs{Receiver: receiver, Sessions: sessions, HostName: mxHost})
			if err != nil {
				t.Fatal(err)
			}
			endpoint := &userDirectMxEndpoint{direct: direct}
			endpoint.start(ctx, t)
			return endpoint, status.SpkiSha256
		}
		select {
		case <-wait.Done():
			t.Fatalf("%s's approved receiver did not start: %+v (%v)", device.Name, status, wait.Err())
		case <-time.After(settings.RetryInterval):
		}
	}
}

// Sends the receiver's normal signed key attestation through the private DNS API.
type userDirectMxKeyPublisher struct {
	world  *World
	device *sidecar.Sidecar
}

// Publishes the current key and any retired hashes on the enrolled receiver's credential.
func (self *userDirectMxKeyPublisher) PublishKeyRecord(ctx context.Context, host string, key *sidecar.TlsDeviceKey, names []string, retired [][sha256.Size]byte) error {
	identity := self.device.Identity()
	namesHash, err := sidecar.TlsIdentifierSetHash(names)
	if err != nil {
		return err
	}
	spki := key.SpkiSha256()
	attestation, err := sidecar.SignTlsKeyAttestation(&protocol.TlsKeyAttestation{
		NetworkId: identity.NetworkId.Bytes(), SidecarId: identity.SidecarId.Bytes(),
		SpkiSha256: spki[:], IdentifierSetSha256: namesHash[:], IssueTimeMillis: uint64(time.Now().UnixMilli()),
	}, self.device.Sign)
	if err != nil {
		return err
	}
	request := &sidecar.DnsKeyRecordRequest{Host: host, Spki: key.Spki(), Attestation: attestation}
	for _, hash := range retired {
		request.RetireSpkiSha256s = append(request.RetireSpkiSha256s, bytes.Clone(hash[:]))
	}
	body, err := json.Marshal(request)
	if err != nil {
		return err
	}
	origin := self.world.T3().Api().ServiceOrigin("dns")
	token, err := self.device.ServiceToken(ctx, origin, nil)
	if err != nil {
		return err
	}
	code, answer := worldCall(ctx, self.world, http.MethodPost, origin+sidecar.DnsKeyRecordPath, token, string(body))
	var signed sidecar.DnsKeyRecordAnswer
	if code != http.StatusOK || json.Unmarshal(answer, &signed) != nil || signed.Version == 0 {
		return fmt.Errorf("publishing the receiver's key returned HTTP %d (%s)", code, answer)
	}
	return nil
}

// Checks each receiver row the real prober wrote through the edge-authenticated probe API.
func checkUserDirectMxRows(t testing.TB, ctx context.Context, networkId server.Id, addresses []netip.Addr, state model.MailDirectMxState) {
	t.Helper()
	rows := model.ListMailDirectMx(ctx, networkId)
	if len(rows) != len(addresses) {
		t.Fatalf("expected %d direct MX assignments, got %d", len(addresses), len(rows))
	}
	for _, row := range rows {
		if row.State != state || row.VerifyTime.IsZero() || !slices.Contains(addresses, row.Address) {
			t.Fatalf("expected a %s direct MX assignment, got %+v", state, row)
		}
	}
}

var errUserDirectMxUnavailable = errors.New("all direct MX connections failed before SMTP")

// Tries the advertised addresses until one answers. It never retries a transaction past its envelope.
func sendUserDirectMail(ctx context.Context, dial func(context.Context, netip.AddrPort) (net.Conn, error), addresses []netip.Addr, delivery *WorldMailDelivery, verify func(tls.ConnectionState) error) (netip.Addr, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	for _, address := range addresses {
		conn, err := dial(ctx, netip.AddrPortFrom(address, worldMailPort))
		if err != nil {
			continue
		}
		defer conn.Close()
		deadline, _ := ctx.Deadline()
		if err := conn.SetDeadline(deadline); err != nil {
			return address, err
		}
		client, err := smtp.NewClient(conn, delivery.Dns.MxHost)
		if err != nil {
			return address, err
		}
		defer client.Close()
		if err := client.Hello("mta.sender.example"); err != nil {
			return address, err
		}
		// DANE-EE checks the leaf's key against authenticated TLSA, including self-signed receiver certificates.
		if err := client.StartTLS(&tls.Config{ServerName: delivery.Dns.MxHost, MinVersion: tls.VersionTLS12, InsecureSkipVerify: true, VerifyConnection: verify}); err != nil {
			return address, err
		}
		if err := client.Mail(delivery.From); err != nil {
			return address, err
		}
		if err := client.Rcpt(delivery.To[0]); err != nil {
			return address, err
		}
		writer, err := client.Data()
		if err != nil {
			return address, err
		}
		if _, err := writer.Write(delivery.Message); err != nil {
			return address, err
		}
		if err := writer.Close(); err != nil {
			return address, err
		}
		client.Quit()
		return address, nil
	}
	return netip.Addr{}, errUserDirectMxUnavailable
}
