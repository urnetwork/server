//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecarhost"
	"github.com/urnetwork/server/taskworker/work"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/certsservice"
	"github.com/urnetwork/sidecar/dnsservice"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	team7CaaDomain          = "strong.team7.example"
	team7CaaGood            = "www." + team7CaaDomain
	team7CaaAlias           = "alias." + team7CaaDomain
	team7CaaIssuer          = "issuer.team7.example"
	team7CaaCustomerAccount = "https://" + team7CaaIssuer + "/acme/acct/customer"
)

// A direct companion for the server-side strong CAA requirement and the route
// check at every edge after it. Pebble does not check accounturi, and this test
// does not claim issuer coverage.
func TestE2eUserTeam7HostedStrongCaaConfiguration(t *testing.T) {
	qualification := qualifyUserTeam(t, "TEAM-7", 1, "")
	closing := newCaseClose(t, "TEAM-7", defaultPebbleCaseCloseSettings("TEAM-7"))
	closing.settings.Privacy.NoCanaryReason = "nobody writes anything of their own: every name and record of the case is public"
	closing.leaveOut("the case moves no metered file", sidecartest.CaseCheckMoney)
	closing.leaveOut("a domain is api's own row, which no signed log records", sidecartest.CaseCheckRecord)
	closing.leaveOut("the case reads api's own answer to the console; TestE2eUserTeam7 reads what the devices show", sidecartest.CaseCheckScreen)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := defaultDnsCertsSettings()
		settings.NetworkCount = 1
		worldSettings := DefaultWorldSettings()
		worldSettings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockTlsedge}
		worldSettings.CaseClose = closing
		stack := newDnsCertsStackForWorld(t, settings, worldSettings)
		world := stack.World
		defer world.Close()
		// how many TLS names a network holds follows its standing, which a process that reads none takes for a new one's
		world.T3().OnClose(itBridgeInstallAbuseStanding(world.T3().Context()))
		ctx, cancel := world.StepContext(t.Context(), settings.PhaseTimeout)
		defer cancel()

		proof := startUserTeamDomainProof(t, model.NetworkDomainChallengeName(team7CaaDomain))
		model.SetNetworkDomainResolver(proof)
		defer model.SetNetworkDomainResolver(nil)
		team := userTeamDomainTeam(t, ctx, world, "ana", []string{settings.DnsAclGrant, settings.TlsAclGrant(time.Now().Add(settings.TlsGrantLife))})
		checkUserTeamDomainOwner(t, team)
		args := &model.NetworkDomainArgs{Domain: team7CaaDomain}
		added := userTeamDomainCall[model.NetworkDomainResult](t, ctx, world, http.MethodPost, "/network/domain-add", team.Owner.Root, args)
		if added.Error != nil || added.Domain == nil || added.Domain.Verified || added.Domain.TxtValue == "" {
			t.Fatal("the Owner did not receive a fresh DNS ownership proof")
		}
		proof.publish(added.Domain.TxtValue)
		verified := userTeamDomainCall[model.NetworkDomainResult](t, ctx, world, http.MethodPost, "/network/domain-verify", team.Owner.Root, args)
		if verified.Error != nil || verified.Domain == nil || !verified.Domain.Verified {
			t.Fatal("the private ownership TXT did not verify")
		}
		console := func() *sidecar.NetworkDns {
			return userTeamDomainCall[sidecar.NetworkDns](t, ctx, world, http.MethodGet, "/network/dns", team.Owner.Root, nil)
		}
		state := console()
		if state.Apex() == "" || len(state.CustomDomains) != 1 || state.CustomDomains[0].Domain != team7CaaDomain {
			t.Fatal("the Owner console lacks the verified domain and its DNS label")
		}
		// a new network may hold one TLS name, and this one maps two hosts
		if err := worldAgeNetwork(ctx, team.NetworkId, settings.NetworkAge); err != nil {
			t.Fatal(err)
		}
		if err := world.VerifyNetwork(ctx, team.WorldNetwork, false, settings.Tls); err != nil {
			t.Fatal(err)
		}
		root := dns.CanonicalName(state.Root)
		goodOwner := dns.CanonicalName(settings.TlsHost + "." + state.Apex())
		aliasOwner := dns.CanonicalName("alias." + state.Apex())
		dnsFixture, resolver := startTeam7CaaDns(t, ctx, world, root, aliasOwner)

		// The production resolver walks from the address-only host to its customer apex.
		pin, err := sidecar.TlsCaaWalk(ctx, resolver, team7CaaGood, []string{root}, nil)
		if err != nil || pin.EffectiveOwner != team7CaaDomain || len(pin.Effective) != 1 ||
			!pin.AuthorizesAccount(team7CaaIssuer, team7CaaCustomerAccount) ||
			pin.AuthorizesAccount(team7CaaIssuer, "https://"+team7CaaIssuer+"/acme/acct/operator") {
			t.Fatalf("the production walk did not preserve the exact customer account pin: %v, %+v", err, pin)
		}
		edgeAddrs := dnsCertsLbAddresses(world, dns.TypeA)
		q := new(dns.Msg).SetQuestion(dns.Fqdn(team7CaaGood), dns.TypeA)
		address, _, err := (&dns.Client{}).ExchangeContext(ctx, q, dnsFixture.recursive)
		if err != nil || len(edgeAddrs) == 0 || !slices.Equal(dnsCertsAnswerAddresses(address, dns.Fqdn(team7CaaGood), dns.TypeA), edgeAddrs) {
			t.Fatalf("the private customer host did not publish the fixture address: %v", err)
		}

		beforeVersion := team7CaaMapVersion(t, ctx, root)
		for _, pair := range [][2]string{{team7CaaGood, goodOwner}, {team7CaaAlias, aliasOwner}} {
			added := userTeamDomainCall[sidecar.DnsCustomHostAnswer](t, ctx, world, http.MethodPost, "/network/dns/custom-host-add", team.Owner.Root,
				&sidecar.DnsCustomHostAddRequest{Host: pair[0], Owner: pair[1], Mode: sidecar.DnsCustomHostModeStrong})
			host := added.CustomHost
			if host == nil || host.Host != pair[0] || host.Owner != pair[1] || host.CaaMode != sidecar.DnsCustomHostModeStrong ||
				host.State != sidecar.DnsCustomHostStatePending || host.EffectiveCaaChainOk || host.Ready || added.Disclosure != "" {
				t.Fatalf("strong submission did not stay pending with no ready route: %+v", host)
			}
		}
		pending := func(allowAliasVerdict bool) {
			t.Helper()
			hosts := console().CustomHosts
			if len(hosts) != 2 && (!allowAliasVerdict || len(hosts) != 1 || hosts[0].Host != team7CaaGood) {
				t.Fatalf("unexpected pending hosts: %+v", hosts)
			}
			for _, host := range hosts {
				if host.State != sidecar.DnsCustomHostStatePending || host.EffectiveCaaChainOk || host.Ready {
					t.Fatalf("host became eligible before its CAA probe finished: %+v", host)
				}
			}
			if current := team7CaaMapVersion(t, ctx, root); current != beforeVersion {
				t.Fatalf("a pending or refused host advanced the route map %d to %d", beforeVersion, current)
			}
			for _, row := range model.DnsCustomHostActiveRows(ctx) {
				if row.Host == team7CaaGood || row.Host == team7CaaAlias {
					t.Fatalf("the active route source admitted %q early", row.Host)
				}
			}
		}
		pending(false)
		beforeAudit := userTeamDomainAuditSequence(t, ctx, world, team, userTeamDomainAuditCursor{}, false)
		t.Log("team7-caa pending verified Owner and customer pin; both hosts absent from active map")

		// The existing companion installs a no-CAA resolver and does not
		// schedule this chain. Replace only that test fixture install. This
		// loads the real config, DNS client, CAA store and chain against the
		// private namespace, driving one ordinary chain target directly.
		if err := stack.Worker.Stop(); err != nil {
			t.Fatal(err)
		}
		clock := sidecartest.NewFakeClock(time.Now().UTC())
		install := work.NewTlsCertChainsInstall(&work.TlsCertChainsInstallDeps{
			SwitchOn: func() bool { return true },
			ReadConfigFile: func(name string) ([]byte, error) {
				if name != "certs.yml" {
					return nil, fmt.Errorf("unexpected certs config %q", name)
				}
				return stack.certsYaml, nil
			},
			ReadSecretFile: func(name string) ([]byte, error) {
				switch name {
				case settings.AccountFileName:
					return stack.Worker.accountFile, nil
				case server.CertsDnsCredentialFileName:
					return stack.Worker.credentialFile, nil
				default:
					return nil, fmt.Errorf("unexpected test credential file %q", name)
				}
			},
			Host: func(ctx context.Context) (*sidecar.ServiceHost, error) {
				return sidecarhost.NewServiceHost(ctx, &sidecarhost.ServiceHostOptions{Clock: clock}), nil
			},
			DnsTransport:   world.T3().Api().Transport(),
			AcmeHttpClient: stack.workerAcmeHttp,
			CaaResolver:    resolver,
		}, nil)
		defer install.Close()
		if !install.Sync(ctx) {
			t.Fatal("the production taskworker certificate install did not activate")
		}

		checkCtx, stopCheck := context.WithTimeout(ctx, 90*time.Second)
		done := make(chan struct{})
		var result *work.TlsCaaChecksResult
		var checkErr error
		go func() {
			defer close(done)
			result, checkErr = work.TlsCaaChecks(&work.TlsCaaChecksArgs{}, session.NewLocalClientSession(checkCtx, "", nil))
		}()
		defer func() { stopCheck(); <-done }()
		probe := certsservice.DefaultCertsCaaSettings()
		// A real DNS-ready wait can schedule a 1s retry ahead of the
		// probe's own 30s timers. Advance those without counting them.
		var probeTick time.Time
		for {
			probeTick = team7CaaNextTimer(t, checkCtx, clock, done)
			if probeTick.Sub(clock.Now()) == probe.ProbeInterval {
				break
			}
			clock.AdvanceTo(probeTick)
		}
		probeStart := clock.Now()
		canary, err := world.DnsQuery(ctx, goodOwner, dns.TypeCAA, nil)
		if err != nil || stack.Keys.Verify(canary, goodOwner, dns.TypeCAA, time.Now()) != nil {
			t.Fatalf("the ordinary DNS edge did not serve the signed CAA canary: %v", err)
		}
		var issuedPin, nonce string
		for _, rr := range canary.Answer {
			if record, ok := rr.(*dns.CAA); ok {
				switch record.Tag {
				case "issue":
					issuedPin = record.Value
				case sidecar.TlsCaaCanaryTag:
					nonce = record.Value
				}
			}
		}
		nonceBytes, nonceErr := hex.DecodeString(nonce)
		if issuedPin != team7CaaIssuer+"; accounturi="+team7CaaCustomerAccount || nonceErr != nil || len(nonceBytes) != 16 {
			t.Fatal("the signed canary does not hold the production nonce and exact customer pin")
		}
		pending(true)
		t.Log("team7-caa signed DNS canary visible with original customer pin; no map activation")
		for probeTick.Before(probeStart.Add(probe.ProbeWindow)) {
			clock.AdvanceTo(probeTick)
			probeTick = team7CaaNextTimer(t, checkCtx, clock, done)
			if probeTick.Sub(clock.Now()) != probe.ProbeInterval {
				t.Fatalf("CAA probe changed its interval: %s", probeTick.Sub(clock.Now()))
			}
		}
		if elapsed := clock.Now().Sub(probeStart); elapsed != probe.ProbeWindow-probe.ProbeInterval {
			t.Fatalf("did not observe the exact last wait in the default probe window: %v", elapsed)
		}
		pending(true)
		clock.AdvanceTo(probeTick)
		select {
		case <-done:
		case <-checkCtx.Done():
			t.Fatal("the shipped CAA check did not finish after the full probe window")
		}
		if checkErr != nil || result == nil || result.Idle || result.Failed || result.ActivatedCount != 1 ||
			result.RefusedCount != 1 || result.InconclusiveCount != 0 || result.DroppedCount != 0 {
			t.Fatalf("CAA target must activate the address-only host and refuse the CNAME: result %s, error %v", team7CaaResult(result), checkErr)
		}
		for _, name := range []string{team7CaaGood, team7CaaDomain} {
			for _, ip := range []string{"127.0.0.2", "127.0.0.3"} {
				if count := dnsFixture.directCount(ip, name); count != int(probe.ProbeWindow/probe.ProbeInterval)+1 {
					t.Fatalf("nonrecursive CAA wire queries for %s to %s: %d", name, ip, count)
				}
			}
		}
		if !dnsFixture.sawAlias() {
			t.Fatal("the CNAME negative control was never read from private DNS")
		}

		final := console().CustomHosts
		if len(final) != 1 || final[0].Host != team7CaaGood || final[0].Owner != goodOwner ||
			final[0].CaaMode != sidecar.DnsCustomHostModeStrong || final[0].State != sidecar.DnsCustomHostStateActive ||
			!final[0].EffectiveCaaChainOk || final[0].Ready {
			t.Fatalf("the Owner did not see one CAA-active mapping still awaiting real edge readiness: %+v", final)
		}
		// Read the durable version before the canonical map getter, since
		// that getter can repair a missing raise and mask a test failure.
		if version := team7CaaMapVersion(t, ctx, root); version != beforeVersion+1 {
			t.Fatalf("the check did not commit exactly one map raise: %d -> %d", beforeVersion, version)
		}
		m, err := model.GetDnsCustomHostMap(ctx, root)
		if err != nil || m == nil || m.Version != uint64(beforeVersion+1) || !slices.Equal(m.Hosts, []string{team7CaaGood}) ||
			m.Digest != dnsservice.DnsCustomHostMapDigest([]string{team7CaaGood}) {
			t.Fatalf("the native map has anything but the CAA-approved host: %+v (%v)", m, err)
		}
		checkTeam7CaaAudit(t, ctx, world, team, beforeAudit)
		// State: the zone's records of the owner name, which an edge that starts again reads from the store, where the canary
		// the worker removed must not stand for it to serve again
		qualification.checkpoint(t, world, WorldBlockDnsedge)
		_, err = world.AwaitDnsAnswer(ctx, goodOwner, dns.TypeCAA, func(response *dns.Msg) bool {
			if response == nil || !response.Authoritative || response.Rcode != dns.RcodeSuccess || len(response.Answer) != 0 {
				return false
			}
			// The edge's compact denial is in Authority, under DO even
			// when the canary's name no longer exists. Verify its exact
			// owner and signature against the root's trusted zone keys.
			hasDenial := slices.ContainsFunc(response.Ns, func(rr dns.RR) bool {
				nsec, ok := rr.(*dns.NSEC)
				return ok && dns.CanonicalName(nsec.Hdr.Name) == goodOwner &&
					slices.Contains(nsec.TypeBitMap, dns.TypeNSEC) && slices.Contains(nsec.TypeBitMap, dns.TypeRRSIG) &&
					!slices.Contains(nsec.TypeBitMap, dns.TypeCAA)
			})
			return hasDenial && stack.Keys.Verify(&dns.Msg{Answer: response.Ns}, goodOwner, dns.TypeNSEC, time.Now()) == nil
		}, nil)
		if err != nil {
			t.Fatalf("the worker did not remove its own signed canary from the DNS edge: %v", err)
		}
		t.Logf("team7-caa final default %s probe and two authorities; activated=1 refused=1 signed canary removed; map committed", probe.ProbeWindow)
		checkUserTeamDomainEveryEdge(t, ctx, stack, team, team7CaaGood)

		const mapped = "host the edges serve"
		closing.Effects().Did(mapped, team7CaaGood)
		closing.Effects().Refused(mapped, team7CaaAlias)
		closing.Effects().Read(mapped, func(ctx context.Context) ([]string, error) {
			hosts := []string{}
			for _, row := range model.DnsCustomHostActiveRows(ctx) {
				hosts = append(hosts, row.Host)
			}
			return hosts, nil
		})
		closing.finish(ctx, t)
		qualification.finish(t)
	})
}

