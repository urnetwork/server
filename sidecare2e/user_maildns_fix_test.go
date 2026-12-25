//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What MAILDNS-7 to MAILDNS-11 share (INTEGRATION.md section 7.14): a world whose name servers, resolvers and
// production check of mail records are the DNS hosts' (world_dns_hosts_test.go), a network whose laptop sends its mail,
// and one network's records as its apps read them.
//
// A check's findings need passes an hour apart, and no device takes a check dated after its own clock, so the passes of
// a case run from a day and a half ago up to now, each later than the last (maildnsFix.check). A write of the zone puts
// the checks off while old answers may stand in caches; a pass whose step is not about that wait says so by ending it.

package sidecare2e

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/dnsservice"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
)

const (
	// How long ago a case's first check ran.
	maildnsFixFirstCheck = 36 * time.Hour
	// Two checks this far apart that both fail are a fault that stands, past the hour a first failure waits.
	maildnsFixRetry = 65 * time.Minute
	// How long the laptop asks nothing before its last look counts as the last.
	maildnsFixQuiet = 3 * time.Second
)

// The world of one case.
type maildnsFix struct {
	world   *World
	space   *sdk.NetworkSpace
	hosts   *WorldDnsHosts
	closing *caseClose
	run     *userVariantRun
	smoke   *worldSmokeMailSettings
	// the time of the newest check
	lastCheck time.Time
	// What an opened network's laptop needs before its mail starts, and a change to that mail's settings; nil for neither.
	prepare func(ctx context.Context, t testing.TB, opened *maildnsFixNetwork)
	mail    func(settings *sidecar.MailSettings)
}

// Opens run's variant of the world with blocks beside evs, gkm, sockets, dns and dnsedge. hostsSettings nil takes the
// DNS hosts' defaults.
func newMaildnsFix(t testing.TB, run *userVariantRun, closing *caseClose, hostsSettings *WorldDnsHostsSettings, blocks ...string) *maildnsFix {
	t.Helper()
	world, space := newMaildnsFixWorld(t, run, closing, nil, append([]string{WorldBlockDns, WorldBlockDnsedge}, blocks...)...)
	opened := false
	defer func() {
		if !opened {
			world.Close()
		}
	}()
	fix := newMaildnsFixOn(t, run, closing, world, space, hostsSettings)
	opened = true
	return fix
}

// The world alone, with blocks beside evs, gkm and sockets. adjust, where not nil, changes its settings.
func newMaildnsFixWorld(t testing.TB, run *userVariantRun, closing *caseClose, adjust func(settings *WorldSettings), blocks ...string) (*World, *sdk.NetworkSpace) {
	t.Helper()
	return newUserSdkWorld(t, func(settings *WorldSettings) {
		settings.NetworkCount = 0
		settings.Blocks = append([]string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets}, blocks...)
		if run.Variant == "store" {
			settings.T3.NetworkStore = sidecart3.T3WorldStoreLocal
		}
		settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		settings.Dnssec.Sender = defaultWorldInternetSenderSettings()
		// the check reads each mx host's A and AAAA
		settings.LbIpv6Router = true
		// dns.yml with a report host, customers' mail domains, and the lb's address sending with its PTR
		settings.AdjustDns = func(dnsSettings *dnsservice.DnsSettings) {
			for _, records := range dnsSettings.RootRecords {
				records.ReportMx = "rpt.reports.example."
			}
			dnsSettings.Delegated.Enabled = true
			dnsSettings.SendingAddresses = []dnsservice.DnsSendingAddress{{Address: settings.LbAddress, Name: "o1.out.reports.example."}}
			octets := settings.LbAddress.As4()
			dnsSettings.Reverse.Zones = []dnsservice.DnsReverseZoneSettings{{
				Zone:   fmt.Sprintf("%d.%d.%d.in-addr.arpa.", octets[2], octets[1], octets[0]),
				Prefix: netip.PrefixFrom(settings.LbAddress, 24).Masked().String(),
			}}
		}
		maildnsProductionRoot(settings.Hosts)
		settings.Hosts.DnsNsGlue = map[string][]string{"ns1": {"192.0.2.53", "2001:db8::53"}, "ns2": {"198.51.100.53", "2001:db8:1::53"}}
		settings.SmtpFixtureVerifier = func(context.Context) sidecar.SmtpProofVerifier {
			return sidecartest.NewFakeSmtpProofVerifier(&sidecartest.FakeSmtpProofScript{HoldAfterClientRecords: 3, MailForwardedAtClientRecord: 5})
		}
		// a send that waits prints why, which the sender logs at level 2
		settings.DumpLogLineCount = 200000
		device := *cmp.Or(settings.T3.Sidecar, sidecart3.DefaultT3SidecarSettings())
		device.MaxLogLevel = 2
		settings.T3.Sidecar = &device
		if adjust != nil {
			adjust(settings)
		}
	}, closing.join)
}

// Stands the DNS hosts around world, whose dns blocks run.
func newMaildnsFixOn(t testing.TB, run *userVariantRun, closing *caseClose, world *World, space *sdk.NetworkSpace, hostsSettings *WorldDnsHostsSettings) *maildnsFix {
	t.Helper()
	hosts, err := world.StartDnsHosts(hostsSettings)
	if err != nil {
		t.Fatal(err)
	}
	return &maildnsFix{
		world: world, space: space, hosts: hosts, closing: closing, run: run, smoke: defaultWorldSmokeMailSettings(),
		lastCheck: time.Now().Add(-maildnsFixFirstCheck).UTC().Truncate(time.Microsecond),
	}
}

