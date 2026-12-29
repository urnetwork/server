//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TIER-22's own domain (INTEGRATION.md section 7.10): Sam's Community network verifies sam.example, serves
// blog.sam.example on the TLS edge with its CAA set naming his own ACME account, and the check of mail records covers the
// domain. The domain is at a DNS host outside URnetwork, and every party reads it there: api for its TXT, certs for its
// CAA set at the domain's own name servers, Pebble for the challenge and the check of mail records for the rest.

package sidecare2e

import (
	"context"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecarhost"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/server/taskworker/work"
)

const (
	userTierPlanDomain = "sam.example"
	userTierPlanLabel  = "blog"
	// How long Sam's site is published for, by his approval on his other device: Community's publishes last a week at
	// most, and the step down reads this one three days on.
	userTierPlanPublish = 144 * time.Hour
	// The issuer ur names in the CAA record it shows with a new account.
	userTierPlanIssuer = "letsencrypt.org"
	// The certs resolver's recursive server, which the case answers with the public resolver.
	userTierPlanRecursive = "192.0.2.53:53"
)

// One of Sam's networks with a domain of his own.
type userTierPlanSite struct {
	stack *dnsCertsStack
	// the policy as the taskworker's verified source has it, at the version that publishes the site
	gate    *sidecar.AclGateCache
	version uint64
	hosts   *WorldDnsHosts
	network *WorldNetwork
	laptop  *sidecart3.T3Device
	mail    *sidecar.MailClient
	phone   *userSdkPhone
	root    string
}

// A world where every network starts on Community, with the certificate stack and the DNS hosts around it.
func newUserTierPlanStack(t testing.TB, closing *caseClose) (*dnsCertsStack, *sdk.NetworkSpace) {
	t.Helper()
	settings := defaultDnsCertsSettings()
	settings.PebbleNonceRejectPercent = 0
	settings.CaseTimeout = 9 * time.Minute
	settings.TlsHost = userTierPlanLabel
	world, space := newUserSdkWorld(t, func(world *WorldSettings) {
		closing.join(world)
		world.NetworkCount = 0
		world.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockTlsedge, WorldBlockMxedge}
		world.T3.NetworkStore = sidecart3.T3WorldStoreLocal
		world.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		hosts := *world.Hosts
		hosts.CaseTimeout = settings.CaseTimeout
		world.Hosts = &hosts
	})
	// each key in the head of a request to the server that checks it: a device's order at api's certs routes carries its
	// service token, and the edge and the certs worker each their own key at the dns API
	for kind, source := range map[string]string{"service_token": "api request head", "dns_internal_credential": WorldBlockDns + " request head"} {
		if err := world.T3().Net().Capture().ExpectCredential(kind, sidecartest.PrivacyClassHandler, source); err != nil {
			t.Fatal(err)
		}
	}
	return startDnsCertsOnWorld(t, settings, world), space
}