func team7CaaResult(result *work.TlsCaaChecksResult) string {
	if result == nil {
		return "nil"
	}
	return fmt.Sprintf("idle=%t failed=%t activated=%d refused=%d inconclusive=%d dropped=%d",
		result.Idle, result.Failed, result.ActivatedCount, result.RefusedCount, result.InconclusiveCount, result.DroppedCount)
}

func team7CaaNextTimer(t testing.TB, ctx context.Context, clock *sidecartest.FakeClock, done <-chan struct{}) time.Time {
	t.Helper()
	for {
		timers, changed := clock.WatchTimers()
		if len(timers) == 1 {
			return timers[0]
		}
		if len(timers) != 0 {
			t.Fatalf("the CAA worker has %d timers for one remaining probe", len(timers))
		}
		select {
		case <-changed:
		case <-done:
			t.Fatal("the CAA check returned before the full positive probe window")
		case <-ctx.Done():
			t.Fatal("the CAA worker never reached its next probe wait")
		}
	}
}

func team7CaaMapVersion(t testing.TB, ctx context.Context, root string) (version int64) {
	t.Helper()
	var err error
	server.Db(ctx, func(conn server.PgConn) {
		err = conn.QueryRow(ctx, "SELECT custom_host_map_version FROM dns_root WHERE root = $1", root).Scan(&version)
	})
	if err != nil {
		t.Fatalf("read the committed DNS map version: %v", err)
	}
	return
}