// Runs statement in a transaction of its own and returns how many rows it touched.
func maildnsFixSql(ctx context.Context, t testing.TB, statement string, args ...any) (rows int64) {
	t.Helper()
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) { rows = server.RaisePgResult(tx.Exec(ctx, statement, args...)).RowsAffected() })
	}, func(err error) {
		t.Fatalf("%s: %v", strings.Join(strings.Fields(statement), " "), err)
	})
	return rows
}

// Reads the one row and column query answers.
func maildnsFixRead[T any](ctx context.Context, t testing.TB, query string, args ...any) (value T) {
	t.Helper()
	server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) { server.Raise(conn.QueryRow(ctx, query, args...).Scan(&value)) })
	}, func(err error) {
		t.Fatalf("%s: %v", strings.Join(strings.Fields(query), " "), err)
	})
	return value
}

// One pass of production's check at, over networkIds, which it makes due whatever they wait for: at is later than every
// earlier pass and not after now. It returns the alarms that pass raised.
func (self *maildnsFix) check(ctx context.Context, t testing.TB, at time.Time, networkIds ...server.Id) []WorldDnsAlarm {
	t.Helper()
	at = self.due(ctx, t, at, networkIds...)
	before := len(self.hosts.Alarms())
	if err := self.hosts.RunCheck(ctx, at); err != nil {
		t.Fatalf("the check at %v: %v", at, err)
	}
	alarms := self.hosts.Alarms()[before:]
	if len(alarms) != 0 {
		t.Logf("the check at %v raised %+v over %s", at, alarms, maildnsFixFaults(ctx, t))
	}
	return alarms
}

// Every record the last checks did not find as it should be, for a step's failure to name.
func maildnsFixFaults(ctx context.Context, t testing.TB) string {
	t.Helper()
	return maildnsFixRead[string](ctx, t, `
		SELECT coalesce(string_agg(format('%s %s %s (%s): have %s, want %s', owner, rrtype, state, reason, left(have, 80), left(want, 80)), '; ' ORDER BY owner, rrtype), 'no record')
		FROM (SELECT * FROM mail_dns_check WHERE state NOT IN ('ok', 'by_design', 'note') ORDER BY owner, rrtype LIMIT 12) AS faults
	`)
}

// The check after the last one, step later but never after now.
func (self *maildnsFix) checkAfter(ctx context.Context, t testing.TB, step time.Duration, networkIds ...server.Id) []WorldDnsAlarm {
	t.Helper()
	at := self.lastCheck.Add(step)
	if now := time.Now(); now.Before(at) {
		at = now
	}
	return self.check(ctx, t, at, networkIds...)
}

// Makes networkIds due at at and ends their waits for old answers to leave caches.
func (self *maildnsFix) due(ctx context.Context, t testing.TB, at time.Time, networkIds ...server.Id) time.Time {
	t.Helper()
	at = at.UTC().Truncate(time.Microsecond)
	if !self.lastCheck.Before(at) || at.After(time.Now()) {
		t.Fatalf("a check at %v is not between the last at %v and now", at, self.lastCheck)
	}
	self.lastCheck = at
	for _, networkId := range networkIds {
		if maildnsFixSql(ctx, t, `UPDATE network_dns_zone SET mail_records_due = $2 WHERE network_id = $1`, networkId, at) == 0 {
			t.Fatalf("network %s has no zone to check", networkId)
		}
		maildnsFixSql(ctx, t, `UPDATE mail_dns_check SET grace_until = NULL WHERE network_id = $1`, networkId)
	}
	return at
}

// The check at at, over networkIds, in which the database refuses the repair of one of them: the pass stops there, and
// its next attempt fails as well. It returns the alarms of the two attempts.
func (self *maildnsFix) failRepair(ctx context.Context, t testing.TB, at time.Time, networkIds ...server.Id) []WorldDnsAlarm {
	t.Helper()
	at = self.due(ctx, t, at, networkIds...)
	before := len(self.hosts.Alarms())
	job := self.hosts.checkJob(at)
	var pass *model.MailDnsPass
	for refused := 0; refused < 2; {
		next, err := job.Run(ctx, self.world.dnssec.root, pass, at)
		if err != nil {
			if next == nil || !next.Repair {
				t.Fatalf("the check at %v failed before its repairs: %v", at, err)
			}
			refused++
		} else if next == nil {
			t.Fatalf("the check at %v ended with %d refused repairs", at, refused)
		}
		pass = next
	}
	return self.hosts.Alarms()[before:]
}

// The first pass, which takes every zone into the job, then a check of networkIds.
func (self *maildnsFix) begin(ctx context.Context, t testing.TB, networkIds ...server.Id) {
	t.Helper()
	if err := self.hosts.RunCheck(ctx, self.lastCheck); err != nil {
		t.Fatalf("the first pass: %v", err)
	}
	if alarms := self.checkAfter(ctx, t, time.Minute, networkIds...); len(alarms) != 0 {
		t.Fatalf("a check of healthy zones raised %+v", alarms)
	}
}

