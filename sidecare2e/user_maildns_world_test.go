//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The world of MAILDNS-1 to MAILDNS-6 (user_maildns_test.go): networks whose own mail records are read where a sender
// reads them, at both name servers over IPv4, IPv6, UDP and TCP and at two validating resolvers, and where a person
// reads them, in api's answer, the app and ur mail records.
//
// Time passes as in the managed DMARC cases (user_maildns_managed_world_test.go): what the server keeps of a network's
// records moves back. The resolvers' caches either empty with it, or, where a case is about them, age on a clock of
// its own that moves on by as much.

package sidecare2e

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/smtp"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/dnsservice"
	"github.com/urnetwork/sidecar/mxedgeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
)

// What a case of a network's own mail records sets beside the managed world's own settings.
type maildnsSetSettings struct {
	*maildnsManagedSettings
	// the blocks beside evs, gkm, sockets, mxedge, dns and dnsedge
	Blocks []string
	// A certs worker and Pebble, for a receiver that serves its policy with an issued certificate.
	Certs bool
	// The resolvers' caches age on a clock of the case, which elapse moves on.
	AgeCaches bool
	// The longest a due check may come after the time that makes it due: past any jitter.
	DailyCheck time.Duration
	// past the longest TTL a mail record has, an hour
	Window time.Duration
	Mail   *worldSmokeMailSettings
}

// The values the cases run with.
func defaultMaildnsSetSettings() *maildnsSetSettings {
	settings := &maildnsSetSettings{
		maildnsManagedSettings: defaultMaildnsManagedSettings(),
		DailyCheck:             26 * time.Hour,
		Window:                 time.Hour + time.Minute,
		Mail:                   defaultWorldSmokeMailSettings(),
	}
	settings.Mail.Mail.DeliveryTimeout = time.Minute
	return settings
}

// Those settings for a case whose networks turn mail on: the certificates that their receivers serve the policy with.
func maildnsSetMailSettings() *maildnsSetSettings {
	settings := defaultMaildnsSetSettings()
	settings.Certs = true
	settings.Blocks = []string{WorldBlockTlsedge}
	return settings
}

// One run of a case: its world, the DNS hosts around it, and its networks.
type maildnsSet struct {
	settings *maildnsSetSettings
	run      *userVariantRun
	closing  *caseClose
	world    *World
	space    *sdk.NetworkSpace
	hosts    *WorldDnsHosts
	// nil without the settings' Certs, and without AgeCaches
	stack *dnsCertsStack
	clock *sidecartest.CaseClock
	// every network whose time elapse moves
	networks []*maildnsSetNetwork
}

// Runs one case on the variant the environment names: its world, its story, a fault on a chaos run, then its close.
func runMaildnsSet(t *testing.T, caseId string, settings *maildnsSetSettings, served []string, expect func(closing *caseClose) error,
	story func(ctx context.Context, t testing.TB, set *maildnsSet)) {
	requireUserSdkFixture(t)
	run := newUserVariantRun(t, caseId, served...)
	closeSettings := defaultCaseCloseSettings(caseId)
	if settings.Certs {
		closeSettings = defaultPebbleCaseCloseSettings(caseId)
	}
	closing := newCaseClose(t, caseId, closeSettings)
	closing.leaveOut("the case counts each zone's writes in the step that makes them", sidecartest.CaseCheckOnce)
	closing.leaveOut("mail records draw on no balance", sidecartest.CaseCheckMoney)
	closing.leaveOut("the platform writes its own records, which no device signs", sidecartest.CaseCheckRecord)
	closing.leaveOut("the case holds the app and ur to the states api answers, at each step", sidecartest.CaseCheckScreen)
	if !settings.Certs {
		closing.settings.Privacy.NoCanaryReason = "no mail is on and nobody writes anything of their own: every record of the case is public"
	}
	if expect != nil {
		if err := expect(closing); err != nil {
			t.Fatal(err)
		}
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		set := &maildnsSet{settings: settings, run: run, closing: closing}
		set.world, set.space = newUserSdkWorld(t, closing.join, settings.configureWorld, set.configureWorld)
		defer set.world.Close()
		defer set.space.Close()
		ctx, cancel := set.world.StepContext(t.Context(), settings.CaseTimeout)
		defer cancel()
		defer set.close(t)
		set.open(t)
		story(ctx, t, set)
		run.Complete()
		closing.finish(ctx, t)
	})
}

// The settings' blocks and the variant's store, and dns.yml with the mail edge's address sending under a HELO name of
// the operators' own domain, its PTR in a reverse zone of URnetwork's.
func (self *maildnsSet) configureWorld(settings *WorldSettings) {
	settings.Blocks = append(settings.Blocks, self.settings.Blocks...)
	if self.settings.Certs {
		// startDnsCertsOnWorld starts these two itself
		settings.Blocks = slices.DeleteFunc(settings.Blocks, func(name string) bool { return name == WorldBlockDns || name == WorldBlockDnsedge })
	}
	if self.store() {
		settings.T3.NetworkStore = sidecart3.T3WorldStoreLocal
	}
	hosts := settings.Hosts
	maildnsProductionRoot(hosts)
	adjust, address := settings.AdjustDns, hosts.SmtpAddress
	settings.AdjustDns = func(dnsSettings *dnsservice.DnsSettings) {
		adjust(dnsSettings)
		dnsSettings.SendingAddresses = []dnsservice.DnsSendingAddress{{Address: address, Name: maildnsSetHelo}}
		octets := address.As4()
		dnsSettings.Reverse.Zones = []dnsservice.DnsReverseZoneSettings{{
			Zone:   fmt.Sprintf("%d.%d.%d.in-addr.arpa.", octets[2], octets[1], octets[0]),
			Prefix: netip.PrefixFrom(address, 24).Masked().String(),
		}}
	}
}

// The root of the people's names. It is as long as ur.network, so an answer here is as many bytes as production's.
const maildnsSetRoot = "ur.example"

// Puts the people's names under maildnsSetRoot, for a world whose check reads a burner's selector: under a longer root
// its answer passes the 512 bytes that a burner's label is drawn to fit.
func maildnsProductionRoot(hosts *e2eHostsSettings) {
	hosts.DnsRoot = maildnsSetRoot + "."
	hosts.TlsEdgeRoot, hosts.MxRouteRoot, hosts.MxPlatformRoot, hosts.SmtpRoot = maildnsSetRoot, maildnsSetRoot, maildnsSetRoot, maildnsSetRoot
}

// the name the platform's sending address greets with
const maildnsSetHelo = "o1.out.reports.example."

// Whether the networks keep their content on devices of their own.
func (self *maildnsSet) store() bool {
	return self.run.Variant == userVariantStore
}

// Opens the DNS hosts, the certificates and the checks the settings ask for.
func (self *maildnsSet) open(t testing.TB) {
	t.Helper()
	hostsSettings := DefaultWorldDnsHostsSettings()
	if self.settings.Certs {
		certs := defaultDnsCertsSettings()
		certs.PebbleNonceRejectPercent = 0
		certs.CaseTimeout = self.settings.CaseTimeout
		self.stack = startDnsCertsOnWorld(t, certs, self.world)
		// api installs this at its start: without it every network counts as on probation, which claims no alias
		self.world.T3().OnClose(itBridgeInstallAbuseStanding(self.world.T3().Context()))
		hostsSettings.CheckRoots = self.stack.Pebble.Roots
	}
	if self.settings.AgeCaches {
		self.clock = sidecartest.NewCaseClock(nil, nil)
		hostsSettings.Clock = self.clock
		// the clock empties the caches
		self.settings.CacheLife = 1000 * time.Hour
	}
	var err error
	if self.hosts, err = self.world.StartDnsHosts(hostsSettings); err != nil {
		t.Fatal(err)
	}
}

// Closes the networks, and logs their mail sessions after a failure.
func (self *maildnsSet) close(t testing.TB) {
	if t.Failed() {
		self.logMailSessions(t)
	}
	for _, network := range slices.Backward(self.networks) {
		network.maildnsManaged.close(t)
	}
}

// Logs how each session at a mail host of the case's networks ended, once mxedge has written the last of them.
func (self *maildnsSet) logMailSessions(t testing.TB) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	settings := mxedgeservice.DefaultMxEdgeSettings()
	select {
	case <-ctx.Done():
	case <-time.After(settings.RecordFlushInterval + settings.StoreTimeout):
	}
	for _, network := range self.networks {
		sessions := []string{}
		maildnsManagedTx(ctx, t, "read the mail sessions", func(tx server.PgTx) {
			rows, err := tx.Query(ctx, `SELECT start_time, result FROM mail_connection_record WHERE network_id = $1 ORDER BY start_time`, network.networkId)
			server.WithPgResult(rows, err, func() {
				for rows.Next() {
					var start time.Time
					var result string
					server.Raise(rows.Scan(&start, &result))
					sessions = append(sessions, start.Format("15:04:05.000")+" "+result)
				}
			})
		})
		t.Logf("%s's mail sessions: %s", network.name, strings.Join(sessions, ", "))
	}
}

// The root every network's zone is under, canonical and as a mail domain ends.
func (self *maildnsSet) root() string {
	return self.world.dnssec.root
}

// The root without its last dot.
func (self *maildnsSet) rootDomain() string {
	return strings.TrimSuffix(self.root(), ".")
}

// Lets duration pass for every network of the case, and for the resolvers.
func (self *maildnsSet) elapse(ctx context.Context, t testing.TB, duration time.Duration) {
	t.Helper()
	if duration <= 0 {
		return
	}
	for _, network := range self.networks {
		network.elapse(ctx, t, duration)
	}
	if self.clock != nil {
		if err := self.clock.Advance(ctx, duration); err != nil {
			t.Fatal(err)
		}
	}
}