func checkTeam7CaaAudit(t testing.TB, ctx context.Context, world *World, team *WorldTeam, before userTeamDomainAuditCursor) {
	t.Helper()
	path := fmt.Sprintf("/network/admin-events?after=%d&limit=20", before.seq)
	result := userTeamDomainCall[model.GetNetworkAdminEventsResult](t, ctx, world, http.MethodGet, path, team.Owner.Root, nil)
	if result.More || len(result.Events) < 2 || result.Events[0].Seq != before.seq+1 || result.Events[0].PrevSha256 != before.hash ||
		model.VerifyNetworkAdminEventResults(team.NetworkId, result.Events) != nil {
		t.Fatal("the Owner did not read the durable CAA verdicts on the original audit chain")
	}
	outcomes := map[string]int{}
	for _, event := range result.Events {
		if event.Action == model.AdminEventActionDnsCustomHostCaa {
			if event.ActorKind != model.AdminEventActorSystem || event.TargetKind != model.AdminEventTargetDnsCustomHost {
				t.Fatal("the CAA verdict event is not the system's custom-host event")
			}
			outcomes[event.Result]++
		}
	}
	if len(outcomes) != 2 || outcomes[model.AdminEventResultOk] != 1 || outcomes[model.AdminEventResultDnsCustomHostOperatorAlias] != 1 {
		t.Fatalf("the Owner feed did not distinguish the CAA verdicts: %v", outcomes)
	}
}