// A laptop that only sends provides Service only while it dials smtpedge, so it refuses the contract of what smtpedge
// sends it at another time: to end what it still held of the laptop as the block stops, and to a laptop started again,
// for the process before it. The laptop says so in three lines, and nothing it asked for is lost: the case's own sends
// all reach the shop. times is how often the case has one or the other.
func (self *maildnsFix) refusesContracts(t testing.TB, times int) {
	t.Helper()
	if err := self.closing.Surprises().Expect("a laptop that only sends refuses the contract of what smtpedge sends it while it dials nothing",
		sidecartest.CaseSurpriseError, `Contract verification failed|exit contract verification failed \(Service\)`, 0, 3*times); err != nil {
		t.Fatal(err)
	}
}

// One network of a case, with a laptop that sends its mail.
type maildnsFixNetwork struct {
	fix     *maildnsFix
	network *WorldNetwork
	laptop  *sidecart3.T3Device
	client  *sidecar.MailClient
	// the signed-in owner's bearer
	root string
	zone *sidecar.DnsZone
	// the network's mail domain, and the person's own address at it
	domain  string
	address string
}

// Opens a network named name, past the days a new network and new mail wait, whose laptop runs its mail and has the
// person's address, <name>@<domain>. receive makes it a receiver too, and adjust changes the laptop's settings.
func (self *maildnsFix) open(ctx context.Context, t testing.TB, name string, receive bool, adjust func(device *sidecar.SidecarSettings)) *maildnsFixNetwork {
	t.Helper()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	world := self.world
	add := world.AddNetwork
	if self.run.Variant == "store" {
		add = world.AddNetworkBeforeMove
	}
	network, err := add(ctx, name, 1, func(_ string, device *sidecar.SidecarSettings) {
		self.senderSettings(device)
		if adjust != nil {
			adjust(device)
		}
	})
	check(err)
	opened := &maildnsFixNetwork{fix: self, network: network, laptop: network.Owner()}
	check(worldAgeNetwork(ctx, network.NetworkId, self.smoke.SenderNetworkAge))
	if self.run.Variant == "hosted" {
		check(world.VerifyNetwork(ctx, network, false, nil))
	}
	root, signIn, err := model.MintNetworkSignIn(ctx, network.OwnerUserId, network.NetworkId, "password", false)
	check(err)
	if signIn == nil || root == "" {
		t.Fatalf("%s's owner did not sign in", name)
	}
	opened.root = "Bearer " + root
	_, err = world.SaveAclPolicy(ctx, network, opened.laptop, worldAclPolicy(self.smoke.AclGrants...))
	check(err)
	if self.prepare != nil {
		self.prepare(ctx, t, opened)
	}
	self.startLaptop(ctx, t, opened, receive)
	_, err = world.EnableMail(ctx, opened.laptop, opened.client, self.smoke.Mail)
	check(err)
	check(worldAgeMailEnable(ctx, network.NetworkId, self.smoke.SenderMailAge))
	opened.zone, err = worldDeviceZone(ctx, opened.laptop)
	check(err)
	alias, err := opened.client.CreateAlias(ctx, &sidecar.MailAliasCreateArgs{LocalPart: name})
	check(err)
	if alias == nil || !alias.Known {
		t.Fatalf("%s's address did not open", name)
	}
	opened.address = alias.Address
	_, opened.domain, _ = strings.Cut(alias.Address, "@")
	if receive {
		_, err = world.AwaitMailReceiver(ctx, opened.laptop, opened.client, self.smoke.Mail)
		check(err)
	}
	return opened
}

// A stand-in for the prover's hardware, and retries that suit a step.
func (self *maildnsFix) senderSettings(device *sidecar.SidecarSettings) {
	measure := self.smoke.Prover
	prover := sidecartest.SmtpSendWorldProver(measure.DataProofByteCount)
	prover.Measure = &sidecar.SmtpProverMeasure{
		DataProofBytes: measure.DataProofByteCount, DataBytesPerSecond: measure.DataBytesPerSecond,
		MeasureTime: time.Now(), UnitTime: measure.UnitTime, HeadByteCount: measure.HeadByteCount,
		HeaderRecordByteCount: measure.HeaderRecordByteCount, EnvelopeGroupCount: measure.EnvelopeGroupCount,
	}
	device.Connect.SmtpProver = sidecartest.NewFakeSmtpProver(prover)
	sender := device.Connect.SmtpSender
	sender.OutboxPollInterval, sender.DkimAnswerRetryInterval = time.Second, time.Second
	sender.RetryFirstTimeout, sender.RetryMaxTimeout = time.Second, 5*time.Second
}