// Sam's network on Community, or on Pro.
func newUserTierPlanSite(ctx context.Context, t testing.TB, stack *dnsCertsStack, pro bool) *userTierPlanSite {
	t.Helper()
	world, settings := stack.World, stack.settings
	hosts, err := world.StartDnsHosts(nil)
	if err != nil {
		t.Fatal(err)
	}
	gate, closeGate, err := world.T3().AddGate("tier22-published")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeGate)
	network, err := world.AddNetworkBeforeMove(ctx, "sam", 2, func(_ string, device *sidecar.SidecarSettings) {
		device.UserRoot = userStoreLabelRoot
		device.Tls.CertsResource = world.T3().Api().ServiceOrigin("certs")
	})
	if err != nil {
		t.Fatal(err)
	}
	self := &userTierPlanSite{
		stack: stack, gate: gate, hosts: hosts, network: network, laptop: network.Owner(),
		root: "Bearer " + session.NewByJwt(network.NetworkId, network.OwnerUserId, network.Name, false, false).Testing_Sign(),
	}
	if err := worldAgeNetwork(ctx, network.NetworkId, settings.NetworkAge); err != nil {
		t.Fatal(err)
	}
	if err := world.VerifyNetwork(ctx, network, pro, settings.Tls); err != nil {
		t.Fatal(err)
	}
	// api installs this at its start: without it every network counts as on probation, which has one endpoint
	world.T3().OnClose(itBridgeInstallAbuseStanding(world.T3().Context()))
	policy := strings.TrimSuffix(worldAclPolicy(defaultWorldSmokeMailSettings().AclGrants...), "}") +
		fmt.Sprintf(`, "requests": [{"src": ["autogroup:member"], "dst": ["dns:%s", "sock:tls/443/%s"], "allow": ["publish", "listen"], `+
			`"maxExpiry": "%dd", "approver": ["autogroup:self"], "evidence": ["device"]}]}`, userTierPlanLabel, userTierPlanLabel, userTierPlanPublish/(24*time.Hour))
	if _, err := world.SaveAclPolicy(ctx, network, self.laptop, policy); err != nil {
		t.Fatal(err)
	}
	if _, err := world.InstallApprovalGate(ctx, self.laptop); err != nil {
		t.Fatal(err)
	}
	filer := sidecar.NewAclGrantFiler(self.laptop.Sidecar(), self.laptop.Follower().AclEngine())
	t.Cleanup(self.laptop.Sidecar().RegisterEffectLookup(sidecar.SidecarActionPublish, filer.Lookup))
	if err := publishUserPay6Host(ctx, t, network, filer, userTierPlanLabel, userTierPlanPublish); err != nil {
		t.Fatalf("publish Sam's site: %v", err)
	}
	pin := self.laptop.Follower().Client().Pin()
	if err := network.Sync(ctx, pin.GetVersion()); err != nil {
		t.Fatal(err)
	}
	self.version = pin.GetVersion()
	return self
}

// A phone of network's owner, enrolled before entry 23 as the network's laptop is and admitted by it.
func openUserTierPlanPhone(ctx context.Context, t testing.TB, space *sdk.NetworkSpace, network *WorldNetwork, components ...string) *userSdkPhone {
	t.Helper()
	if err := worldNameHostedStore(ctx, network.NetworkId, true); err != nil {
		t.Fatal(err)
	}
	phone := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, components...)
	opened := false
	defer func() {
		if !opened {
			phone.close(t)
		}
	}()
	userFindAdmitPhone(ctx, t, network.Owner(), phone.app)
	if err := worldNameHostedStore(ctx, network.NetworkId, false); err != nil {
		t.Fatal(err)
	}
	opened = true
	return phone
}

// Holds the network's tier as the database has it.
func (self *userTierPlanSite) checkTier(ctx context.Context, t testing.TB, want model.NetworkTier) {
	t.Helper()
	if tier := model.NetworkTierOfFresh(ctx, self.network.NetworkId); tier != want {
		t.Fatalf("Sam's network is on %s, not %s", tier, want)
	}
}

// What Sam's DNS console shows.
func (self *userTierPlanSite) console(ctx context.Context, t testing.TB) *sidecar.NetworkDns {
	t.Helper()
	return userTeamDomainCall[sidecar.NetworkDns](t, ctx, self.stack.World, http.MethodGet, "/network/dns", self.root, nil)
}

// Sam adds one record at his DNS host, each line of value one record.
func (self *userTierPlanSite) addRecord(t testing.TB, owner, recordType, value string) {
	t.Helper()
	addUserTierPlanRecord(t, self.hosts, userTierPlanDomain, owner, recordType, value)
}