type team7CaaDns struct {
	world      *World
	ctx        context.Context
	root       string
	aliasOwner string
	recursive  string
	mu         sync.Mutex
	direct     map[string]int
	alias      bool
}

func startTeam7CaaDns(t testing.TB, ctx context.Context, world *World, root string, aliasOwner string) (*team7CaaDns, *server.CertsCaaResolver) {
	t.Helper()
	fixture := &team7CaaDns{world: world, ctx: ctx, root: root, aliasOwner: aliasOwner, direct: map[string]int{}}
	start := func(ip string, port int) *net.UDPAddr {
		t.Helper()
		packet, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP(ip), Port: port})
		if err != nil {
			t.Fatal(err)
		}
		ready := make(chan struct{})
		s := &dns.Server{PacketConn: packet, NotifyStartedFunc: func() { close(ready) },
			Handler: dns.HandlerFunc(func(w dns.ResponseWriter, q *dns.Msg) { fixture.serve(ip, w, q) })}
		done := make(chan error, 1)
		go func() { done <- s.ActivateAndServe() }()
		select {
		case <-ready:
		case err := <-done:
			packet.Close()
			t.Fatalf("start private CAA DNS: %v", err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := s.ShutdownContext(ctx); err != nil {
				t.Errorf("stop private CAA DNS: %v", err)
			}
			if err := <-done; err != nil {
				t.Errorf("private CAA DNS ended: %v", err)
			}
		})
		return packet.LocalAddr().(*net.UDPAddr)
	}
	fixture.recursive = start("127.0.0.1", 0).String()
	port := start("127.0.0.2", 0).Port
	start("127.0.0.3", port)
	settings := server.DefaultCertsCaaResolverSettings()
	settings.Resolvers = []string{fixture.recursive}
	settings.AuthoritativePort = port
	resolver, err := server.NewCertsCaaResolver(settings, nil)
	if err != nil {
		t.Fatal(err)
	}
	return fixture, resolver
}