// Runs opened's laptop's mail as `ur daemon` does, with its person saying yes there to an address and to each message.
// A laptop that was Restarted starts its mail again here.
func (self *maildnsFix) startLaptop(ctx context.Context, t testing.TB, opened *maildnsFixNetwork, receive bool) {
	t.Helper()
	world, laptop := self.world, opened.laptop
	if _, err := world.InstallDeviceGate(ctx, laptop, sidecar.SidecarActionAliasCreate, sidecar.SidecarActionMail); err != nil {
		t.Fatalf("%s's gate: %v", laptop.Name, err)
	}
	anchors, err := world.dnssec.Anchors()
	if err != nil {
		t.Fatal(err)
	}
	// before anything asks for the laptop's mail, whose sender would otherwise look for public resolvers
	settings, err := world.deviceMailSettings(laptop.Name, receive, self.smoke.Mail)
	if err != nil {
		t.Fatal(err)
	}
	resolver := world.dnssec.As(laptop.Name)
	settings.Send.ResolverFactory = func() (*sidecar.MailSenderResolver, error) {
		return &sidecar.MailSenderResolver{Doh: resolver, Anchors: anchors, DialAuthority: resolver.DialAuthority}, nil
	}
	// a receiver looks for its own record at the same name servers, and at each of its passes until they answer
	receiverDoh := settings.Receive.ResolverFactory
	settings.Receive.ResolverFactory = func() (*sidecar.MailReceiverResolver, error) {
		receiver, err := receiverDoh()
		if err == nil {
			receiver.DialAuthority = resolver.DialAuthority
		}
		return receiver, err
	}
	if self.mail != nil {
		self.mail(settings)
	}
	if _, err := laptop.Sidecar().MailWith(settings); err != nil {
		t.Fatalf("%s's mail settings: %v", laptop.Name, err)
	}
	if opened.client, err = world.StartMail(ctx, laptop, receive, self.smoke.Mail); err != nil {
		t.Fatal(err)
	}
	if err := world.AwaitSockets(ctx, laptop, nil); err != nil {
		t.Fatal(err)
	}
}

// The laptop is closed while during runs, its keychain and store on its disk, and then opened again with its mail.
func (self *maildnsFixNetwork) sleep(ctx context.Context, t testing.TB, receive bool, during func()) {
	t.Helper()
	identity := *self.laptop.Sidecar().Identity()
	closeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	err := self.laptop.Sidecar().CloseAndWait(closeCtx)
	cancel()
	if err != nil {
		t.Fatalf("close %s: %v", self.laptop.Name, err)
	}
	during()
	if err := self.laptop.Restart(ctx); err != nil {
		t.Fatalf("open %s again: %v", self.laptop.Name, err)
	}
	if again := self.laptop.Sidecar().Identity(); again == nil || again.SidecarId != identity.SidecarId {
		t.Fatalf("%s opened again as another device: %+v", self.laptop.Name, again)
	}
	world := self.fix.world
	world.socketsLock.Lock()
	delete(world.socketsStarted, self.laptop)
	world.socketsLock.Unlock()
	self.fix.startLaptop(ctx, t, self, receive)
}

// Gives the laptop's row on the devices page the name its owner gave it.
func (self *maildnsFixNetwork) nameLaptop(ctx context.Context, t testing.TB, name string) {
	t.Helper()
	deviceId := maildnsFixRead[server.Id](ctx, t, `
		SELECT device.device_id FROM network_client bound
		JOIN network_client listed ON listed.client_id = coalesce(bound.source_client_id, bound.client_id)
		JOIN device ON device.device_id = listed.device_id
		WHERE bound.client_id = $1
	`, server.Id(self.laptop.Sidecar().Identity().ClientId))
	result := userTeamDomainCall[model.DeviceSetNameResult](t, ctx, self.fix.world, http.MethodPost, "/device/set-name", self.root,
		&model.DeviceSetNameArgs{DeviceId: deviceId, DeviceName: name})
	if result.Error != nil {
		t.Fatalf("name the laptop: %s", result.Error.Message)
	}
}

// Changes the network's record of owner and rrtype as maildnsFixFault does.
func (self *maildnsFixNetwork) fault(ctx context.Context, t testing.TB, owner string, rrtype uint16, values ...string) []string {
	t.Helper()
	return maildnsFixFault(ctx, t, self.zone.Root, self.network.NetworkId, owner, rrtype, values...)
}

// Deletes one record of networkId's zone, or replaces it by values where there are any, as a write of the platform's
// would: journaled, so the edges serve it and the devices hear of it. It returns the record's values as they were.
func maildnsFixFault(ctx context.Context, t testing.TB, root string, networkId server.Id, owner string, rrtype uint16, values ...string) []string {
	t.Helper()
	owner = dns.CanonicalName(dns.Fqdn(owner))
	had, kind := maildnsFixRow(ctx, t, networkId, owner, rrtype)
	if had == nil {
		t.Fatalf("the zone holds no %s %s to change", owner, dns.TypeToString[rrtype])
	}
	args := &model.DnsWriteArgs{Root: root, NetworkId: networkId}
	if len(values) == 0 {
		args.Deletes = []dnsservice.DnsRecordKey{{Owner: owner, Type: rrtype}}
	} else {
		args.Upserts = []dnsservice.DnsRecordSet{{Owner: owner, Type: rrtype, Ttl: 300, Kind: kind, Rdata: values}}
	}
	if _, err := model.DnsWrite(ctx, args); err != nil {
		t.Fatalf("change %s %s: %v", owner, dns.TypeToString[rrtype], err)
	}
	return had
}

// One record of a network's zone as its row holds it, nil values for no row.
func maildnsFixRow(ctx context.Context, t testing.TB, networkId server.Id, owner string, rrtype uint16) (values []string, kind dnsservice.DnsRecordKind) {
	t.Helper()
	server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(ctx, `SELECT rdata, kind FROM network_dns_record WHERE network_id = $1 AND owner = $2 AND rrtype = $3`,
				networkId, dns.CanonicalName(dns.Fqdn(owner)), rrtype)
			server.WithPgResult(result, err, func() {
				if result.Next() {
					server.Raise(result.Scan(&values, &kind))
				}
			})
		})
	}, func(err error) {
		t.Fatalf("read %s %s: %v", owner, dns.TypeToString[rrtype], err)
	})
	return values, kind
}