// One pass of production's job, for which each of networks must be due, and the alarms it raised.
func (self *maildnsSet) check(ctx context.Context, t testing.TB, what string, networks ...*maildnsSetNetwork) []WorldDnsAlarm {
	t.Helper()
	before := len(self.hosts.Alarms())
	now := time.Now()
	if err := self.hosts.RunCheck(ctx, now); err != nil {
		t.Fatalf("%s: the mail records job: %v", what, err)
	}
	for _, network := range networks {
		last := network.lastCheck(ctx, t)
		// every other check of the case is at least a second older
		if last.Before(now.UTC().Add(-time.Second)) {
			t.Fatalf("%s: the job at %s left %s's network out, last checked at %s", what, now.UTC(), network.name, last)
		}
	}
	return self.hosts.Alarms()[before:]
}

// Empties the resolvers' caches, as if everything in them had run out.
func (self *maildnsSet) flush() {
	for _, name := range []string{worldDnsSiteResolver, worldDnsOutsideResolver, worldDnsPublicResolver} {
		self.hosts.Internet().Resolver(name).Flush(".")
	}
}

// The parties that ask for a record: each name server's addresses over UDP and TCP, and the two validating resolvers
// the check reads.
type maildnsSetAsker struct {
	name string
	// a validating resolver, whose answer carries the AD bit
	validates bool
	ask       func(ctx context.Context, name string, rrtype uint16) (*dns.Msg, error)
}

// One client for each address and transport of the network's name servers.
func (self *maildnsSet) askers() []*maildnsSetAsker {
	askers := []*maildnsSetAsker{}
	dial := self.hosts.Internet().Network().Dialer("the case")
	glue := self.world.settings.Hosts.DnsNsGlue
	for _, server := range slices.Sorted(maps.Keys(glue)) {
		for _, address := range glue[server] {
			for _, network := range []string{"udp", "tcp"} {
				askers = append(askers, &maildnsSetAsker{
					name: server + " at " + address + " over " + network,
					ask: func(ctx context.Context, name string, rrtype uint16) (*dns.Msg, error) {
						return maildnsSetExchange(ctx, dial, network, address, maildnsSetQuestion(name, rrtype))
					},
				})
			}
		}
	}
	for _, name := range []string{worldDnsSiteResolver, worldDnsOutsideResolver} {
		askers = append(askers, &maildnsSetAsker{name: "the " + name + " resolver", validates: true, ask: self.hosts.Internet().Resolver(name).Resolve})
	}
	return askers
}

// A question as a validating asker sends it, with room for the signatures.
func maildnsSetQuestion(name string, rrtype uint16) *dns.Msg {
	question := new(dns.Msg)
	question.SetQuestion(dns.Fqdn(name), rrtype)
	question.SetEdns0(4096, true)
	return question
}

// One question to a name server's address, over a connection of its own.
func maildnsSetExchange(ctx context.Context, dial func(ctx context.Context, network string, address string) (net.Conn, error),
	network string, address string, question *dns.Msg) (*dns.Msg, error) {
	conn, err := dial(ctx, network, net.JoinHostPort(address, "53"))
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	client := &dns.Client{Net: network, UDPSize: 4096, Timeout: 5 * time.Second}
	answer, _, err := client.ExchangeWithConnContext(ctx, question, &dns.Conn{Conn: conn, UDPSize: 4096})
	return answer, err
}

// The values answer gives name for rrtype, each as a zone file writes it, sorted.
func maildnsSetValues(answer *dns.Msg, name string, rrtype uint16) []string {
	values := []string{}
	if answer == nil {
		return values
	}
	for _, rr := range answer.Answer {
		if rr.Header().Rrtype == rrtype && dns.CanonicalName(rr.Header().Name) == dns.CanonicalName(name) {
			values = append(values, strings.TrimPrefix(rr.String(), rr.Header().String()))
		}
	}
	slices.Sort(values)
	return values
}

// A record set by "owner TYPE", each with its values as a zone file writes them; no value is a record that is not there.
type maildnsSetRecords map[string][]string

// These records with others added or put in their place.
func (self maildnsSetRecords) with(records maildnsSetRecords) maildnsSetRecords {
	all := maps.Clone(self)
	maps.Copy(all, records)
	return all
}

// The name and the type a key stands for.
func maildnsSetKey(key string) (owner string, rrtype uint16) {
	owner, name, _ := strings.Cut(key, " ")
	return owner, dns.StringToType[name]
}

// text as one TXT record, in strings of at most 255 bytes as an answer writes a long key.
func maildnsSetTxt(text string) []string {
	return []string{maildnsFixTxt(text)}
}

// Waits until the dns edge serves every record of want, then holds every name server's address and both resolvers to
// it: the same values, and from the resolvers validated.
func (self *maildnsSet) wantServed(ctx context.Context, t testing.TB, what string, want maildnsSetRecords) {
	t.Helper()
	if self.clock == nil {
		self.flush()
	}
	for _, key := range slices.Sorted(maps.Keys(want)) {
		owner, rrtype := maildnsSetKey(key)
		values := slices.Sorted(slices.Values(want[key]))
		answer, err := self.world.AwaitDnsAnswer(ctx, owner, rrtype, func(answer *dns.Msg) bool {
			return slices.Equal(maildnsSetValues(answer, owner, rrtype), values)
		}, nil)
		if err != nil {
			t.Errorf("%s: the dns edge never answered %s with %q, last %q: %v", what, key, values, maildnsSetValues(answer, owner, rrtype), err)
		}
	}
	for _, asker := range self.askers() {
		if asker.validates && self.clock != nil {
			// the case's own steps read what these keep
			continue
		}
		for _, key := range slices.Sorted(maps.Keys(want)) {
			owner, rrtype := maildnsSetKey(key)
			answer, err := asker.ask(ctx, owner, rrtype)
			values := slices.Sorted(slices.Values(want[key]))
			if got := maildnsSetValues(answer, owner, rrtype); err != nil || !slices.Equal(got, values) || asker.validates && !answer.AuthenticatedData {
				t.Errorf("%s: %s answers %s with %q, not %q: %v %v", what, asker.name, key, got, values, answer, err)
			}
		}
	}
}

// Holds what the check's reader finds of the TXT record at owner, one of the network's own, to a state for each address
// of the two name servers, in the order of their words, and one for each resolver, the site's first.
func (self *maildnsSetNetwork) wantEvidence(ctx context.Context, t testing.TB, what string, owner string, want string, servers string, resolvers string) {
	t.Helper()
	reader := model.MailDnsReaderFor(self.set.root(), self.set.hosts.DnsSettings())
	evidence := reader.ReadMailRecord(ctx, model.MailDnsQuestion{Domain: self.domain, Owner: owner, Type: "TXT", Want: want, Kind: "label"})
	states := func(answers []model.MailDnsObservation) (states []string) {
		for _, answer := range answers {
			states = append(states, answer.State)
		}
		return states
	}
	served := states(evidence.Authorities)
	slices.Sort(served)
	if strings.Join(served, " ") != servers || strings.Join(states(evidence.Validators[:]), " ") != resolvers {
		t.Errorf("%s: %s reads %+v, not %s at the name servers and %s at the resolvers", what, owner, evidence, servers, resolvers)
	}
}

// One pass of production's job over the network's due check in which the database refuses the repair, which the pass
// tries twice. It answers the alarms.
func (self *maildnsSetNetwork) checkRefused(ctx context.Context, t testing.TB, what string) []WorldDnsAlarm {
	t.Helper()
	root, now := self.set.root(), time.Now()
	job, alarms := model.NewMailDnsJob(model.NewMailDnsReader(root)), []WorldDnsAlarm{}
	job.Interfaces = func(int) []server.ServicesMailInterface {
		settings := self.set.world.settings
		return []server.ServicesMailInterface{{Interface: settings.LbName, Ipv4: settings.LbAddress, Ipv6: settings.LbIpv6Address, Router: true}}
	}
	log := job.Alarm
	job.Alarm = func(reason string, page bool) {
		log(reason, page)
		alarms = append(alarms, WorldDnsAlarm{At: now, Reason: reason, Page: page})
	}
	var pass *model.MailDnsPass
	for refusedCount := 0; refusedCount < 2; {
		next, err := job.Run(ctx, root, pass, now)
		switch {
		case err != nil && (next == nil || !next.Repair):
			t.Fatalf("%s: the job failed before its repairs: %v", what, err)
		case err != nil:
			refusedCount++
		case next == nil:
			t.Fatalf("%s: the job ended with %d refused repairs", what, refusedCount)
		}
		pass = next
	}
	return alarms
}

// How many events of its mail records the network's admin log has for action.
func (self *maildnsSetNetwork) eventCount(ctx context.Context, action string) (count int) {
	for _, event := range model.GetNetworkAdminEvents(ctx, self.networkId, 0, 1000) {
		if event.Action == "mail.records."+action {
			count++
		}
	}
	return count
}