func (d *team7CaaDns) serve(ip string, w dns.ResponseWriter, request *dns.Msg) {
	answer := new(dns.Msg).SetReply(request)
	defer func() { _ = w.WriteMsg(answer) }()
	if len(request.Question) != 1 || request.RecursionDesired != (ip == "127.0.0.1") {
		answer.Rcode = dns.RcodeRefused
		return
	}
	answer.Authoritative = !request.RecursionDesired
	answer.RecursionAvailable = request.RecursionDesired
	question := request.Question[0]
	name := dns.CanonicalName(question.Name)
	apex := dns.Fqdn(team7CaaDomain)
	if dns.IsSubDomain(d.root, name) {
		actual, err := d.world.DnsQuery(d.ctx, name, question.Qtype, nil)
		if err != nil {
			answer.Rcode = dns.RcodeServerFailure
			return
		}
		answer.Rcode, answer.Answer, answer.Ns = actual.Rcode, actual.Answer, actual.Ns
		return
	}
	if !dns.IsSubDomain(apex, name) {
		answer.Rcode = dns.RcodeNameError
		return
	}
	header := dns.RR_Header{Name: name, Rrtype: question.Qtype, Class: dns.ClassINET, Ttl: 60}
	soa := &dns.SOA{
		Hdr: dns.RR_Header{Name: apex, Rrtype: dns.TypeSOA, Class: dns.ClassINET, Ttl: 60},
		Ns:  "ns1." + apex, Mbox: "hostmaster." + apex, Serial: 1, Refresh: 60, Retry: 60, Expire: 3600, Minttl: 60,
	}
	switch {
	case question.Qtype == dns.TypeNS && name == apex:
		for _, ns := range []string{"ns1.", "ns2."} {
			answer.Answer = append(answer.Answer, &dns.NS{Hdr: header, Ns: ns + apex})
		}
	case question.Qtype == dns.TypeSOA && name == apex:
		answer.Answer = []dns.RR{soa}
	case question.Qtype == dns.TypeA && (name == "ns1."+apex || name == "ns2."+apex):
		last := byte(2)
		if name == "ns2."+apex {
			last = 3
		}
		answer.Answer = []dns.RR{&dns.A{Hdr: header, A: net.IPv4(127, 0, 0, last)}}
	case question.Qtype == dns.TypeA && name == dns.Fqdn(team7CaaGood):
		for _, addr := range dnsCertsLbAddresses(d.world, dns.TypeA) {
			answer.Answer = append(answer.Answer, &dns.A{Hdr: header, A: net.IP(addr.AsSlice())})
		}
	case question.Qtype == dns.TypeCAA:
		d.mu.Lock()
		if !request.RecursionDesired {
			d.direct[ip+" "+strings.TrimSuffix(name, ".")]++
		}
		if name == dns.Fqdn(team7CaaAlias) {
			d.alias = true
		}
		d.mu.Unlock()
		switch name {
		case apex:
			answer.Answer = []dns.RR{&dns.CAA{Hdr: header, Tag: "issue", Value: team7CaaIssuer + "; accounturi=" + team7CaaCustomerAccount}}
		case dns.Fqdn(team7CaaAlias):
			header.Rrtype = dns.TypeCNAME
			answer.Answer = []dns.RR{&dns.CNAME{Hdr: header, Target: d.aliasOwner}}
		default:
			answer.Ns = []dns.RR{soa}
		}
	default:
		answer.Ns = []dns.RR{soa}
	}
}

func (d *team7CaaDns) directCount(ip string, name string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.direct[ip+" "+name]
}

func (d *team7CaaDns) sawAlias() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.alias
}