// The version of the network's zone, which every write of it raises.
func (self *maildnsFixNetwork) version(ctx context.Context, t testing.TB) uint64 {
	t.Helper()
	version, err := model.GetDnsZoneVersion(ctx, self.zone.Root, self.network.NetworkId)
	if err != nil {
		t.Fatal(err)
	}
	return version
}

// The TXT strings each name server serves at name, asked as a sending device asks: directly, over TCP.
func (self *maildnsFix) served(ctx context.Context, t testing.TB, name string) map[string][]string {
	t.Helper()
	answers := map[string][]string{}
	for ns, addresses := range self.world.HostsSettings().DnsNsGlue {
		answer, err := self.askNs(ctx, addresses[0], name)
		if err != nil {
			t.Fatalf("ask %s for %s: %v", ns, name, err)
		}
		texts := []string{}
		for _, rr := range answer.Answer {
			if txt, ok := rr.(*dns.TXT); ok {
				texts = append(texts, strings.Join(txt.Txt, ""))
			}
		}
		answers[ns] = texts
	}
	return answers
}

// Asks the name server at address for the TXT records of name.
func (self *maildnsFix) askNs(ctx context.Context, address string, name string) (*dns.Msg, error) {
	conn, err := self.world.dnssec.As("case").DialAuthority(ctx, "tcp", net.JoinHostPort(address, "53"))
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	question := new(dns.Msg)
	question.SetQuestion(dns.Fqdn(name), dns.TypeTXT)
	question.SetEdns0(4096, true)
	answer, _, err := (&dns.Client{Net: "tcp"}).ExchangeWithConnContext(ctx, question, &dns.Conn{Conn: conn})
	return answer, err
}

// What the zone's wildcard answers at every name that holds no TXT of its own.
const maildnsFixWildcardTxt = "v=spf1 -all"

// Waits until both name servers serve want at name, "" for no record of its own, and empties the resolvers' caches of it.
func (self *maildnsFix) awaitServed(ctx context.Context, t testing.TB, name string, want string) {
	t.Helper()
	userRecoveryWait(ctx, t, "both name servers' "+name, func() (bool, error) {
		answers := self.served(ctx, t, name)
		for ns, texts := range answers {
			if want == "" && !strings.HasPrefix(name, "*.") && slices.Equal(texts, []string{maildnsFixWildcardTxt}) {
				continue
			}
			if want == "" && len(texts) != 0 || want != "" && !slices.Equal(texts, []string{want}) {
				return false, fmt.Errorf("%s serves %q", ns, texts)
			}
		}
		return true, nil
	})
	self.flush(name)
}

// Empties the caches of name of the resolvers a check asks beside the name servers, and of the shop's.
func (self *maildnsFix) flush(name string) {
	for _, resolver := range []string{worldDnsSiteResolver, worldDnsOutsideResolver, worldDnsPublicResolver} {
		self.hosts.Internet().Resolver(resolver).Flush(dns.CanonicalName(dns.Fqdn(name)))
	}
}

// One device's selector at a domain, as the server holds it.
type maildnsFixSelector struct {
	Selector string
	Domain   string
	State    string
	// the record's owner, absolute, and its value
	Owner string
	Value string
}

// The network's selectors for domain in state, the newest post first.
func (self *maildnsFixNetwork) selectors(ctx context.Context, t testing.TB, domain string, state string) []*maildnsFixSelector {
	t.Helper()
	found := []*maildnsFixSelector{}
	server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(ctx, `
				SELECT selector, domain, state, public_key FROM smtp_dkim_key
				WHERE network_id = $1 AND domain = $2 AND state = $3 ORDER BY publish_time DESC
			`, self.network.NetworkId, domain, state)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var key []byte
					selector := &maildnsFixSelector{}
					server.Raise(result.Scan(&selector.Selector, &selector.Domain, &selector.State, &key))
					selector.Owner = dns.Fqdn(selector.Selector + "._domainkey." + selector.Domain)
					selector.Value = "v=DKIM1; k=rsa; p=" + base64.StdEncoding.EncodeToString(key)
					found = append(found, selector)
				}
			})
		})
	}, func(err error) {
		t.Fatalf("read the selectors of %s: %v", domain, err)
	})
	return found
}

// The laptop's one live selector for domain.
func (self *maildnsFixNetwork) selector(ctx context.Context, t testing.TB, domain string) *maildnsFixSelector {
	t.Helper()
	found := self.selectors(ctx, t, domain, model.SmtpDkimKeyStatePublished)
	if len(found) != 1 {
		t.Fatalf("%s has %d live selectors: %+v", domain, len(found), found)
	}
	return found[0]
}

// text as the person types it on the laptop, with words of its own that no server may hold.
func (self *maildnsFixNetwork) writes(text string) string {
	text += "\n" + self.fix.world.T3().Net().Capture().CanaryText("the text of a message")
	self.fix.closing.Screens().Showed("laptop", "a message as it is written", text)
	return text
}