// Adds a record at the domain's DNS host, one for each line of value.
func addUserTierPlanRecord(t testing.TB, hosts *WorldDnsHosts, domain, owner, recordType, value string) {
	t.Helper()
	for _, line := range strings.Split(value, "\n") {
		if err := hosts.Internet().Host(WorldDnsHostPlain).AddRecord(domain, owner, recordType, line); err != nil {
			t.Fatalf("add %s %s %q at the DNS host: %v", owner, recordType, line, err)
		}
	}
}

// Copies the records the setup page gives root for the names under domain that URnetwork keeps, but forgotten, to the
// domain's DNS host by hand, as that host takes no request from URnetwork.
func copyUserTierPlanRecords(t testing.TB, ctx context.Context, world *World, hosts *WorldDnsHosts, root, domain, forgotten string) {
	t.Helper()
	change := userTeamDomainCall[model.MailDnsChange](t, ctx, world, http.MethodPost, "/network/dns/connect", root,
		&model.MailDnsConnectArgs{Domain: domain, Groups: []string{"delegate"}})
	if change.ApplyUrl != "" || len(change.Records) == 0 {
		t.Fatalf("the setup page gave no records to copy: %+v", change)
	}
	skipped := 0
	for _, record := range change.Records {
		if record.Type+" "+record.Owner == forgotten {
			skipped++
			continue
		}
		addUserTierPlanRecord(t, hosts, domain, record.Owner, record.Type, record.Want)
	}
	if forgotten != "" && skipped != 1 {
		t.Fatalf("the setup page lists %s %d times", forgotten, skipped)
	}
}

// Publishes a host for each of labels under sam.example in strong mode, all at the one name his network publishes: the
// hosts first, which wait unmapped, then Sam's own ACME account and the CAA set that names it, which certs read at the
// domain's name servers before they map the hosts.
func (self *userTierPlanSite) publish(ctx context.Context, t testing.TB, labels ...string) []*userTeamDomainSite {
	t.Helper()
	stack, world := self.stack, self.stack.World
	console := self.console(ctx, t)
	if console.Apex() == "" || len(console.CustomDomains) != 1 || console.CustomDomains[0].Domain != userTierPlanDomain ||
		!strings.HasSuffix(dns.CanonicalName(console.CustomDomains[0].AcmeChallengeTarget), ".acme."+dns.CanonicalName(console.Root)) {
		t.Fatalf("Sam's console does not show his verified domain and its challenge target: %+v", console.CustomDomains)
	}
	publisher := certifyUserTeamDomainPublisher(t, ctx, stack, self.network, self.laptop)
	// The stack's worker reads no CAA set for any name, and would refuse a host that waits. It stands aside until the
	// case's own check has run.
	if err := stack.Worker.Stop(); err != nil {
		t.Fatal(err)
	}
	ownerName := dns.CanonicalName(userTierPlanLabel + "." + console.Apex())
	hosts := []string{}
	for _, label := range labels {
		host := label + "." + userTierPlanDomain
		hosts = append(hosts, host)
		self.addRecord(t, "_acme-challenge."+label, "CNAME", dns.Fqdn(console.CustomDomains[0].AcmeChallengeTarget))
		for _, address := range dnsCertsLbAddresses(world, dns.TypeA) {
			self.addRecord(t, label, "A", address.String())
		}
		added := userTeamDomainCall[sidecar.DnsCustomHostAnswer](t, ctx, world, http.MethodPost, "/network/dns/custom-host-add", self.root,
			&sidecar.DnsCustomHostAddRequest{Host: host, Owner: ownerName, Mode: sidecar.DnsCustomHostModeStrong})
		if added := added.CustomHost; added == nil || added.CaaMode != sidecar.DnsCustomHostModeStrong || added.State != sidecar.DnsCustomHostStatePending ||
			added.EffectiveCaaChainOk || added.Ready {
			t.Fatalf("the strong host %s did not wait for its CAA check: %+v", host, added)
		}
	}
	orderer, account := newUserTeamDomainOrderer(t, ctx, stack, publisher, self.network.MemberId(), userTierPlanDomain)
	self.addRecord(t, "@", "CAA", `0 issue "`+userTierPlanIssuer+"; accounturi="+account.AccountUri+`"`)
	resolver := self.caaResolver(t)
	for _, host := range hosts {
		walk, err := sidecar.TlsCaaWalk(ctx, resolver, host, []string{dns.CanonicalName(console.Root)}, nil)
		if err != nil || walk.EffectiveOwner != userTierPlanDomain || !walk.AuthorizesAccount(userTierPlanIssuer, account.AccountUri) ||
			walk.AuthorizesAccount(userTierPlanIssuer, account.AccountUri+"0") {
			t.Fatalf("the CAA set in force does not name Sam's ACME account alone: %+v, %v", walk, err)
		}
	}
	result := self.checkCaa(ctx, t, resolver)
	if result.ActivatedCount != len(hosts) || result.RefusedCount != 0 || result.InconclusiveCount != 0 || result.DroppedCount != 0 {
		t.Fatalf("the CAA check of Sam's hosts: %s", team7CaaResult(result))
	}
	leaves := []userTeamDomainLeaf{}
	for _, host := range hosts {
		self.checkHost(ctx, t, host, ownerName, sidecar.DnsCustomHostStateActive)
		leaves = append(leaves, userTeamDomainLeaf{host: host, leaf: issueUserTeamDomainLeaf(t, ctx, stack, publisher, orderer, host)})
	}
	return serveUserTeamDomainHosts(t, ctx, stack, publisher, ownerName, leaves...)
}