// Holds each of want's records, a name every network shares, to what both validating resolvers answer and to what the
// monitor's reader finds of it where the monitor looks, as kind: "root" for a zone of URnetwork's, "platform" for a name
// in a domain of the operators' own beside it.
func (self *maildnsSet) wantShared(ctx context.Context, t testing.TB, what string, want maildnsSetRecords, kind string) {
	t.Helper()
	reader := model.MailDnsReaderFor(self.root(), self.hosts.DnsSettings())
	for _, key := range slices.Sorted(maps.Keys(want)) {
		owner, rrtype := maildnsSetKey(key)
		values := slices.Sorted(slices.Values(want[key]))
		for _, name := range []string{worldDnsSiteResolver, worldDnsOutsideResolver} {
			answer, err := self.hosts.Internet().Resolver(name).Resolve(ctx, owner, rrtype)
			// a reverse zone is not signed
			if got := maildnsSetValues(answer, owner, rrtype); err != nil || !slices.Equal(got, values) || answer.AuthenticatedData == (rrtype == dns.TypePTR) {
				t.Errorf("%s: the %s resolver answers %s with %q, not %q: %v %v", what, name, key, got, values, answer, err)
			}
		}
		evidence := reader.ReadMailRecord(ctx, model.MailDnsQuestion{
			Domain: self.rootDomain(), Owner: owner, Type: dns.TypeToString[rrtype], Want: strings.Trim(values[0], `"`), Kind: kind,
		})
		if len(evidence.Authorities) == 0 {
			t.Errorf("%s: no name server answered the monitor for %s", what, key)
		}
		for _, answer := range append(slices.Clone(evidence.Authorities), evidence.Validators[:]...) {
			if answer.State != "ok" {
				t.Errorf("%s: the monitor reads %s as %+v", what, key, evidence)
				break
			}
		}
	}
}

// Holds every answer of want's records to what a receiver takes without EDNS: at most 512 bytes, none cut, and no
// authority section to fill it. A denial, which carries its zone's SOA there, is none.
func (self *maildnsSet) wantSmall(ctx context.Context, t testing.TB, want maildnsSetRecords) {
	t.Helper()
	dial := self.hosts.Internet().Network().Dialer("a receiver without EDNS")
	glue := self.world.settings.Hosts.DnsNsGlue
	for _, server := range slices.Sorted(maps.Keys(glue)) {
		for _, key := range slices.Sorted(maps.Keys(want)) {
			if len(want[key]) == 0 {
				continue
			}
			owner, rrtype := maildnsSetKey(key)
			question := new(dns.Msg)
			question.SetQuestion(dns.Fqdn(owner), rrtype)
			answer, err := maildnsSetExchange(ctx, dial, "udp", glue[server][0], question)
			if err == nil {
				// its length as it came, its owner's name written once
				answer.Compress = true
			}
			if err != nil || answer.Truncated || dns.MinMsgSize < answer.Len() || len(answer.Ns) != 0 ||
				!slices.Equal(maildnsSetValues(answer, owner, rrtype), slices.Sorted(slices.Values(want[key]))) {
				t.Errorf("%s answers %s without EDNS as %v: %v", server, key, answer, err)
			}
		}
	}
}

// One network of a case: its laptop, its owner's app on a phone, and ur on the laptop.
type maildnsSetNetwork struct {
	// the network's time, its checks and its people's apps
	*maildnsManaged
	set     *maildnsSet
	name    string
	network *WorldNetwork
	// nil for a person's own network
	team   *WorldTeam
	laptop *sidecart3.T3Device
	mail   *sidecar.MailClient
	phone  *maildnsManagedPerson
	cli    *userGatewayCli
	// the network paid, so its zone publishes a policy once its mail is on
	verified bool
	// what it is on without a compute plan
	tier model.NetworkTier
	// <label>.<root>, as a mail domain, and the label's DNS name
	domain string
	apex   string
	// where receivers send this network's reports, <token>@<report host>
	reports string
	// the sign-in of a device that nothing runs, where the network has no laptop
	device string
}

// What a new network of the case is: whether it receives mail, what it paid and what its document grants.
type maildnsSetNetworkArgs struct {
	// the laptop receives mail
	Receive bool
	// the laptop's settings before it enrolls
	Device func(settings *sidecar.SidecarSettings)
	// the network paid once, and is on Pro by it
	Verified bool
	Pro      bool
	// the network never paid, and its owner proved no address
	Unverified bool
	// the grants of its document beside the smoke world's
	Grants []string
}