// Sends one message from the person's own address and waits until the shop outside URnetwork takes it.
func (self *maildnsFixNetwork) send(ctx context.Context, t testing.TB, subject string) *sidecartest.MxTransaction {
	t.Helper()
	shop := self.fix.world.dnssec.sender
	before := len(shop.Mx().Transactions())
	sent, err := self.client.Send(ctx, &sidecar.MailSendArgs{
		From: self.address, To: []string{shop.Address("support")}, Subject: subject, Text: self.writes("The rehearsal room is free on Thursday."),
	})
	if err != nil || sent == nil || sent.SendId == (sidecar.Id{}) {
		t.Fatalf("send %q: %+v, %v", subject, sent, err)
	}
	return self.taken(ctx, t, sent.SendId, subject, before)
}

// Replies from the burner address on the laptop and waits until the shop takes it.
func (self *maildnsFixNetwork) reply(ctx context.Context, t testing.TB, from string, subject string) *sidecartest.MxTransaction {
	t.Helper()
	shop := self.fix.world.dnssec.sender
	before := len(shop.Mx().Transactions())
	sent, err := self.client.Reply(ctx, &sidecar.MailReplyArgs{
		From: from, To: []string{shop.Address("support")}, Subject: subject, Text: self.writes("Is it still for sale?"),
	})
	if err != nil || sent == nil || sent.SendId == (sidecar.Id{}) {
		t.Fatalf("reply %q: %+v, %v", subject, sent, err)
	}
	return self.taken(ctx, t, sent.SendId, subject, before)
}

// Waits until the shop took the message of sendId, the only one since it had taken before of them, and the laptop says so.
func (self *maildnsFixNetwork) taken(ctx context.Context, t testing.TB, sendId sidecar.Id, subject string, before int) *sidecartest.MxTransaction {
	t.Helper()
	shop := self.fix.world.dnssec.sender
	awaitBurnerSendResult(ctx, t, self.fix.world, self.laptop, self.client, sendId, shop.Domain(), self.fix.smoke.Mail)
	transactions := shop.Mx().Transactions()[before:]
	if len(transactions) != 1 || !transactions[0].Secure || !strings.Contains(string(transactions[0].Message), subject) {
		t.Fatalf("the shop took %q in %d transactions", subject, len(transactions))
	}
	self.saysStatus(ctx, t, sendId, sidecar.SmtpOutcomeSent)
	return transactions[0]
}

// The laptop shows what became of the message of sendId, which is want at the shop.
func (self *maildnsFixNetwork) saysStatus(ctx context.Context, t testing.TB, sendId sidecar.Id, want sidecar.SmtpOutcomeKind) {
	t.Helper()
	result, err := self.client.SendResult(ctx, sendId)
	if err != nil {
		t.Fatalf("read what became of a message: %v", err)
	}
	const status = "a message's status"
	screens := self.fix.closing.Screens()
	for _, domain := range result.Domains {
		screens.Showed("laptop", status, fmt.Sprintf("%s: outcome %d", domain.Domain, domain.Outcome))
	}
	screens.Says("laptop", status, fmt.Sprintf("%s: outcome %d", self.fix.world.dnssec.sender.Domain(), want))
}

// The shop's own judgement of a message it took: signed by the author's domain, and passing DMARC.
func (self *maildnsFix) judge(ctx context.Context, t testing.TB, receiver *sidecartest.DmarcReceiver, transaction *sidecartest.MxTransaction, what string) *sidecartest.DmarcVerdict {
	t.Helper()
	verdict, err := receiver.Judge(ctx, sidecartest.DmarcMailOf(transaction))
	if err != nil {
		t.Fatalf("the shop judges %s: %v", what, err)
	}
	if !verdict.Pass || !verdict.DkimAligned {
		t.Fatalf("%s did not pass DMARC by its signature: %+v", what, verdict)
	}
	return verdict
}

// The message was signed under selector's key, which is what let it pass.
func (self *maildnsFix) requireSigned(t testing.TB, verdict *sidecartest.DmarcVerdict, selector *maildnsFixSelector) {
	t.Helper()
	if !slices.ContainsFunc(verdict.DkimResults, func(signature sidecartest.DmarcSignature) bool {
		return signature.Result == "pass" && signature.Aligned && signature.Domain == selector.Domain && signature.Selector == selector.Selector
	}) {
		t.Errorf("the message was signed as %+v, not under %s", verdict.DkimResults, selector.Owner)
	}
}

// The day's report of the shop counts messages, and failures of them without an aligned signature.
func (self *maildnsFix) requireAggregates(t testing.TB, receiver *sidecartest.DmarcReceiver, failures int) {
	t.Helper()
	messages, failed := 0, 0
	for _, row := range receiver.Aggregates() {
		messages += row.Count
		if !row.DkimAligned {
			failed += row.Count
		}
	}
	if messages == 0 || failed != failures {
		t.Errorf("the shop's report counts %d DKIM failures in %d messages, not %d: %+v", failed, messages, failures, receiver.Aggregates())
	}
}

// How often the laptop asked each name server for owner.
func (self *maildnsFixNetwork) looks(owner string) map[string]int {
	counts := map[string]int{}
	for _, name := range []string{"ns1", "ns2"} {
		for _, query := range self.fix.hosts.Internet().Relay(name).Queries() {
			if query.From == self.laptop.Name && strings.EqualFold(dns.Fqdn(query.Name), dns.Fqdn(owner)) {
				counts[name]++
			}
		}
	}
	return counts
}