// Sam's console shows host as a strong one in state, its CAA set checked.
func (self *userTierPlanSite) checkHost(ctx context.Context, t testing.TB, host, ownerName, state string) {
	t.Helper()
	hosts := self.console(ctx, t).CustomHosts
	index := slices.IndexFunc(hosts, func(shown sidecar.DnsCustomHost) bool { return shown.Host == host })
	if index < 0 || hosts[index].Owner != ownerName || hosts[index].CaaMode != sidecar.DnsCustomHostModeStrong ||
		hosts[index].State != state || !hosts[index].EffectiveCaaChainOk {
		t.Fatalf("Sam's console does not show %s as strong and %s: %+v", host, state, hosts)
	}
}

// certs' reader of CAA sets: its recursive question goes to the public resolver, and each other one to the name server
// at the address it names.
func (self *userTierPlanSite) caaResolver(t testing.TB) *server.CertsCaaResolver {
	t.Helper()
	settings := server.DefaultCertsCaaResolverSettings()
	settings.Resolvers = []string{userTierPlanRecursive}
	internet := self.hosts.Internet()
	resolver, err := server.NewCertsCaaResolver(settings, func(ctx context.Context, message *dns.Msg, address string) (*dns.Msg, error) {
		if address == userTierPlanRecursive {
			return internet.Resolver(worldDnsPublicResolver).ExchangeDns(ctx, "certs", message)
		}
		target, err := netip.ParseAddrPort(address)
		if err != nil {
			return nil, err
		}
		return internet.Network().Exchange(ctx, "certs", target.Addr(), message)
	})
	if err != nil {
		t.Fatal(err)
	}
	return resolver
}