// Makes a new network one that has nothing verified: its owner's address is not proven yet, and credits pay for the plan
// that the hosted variant's world gives it.
func (self *maildnsSet) unverify(ctx context.Context, t testing.TB, network *WorldNetwork) {
	t.Helper()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_balance SET net_revenue_nano_cents = 0, subsidy_net_revenue_nano_cents = 0 WHERE network_id = $1`, network.NetworkId))
	})
	unverifyUserTierPlanAccount(ctx, t, network)
}

// Opens name's network, on Pro in the hosted world and on Community in the other: a laptop whose mail runs and is off,
// and the owner's app on a phone. A domain that is not yet drawn is drawn by the laptop.
func (self *maildnsSet) addNetwork(ctx context.Context, t testing.TB, name string, args *maildnsSetNetworkArgs) *maildnsSetNetwork {
	t.Helper()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	world, mail := self.world, self.settings.Mail
	add := world.AddNetwork
	if self.store() {
		add = world.AddNetworkBeforeMove
	}
	network, err := add(ctx, name, 1, func(_ string, device *sidecar.SidecarSettings) {
		self.configureDevice(device)
		if args.Device != nil {
			args.Device(device)
		}
	})
	check(err)
	opened := self.newNetwork(name, network, args.Verified || args.Pro)
	if args.Pro {
		opened.tier = model.NetworkTierPro
	}
	check(worldAgeNetwork(ctx, network.NetworkId, mail.SenderNetworkAge))
	if args.Unverified {
		self.unverify(ctx, t, network)
	}
	if args.Verified || args.Pro {
		check(world.VerifyNetwork(ctx, network, args.Pro, nil))
	}
	root, signIn, err := model.MintNetworkSignIn(ctx, network.OwnerUserId, network.NetworkId, "password", false)
	check(err)
	if signIn == nil || root == "" {
		t.Fatalf("%s did not sign in", name)
	}
	opened.root = "Bearer " + root
	_, err = world.SaveAclPolicy(ctx, network, opened.laptop, worldAclPolicy(append(slices.Clone(mail.AclGrants), args.Grants...)...))
	check(err)
	opened.startLaptop(ctx, t, args.Receive)
	return opened
}

// The settings every laptop of the case enrolls with.
func (self *maildnsSet) configureDevice(device *sidecar.SidecarSettings) {
	if self.settings.Certs {
		device.Tls.CertsResource = self.world.T3().Api().ServiceOrigin("certs")
	}
}

// A network of the set, with no domain of its own yet.
func (self *maildnsSet) newNetwork(name string, network *WorldNetwork, verified bool) *maildnsSetNetwork {
	return &maildnsSetNetwork{
		maildnsManaged: &maildnsManaged{
			settings: self.settings.maildnsManagedSettings, world: self.world, hosts: self.hosts, networkId: network.NetworkId,
			domainOwners: map[string]string{}, today: maildnsManagedUtcDay(), keepsPolicyId: true,
		},
		set: self, name: name, network: network, laptop: network.Owner(), verified: verified, tier: model.NetworkTierFree,
	}
}

// Opens name's Team, which paid: its Owner's laptop takes the Team's mail. A Team's content is in the hosted store in
// both worlds.
func (self *maildnsSet) addTeam(ctx context.Context, t testing.TB, name string) *maildnsSetNetwork {
	t.Helper()
	settings := DefaultWorldTeamSettings()
	settings.Name, settings.OwnerDeviceCount, settings.Tags = name, 1, nil
	settings.OwnerDeviceSettings = func(_ string, device *sidecar.SidecarSettings) { self.configureDevice(device) }
	settings.Grants = self.settings.Mail.AclGrants
	// the case saves its document more often than a person does
	settings.SidecarLimits["config_bases_per_min"] = 6000
	team, err := self.world.AddTeamNetwork(ctx, settings)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	opened := self.newNetwork(name, team.WorldNetwork, true)
	opened.team, opened.root = team, team.Owner.Root
	if err := worldAgeNetwork(ctx, team.NetworkId, self.settings.Mail.SenderNetworkAge); err != nil {
		t.Fatal(err)
	}
	if err := self.world.VerifyNetwork(ctx, team.WorldNetwork, false, nil); err != nil {
		t.Fatal(err)
	}
	opened.startLaptop(ctx, t, true)
	return opened
}

// Starts the mail of the network's laptop, which draws the network's domain where it has none.
func (self *maildnsSetNetwork) startLaptop(ctx context.Context, t testing.TB, receive bool) {
	t.Helper()
	world, mail, name := self.set.world, self.set.settings.Mail.Mail, self.name+"'s laptop"
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	_, err := world.InstallDeviceGate(ctx, self.laptop, sidecar.SidecarActionAliasCreate, sidecar.SidecarActionMail)
	check(err)
	// before StartMail, which keeps the settings the first call gave: a sender's lookups ask the world's DNS too
	mailSettings, err := world.deviceMailSettings(name, receive, mail)
	check(err)
	// the receiver finds a new key of the device's at its next look, ten minutes apart in production
	mailSettings.Receive.Receiver.KeyCheckInterval = mail.ReceiverRetryInterval
	anchors, err := world.dnssec.Anchors()
	check(err)
	party := world.dnssec.As(name)
	mailSettings.Send.ResolverFactory = func() (*sidecar.MailSenderResolver, error) {
		return &sidecar.MailSenderResolver{Doh: party, Anchors: anchors, DialAuthority: party.DialAuthority}, nil
	}
	// its receiver looks for its own record at the world's name servers, as often as somebody reads the mail records
	receiverDoh := mailSettings.Receive.ResolverFactory
	mailSettings.Receive.ResolverFactory = func() (*sidecar.MailReceiverResolver, error) {
		receiver, err := receiverDoh()
		if err == nil {
			receiver.DialAuthority = party.DialAuthority
		}
		return receiver, err
	}
	_, err = self.laptop.Sidecar().MailWith(mailSettings)
	check(err)
	self.mail, err = world.StartMail(ctx, self.laptop, receive, mail)
	check(err)
	check(world.AwaitSockets(ctx, self.laptop, nil))
	self.readDomain(ctx, t)
	self.set.networks = append(self.set.networks, self)
}

// A network whose owner has signed up, with no domain yet, and the token of a device of theirs that nothing runs: it
// asks api what a laptop asks.
func (self *maildnsSet) addAccount(ctx context.Context, t testing.TB, name string) (account *maildnsSetNetwork, device string) {
	t.Helper()
	network, err := self.world.T3().AddNetwork(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	account = &maildnsSetNetwork{
		maildnsManaged: &maildnsManaged{
			settings: self.settings.maildnsManagedSettings, world: self.world, hosts: self.hosts, networkId: network.NetworkId,
			domainOwners: map[string]string{}, today: maildnsManagedUtcDay(), keepsPolicyId: true,
		},
		set: self, name: name,
	}
	owner := session.NewByJwt(network.NetworkId, network.OwnerUserId, name, false, false)
	account.root = "Bearer " + owner.Testing_Sign()
	deviceId, clientId := server.NewId(), server.NewId()
	model.Testing_CreateDevice(ctx, network.NetworkId, deviceId, clientId, name+"'s laptop", "")
	self.networks = append(self.networks, account)
	account.device = "Bearer " + owner.Client(deviceId, clientId).Testing_Sign()
	return account, account.device
}

// The device of credential reads the network's label, which api draws at the first read. status is api's.
func (self *maildnsSetNetwork) readLabel(ctx context.Context, t testing.TB, credential string) (status int) {
	t.Helper()
	status, answer, err := self.world.T3().Api().Call(ctx, http.MethodGet, "/sidecar/label", credential, nil)
	if err != nil {
		t.Fatal(err)
	}
	if status != http.StatusOK {
		return status
	}
	label := &sidecar.SidecarLabel{}
	if err := json.Unmarshal(answer, label); err != nil || label.Label == "" {
		t.Fatalf("api answers %s's label as %s: %v", self.name, answer, err)
	}
	self.setLabel(ctx, t, label.Label)
	return status
}

// The network's domain and its report address, as its laptop and its zone have them.
func (self *maildnsSetNetwork) readDomain(ctx context.Context, t testing.TB) {
	t.Helper()
	zone, err := worldDeviceZone(ctx, self.laptop)
	if err != nil {
		t.Fatal(err)
	}
	self.setLabel(ctx, t, zone.Label)
}

// Names the network's domain under the root, and its address for reports.
func (self *maildnsSetNetwork) setLabel(ctx context.Context, t testing.TB, label string) {
	t.Helper()
	self.apex = label + "." + self.set.root()
	self.domain = strings.TrimSuffix(self.apex, ".")
	token, err := worldNetworkReportToken(ctx, self.networkId, self.set.root())
	if err != nil {
		t.Fatal(err)
	}
	self.reports = token + "@" + maildnsManagedReportHost
}

// The owner's phone, on the network from now on, and ur on the laptop. The phone's app binds its mail once the
// laptop's mail is there.
func (self *maildnsSetNetwork) openApps(ctx context.Context, t testing.TB) {
	t.Helper()
	// a person's phone joins the hosted store that the network's content is still in
	joins := self.set.store() && self.team == nil
	if joins {
		if err := worldNameHostedStoreOver(ctx, self.networkId, true, self.tier); err != nil {
			t.Fatal(err)
		}
		// api may have read where the network stores for its laptop a moment ago, and would tell the phone the same
		model.Testing_ExpireNetworkStorageHosting(self.networkId)
	}
	self.phone = self.openPerson(ctx, t, self.name, self.root, self.laptop)
	// closed with the managed world's people
	self.ana = self.phone
	if joins {
		if err := worldNameHostedStoreOver(ctx, self.networkId, false, self.tier); err != nil {
			t.Fatal(err)
		}
	}
	binary := cmp.Or(os.Getenv(nativePublicTlsBinaryEnv), os.Getenv("UR_START3_CLI"))
	if binary == "" {
		t.Fatal("the fixture gives no ur")
	}
	self.cli = newUserPay2CliOf(t, ctx, binary, self.laptop.Sidecar(), nil)
	// ur daemon's own method, whose package cannot be linked here
	err := self.cli.daemon.RegisterMethod(&sidecar.DaemonMethod{Name: "mail.records", Handler: func(ctx context.Context, call *sidecar.DaemonCall) (any, error) {
		request := &sidecar.MailRecordsRequest{}
		if len(call.Params) != 0 {
			if err := json.Unmarshal(call.Params, request); err != nil {
				return nil, err
			}
		}
		if request.Action == "" {
			request.Action = "read"
		}
		return self.mail.MailRecords(ctx, request)
	}})
	if err != nil {
		t.Fatal(err)
	}
}

// The time of the network's newest check, the epoch before any.
func (self *maildnsSetNetwork) lastCheck(ctx context.Context, t testing.TB) time.Time {
	t.Helper()
	var last time.Time
	maildnsManagedTx(ctx, t, "read the check's time", func(tx server.PgTx) {
		server.Raise(tx.QueryRow(ctx, `SELECT coalesce(max(last_check_time), 'epoch') FROM mail_dns_check WHERE network_id = $1`, self.networkId).Scan(&last))
	})
	return last
}

// What api answers a device of the network about its mail records.
func (self *maildnsSetNetwork) answer(ctx context.Context, t testing.TB) *model.MailRecords {
	t.Helper()
	device := self.device
	if self.laptop != nil {
		device = self.laptop.Bearer()
	}
	return userTeamDomainCall[model.MailRecords](t, ctx, self.world, http.MethodGet, "/mail/records", device, nil)
}

// One domain's screen: its prompt, and each record's state by "owner TYPE", with why where it has a reason.
type maildnsSetScreen struct {
	prompt string
	states map[string]string
	have   map[string]string
}

// The screen as text, for a failure's words.
func (self *maildnsSetScreen) String() string {
	lines := []string{"prompt " + self.prompt}
	for _, key := range slices.Sorted(maps.Keys(self.states)) {
		lines = append(lines, "  "+key+"  "+self.states[key]+"  "+self.have[key])
	}
	return strings.Join(lines, "\n")
}

// domain as api answers it, and holds the owner's app and ur on the laptop to the same prompt and the same states,
// where the network has them.
func (self *maildnsSetNetwork) screen(ctx context.Context, t testing.TB, what string, domain string) *maildnsSetScreen {
	t.Helper()
	answer := self.answer(ctx, t)
	index := slices.IndexFunc(answer.Domains, func(shown *model.MailDomain) bool { return shown.Domain == domain })
	if index < 0 {
		t.Fatalf("%s: api lists no %s for %s", what, domain, self.name)
	}
	screen := &maildnsSetScreen{prompt: answer.Domains[index].Prompt, states: map[string]string{}, have: map[string]string{}}
	plain, wanted := map[string]string{}, map[string][]string{}
	for _, record := range answer.Domains[index].Records {
		key := record.Owner + " " + record.Type
		plain[key] = userMailRecordStateSaid(record.State)
		if values := strings.FieldsFunc(record.Want, func(r rune) bool { return r == '\n' }); len(values) != 0 {
			wanted[key] = append(wanted[key], values...)
		}
		screen.states[key], screen.have[key] = strings.TrimSpace(record.State+" "+record.Reason), record.Have
	}
	if self.phone != nil {
		card, states := self.phone.wantCard(ctx, t, domain), map[string]string{}
		for i := range card.Records.Len() {
			record := card.Records.Get(i)
			states[record.Owner+" "+record.Type] = strings.TrimSpace(record.State + " " + record.Reason)
		}
		if card.Prompt != screen.prompt || !maps.Equal(states, screen.states) {
			t.Errorf("%s: %s's app shows %s as %q %v, and api answers\n%s", what, self.name, domain, card.Prompt, states, screen)
		}
	}
	if self.cli != nil {
		prompt, states, values := self.cliRecords(ctx, t, domain)
		if prompt != userMailPromptSaid(screen.prompt, answer.Domains[index].Device) || !maps.Equal(states, plain) {
			t.Errorf("%s: ur mail records shows %s as %q %v, and api answers\n%s", what, domain, prompt, states, screen)
		}
		if !maps.EqualFunc(values, wanted, slices.Equal) {
			t.Errorf("%s: ur mail records has %s's owner set %q, and api wants %q", what, domain, values, wanted)
		}
	}
	return screen
}

// What ur mail records calls a record's state.
func userMailRecordStateSaid(state string) string {
	said := map[string]string{"wrong": "unexpected value", "propagating": "waiting for DNS", "unreachable": "DNS was unreachable",
		"bogus": "DNSSEC validation failed", "by_design": "no action needed", "note": "no action needed"}[state]
	if said == "" {
		return state
	}
	return said
}

// What ur mail records says of a domain that asks prompt of its person, where device can fix it.
func userMailPromptSaid(prompt string, device string) string {
	switch {
	case prompt == "another_device" && device != "":
		return "open URnetwork on " + device + " to restore its key"
	case prompt == "checking":
		return "checking"
	}
	return map[string]string{"hidden": "nothing to fix", "fix": "needs a fix", "another_device": "another of your devices can fix this",
		"ask_admin": "an Owner or Admin can fix this", "ours": "we're fixing this, nothing for you to do"}[prompt]
}

// domain as ur mail records prints it on the laptop: its prompt, and by "owner TYPE" each record's state and the values
// to set, a line each.
func (self *maildnsSetNetwork) cliRecords(ctx context.Context, t testing.TB, domain string) (prompt string, states map[string]string, values map[string][]string) {
	t.Helper()
	output, err := self.cli.command(ctx, self.cli.executable, "mail", "records").CombinedOutput()
	if err != nil {
		t.Fatalf("ur mail records: %v\n%s", err, output)
	}
	states, values = map[string]string{}, map[string][]string{}
	listed := false
	for line := range strings.Lines(string(output)) {
		if !strings.HasPrefix(line, "  ") {
			name, asks, _ := strings.Cut(strings.TrimRight(line, "\n"), "  ")
			if listed = name == domain; listed {
				prompt = asks
			}
			continue
		}
		if name, state, value, ok := userMailRecordLine(line); listed && ok {
			states[name] = state
			if value != "" {
				values[name] = append(values[name], value)
			}
		}
	}
	return prompt, states, values
}

// A line of `ur mail records` for one value that a record needs: "owner TYPE", the record's state, and the value, "" for
// a record that needs none. Not ok for what is there instead, which stands further in.
func userMailRecordLine(line string) (name string, state string, value string, ok bool) {
	line, indented := strings.CutPrefix(strings.TrimRight(line, "\n"), "  ")
	if !indented || strings.HasPrefix(line, " ") {
		return "", "", "", false
	}
	name, rest, ok := strings.Cut(line, "  ")
	state, value, _ = strings.Cut(rest, "  ")
	return name, state, value, ok && len(strings.Fields(name)) == 2
}

// Holds domain's screen to prompt and to exactly the records of want, each by "owner TYPE" with its state and reason.
func (self *maildnsSetNetwork) wantScreen(ctx context.Context, t testing.TB, what string, domain string, prompt string, want map[string]string) {
	t.Helper()
	screen := self.screen(ctx, t, what, domain)
	if screen.prompt != prompt || !maps.Equal(screen.states, want) {
		wanted := []string{}
		for _, key := range slices.Sorted(maps.Keys(want)) {
			wanted = append(wanted, "  "+key+"  "+want[key])
		}
		t.Errorf("%s: %s reads\n%s\nand should read prompt %s\n%s", what, domain, screen, prompt, strings.Join(wanted, "\n"))
	}
}

// Turns mail off for the whole network on the person's phone, on the page of their mail records.
func (self *maildnsSetNetwork) turnOffMail(ctx context.Context, t testing.TB) {
	t.Helper()
	page := self.phone.phone.app.OpenMailRecordsViewController(self.phone.space.GetApi())
	defer page.Close()
	page.Start()
	await := func(what string, shows func(snapshot *sdk.SidecarMailRecordsSnapshot) bool) {
		t.Helper()
		userRecoveryWait(ctx, t, what+" on the phone of "+self.name, func() (bool, error) {
			snapshot := page.GetSnapshot()
			if shows(snapshot) {
				return true, nil
			}
			words, err := json.Marshal(snapshot)
			return false, errors.Join(err, fmt.Errorf("the page shows %s", words))
		})
	}
	await("the button that turns mail off", func(snapshot *sdk.SidecarMailRecordsSnapshot) bool { return snapshot.CanTurnOff })
	page.TurnOffMail()
	await("mail off", func(snapshot *sdk.SidecarMailRecordsSnapshot) bool {
		return snapshot.Act == sdk.SidecarMailRecordsActTurnOff && snapshot.Task != nil && snapshot.Task.State == sdk.SidecarMailTaskDone &&
			snapshot.MailState == sdk.SidecarNetworkMailOff && snapshot.TurnedOff
	})
}

// Every record of records that is there read ok, and nothing to say.
func maildnsSetOk(records ...maildnsSetRecords) map[string]string {
	states := map[string]string{}
	for _, some := range records {
		for key, values := range some {
			if len(values) != 0 {
				states[key] = "ok"
			}
		}
	}
	return states
}

// The domains api lists for the network, in its order.
func (self *maildnsSetNetwork) domains(ctx context.Context, t testing.TB) []string {
	t.Helper()
	domains := []string{}
	for _, shown := range self.answer(ctx, t).Domains {
		domains = append(domains, shown.Kind+" "+shown.Domain)
	}
	return domains
}

// The strict policy of a zone with reports to reports: a label's and an alias's carry psd=n, a scope's no psd tag.
func maildnsSetPolicy(reports string, scope bool) string {
	psd := "psd=n; "
	if scope {
		psd = ""
	}
	return "v=DMARC1; p=reject; sp=reject; np=reject; " + psd + "adkim=s; aspf=s; rua=mailto:" + reports
}

// The records of a zone with mail off (DESIGN section 12.7): mail for no address, and none from any.
func maildnsSetOff(apex string, reports string) maildnsSetRecords {
	return maildnsSetRecords{
		apex + " MX": {"0 ."}, "*." + apex + " MX": {"0 ."},
		apex + " TXT": maildnsSetTxt("v=spf1 -all"), "*." + apex + " TXT": maildnsSetTxt("v=spf1 -all"),
		"_dmarc." + apex + " TXT": maildnsSetTxt(maildnsSetPolicy(reports, false)),
	}
}

// The records mail on adds or changes, without the receivers' TLSA and the policy's id: MX to the zone's own mx, mx and
// the envelope name b with their SPF, and where senders report their TLS.
func (self *maildnsSet) on(apex string, reports string, scope bool) maildnsSetRecords {
	mx := []string{"10 mx." + apex}
	records := maildnsSetRecords{
		apex + " MX": mx, "*." + apex + " MX": mx, "b." + apex + " MX": mx,
		apex + " TXT": maildnsSetTxt("v=spf1 -all"), "*." + apex + " TXT": maildnsSetTxt("v=spf1 -all"),
		"mx." + apex + " TXT": maildnsSetTxt("v=spf1 -all"),
		"mx." + apex + " A":   {self.world.settings.LbAddress.String()}, "mx." + apex + " AAAA": {self.world.settings.LbIpv6Address.String()},
		"b." + apex + " TXT":          maildnsSetTxt("v=spf1 include:_spf." + self.rootDomain() + " ~all"),
		"_dmarc." + apex + " TXT":     maildnsSetTxt(maildnsSetPolicy(reports, scope)),
		"_smtp._tls." + apex + " TXT": maildnsSetTxt("v=TLSRPTv1; rua=mailto:" + reports),
	}
	return records
}

// What answers with mail off at the names that mail on alone writes: the wildcard's SPF where a TXT is asked, and
// nothing for a key, unless mail was on before (maildnsSetKept). Their addresses are the edge's, as every name's of the zone.
func maildnsSetGone(apex string) maildnsSetRecords {
	none := maildnsSetTxt("v=spf1 -all")
	return maildnsSetRecords{
		"_smtp._tls." + apex + " TXT": none, "_mta-sts." + apex + " TXT": none, "selector._domainkey." + apex + " TXT": none,
		"_25._tcp.mx." + apex + " TLSA": {}, "b." + apex + " MX": {"0 ."}, "b." + apex + " TXT": none,
	}
}

// What on's records keep once mail is off again (DESIGN sections 12.7, 15.6; owner decision 1166): the keys that the
// network's devices published, their TLSA and their DKIM selectors, for mail on its way and for mail turned on again.
func maildnsSetKept(on maildnsSetRecords) maildnsSetRecords {
	kept := maildnsSetRecords{}
	for key, values := range on {
		if strings.HasSuffix(key, " TLSA") || strings.Contains(key, "._domainkey.") {
			kept[key] = values
		}
	}
	return kept
}

// Changes the network's own row at owner outside the product's writers, as a wrong hand at the database would: the
// record keeps its kind, and the edges serve what it says. It answers the values the row had.
func (self *maildnsSetNetwork) spoil(ctx context.Context, t testing.TB, owner string, rrtype uint16, ttl uint32, values ...string) []string {
	t.Helper()
	var had []string
	var kind dnsservice.DnsRecordKind
	maildnsManagedTx(ctx, t, "read a row", func(tx server.PgTx) {
		server.Raise(tx.QueryRow(ctx, `SELECT rdata, kind FROM network_dns_record WHERE root = $1 AND network_id = $2 AND owner = $3 AND rrtype = $4`,
			self.set.root(), self.networkId, owner, rrtype).Scan(&had, &kind))
	})
	args := &model.DnsWriteArgs{Root: self.set.root(), NetworkId: self.networkId}
	if len(values) == 0 {
		args.Deletes = []dnsservice.DnsRecordKey{{Owner: owner, Type: rrtype}}
	} else {
		args.Upserts = []dnsservice.DnsRecordSet{{Owner: owner, Type: rrtype, Ttl: ttl, Kind: kind, Rdata: values}}
	}
	if _, err := model.DnsWrite(ctx, args); err != nil {
		t.Fatalf("change %s %s: %v", owner, dns.TypeToString[rrtype], err)
	}
	return had
}

// The journal's rows after serial that touch a name at or under one of apexes, oldest first.
func (self *maildnsSet) journal(ctx context.Context, t testing.TB, after uint64, apexes ...string) []*dnsservice.DnsJournalRow {
	t.Helper()
	rows := []*dnsservice.DnsJournalRow{}
	for {
		read, err := model.GetDnsJournal(ctx, self.root(), after, 500)
		if err != nil {
			t.Fatal(err)
		}
		if len(read.Rows) == 0 {
			return rows
		}
		for index := range read.Rows {
			row := &read.Rows[index]
			after = row.Serial
			under := func(owner string) bool {
				return slices.ContainsFunc(apexes, func(apex string) bool { return dns.IsSubDomain(apex, owner) })
			}
			if slices.ContainsFunc(row.Upserts, func(set dnsservice.DnsRecordSet) bool { return under(set.Owner) }) ||
				slices.ContainsFunc(row.Deletes, func(key dnsservice.DnsRecordKey) bool { return under(key.Owner) }) {
				rows = append(rows, row)
			}
		}
	}
}

// The root's serial as the database has it.
func (self *maildnsSet) serial(ctx context.Context, t testing.TB) uint64 {
	t.Helper()
	state, err := model.GetDnsRootState(ctx, self.root())
	if err != nil {
		t.Fatal(err)
	}
	return state.Serial
}

// In a chaos run the dns edge starts again on its feed, and serves what it served before.
func (self *maildnsSet) outage(ctx context.Context, t testing.TB, want maildnsSetRecords) {
	t.Helper()
	if !self.run.Chaos {
		return
	}
	if err := self.world.Restart(WorldBlockDnsedge); err != nil {
		self.world.FailProgress(t, "the dns edge starts again", err, nil)
	}
	self.wantServed(ctx, t, "after the dns edge's restart", want)
	self.run.AddFaults(1)
}

// The network claims its own name as an alias, and its laptop orders the certificate that names it, as ur daemon does at
// its next pass. It answers the alias's mail domain once the alias answers in DNS, which that certificate lets it, and
// the taskworker's mail route job has passed.
func (self *maildnsSetNetwork) claimAlias(ctx context.Context, t testing.TB, publisher *dnsCertsPublisher) (domain string) {
	t.Helper()
	settings := self.set.settings.Mail.Mail
	ctx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	pause := func(what string, last any) {
		t.Helper()
		select {
		case <-ctx.Done():
			t.Fatalf("%s: %v (%s)", what, last, self.set.stack.DescribeCerts())
		case <-time.After(settings.RetryInterval):
		}
	}
	var name string
	maildnsManagedTx(ctx, t, "read the network's name", func(tx server.PgTx) {
		server.Raise(tx.QueryRow(ctx, `SELECT network_name FROM network WHERE network_id = $1`, self.networkId).Scan(&name))
	})
	claimed := &sidecar.DnsAliasAnswer{}
	for {
		status, answer, err := self.set.world.T3().Api().Call(ctx, http.MethodPost, sidecar.NetworkDnsAliasClaimPath, self.root,
			&sidecar.DnsAliasClaimRequest{Name: name})
		if err == nil && status == http.StatusOK {
			if err := json.Unmarshal(answer, claimed); err != nil {
				t.Fatal(err)
			}
			break
		}
		if err == nil && status != http.StatusServiceUnavailable {
			t.Fatalf("api refuses %s's claim of %s with %d %s", self.name, name, status, answer)
		}
		pause("api never loaded the network that claims "+name, fmt.Sprintf("%d %s %v", status, answer, err))
	}
	domain = name + "." + self.set.rootDomain()
	if claimed.Name != domain || claimed.State != sidecar.DnsAliasStateLive || claimed.Certified || claimed.Disclosure == "" {
		t.Errorf("%s's claim of %s is answered %+v", self.name, domain, claimed)
	}
	for {
		err := publisher.Component.CertManager().Sync(ctx)
		if _, kickErr := dnsCertsKick(ctx, "tls_cert_orders"); err == nil {
			err = kickErr
		}
		answer, queryErr := self.set.world.DnsQuery(ctx, domain, dns.TypeMX, nil)
		if queryErr == nil && len(maildnsSetValues(answer, domain, dns.TypeMX)) != 0 {
			projectUserTeam9MailRoutes(ctx, t, nil)
			return domain
		}
		pause("the alias "+domain+" never answered", fmt.Sprintf("%v, %v", err, queryErr))
	}
}

// Ana's laptop declares scope as member's own in the Team, and saves the Team's document, which lets each member's
// devices take their scope's mail. The records of the scope come with the base that holds both.
func (self *maildnsSetNetwork) declareScope(ctx context.Context, t testing.TB, scope string, member *WorldTeamMember) {
	t.Helper()
	filed, err := self.laptop.Sidecar().SaveTeamScope(ctx, &sidecar.TeamScopeBinding{Label: scope, MemberId: member.MemberId}, sidecar.SidecarActConfirmed)
	if err != nil || filed.Label != scope || filed.MemberId != member.MemberId {
		t.Fatalf("%s gives %s a scope: %+v, %v", self.name, member.Name, filed, err)
	}
	grant := `{"src": ["autogroup:member"], "dst": ["sock:smtp/25/` + sidecar.MailScopeHost(scope) + `"], "allow": ["listen"]}`
	grants := append(slices.Clone(self.set.settings.Mail.AclGrants), grant)
	if _, err := self.team.SaveAclPolicy(ctx, self.laptop, self.team.AclPolicy(grants...)); err != nil {
		t.Fatal(err)
	}
}

// Runs the receiver of scope's mail on its member's device until it serves with its key in DNS, and answers the TLSA of
// that key. It is the network's own receiver and session under the scope's host. The mail component runs none for a
// scope yet (sidecar/mail_scope.go), and the scope has no addresses here, so a sender's RCPT finds nobody.
func (self *maildnsSetNetwork) receiveScope(ctx context.Context, t testing.TB, scope string, device *sidecart3.T3Device) maildnsSetRecords {
	t.Helper()
	set, settings := self.set, self.set.settings.Mail.Mail
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("the receiver of the scope %s: %v", scope, err)
		}
	}
	_, err := set.world.InstallDeviceGate(ctx, device, sidecar.SidecarActionAliasCreate)
	check(err)
	_, err = set.world.StartMail(ctx, device, false, settings)
	check(err)
	check(set.world.AwaitSockets(ctx, device, nil))
	running := device.Sidecar()
	api, err := controlPlaneDeviceApi(ctx, device)
	check(err)
	sidecarId := running.Identity().SidecarId
	depositor, err := sidecar.NewMailDepositor(&sidecar.MailDepositorArgs{Repo: running.EvsClient().Repo, ReceiverSidecarId: sidecarId})
	check(err)
	checks := sidecar.DefaultMailAuthSettings()
	sessions, err := sidecar.NewMailSessionServer(&sidecar.MailSessionArgs{
		ReceiverSidecarId: sidecarId,
		Resolve: func(context.Context, string) (*sidecar.MailSessionRecipient, error) {
			return &sidecar.MailSessionRecipient{}, nil
		},
		Status: api.MailStatus, Limits: api.Limits, Depositor: depositor, SpoolStore: sidecartest.NewFakeStore().Root(),
		Checker:  sidecar.NewMailAuthChecker(sidecar.NewMailDnsStub(set.world.dnssec, nil, checks), nil, checks),
		Slots:    sidecar.NewMailAuthSlots(checks),
		Settings: sidecar.DefaultMailSessionSettings(),
	})
	check(err)
	receiverSettings := sidecar.DefaultMailReceiverSettings()
	receiverSettings.TlsaTtl, receiverSettings.TlsaLiveTtlCount = settings.TlsaTtl, settings.TlsaLiveTtlCount
	receiverSettings.ListenRetryInterval, receiverSettings.PublishRetryInterval = settings.ReceiverRetryInterval, settings.ReceiverRetryInterval
	label := strings.TrimSuffix(self.domain, "."+set.rootDomain())
	receiver, err := sidecar.NewMailReceiver(&sidecar.MailReceiverArgs{
		Host: sidecar.MailScopeHost(scope), Keys: running.MailReceiverKeys(), Settings: receiverSettings,
		Listen: func(ctx context.Context, address string, settings *sidecar.SocketListenSettings) (sidecar.MailReceiverListener, error) {
			return set.world.Listen(ctx, device, address, settings, nil)
		},
		Names: func(context.Context) ([]string, error) {
			return sidecar.TlsIdentifierSet(set.rootDomain(), label, scope, nil)
		},
		Publisher: &maildnsSetKeyPublisher{set: set, sidecar: running},
		Serve:     sessions.Serve,
	})
	check(err)
	check(receiver.Start(ctx))
	waitCtx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	for {
		status := receiver.Status()
		if status.Serving {
			projectUserTeam9MailRoutes(ctx, t, nil)
			return maildnsSetTlsa(sidecar.MailScopeHost(scope)+"."+self.apex, status.SpkiSha256)
		}
		select {
		case <-waitCtx.Done():
			t.Fatalf("the receiver of the scope %s never served: %+v", scope, status)
		case <-time.After(settings.RetryInterval):
		}
	}
}

// The key record of a scope's receiver, which only a device's own mail component publishes: signed by the device's
// identity key and sent on its service token.
type maildnsSetKeyPublisher struct {
	set     *maildnsSet
	sidecar *sidecar.Sidecar
}

// See sidecar.MailReceiverKeyPublisher.
func (self *maildnsSetKeyPublisher) PublishKeyRecord(ctx context.Context, host string, key *sidecar.TlsDeviceKey, names []string, retired [][sha256.Size]byte) error {
	identity := self.sidecar.Identity()
	namesHash, err := sidecar.TlsIdentifierSetHash(names)
	if err != nil {
		return err
	}
	spki := key.SpkiSha256()
	attestation, err := sidecar.SignTlsKeyAttestation(&protocol.TlsKeyAttestation{
		NetworkId: identity.NetworkId.Bytes(), SidecarId: identity.SidecarId.Bytes(),
		SpkiSha256: spki[:], IdentifierSetSha256: namesHash[:], IssueTimeMillis: uint64(time.Now().UnixMilli()),
	}, self.sidecar.Sign)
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
	origin := self.set.world.T3().Api().ServiceOrigin("dns")
	token, err := self.sidecar.ServiceToken(ctx, origin, nil)
	if err != nil {
		return err
	}
	code, answer := worldCall(ctx, self.set.world, http.MethodPost, origin+sidecar.DnsKeyRecordPath, token, string(body))
	if code != http.StatusOK {
		return fmt.Errorf("the key record of %s is answered %d: %s", host, code, answer)
	}
	return nil
}

// The network's laptop as it stands now takes a certificate for the network's names, with which its receiver serves the
// policy and a mail host.
func (self *maildnsSetNetwork) certify(ctx context.Context, t testing.TB) *dnsCertsPublisher {
	t.Helper()
	return certifyUserTeamDomainPublisher(t, ctx, self.set.stack, self.network, self.laptop)
}

// Turns the network's mail on from the laptop, as ur mail enable does, and answers the zone's whole mail-on set.
func (self *maildnsSetNetwork) enable(ctx context.Context, t testing.TB) maildnsSetRecords {
	t.Helper()
	settings := self.set.settings.Mail
	if _, err := self.set.world.EnableMail(ctx, self.laptop, self.mail, settings.Mail); err != nil {
		t.Fatal(err)
	}
	return self.awaitOn(ctx, t)
}

// Waits until the laptop receives with its key in DNS, and answers the zone's whole mail-on set.
func (self *maildnsSetNetwork) awaitOn(ctx context.Context, t testing.TB) maildnsSetRecords {
	t.Helper()
	settings := self.set.settings.Mail
	if err := worldAgeMailEnable(ctx, self.networkId, settings.SenderMailAge); err != nil {
		t.Fatal(err)
	}
	if _, err := self.set.world.AwaitMailReceiver(ctx, self.laptop, self.mail, settings.Mail); err != nil {
		t.Fatal(err)
	}
	on := self.set.on(self.apex, self.reports, false).with(self.tlsa(t, self.apex))
	if self.verified {
		on = on.with(self.set.policyRecord(ctx, t, self.apex))
	}
	return on
}

// The TLSA of the mail host at apex for the laptop's current key.
func (self *maildnsSetNetwork) tlsa(t testing.TB, apex string) maildnsSetRecords {
	t.Helper()
	pin, err := worldTlsKeySpkiSha256(self.laptop)
	if err != nil {
		t.Fatal(err)
	}
	return maildnsSetTlsa("mx."+apex, pin)
}

// The TLSA of a mail host for keys of these SPKI SHA-256.
func maildnsSetTlsa(host string, spkiSha256s ...[]byte) maildnsSetRecords {
	values := []string{}
	for _, digest := range spkiSha256s {
		values = append(values, "3 1 1 "+hex.EncodeToString(digest))
	}
	return maildnsSetRecords{"_25._tcp." + host + " TLSA": values}
}

// _mta-sts at apex as the dns edge answers it, once it holds a policy's id: its UTC time, to the second.
func (self *maildnsSet) policyRecord(ctx context.Context, t testing.TB, apex string) maildnsSetRecords {
	t.Helper()
	owner := "_mta-sts." + apex
	id := regexp.MustCompile(`^"v=STSv1; id=([0-9]{14})"$`)
	answer, err := self.world.AwaitDnsAnswer(ctx, owner, dns.TypeTXT, func(answer *dns.Msg) bool {
		values := maildnsSetValues(answer, owner, dns.TypeTXT)
		return len(values) == 1 && id.MatchString(values[0])
	}, nil)
	values := maildnsSetValues(answer, owner, dns.TypeTXT)
	if err != nil {
		t.Fatalf("%s never held a policy's id, last %q: %v", owner, values, err)
	}
	made, err := time.Parse("20060102150405", id.FindStringSubmatch(values[0])[1])
	if err != nil || time.Hour < time.Since(made) || made.After(time.Now().Add(time.Minute)) {
		t.Errorf("%s holds an id of another time: %q, %v", owner, values, err)
	}
	return maildnsSetRecords{owner + " TXT": values}
}

// The policy that domain's receivers serve, fetched as a sender fetches it: at the address that a resolver answers,
// over TLS under the certificate authority's roots.
func (self *maildnsSet) wantPolicy(ctx context.Context, t testing.TB, domain string) {
	t.Helper()
	host := "mta-sts." + domain
	resolver := self.hosts.Internet().Resolver(worldDnsOutsideResolver)
	answer, err := resolver.Resolve(ctx, host, dns.TypeA)
	addresses := maildnsSetValues(answer, host, dns.TypeA)
	if err != nil || len(addresses) != 1 {
		t.Errorf("a resolver answers %s's address as %q: %v", host, addresses, err)
		return
	}
	address, err := netip.ParseAddr(addresses[0])
	if err != nil {
		t.Fatal(err)
	}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network string, _ string) (net.Conn, error) {
			return self.world.DialLb(ctx, self.settings.Mail.Mail.SenderAddress, netip.AddrPortFrom(address, 443))
		},
		TLSClientConfig: &tls.Config{RootCAs: self.stack.Pebble.Roots, MinVersion: tls.VersionTLS12}, DisableKeepAlives: true,
	}
	defer transport.CloseIdleConnections()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+"/.well-known/mta-sts.txt", nil)
	if err != nil {
		t.Fatal(err)
	}
	// a receiver publishes its policy a pass after it listens
	waitCtx, cancel := context.WithTimeout(ctx, self.settings.Mail.Mail.Timeout)
	defer cancel()
	var response *http.Response
	for {
		if response, err = transport.RoundTrip(request.Clone(waitCtx)); err == nil {
			break
		}
		select {
		case <-waitCtx.Done():
			t.Errorf("a sender's fetch of %s's policy: %v", domain, err)
			return
		case <-time.After(self.settings.Mail.Mail.RetryInterval):
		}
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 64*1024))
	media, _, mediaErr := mime.ParseMediaType(response.Header.Get("Content-Type"))
	lines := slices.DeleteFunc(strings.Split(strings.ReplaceAll(string(body), "\r\n", "\n"), "\n"), func(line string) bool { return line == "" })
	want := []string{"version: STSv1", "mode: enforce", "mx: mx." + domain, "max_age: 1209600"}
	if err != nil || mediaErr != nil || response.StatusCode != http.StatusOK || media != "text/plain" || !slices.Equal(lines, want) {
		t.Errorf("%s's receivers serve %d %q as the policy: %q, %v", domain, response.StatusCode, media, body, err)
	}
}

// The SPKI SHA-256 of the key that the mail host mx.<domain> meets a sender's STARTTLS with, or why there was no
// handshake. The session ends before MAIL.
func (self *maildnsSet) servedKey(ctx context.Context, domain string) ([]byte, error) {
	conn, err := self.world.DialLb(ctx, self.settings.Mail.Mail.SenderAddress, netip.AddrPortFrom(self.world.settings.LbAddress, worldMailPort))
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			return nil, err
		}
	}
	host := "mx." + domain
	client, err := smtp.NewClient(conn, host)
	if err != nil {
		return nil, err
	}
	defer client.Close()
	if err := client.Hello(self.settings.Mail.Mail.SenderHelo); err != nil {
		return nil, err
	}
	// a DANE sender judges the key alone
	if err := client.StartTLS(&tls.Config{ServerName: host, InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}); err != nil {
		return nil, err
	}
	state, ok := client.TLSConnectionState()
	if !ok || len(state.PeerCertificates) == 0 {
		return nil, errors.New("the mail host presented no certificate")
	}
	digest := sha256.Sum256(state.PeerCertificates[0].RawSubjectPublicKeyInfo)
	return digest[:], client.Quit()
}

// Check now in the network's app, a minute after its last check at the latest, and the job it asks for.
func (self *maildnsSetNetwork) checkAgain(ctx context.Context, t testing.TB, what string) {
	t.Helper()
	self.askCheck(ctx, t, what)
	self.set.check(ctx, t, what, self)
}

// Lets the wait between two checks pass, and asks for one.
func (self *maildnsSetNetwork) askCheck(ctx context.Context, t testing.TB, what string) {
	t.Helper()
	self.set.elapse(ctx, t, self.settings.CheckNowInterval+time.Second)
	self.tapCheck(ctx, t, what)
}

// Check now in the network's app, which asks for the job's next pass where the last one was asked for a minute ago.
func (self *maildnsSetNetwork) tapCheck(ctx context.Context, t testing.TB, what string) {
	t.Helper()
	answer := self.phone.readRecords(ctx, t, func(_ bool, callback sdk.SidecarMailRecordsCallback) {
		self.phone.phone.app.GetMail().CheckMailRecords(callback)
	})
	if !answer.Ok {
		t.Fatalf("%s: Check now in %s's app: %s (%s)", what, self.name, answer.Message, answer.Code)
	}
}

// Holds that each of records shows in domain's screen with its state in want, whatever else is there.
func (self *maildnsSetNetwork) wantStates(ctx context.Context, t testing.TB, what string, domain string, want map[string]string) *maildnsSetScreen {
	t.Helper()
	screen := self.screen(ctx, t, what, domain)
	for _, key := range slices.Sorted(maps.Keys(want)) {
		if state, ok := screen.states[key]; !ok || state != want[key] {
			t.Errorf("%s: %s reads %q (listed %t), not %q", what, key, state, ok, want[key])
		}
	}
	return screen
}

// The app on the laptop itself, over ur daemon: the desk's B21, whose switch makes the laptop the receiver.
func (self *maildnsSetNetwork) openDesk(ctx context.Context, t testing.TB) *sdk.SidecarMail {
	t.Helper()
	settings := self.set.settings.Mail.Mail
	// ur daemon's own methods, whose package cannot be linked here
	for _, method := range []*sidecar.DaemonMethod{
		{Name: "mail.enable", Confirm: true, Handler: func(ctx context.Context, _ *sidecar.DaemonCall) (any, error) {
			enabled, err := self.set.world.EnableMail(ctx, self.laptop, self.mail, settings)
			if err != nil {
				return nil, err
			}
			return map[string]any{"enabled_time_ms": enabled.EnabledTime.UnixMilli()}, nil
		}},
		{Name: "indexer.designate", Network: true, Confirm: true, Handler: home9MailDesignation(true)},
	} {
		if err := self.cli.daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	for _, entry := range self.cli.env {
		if value, ok := strings.CutPrefix(entry, "XDG_RUNTIME_DIR="); ok {
			t.Setenv("XDG_RUNTIME_DIR", value)
		}
	}
	desk := sdk.DefaultSidecarSettings()
	desk.Instance = self.cli.instance
	app, err := sdk.NewSidecarRemote(nil, desk)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	mail := app.GetMail()
	if mail == nil {
		t.Fatal("the app on the laptop has no mail")
	}
	return mail
}

// How many checks of owner's record the server keeps, and the newest one's result.
func (self *maildnsSetNetwork) observed(ctx context.Context, t testing.TB, owner string, rrtype string) (count int, newest string) {
	t.Helper()
	maildnsManagedTx(ctx, t, "read the checks", func(tx server.PgTx) {
		server.Raise(tx.QueryRow(ctx, `
			SELECT count(*), coalesce((array_agg(result ORDER BY checked_at DESC))[1], '') FROM mail_dns_observation
			WHERE network_id = $1 AND owner = $2 AND rrtype = $3
		`, self.networkId, owner, rrtype).Scan(&count, &newest))
	})
	return count, newest
}

// Turns the network's laptop off, and waits until the mail host at its domain has no receiver to hand a sender to.
func (self *maildnsSetNetwork) turnOff(ctx context.Context, t testing.TB) {
	t.Helper()
	self.laptop.T3Sidecar.Close()
	self.cli = nil
	settings := self.set.settings.Mail.Mail
	ctx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	for {
		// The mail host refuses at once when no receiver is registered. One that left without a word is registered a
		// little longer, and there the refusal comes later than a check waits for it.
		served, err := func() ([]byte, error) {
			ctx, cancel := context.WithTimeout(ctx, model.DefaultMailDnsSettings().CheckTimeout)
			defer cancel()
			return self.set.servedKey(ctx, self.domain)
		}()
		var refused *net.OpError
		if errors.As(err, &refused) && refused.Op == "remote error" {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("a sender still meets the key %x at %s with the laptop off: %v", served, self.domain, err)
		case <-time.After(settings.RetryInterval):
		}
	}
}

// A letter that a laptop took.
type maildnsSetLetter struct {
	Subject   string
	MessageId string
}

// A letter from the world's shop reaches address, and the laptop shows it. Its subject and body are private text that
// the close looks for everywhere else.
func (self *maildnsSetNetwork) receive(ctx context.Context, t testing.TB, address string, route *WorldMailDns) *maildnsSetLetter {
	t.Helper()
	world, settings, shop := self.set.world, self.set.settings.Mail.Mail, self.set.world.dnssec.sender
	capture := self.set.closing.currentCapture()
	letter, body := &maildnsSetLetter{Subject: capture.CanaryText("mail subject")}, capture.CanaryText("mail body")
	letter.MessageId = letter.Subject[:16] + "@" + shop.Domain()
	from := shop.Address("support")
	message, err := shop.Message(ctx, worldSenderAligned, from, address, letter.Subject, letter.MessageId, body)
	if err != nil {
		t.Fatal(err)
	}
	deliverOfflineMailBeforeDataRetries(t, ctx, world, &WorldMailDelivery{Dns: route, From: from, To: []string{address}, Message: message}, settings)
	got, err := world.AwaitMailMessage(ctx, self.laptop, self.mail, letter.Subject, nil, settings)
	if err != nil || strings.TrimSpace(got.Read.Text) != body {
		t.Fatalf("%s's laptop does not read its letter: %v", self.name, err)
	}
	self.set.closing.Screens().Showed(self.name+"'s laptop", "mail", got.Header("Subject")+"\n"+got.Read.Text)
	return letter
}

// Opens the owner's own address, and answers it once a letter came there.
func (self *maildnsSetNetwork) openAddress(ctx context.Context, t testing.TB) string {
	t.Helper()
	alias, err := self.mail.CreateAlias(ctx, &sidecar.MailAliasCreateArgs{LocalPart: self.name})
	if err != nil || alias == nil || !alias.Known {
		t.Fatalf("%s has no address: %+v, %v", self.name, alias, err)
	}
	self.receive(ctx, t, alias.Address, self.route(ctx, t, self.domain))
	return alias.Address
}

// Where the internet sends the mail of domain, once the laptop's key is in DNS.
func (self *maildnsSetNetwork) route(ctx context.Context, t testing.TB, domain string) *WorldMailDns {
	t.Helper()
	pin, err := worldTlsKeySpkiSha256(self.laptop)
	if err != nil {
		t.Fatal(err)
	}
	route, err := self.set.world.AwaitMailDns(ctx, domain, [][]byte{pin}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return route
}

// The subjects in the laptop's inbox, in its order.
func (self *maildnsSetNetwork) inbox(ctx context.Context, t testing.TB) []string {
	t.Helper()
	page, err := self.mail.List(ctx, &sidecar.MailListArgs{Folder: sidecar.MailFolderInbox})
	if err != nil {
		t.Fatal(err)
	}
	subjects := []string{}
	for _, entry := range page.Entries {
		subjects = append(subjects, entry.Entry.GetSubject())
	}
	return subjects
}

// A receiver that judges DMARC by standard, for which the name above the root is a public suffix, as "network" is.
func (self *maildnsSet) receiver(standard sidecartest.DmarcStandard) *sidecartest.DmarcReceiver {
	_, suffix, _ := strings.Cut(self.rootDomain(), ".")
	return self.hosts.NewReceiver(standard, func(settings *sidecartest.DmarcReceiverSettings) { settings.PublicSuffixes = []string{suffix} })
}

// owner's values as the dns edge serves them now.
func (self *maildnsSet) served(ctx context.Context, t testing.TB, owner string, rrtype uint16) []string {
	t.Helper()
	answer, err := self.world.DnsQuery(ctx, owner, rrtype, nil)
	if err != nil {
		t.Fatalf("ask the dns edge for %s %s: %v", owner, dns.TypeToString[rrtype], err)
	}
	return maildnsSetValues(answer, owner, rrtype)
}

// How many rows of each of the server's tables hold text, the tables with none left out.
func (self *maildnsSet) rowsNaming(ctx context.Context, t testing.TB, text string) map[string]int {
	t.Helper()
	counts := map[string]int{}
	maildnsManagedTx(ctx, t, "search the server's rows", func(tx server.PgTx) {
		clear(counts)
		tables := []string{}
		result, err := tx.Query(ctx, `
			SELECT quote_ident(table_name) FROM information_schema.tables
			WHERE table_schema = current_schema() AND table_type = 'BASE TABLE' ORDER BY table_name
		`)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var table string
				server.Raise(result.Scan(&table))
				tables = append(tables, table)
			}
		})
		if len(tables) == 0 {
			t.Fatal("the server's database lists no tables")
		}
		for _, table := range tables {
			var count int
			server.Raise(tx.QueryRow(ctx, `SELECT count(*) FROM `+table+` held WHERE strpos(held::text, $1) > 0`, text).Scan(&count))
			if count != 0 {
				counts[table] = count
			}
		}
	})
	return counts
}

// Who asked a resolver for a name that holds text, but for the parties whose questions the case makes itself.
func (self *maildnsSet) askedFor(text string) []string {
	asked := []string{}
	for _, name := range []string{worldDnsSiteResolver, worldDnsOutsideResolver, worldDnsPublicResolver} {
		for _, query := range self.hosts.Internet().Resolver(name).Queries() {
			if query.From != maildnsSetInProcess && strings.Contains(query.Name, text) {
				asked = append(asked, query.From+" asks the "+name+" resolver for "+query.Name+" "+query.Type)
			}
		}
	}
	return asked
}

// how the resolvers log the case's own questions, and those of the receivers it stands up
const maildnsSetInProcess = "in process"

// A burner of the network's for site, once the laptop takes its mail, and its mail domain.
func (self *maildnsSetNetwork) burner(ctx context.Context, t testing.TB, site string) (created *sidecar.MailBurnerCreated, domain string) {
	t.Helper()
	created, err := self.mail.CreateBurner(ctx, &sidecar.MailBurnerCreateArgs{Site: site})
	if err != nil || created == nil || created.Info == nil || !created.Info.Granted {
		t.Fatalf("a burner for %s: %+v, %v", site, created, err)
	}
	awaitBurnerRecipient(ctx, t, self.mail, created.Info, self.set.settings.Mail.Mail)
	_, domain, _ = strings.Cut(created.Address, "@")
	return created, domain
}