// Both name servers answer the laptop's questions for one name with a server failure, which tells it nothing: it
// neither posts the record nor signs under it.
type maildnsFixHold struct {
	handles []*sidecartest.FakeDnsFaultHandle
}

// Has the domain's two name servers fail each question about owner.
func (self *maildnsFixNetwork) holdLaptop(owner string) *maildnsFixHold {
	hold := &maildnsFixHold{}
	for _, name := range []string{"ns1", "ns2"} {
		hold.handles = append(hold.handles, self.fix.hosts.Internet().Relay(name).AddFault(sidecartest.FakeDnsFault{
			Kind: sidecartest.FakeDnsFaultServfail, From: self.laptop.Name, Name: dns.CanonicalName(dns.Fqdn(owner)),
		}))
	}
	return hold
}

// How often it made a question fail.
func (self *maildnsFixHold) acted() int {
	count := 0
	for _, handle := range self.handles {
		count += handle.ActedCount()
	}
	return count
}

// Waits until the laptop asked more often than since, and has nothing more to ask for a moment: every notice the case
// caused by then has had its look.
func (self *maildnsFixHold) awaitLook(ctx context.Context, t testing.TB, since int) {
	t.Helper()
	last, changed := self.acted(), time.Now()
	userRecoveryWait(ctx, t, "the laptop's look at a name server that fails", func() (bool, error) {
		if count := self.acted(); count != last {
			last, changed = count, time.Now()
		}
		return since < last && maildnsFixQuiet <= time.Since(changed), nil
	})
}

// Has the questions answered again.
func (self *maildnsFixHold) release() {
	for _, handle := range self.handles {
		handle.Remove()
	}
}

// What one call of the app's records answers.
func maildnsFixRecords(ctx context.Context, t testing.TB, call func(callback sdk.SidecarMailRecordsCallback)) *sdk.SidecarMailRecords {
	t.Helper()
	callCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	callback, replies := connect.NewBlockingApiCallback[*sdk.SidecarMailRecords](callCtx)
	call(userTierPlanRecordsCallback(func(records *sdk.SidecarMailRecords, err error) { callback.Result(records, err) }))
	select {
	case reply := <-replies:
		if reply.Error != nil || reply.Result == nil {
			t.Fatalf("the app read no mail records: %v", reply.Error)
		}
		return reply.Result
	case <-callCtx.Done():
		t.Fatalf("the app's mail records did not answer: %v", callCtx.Err())
	}
	return nil
}

// Burner settings' records as an app reads them from the last check, shown to the case's screens as device's.
func (self *maildnsFix) screen(ctx context.Context, t testing.TB, device string, app *sdk.Sidecar) *sdk.SidecarMailRecords {
	t.Helper()
	records := maildnsFixRecords(ctx, t, func(callback sdk.SidecarMailRecordsCallback) { app.GetMail().GetMailRecords(false, callback) })
	if !records.Ok {
		t.Fatalf("%s's Burner settings: %s %s", device, records.Code, records.Message)
	}
	self.showed(t, device, records)
	return records
}

// Keeps what a device's app showed, for the case's close.
func (self *maildnsFix) showed(t testing.TB, device string, records any) string {
	t.Helper()
	text, err := json.Marshal(records)
	if err != nil {
		t.Fatal(err)
	}
	self.closing.Screens().Showed(device, "Burner settings' mail records", string(text))
	return string(text)
}

// domain's section of the records.
func maildnsFixDomain(t testing.TB, records *sdk.SidecarMailRecords, domain string) *sdk.SidecarMailDomain {
	t.Helper()
	for index := range records.Domains.Len() {
		if section := records.Domains.Get(index); section.Domain == domain {
			return section
		}
	}
	text, _ := json.Marshal(records)
	t.Fatalf("Burner settings do not list %s: %s", domain, text)
	return nil
}

// The record of owner and rrtype in section, nil for none.
func maildnsFixRecord(section *sdk.SidecarMailDomain, owner string, rrtype string) *sdk.SidecarMailRecord {
	for index := range section.Records.Len() {
		if row := section.Records.Get(index); row.Owner == dns.Fqdn(owner) && row.Type == rrtype {
			return row
		}
	}
	return nil
}

// The repairs of owner's rrtype record in section's history, newest first.
func maildnsFixRepairs(section *sdk.SidecarMailDomain, owner string, rrtype string) []*sdk.SidecarMailRecordChange {
	repairs := []*sdk.SidecarMailRecordChange{}
	for index := range section.History.Len() {
		if change := section.History.Get(index); change.Action == "repair" && change.Owner == dns.Fqdn(owner) && change.Type == rrtype {
			repairs = append(repairs, change)
		}
	}
	return repairs
}

// Whether every record of every section reads as set, which hides the prompt.
func maildnsFixAllSet(records *sdk.SidecarMailRecords) error {
	if !records.Ok || records.ShowPrompt || records.Fixes.Len() != 0 || records.CanApply || records.Domains.Len() == 0 {
		return fmt.Errorf("ok %t, prompt %t, %d fixes, apply %t, %d domains", records.Ok, records.ShowPrompt, records.Fixes.Len(), records.CanApply, records.Domains.Len())
	}
	for index := range records.Domains.Len() {
		section := records.Domains.Get(index)
		if section.Prompt != "hidden" || section.Records.Len() == 0 {
			return fmt.Errorf("%s prompts %q over %d records", section.Domain, section.Prompt, section.Records.Len())
		}
		for row := range section.Records.Len() {
			if record := section.Records.Get(row); !slices.Contains([]string{"ok", "by_design", "note"}, record.State) {
				return fmt.Errorf("%s %s reads %s (%s): have %q, want %q", record.Owner, record.Type, record.State, record.Reason, record.Have, record.Want)
			}
		}
	}
	return nil
}