// One run of certs' CAA checks as the taskworker makes it, its probe's ten minutes passed on a clock of its own. The
// stack's worker is stopped, and starts again after it.
func (self *userTierPlanSite) checkCaa(ctx context.Context, t testing.TB, resolver *server.CertsCaaResolver) *work.TlsCaaChecksResult {
	t.Helper()
	stack := self.stack
	clock := sidecartest.NewFakeClock(time.Now().UTC())
	install := work.NewTlsCertChainsInstall(&work.TlsCertChainsInstallDeps{
		SwitchOn: func() bool { return true },
		ReadConfigFile: func(name string) ([]byte, error) {
			if name != "certs.yml" {
				return nil, fmt.Errorf("the case's config holds no %s", name)
			}
			return stack.certsYaml, nil
		},
		ReadSecretFile: func(name string) ([]byte, error) {
			switch name {
			case stack.settings.AccountFileName:
				return stack.Worker.accountFile, nil
			case server.CertsDnsCredentialFileName:
				return stack.Worker.credentialFile, nil
			}
			return nil, fmt.Errorf("the case holds no %s", name)
		},
		Host: func(ctx context.Context) (*sidecar.ServiceHost, error) {
			return sidecarhost.NewServiceHost(ctx, &sidecarhost.ServiceHostOptions{Clock: clock}), nil
		},
		DnsTransport:   stack.World.T3().Api().Transport(),
		AcmeHttpClient: stack.workerAcmeHttp,
		CaaResolver:    resolver,
	}, nil)
	if !install.Sync(ctx) {
		install.Close()
		t.Fatal("certs' install did not take the DNS hosts' resolver")
	}

	checkCtx, stopCheck := context.WithTimeout(ctx, stack.settings.Tls.Timeout)
	defer stopCheck()
	done := make(chan struct{})
	var result *work.TlsCaaChecksResult
	var err error
	go func() {
		defer close(done)
		result, err = work.TlsCaaChecks(&work.TlsCaaChecksArgs{}, session.NewLocalClientSession(checkCtx, "", nil))
	}()
	for running := true; running; {
		timers, changed := clock.WatchTimers()
		if 0 < len(timers) {
			clock.AdvanceTo(slices.MinFunc(timers, time.Time.Compare))
			continue
		}
		select {
		case <-changed:
		case <-done:
			running = false
		}
	}
	install.Close()
	if err != nil || result == nil || result.Failed {
		t.Fatalf("certs' CAA check did not finish: %s, %v", team7CaaResult(result), err)
	}
	if err := stack.Worker.Start(); err != nil {
		t.Fatal(err)
	}
	return result
}

// The check of mail records covers sam.example: Sam copies the records the setup page gives him but one, asks for a
// check in the app, and the app and ur both show the domain with that record missing and the others found.
func (self *userTierPlanSite) checkMailRecords(ctx context.Context, t testing.TB, binary string) {
	t.Helper()
	world := self.stack.World
	var err error
	if self.mail, err = world.StartMail(ctx, self.laptop, false, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := world.EnableMail(ctx, self.laptop, self.mail, nil); err != nil {
		t.Fatal(err)
	}
	forgotten := "CNAME _smtp._tls." + userTierPlanDomain + "."
	copyUserTierPlanRecords(t, ctx, world, self.hosts, self.root, userTierPlanDomain, forgotten)
	self.addRecord(t, "@", "MX", "10 mx."+dns.Fqdn(self.console(ctx, t).Apex()))

	awaitUserMailShopSdkMail(t, ctx, self.phone.app.Core())
	app := self.phone.app.GetMail()
	if app == nil {
		t.Fatal("Sam's app shows no mail")
	}
	read := func(what string, call func(callback sdk.SidecarMailRecordsCallback)) *sdk.SidecarMailRecords {
		t.Helper()
		answers := make(chan *sdk.SidecarMailRecords, 1)
		call(userTierPlanRecordsCallback(func(records *sdk.SidecarMailRecords, err error) {
			if err != nil {
				records = &sdk.SidecarMailRecords{Message: err.Error()}
			}
			answers <- records
		}))
		select {
		case records := <-answers:
			if !records.Ok {
				t.Fatalf("%s in Sam's app: %s (%s)", what, records.Message, records.Code)
			}
			return records
		case <-ctx.Done():
			t.Fatalf("%s in Sam's app: %v", what, ctx.Err())
			return nil
		}
	}
	read("Check now", app.CheckMailRecords)
	if err := self.hosts.RunCheck(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	// a record that Sam forgot is his to add, and nothing of the network's own zone is at fault
	if findings := worldDnsFindings(self.hosts); len(findings) != 0 {
		t.Fatalf("the check of Sam's domain found %q", findings)
	}
	records := read("the mail records", func(callback sdk.SidecarMailRecordsCallback) { app.GetMailRecords(false, callback) })
	states := map[string]string{}
	for index := range records.Domains.Len() {
		domain := records.Domains.Get(index)
		if domain.Domain != userTierPlanDomain {
			continue
		}
		if domain.Kind != "custom" || domain.Checked == 0 {
			t.Fatalf("the app shows sam.example as %+v", domain)
		}
		for recordIndex := range domain.Records.Len() {
			record := domain.Records.Get(recordIndex)
			states[record.Type+" "+record.Owner] = record.State
		}
	}
	if states[forgotten] != "missing" {
		t.Fatalf("the check read the record Sam left out as %q: %v", states[forgotten], states)
	}
	for _, name := range []string{"MX " + userTierPlanDomain + ".", "CNAME mta-sts." + userTierPlanDomain + "."} {
		if states[name] != "ok" {
			t.Fatalf("the check read %s as %q: %v", name, states[name], states)
		}
	}

	cli := newUserPay2Cli(t, ctx, binary, self.laptop.Sidecar())
	method := &sidecar.DaemonMethod{Name: "mail.records", Handler: func(ctx context.Context, call *sidecar.DaemonCall) (any, error) {
		return self.mail.MailRecords(ctx, &sidecar.MailRecordsRequest{Action: "read"})
	}}
	if err := cli.daemon.RegisterMethod(method); err != nil {
		t.Fatal(err)
	}
	output, err := cli.command(ctx, cli.executable, "mail", "records").CombinedOutput()
	if err != nil {
		t.Fatalf("ur mail records: %v\n%s", err, output)
	}
	shown := map[string]string{}
	inDomain := false
	for _, line := range strings.Split(string(output), "\n") {
		if !strings.HasPrefix(line, "  ") {
			inDomain = strings.HasPrefix(line, userTierPlanDomain+"  ")
			continue
		}
		if name, state, _, ok := userMailRecordLine(line); inDomain && ok {
			owner, kind, _ := strings.Cut(name, " ")
			shown[kind+" "+owner] = state
		}
	}
	for name, state := range states {
		if shown[name] != state {
			t.Fatalf("ur mail records shows %s as %q, the app %q:\n%s", name, shown[name], state, output)
		}
	}
}

// Lets a func take the app's answer about the mail records.
type userTierPlanRecordsCallback func(records *sdk.SidecarMailRecords, err error)

// Hands the records to the function.
func (self userTierPlanRecordsCallback) Result(records *sdk.SidecarMailRecords, err error) {
	self(records, err)
}

// In a chaos run, the TLS edge restarts under the published host.
func (self *userTierPlanSite) outage(t testing.TB, run *userTierStorageQualification) {
	t.Helper()
	if run == nil || !run.chaos {
		return
	}
	if err := self.stack.World.Restart(WorldBlockTlsedge); err != nil {
		t.Fatalf("restart the TLS edge: %v", err)
	}
	run.faults++
}

// See the file's comment.
func runUserTier22Domain(t testing.TB, closing *caseClose, binary string, run *userTierStorageQualification) {
	stack, space := newUserTierPlanStack(t, closing)
	defer stack.World.Close()
	ctx, cancel := stack.World.StepContext(t.Context(), stack.settings.CaseTimeout)
	defer cancel()
	sam := newUserTierPlanSite(ctx, t, stack, false)
	sam.phone = openUserTierPlanPhone(ctx, t, space, sam.network, sdk.SidecarComponentEvs, sdk.SidecarComponentMail)
	defer sam.phone.close(t)
	closing.tierNote(ctx, t, sam.network)
	sam.checkTier(ctx, t, model.NetworkTierFree)
	if err := sam.hosts.AddVerifiedDomain(ctx, sam.root, userTierPlanDomain, WorldDnsHostPlain, sidecartest.FakeDnsHostZoneSettings{Signed: true}); err != nil {
		t.Fatal(err)
	}
	blog := sam.publish(ctx, t, userTierPlanLabel)[0]
	defer blog.close()
	blog.visit(t, ctx, stack)
	sam.outage(t, run)
	blog.visit(t, ctx, stack)
	sam.checkMailRecords(ctx, t, binary)
	sam.checkTier(ctx, t, model.NetworkTierFree)
	closing.finish(ctx, t)
}

// Sam's Pro network serves two hosts of his domain, and Community's DNS entries, one of which each host takes, hold
// just one of them. Past his fourteen days of grace the one he added last is held back, and the first is served as before.
func runUserTier22Downgrade(t testing.TB, closing *caseClose, run *userTierStorageQualification) {
	stack, _ := newUserTierPlanStack(t, closing)
	defer stack.World.Close()
	ctx, cancel := stack.World.StepContext(t.Context(), stack.settings.CaseTimeout)
	defer cancel()
	sam := newUserTierPlanSite(ctx, t, stack, true)
	closing.tierNote(ctx, t, sam.network)
	sam.checkTier(ctx, t, model.NetworkTierPro)
	if err := sam.hosts.AddVerifiedDomain(ctx, sam.root, userTierPlanDomain, WorldDnsHostPlain, sidecartest.FakeDnsHostZoneSettings{Signed: true}); err != nil {
		t.Fatal(err)
	}
	sites := sam.publish(ctx, t, userTierPlanLabel, "tickets")
	// one fewer than his network holds with both hosts (owner decision 1509)
	entries := model.DnsEntryCount(ctx, sam.network.NetworkId)
	if entries < int64(len(sites)) {
		t.Fatalf("Sam's network holds %d DNS entries with %d hosts of his domain", entries, len(sites))
	}
	defer model.Testing_SetSidecarLimits(model.NetworkTierFree, map[string]int64{"dns_entries": entries - 1})()
	blog, tickets := sites[0], sites[1]
	defer blog.close()
	blog.visit(t, ctx, stack)
	tickets.visit(t, ctx, stack)

	networkId := sam.network.NetworkId
	defer installUserHome8PublishedNames(sam.gate, networkId, sam.version)()
	now := server.NowUtc()
	const day = 24 * time.Hour
	if err := worldEndQuotaProBalance(ctx, networkId, now.Add(-13*day)); err != nil {
		t.Fatal(err)
	}
	sam.checkTier(ctx, t, model.NetworkTierFree)
	pass := func(at time.Time, want model.ApplyNetworkDowngradesResult) {
		t.Helper()
		want.LookedCount = 1
		if result, err := model.ApplyNetworkDowngrades(ctx, at, nil); err != nil || result != want {
			t.Fatalf("Sam's step down to Community at %s: %+v, %v, want %+v", at, result, err, want)
		}
	}
	pass(now, model.ApplyNetworkDowngradesResult{})
	sam.checkHost(ctx, t, tickets.host, tickets.ownerName, sidecar.DnsCustomHostStateActive)
	pass(now.Add(2*day), model.ApplyNetworkDowngradesResult{CustomHostsWithheldCount: 1})
	sam.checkHost(ctx, t, blog.host, blog.ownerName, sidecar.DnsCustomHostStateActive)
	sam.checkHost(ctx, t, tickets.host, tickets.ownerName, model.DnsCustomHostStateWithheld)

	sam.outage(t, run)
	awaitQuotaDowngradeTlsRefusal(t, ctx, stack.World, tickets.host, dnsCertsSpkiSha256(tickets.leaf), []byte(stack.settings.TlsRequest), stack.settings.Tls)
	blog.visit(t, ctx, stack)
	pass(now.Add(3*day), model.ApplyNetworkDowngradesResult{})
	closing.finish(ctx, t)
}