// How many primary actions a section offers: its Fix, or none.
func maildnsFixActions(section *sdk.SidecarMailDomain) int {
	if section.Prompt == "fix" {
		return 1
	}
	return 0
}

// The phone of the network's owner, signed in, admitted by the laptop, with its mail open.
func (self *maildnsFixNetwork) openPhone(ctx context.Context, t testing.TB, face sdk.SidecarPresenceSigner) *userSdkPhone {
	t.Helper()
	components := []string{sdk.SidecarComponentEvs, sdk.SidecarComponentMail}
	if self.fix.run.Variant == "store" {
		// a store on the network's own receiver is reached through its sockets, as the app reaches it
		components = append(components, sdk.SidecarComponentSockets)
		// enrolled as the laptop was, before the network moves to its own store
		if err := worldNameHostedStore(ctx, self.network.NetworkId, true); err != nil {
			t.Fatal(err)
		}
		// api may have read where the network stores for its laptop a moment ago, and would tell the phone the same
		model.Testing_ExpireNetworkStorageHosting(self.network.NetworkId)
	}
	phone := openUserSdkPhoneWithApp(ctx, t, self.fix.space, strings.TrimPrefix(self.root, "Bearer "), func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
		if face != nil {
			phone.presence = face
		}
		return openUserSdkApp(t, phone)
	}, components...)
	opened := false
	defer func() {
		if !opened {
			phone.close(t)
		}
	}()
	userFindAdmitPhone(ctx, t, self.laptop, phone.app)
	if self.fix.run.Variant == "store" {
		if err := worldNameHostedStore(ctx, self.network.NetworkId, false); err != nil {
			t.Fatal(err)
		}
	}
	awaitUserMailShopSdkMail(t, ctx, phone.app.Core())
	opened = true
	return phone
}

// A TXT row's text, its strings joined as a resolver joins them.
func maildnsFixText(values []string) string {
	if len(values) != 1 {
		return strings.Join(values, "\n")
	}
	return strings.ReplaceAll(strings.Trim(values[0], `"`), `" "`, "")
}

// text as one TXT record's presentation form, in strings of at most 255 bytes.
func maildnsFixTxt(text string) string {
	parts := []string{}
	for 255 < len(text) {
		parts, text = append(parts, `"`+text[:255]+`"`), text[255:]
	}
	return strings.Join(append(parts, `"`+text+`"`), " ")
}

// The DKIM record of a key no device of the case holds.
func maildnsFixOtherKey(t testing.TB) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	public, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return "v=DKIM1; k=rsa; p=" + base64.StdEncoding.EncodeToString(public)
}

// One call of a computer's mail records, as its app and `ur mail records` make it, shown to the case's screens as
// device's.
func (self *maildnsFix) desk(ctx context.Context, t testing.TB, device string, client *sidecar.MailClient, action string, preview string) *sidecar.MailRecords {
	t.Helper()
	callCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	records, err := client.MailRecords(callCtx, &sidecar.MailRecordsRequest{Action: action, Preview: preview})
	if err != nil {
		t.Fatalf("%s's mail records, to %s: %v", device, action, err)
	}
	self.showed(t, device, records)
	return records
}

// domain's section of a computer's records.
func maildnsFixDeskDomain(t testing.TB, records *sidecar.MailRecords, domain string) *sidecar.MailDomain {
	t.Helper()
	index := slices.IndexFunc(records.Domains, func(section *sidecar.MailDomain) bool { return section.Domain == domain })
	if index < 0 {
		text, _ := json.Marshal(records)
		t.Fatalf("the computer's mail records do not list %s: %s", domain, text)
	}
	return records.Domains[index]
}

// The record of owner and rrtype in a computer's section, nil for none.
func maildnsFixDeskRecord(section *sidecar.MailDomain, owner string, rrtype string) *sidecar.MailRecord {
	index := slices.IndexFunc(section.Records, func(row *sidecar.MailRecord) bool { return row.Owner == dns.Fqdn(owner) && row.Type == rrtype })
	if index < 0 {
		return nil
	}
	return section.Records[index]
}

// The computer's prompt for each of its domains, "hidden" ones left out: what Burner's home and Burner settings show.
func maildnsFixDeskPrompts(records *sidecar.MailRecords) map[string]string {
	prompts := map[string]string{}
	for _, section := range records.Domains {
		if section.Prompt != "hidden" {
			prompts[section.Domain] = section.Prompt
		}
	}
	return prompts
}

// Has the closing expect the zone watch's alarm, which a device raises at each look at a key that is not its own.
func (self *maildnsFix) expectZoneAlarm(t testing.TB) {
	t.Helper()
	if err := self.closing.Surprises().Expect("the zone watch's alarm at a key that is not the laptop's", sidecartest.CaseSurpriseAlarm,
		"^"+string(sidecar.SidecarEventDnsAlarm)+`\b`, 1, 10000); err != nil {
		t.Fatal(err)
	}
}
