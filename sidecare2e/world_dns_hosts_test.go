//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// The world's DNS around URnetwork, for a Team's own domain and for the check of mail records (INTEGRATION.md section
// 10.8 item 13): MAILDNS, TIER-22, and any case that needs a domain at a DNS host outside URnetwork.
// World.StartDnsHosts stands sidecartest's FakeDnsInternet around the running world and points production's own code
// at it, for the world's life:
//
//	registry   ".", "example." and the zones above the world's root, signed with the keys the world's devices
//	           already trust (world_mail_dns_test.go), delegating the world's root to ns1 and ns2 and each
//	           customer's domain to its DNS host
//	hosts      "examplehost" with Domain Connect, URnetwork's template and the test's own signing key, and
//	           "plainhost" without
//	relays     what answers at ns1's and ns2's glue addresses: the world's real dns edge, behind a stand-in that
//	           can fail, forge, drop or hold still
//	resolvers  "site" and "outside", dns.yml's mail_validators; "public", which verifies a domain's TXT for api and
//	           serves outside senders, receivers and the test; and "devices", the public DoH the world's devices and
//	           smtpedge ask, for the world's root and customers' domains alike, which keeps no answer, so a device
//	           sees a record as soon as it is served. Its log names each asker by worldDnssec.As's label
//
// A device's own check of a selector goes to ns1 and ns2 (worldDnssec.DialAuthority), so it is in the relays' logs
// under the same label and in no resolver's.
//
// Production's reader, signer, routes, job and monitor run unchanged: only where a connection leads is the test's
// (model.Testing_SetMailDnsNetwork). A mail host's address reaches the world's lb, as a sender's connection does.
//
// Time: RunCheck and RunMonitor take the pass's time, RunOn gives both to a world's shared clock, and the hosts,
// resolvers and pager run on WorldDnsHostsSettings.Clock. api's routes read real time, and refuse a check from the
// future, so a case that moves days gives all of them one clock that many days back (CaseClock.Skewed) and ends near
// the present.

package sidecare2e

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/miekg/dns"
	"gopkg.in/yaml.v3"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/dnsservice"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/api/handlers"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/monitor"
	"github.com/urnetwork/server/pager"
)

// The names WorldDnsHostsSettings' defaults give the DNS hosts and the resolvers.
const (
	WorldDnsHostConnect = "examplehost"
	WorldDnsHostPlain   = "plainhost"

	worldDnsSiteResolver    = "site"
	worldDnsOutsideResolver = "outside"
	worldDnsPublicResolver  = "public"
	worldDnsDeviceResolver  = "devices"
)

// The name of the TXT records that hold the key Domain Connect requests are signed with.
const worldDnsConnectKeyName = "_dck1.bringyour.com."

// The internet around the world, who runs its hosts, and what production's check, template and pager use there.
type WorldDnsHostsSettings struct {
	// nil is real time
	Clock sidecartest.Clock
	// The hosts, resolvers and their addresses. Its clock, registry zones and URnetwork's root are the world's.
	Internet *sidecartest.FakeDnsInternetSettings
	// what api calls each host, by its name: DNS setup's "One step at your DNS host, Example DNS"
	HostDisplayNames map[string]string
	// where the template's DMARC reports go, when dns.yml names no report host for the root
	ReportHost string
	// The DNS host of the operators' own domain, which holds what the monitor's shared check reads outside the root:
	// the report host's authorization, and each sending address's HELO name (WorldSettings.AdjustDns gives both).
	PlatformHost string
	// the server of the internet sender's zones, in the registry's "example."
	SenderServer sidecartest.FakeDnsHostServer
	// the Domain Connect key: its size, and the most of it one TXT record holds
	SigningKeyBitCount     int
	SigningKeyTxtByteCount int
	// api without the key, so it offers records to copy at every host
	SigningKeyWithheld bool
	// where the check's connections to a mail host's IPv4 and IPv6 addresses come from, as the lb's PROXY header names it
	CheckSource     netip.AddrPort
	CheckSourceIpv6 netip.AddrPort
	// What the check, and the MTAs of NewMta, trust for a mail or policy host's certificate; nil trusts none, so
	// an MTA-STS row reads broken while a TLSA row, judged by its key alone, can read ok. A case whose receivers
	// order at Pebble gives Pebble's roots.
	CheckRoots *x509.CertPool
	// The routers' IPv6 address beside the lb's IPv4, as the check reads the platform's own addresses: a strict-mode MX
	// host's records name both, and none are known while either is. The zero value has no IPv6.
	RouterIpv6 netip.Addr
	// the most steps of one pass
	CheckStepMaxCount int
	// how long the first person has before the second is paged
	PagerEscalateAfter time.Duration
	// how long the rota's service has to take what a run raised
	PagerFlushTimeout time.Duration
	// complete runs without the alert that resolve its page
	PagerClearAfterChecks int
}

// One host with Domain Connect and one without, and a rota that calls its second person when the first is silent.
func DefaultWorldDnsHostsSettings() *WorldDnsHostsSettings {
	return &WorldDnsHostsSettings{
		Internet:           sidecartest.DefaultFakeDnsInternetSettings(),
		HostDisplayNames:   map[string]string{WorldDnsHostConnect: "Example DNS", WorldDnsHostPlain: "Plain DNS"},
		ReportHost:         "rpt.reports.example",
		PlatformHost:       WorldDnsHostPlain,
		SenderServer:       sidecartest.FakeDnsHostServer{Name: "ns.sendernet.example.", Address: netip.MustParseAddr("198.51.100.2")},
		SigningKeyBitCount: 2048,
		// a 2048-bit key takes two records
		SigningKeyTxtByteCount: 200,
		CheckSource:            netip.MustParseAddrPort("203.0.113.200:40053"),
		CheckSourceIpv6:        netip.MustParseAddrPort("[2001:db8:c8::c8]:40053"),
		CheckStepMaxCount:      64,
		PagerEscalateAfter:     30 * time.Minute,
		PagerFlushTimeout:      30 * time.Second,
		PagerClearAfterChecks:  1,
	}
}

// One alarm production's mail records job raised.
type WorldDnsAlarm struct {
	At     time.Time
	Reason string
	// for the rota's pager, else a warning
	Page bool
}

// See the file's header. Safe for concurrent use, but for RunCheck and RunMonitor, which one goroutine calls.
type WorldDnsHosts struct {
	world       *World
	settings    *WorldDnsHostsSettings
	clock       sidecartest.Clock
	internet    *sidecartest.FakeDnsInternet
	dnsSettings *dnsservice.DnsSettings
	signingKey  *rsa.PrivateKey

	pager    *pager.FakeSink
	notifier *monitor.PagerAlertNotifier
	signals  []monitor.Signal

	stateLock sync.Mutex
	alarms    []WorldDnsAlarm
	// how many alarms the monitor's log window has read
	readAlarmCount int
	monitorTime    time.Time
}

// Stands the DNS hosts around the world until it closes. settings nil takes the defaults. One a world.
func (self *World) StartDnsHosts(settings *WorldDnsHostsSettings) (*WorldDnsHosts, error) {
	if settings == nil {
		settings = DefaultWorldDnsHostsSettings()
	}
	if self.dnssec.attached.internet.Load() != nil {
		return nil, errors.New("the world's DNS hosts are started twice")
	}
	if self.settings.LbIpv6Router && !settings.RouterIpv6.IsValid() {
		// the check reads the routers the edges answer from
		copied := *settings
		copied.RouterIpv6 = self.settings.LbIpv6Address
		settings = &copied
	}
	dnsSettings, err := self.dnsSettings()
	if err != nil {
		return nil, err
	}
	signingKey, err := rsa.GenerateKey(rand.Reader, settings.SigningKeyBitCount)
	if err != nil {
		return nil, err
	}
	hosts := &WorldDnsHosts{world: self, settings: settings, clock: settings.Clock, dnsSettings: dnsSettings, signingKey: signingKey}
	if hosts.clock == nil {
		hosts.clock = sidecar.RealClock{}
	}
	hosts.monitorTime = hosts.clock.Now()
	if err := hosts.start(); err != nil {
		return nil, err
	}
	return hosts, nil
}

// Starts the internet, then points production's reader, routes and verifier and the world's devices at it. Each undoes
// itself when the world closes.
func (self *WorldDnsHosts) start() error {
	internetSettings, err := self.internetSettings()
	if err != nil {
		return err
	}
	internet, err := sidecartest.NewFakeDnsInternet(internetSettings)
	if err != nil {
		return err
	}
	self.internet = internet
	internet.Resolver(worldDnsDeviceResolver).Adjust(func(settings *sidecartest.FakeValidatingResolverSettings) { settings.KeepNothing = true })
	self.world.closes = append(self.world.closes, internet.Close)
	if err := errors.Join(self.delegateSender(), self.addPlatformNames(internetSettings.RootServers)); err != nil {
		return err
	}
	if self.dnsSettings.MailValidators, err = internet.Endpoints(worldDnsSiteResolver, worldDnsOutsideResolver); err != nil {
		return err
	}

	roots := self.settings.CheckRoots
	if roots == nil {
		roots = x509.NewCertPool()
	}
	self.world.closes = append(self.world.closes,
		model.Testing_SetDnsZoneSettings(self.dnsSettings),
		model.Testing_SetMailDnsNetwork(&model.MailDnsNetwork{Dial: self.checkDialer(), Roots: roots}),
	)
	connectHost, err := self.connectHost()
	if err != nil {
		return err
	}
	self.world.closes = append(self.world.closes, handlers.Testing_SetMailDnsConnectHost(connectHost))
	model.SetNetworkDomainResolver(internet.Resolver(worldDnsPublicResolver))
	self.world.closes = append(self.world.closes, func() { model.SetNetworkDomainResolver(nil) })
	self.world.dnssec.attached.internet.Store(internet)
	self.world.closes = append(self.world.closes, func() { self.world.dnssec.attached.internet.Store(nil) })

	self.startMonitor()
	return nil
}

// The rota's service and the watcher's pager sender, until the world closes.
func (self *WorldDnsHosts) startPager() {
	now := func() time.Time {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return self.monitorTime
	}
	self.pager = pager.NewFakeSink(pager.FakeSinkSettings{EscalateAfter: self.settings.PagerEscalateAfter, Now: now})
	notifierSettings := monitor.DefaultPagerAlertNotifierSettings()
	notifierSettings.Sink = self.pager
	notifierSettings.Environment = "e2e"
	notifierSettings.ClearAfterCompleteRuns = self.settings.PagerClearAfterChecks
	notifierSettings.Now = now
	notifierSettings.Logf = self.world.t.Logf
	self.notifier = monitor.NewPagerAlertNotifier(notifierSettings)
	self.world.closes = append(self.world.closes, func() {
		ctx, cancel := context.WithTimeout(context.Background(), self.settings.PagerFlushTimeout)
		defer cancel()
		self.notifier.Close(ctx)
	})
}

// The rota and the two signals RunMonitor runs, until the world closes.
func (self *WorldDnsHosts) startMonitor() {
	self.startPager()
	self.signals = []monitor.Signal{
		monitor.Testing_NewSharedMailDnsSignal(func() *dnsservice.DnsSettings { return self.dnsSettings }, &monitor.DnsCanarySettings{
			Source: dnsservice.DnsCanarySourceSite, ApiUrl: self.world.T3().Api().ServiceOrigin("dns"), Bearer: self.world.credentials.dnsMonitorBearer,
		}, self.world.apiClient()),
		monitor.NewLogErrorsSignal(),
	}
}

// The settings' internet, with the world's own keys, root and name servers in it.
func (self *WorldDnsHosts) internetSettings() (*sidecartest.FakeDnsInternetSettings, error) {
	dnssec := self.world.dnssec
	settings := *self.settings.Internet
	settings.Clock = self.settings.Clock
	settings.ResolverNames = append(slices.Clone(settings.ResolverNames), worldDnsDeviceResolver)
	settings.RegistryZones = nil
	settings.RegistryZoneKeys = map[string]*sidecartest.FakeDnsZoneKey{}
	for name, zone := range dnssec.zones {
		if zone.records == nil {
			settings.RegistryZones = append(settings.RegistryZones, name)
			settings.RegistryZoneKeys[name] = &sidecartest.FakeDnsZoneKey{Dnskey: zone.key, Signer: zone.signer}
		}
	}
	// each above the next
	slices.SortFunc(settings.RegistryZones, func(a string, b string) int {
		return cmp.Or(cmp.Compare(dns.CountLabel(a), dns.CountLabel(b)), cmp.Compare(a, b))
	})

	settings.Root = dnssec.root
	settings.RootSigners = []*dns.DS{self.world.credentials.dnsKskRecord.ToDS(dns.SHA256)}
	settings.RootServers = nil
	glue := self.dnsSettings.RootRecords[dnssec.root].Glue
	for _, name := range slices.Sorted(maps.Keys(glue)) {
		addresses := []netip.Addr{}
		for _, text := range glue[name] {
			address, err := netip.ParseAddr(text)
			if err != nil {
				return nil, err
			}
			addresses = append(addresses, address)
		}
		settings.RootServers = append(settings.RootServers, sidecartest.FakeDnsInternetServer{
			Name: name, Addresses: addresses, Authority: sidecartest.FakeDnsAuthorityFunc(self.askEdge),
		})
	}

	reportHost := self.settings.ReportHost
	if reportMx := self.dnsSettings.RootRecords[dnssec.root].ReportMx; reportMx != "" {
		reportHost = strings.TrimSuffix(reportMx, ".")
	}
	settings.Hosts = nil
	for _, host := range self.settings.Internet.Hosts {
		copied := *host
		if host.Connect != nil {
			connect := *host.Connect
			if len(connect.Templates) == 0 {
				connect.Templates = []*sidecartest.FakeConnectTemplate{sidecartest.UrnetworkMailTemplate(dnssec.root, reportHost)}
			}
			connect.LookupKey = func(ctx context.Context, name string) ([]string, error) {
				if dns.CanonicalName(name) != worldDnsConnectKeyName {
					return nil, fmt.Errorf("no key is published at %s", name)
				}
				return sidecartest.FakeConnectKeyTxts(&self.signingKey.PublicKey, self.settings.SigningKeyTxtByteCount)
			}
			copied.Connect = &connect
		}
		settings.Hosts = append(settings.Hosts, &copied)
	}
	return &settings, nil
}

// One question to the world's dns edge as it was asked, over UDP and again over TCP where the answer was cut: a
// relay cuts it again for its own asker.
func (self *WorldDnsHosts) askEdge(ctx context.Context, from string, query *dns.Msg) (*dns.Msg, error) {
	dnssec := self.world.dnssec
	edge := self.world.Block(WorldBlockDnsedge)
	if edge == nil || edge.UdpAddress() == "" {
		return nil, fmt.Errorf("%w: the world's dns edge is stopped", sidecartest.ErrFakeDnsNoAnswer)
	}
	client := &dns.Client{Net: "udp", Timeout: dnssec.settings.ExchangeTimeout, UDPSize: dnssec.settings.UdpBufferByteCount}
	answer, _, err := client.ExchangeContext(ctx, query, edge.UdpAddress())
	if err == nil && !answer.Truncated {
		return answer, nil
	}
	select {
	case dnssec.tcpExchanges <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-dnssec.tcpExchanges }()
	address := edge.DirectAddress(worldDnsPort)
	if address == "" {
		return nil, fmt.Errorf("%w: the world's dns edge is stopped", sidecartest.ErrFakeDnsNoAnswer)
	}
	client = &dns.Client{Net: "tcp", Timeout: dnssec.settings.ExchangeTimeout}
	if answer, _, err = client.ExchangeContext(ctx, query, address); err != nil {
		return nil, fmt.Errorf("%w: %w", sidecartest.ErrFakeDnsNoAnswer, err)
	}
	return answer, nil
}

// Delegates the internet sender's zones, which the world signs itself, so the resolvers find its SPF, DKIM and PTR.
func (self *WorldDnsHosts) delegateSender() error {
	dnssec := self.world.dnssec
	delegated := false
	for name, zone := range dnssec.zones {
		if zone.records == nil {
			continue
		}
		servers := []sidecartest.FakeDnsHostServer{self.settings.SenderServer}
		if err := self.internet.Registry().DelegateTo(name, servers, []*dns.DS{zone.key.ToDS(dns.SHA256)}); err != nil {
			return err
		}
		delegated = true
	}
	if !delegated {
		return nil
	}
	// the server's address, for the zones whose delegation carries no glue; one under example. has written it already
	address := self.settings.SenderServer.Address
	if err := self.internet.Registry().ReplaceRecord("example.", self.settings.SenderServer.Name, "A", address.String()); err != nil {
		return err
	}
	self.internet.Network().Add(netip.AddrPortFrom(address, worldDnsPort), "", sidecartest.FakeDnsAuthorityFunc(
		func(ctx context.Context, from string, query *dns.Msg) (*dns.Msg, error) {
			options := query.IsEdns0()
			answer, err := dnssec.answer(dns.CanonicalName(query.Question[0].Name), query.Question[0].Qtype, options != nil && options.Do())
			if err != nil {
				return nil, err
			}
			answer.Id = query.Id
			answer.Authoritative = true
			return answer, nil
		}))
	return nil
}

// What dns.yml's report host and sending addresses need of the DNS outside the root: the authorization of the root's
// DMARC reports, each HELO name's address and SPF, and the reverse zones, unsigned, at the world's own name servers.
func (self *WorldDnsHosts) addPlatformNames(rootServers []sidecartest.FakeDnsInternetServer) error {
	root := self.world.dnssec.root
	add := func(name string, recordType string, value string) error {
		labels := dns.SplitDomainName(name)
		if len(labels) < 2 || dns.IsSubDomain(root, dns.CanonicalName(name)) {
			return nil
		}
		domain := dns.Fqdn(strings.Join(labels[len(labels)-2:], "."))
		if !self.internet.Serves(domain) {
			if err := self.internet.AddDomain(domain, self.settings.PlatformHost, sidecartest.FakeDnsHostZoneSettings{Signed: true}); err != nil {
				return err
			}
		}
		return self.internet.Host(self.settings.PlatformHost).AddRecord(domain, dns.CanonicalName(name), recordType, value)
	}
	errs := []error{}
	if reportMx := self.dnsSettings.RootRecords[root].ReportMx; reportMx != "" {
		errs = append(errs, add("*._report._dmarc."+reportMx, "TXT", "v=DMARC1"))
	}
	names := map[string]bool{}
	for _, sender := range self.dnsSettings.SendingAddresses {
		errs = append(errs, add(sender.Name, "A", sender.Address.String()))
		if !names[sender.Name] {
			// several addresses may share a name, whose SPF is one record
			names[sender.Name] = true
			errs = append(errs, add(sender.Name, "TXT", "v=spf1 a -all"))
		}
	}
	servers := []sidecartest.FakeDnsHostServer{}
	for _, server := range rootServers {
		for _, address := range server.Addresses {
			servers = append(servers, sidecartest.FakeDnsHostServer{Name: server.Name + "." + root, Address: address})
		}
	}
	for _, zone := range self.dnsSettings.Reverse.Zones {
		errs = append(errs, self.internet.Registry().DelegateTo(zone.Zone, servers, nil))
	}
	return errors.Join(errs...)
}

// A dial function for a party named from at source: DNS to the relays, hosts and resolvers, and a mail host's port to
// the block behind the world's lb or to the internet sender's MX.
func (self *WorldDnsHosts) dialer(from string, source netip.AddrPort) func(ctx context.Context, network string, address string) (net.Conn, error) {
	outside := self.internet.Network().Dialer(from)
	return func(ctx context.Context, network string, address string) (net.Conn, error) {
		target, err := netip.ParseAddrPort(address)
		if err != nil {
			return nil, err
		}
		if target.Port() != worldDnsPort {
			if _, err := self.world.lbTarget(target); err == nil {
				return self.world.DialLb(ctx, source, target)
			}
			if sender := self.world.dnssec.sender; sender != nil && target == netip.AddrPortFrom(sender.settings.MxAddress, worldSmtpPort) {
				return sender.dialMx(ctx, source.Addr())
			}
		}
		return outside(ctx, network, address)
	}
}

// The check's dial function, each connection from the source of its target's family.
func (self *WorldDnsHosts) checkDialer() func(ctx context.Context, network string, address string) (net.Conn, error) {
	ipv4, ipv6 := self.dialer("urnetwork", self.settings.CheckSource), self.dialer("urnetwork", self.settings.CheckSourceIpv6)
	return func(ctx context.Context, network string, address string) (net.Conn, error) {
		if target, err := netip.ParseAddrPort(address); err == nil && !target.Addr().Unmap().Is4() {
			return ipv6(ctx, network, address)
		}
		return ipv4(ctx, network, address)
	}
}

// A mail server on the internet at source, which finds the world by the public resolver and reaches its mail hosts
// and policy hosts through the lb: MAILDNS-16's sender with a cached policy, and HOME-9's, which retries to a burner
// whose receiver sleeps. It reaches hosts of source's family alone. adjust sets its clock, its schedule and whether it
// checks TLSA; nil keeps the defaults, on the hosts' clock.
func (self *WorldDnsHosts) NewMta(source netip.AddrPort, adjust func(settings *sidecartest.RetryingMtaSettings)) *sidecartest.RetryingMta {
	dial := self.dialer("mta", source)
	resolver := self.internet.Resolver(worldDnsPublicResolver)
	settings := sidecartest.DefaultRetryingMtaSettings()
	settings.Clock = self.clock
	settings.Resolve = resolver.Resolve
	addressType := dns.TypeA
	if !source.Addr().Unmap().Is4() {
		addressType = dns.TypeAAAA
	}
	settings.AddressTypes = []uint16{addressType}
	settings.Dial = func(ctx context.Context, mxHost string, address netip.AddrPort) (net.Conn, error) {
		return dial(ctx, "tcp", address.String())
	}
	roots := self.settings.CheckRoots
	if roots == nil {
		roots = x509.NewCertPool()
	}
	settings.Roots = roots
	settings.PolicyTransport = &http.Transport{
		DisableKeepAlives: true,
		TLSClientConfig:   &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			reply, err := resolver.Resolve(ctx, host, addressType)
			if err != nil {
				return nil, err
			}
			for _, rr := range reply.Answer {
				switch record := rr.(type) {
				case *dns.A:
					return dial(ctx, network, net.JoinHostPort(record.A.String(), port))
				case *dns.AAAA:
					return dial(ctx, network, net.JoinHostPort(record.AAAA.String(), port))
				}
			}
			return nil, fmt.Errorf("%s has no address", host)
		},
	}
	if adjust != nil {
		adjust(settings)
	}
	return sidecartest.NewRetryingMta(settings)
}

// A receiver of the world's mail that judges DMARC by standard, through the public resolver: what an outside MX's
// owner would decide of a message the MX world took (sidecartest.DmarcMailOf its transaction). Its ReportRecords are
// what openWorldMailReports' feed sends to a policy's rua.
func (self *WorldDnsHosts) NewReceiver(standard sidecartest.DmarcStandard, adjust func(settings *sidecartest.DmarcReceiverSettings)) *sidecartest.DmarcReceiver {
	settings := sidecartest.DefaultDmarcReceiverSettings(standard)
	settings.Clock = self.clock
	settings.Resolve = self.internet.Resolver(worldDnsPublicResolver).Resolve
	if adjust != nil {
		adjust(settings)
	}
	return sidecartest.NewDmarcReceiver(settings)
}

// api's Domain Connect configuration as mail-dns-connect.yml gives it: every host onboarded that offers it, the
// others known by name.
func (self *WorldDnsHosts) connectHost() (*model.MailDnsConnectHost, error) {
	type entry struct {
		Identity    string   `yaml:"identity"`
		Name        string   `yaml:"name"`
		Nameservers []string `yaml:"nameserver_suffixes"`
		Approved    bool     `yaml:"onboarded"`
		Apply       string   `yaml:"apply_base,omitempty"`
		Groups      []string `yaml:"groups,omitempty"`
		Ns          *bool    `yaml:"ns,omitempty"`
	}
	public, err := x509.MarshalPKIXPublicKey(&self.signingKey.PublicKey)
	if err != nil {
		return nil, err
	}
	private, err := x509.MarshalPKCS8PrivateKey(self.signingKey)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(public)
	config := struct {
		Template    bool    `yaml:"template_approved"`
		W11         bool    `yaml:"w11_approved"`
		Fingerprint string  `yaml:"dck1_spki_sha256"`
		Hosts       []entry `yaml:"hosts"`
	}{Template: true, W11: true, Fingerprint: hex.EncodeToString(digest[:])}
	for _, host := range self.settings.Internet.Hosts {
		known := entry{Identity: host.WebHost, Name: cmp.Or(self.settings.HostDisplayNames[host.Name], host.Name)}
		for _, hostServer := range host.Servers {
			_, suffix, _ := strings.Cut(strings.TrimSuffix(hostServer.Name, "."), ".")
			if !slices.Contains(known.Nameservers, suffix) {
				known.Nameservers = append(known.Nameservers, suffix)
			}
		}
		takesNs := !host.RefuseUnderscoreNs
		known.Ns = &takesNs
		if host.Connect != nil {
			known.Approved, known.Apply = true, "https://"+host.WebHost
			known.Groups = []string{"delegate", "mx", "dmarc", "managed"}
		}
		config.Hosts = append(config.Hosts, known)
	}
	data, err := yaml.Marshal(config)
	if err != nil {
		return nil, err
	}
	connectHost := model.NewMailDnsConnectHost(self.world.dnssec.root, data, func() []byte {
		if self.settings.SigningKeyWithheld {
			return nil
		}
		return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: private})
	})
	if connectHost == nil || (connectHost.SigningKey == nil) != self.settings.SigningKeyWithheld {
		return nil, errors.New("api refused the DNS hosts' configuration")
	}
	return connectHost, nil
}

// The registry, hosts, resolvers and relays: their records, faults and logs.
func (self *WorldDnsHosts) Internet() *sidecartest.FakeDnsInternet {
	return self.internet
}

// dns.yml as api and the monitor read it here.
func (self *WorldDnsHosts) DnsSettings() *dnsservice.DnsSettings {
	return self.dnsSettings
}

// The rota's service: who was paged, for what, and what is still open.
func (self *WorldDnsHosts) Pager() *pager.FakeSink {
	return self.pager
}

// Every alarm RunCheck's passes raised, oldest first.
func (self *WorldDnsHosts) Alarms() []WorldDnsAlarm {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.alarms)
}

// A Team's domain at a DNS host, from its registration to its verification: the zone and its delegation, api's TXT
// challenge added by hand at the host, and api's own check of it through the public resolver. credential is the
// network's owner's or an admin's.
func (self *WorldDnsHosts) AddVerifiedDomain(ctx context.Context, credential string, domain string, host string, zone sidecartest.FakeDnsHostZoneSettings) error {
	if err := self.internet.AddDomain(domain, host, zone); err != nil {
		return err
	}
	call := func(path string) (*model.NetworkDomainState, error) {
		status, reply, err := self.world.T3().Api().Call(ctx, http.MethodPost, path, credential, &model.NetworkDomainArgs{Domain: domain})
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		result := &model.NetworkDomainResult{}
		if status != http.StatusOK || json.Unmarshal(reply, result) != nil || result.Error != nil || result.Domain == nil {
			return nil, fmt.Errorf("%s answered %d: %s", path, status, reply)
		}
		return result.Domain, nil
	}
	challenge, err := call("/network/domain-add")
	if err != nil {
		return err
	}
	if err := self.internet.Host(host).AddRecord(domain, dns.Fqdn(challenge.TxtName), "TXT", challenge.TxtValue); err != nil {
		return err
	}
	verified, err := call("/network/domain-verify")
	if err != nil {
		return err
	}
	if !verified.Verified {
		return fmt.Errorf("api did not verify %s: %+v", domain, verified)
	}
	return nil
}

// Production's mail records job against the world's zones and routers, its alarms kept as raised at now.
func (self *WorldDnsHosts) checkJob(now time.Time) *model.MailDnsJob {
	job := model.NewMailDnsJob(model.NewMailDnsReader(self.world.dnssec.root))
	job.Interfaces = func(int) []server.ServicesMailInterface {
		return []server.ServicesMailInterface{{Interface: self.world.settings.LbName, Ipv4: self.world.settings.LbAddress, Ipv6: self.settings.RouterIpv6, Router: true}}
	}
	log := job.Alarm
	job.Alarm = func(reason string, page bool) {
		log(reason, page)
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.alarms = append(self.alarms, WorldDnsAlarm{At: now, Reason: reason, Page: page})
	}
	return job
}

// One whole pass of production's mail records job at now, each step from the last as the taskworker chains them: the
// networks whose checks are due, then the repairs.
func (self *WorldDnsHosts) RunCheck(ctx context.Context, now time.Time) error {
	job := self.checkJob(now)
	var pass *model.MailDnsPass
	for range self.settings.CheckStepMaxCount {
		next, err := job.Run(ctx, self.world.dnssec.root, pass, now)
		if err != nil {
			return err
		}
		if next == nil {
			return nil
		}
		pass = next
	}
	return fmt.Errorf("a mail records pass is not done after %d steps", self.settings.CheckStepMaxCount)
}

// One run at now of the monitor's checks of mail records, paging as production's watcher does: the shared names, read
// at the relays and resolvers no more often than hourly, and the job's alarms, from the taskworker's log. Every page
// it raised or resolved is at Pager when it returns. The alerts are both signals'.
func (self *WorldDnsHosts) RunMonitor(ctx context.Context, now time.Time) (monitor.Alerts, error) {
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.monitorTime = now
	}()
	// who was to be paged by now, before this run resolves anything
	self.pager.Tick()
	all := monitor.Alerts{}
	for _, signal := range self.signals {
		alerts, err := signal.Run(ctx, monitor.SignalSettings{
			Environment: "e2e",
			Source:      &worldDnsLogSource{hosts: self},
			LogServices: []string{"taskworker"},
			Now:         func() time.Time { return now },
		})
		if err != nil {
			return nil, err
		}
		self.notifier.Handle(signal, monitor.SignalExecution{Alerts: alerts})
		all = append(all, alerts...)
	}
	flushCtx, cancel := context.WithTimeout(ctx, self.settings.PagerFlushTimeout)
	defer cancel()
	return all, self.notifier.Testing_Flush(flushCtx)
}

// Gives a shared clock the mail records job and the monitor, so a step runs each at its times on the way.
// checkInterval 0 is production's 30 seconds, most of whose passes find nothing due over a step of weeks.
func (self *WorldDnsHosts) RunOn(clock *sidecartest.CaseClock, checkInterval time.Duration) error {
	settings := model.DefaultMailDnsSettings()
	return errors.Join(
		clock.Every("mail records job", cmp.Or(checkInterval, settings.PollInterval), self.RunCheck),
		clock.Every("mail records monitor", settings.MonitorInterval, func(ctx context.Context, now time.Time) error {
			_, err := self.RunMonitor(ctx, now)
			return err
		}),
	)
}

// The taskworker's log since the monitor's last run, which holds the job's alarms as glog writes them. The monitor
// reaches nothing else here.
type worldDnsLogSource struct {
	hosts *WorldDnsHosts
}

// The monitor asked for something other than the taskworker's log.
var errWorldDnsLogSource = errors.New("the DNS hosts' monitor reads the taskworker's log alone")

// Unscripted: the log check reads no table.
func (*worldDnsLogSource) PostgreSQL(ctx context.Context, query string) ([]monitor.Row, error) {
	return nil, errWorldDnsLogSource
}

// Unscripted: the log check reads no Redis.
func (*worldDnsLogSource) Redis(ctx context.Context, host monitor.HostSettings, port int, args ...string) (string, error) {
	return "", errWorldDnsLogSource
}

// Unscripted: the log check runs nothing on a host.
func (*worldDnsLogSource) Host(ctx context.Context, host monitor.HostSettings, command string) (string, error) {
	return "", errWorldDnsLogSource
}

// The alarms raised since the last call, as warpctl prints the taskworker's log lines.
func (self *worldDnsLogSource) Local(ctx context.Context, name string, args ...string) (string, error) {
	if len(args) == 0 || args[0] != "logs" {
		return "", errWorldDnsLogSource
	}
	self.hosts.stateLock.Lock()
	defer self.hosts.stateLock.Unlock()
	lines := []string{}
	for _, alarm := range self.hosts.alarms[self.hosts.readAlarmCount:] {
		severity := "W"
		if alarm.Page {
			severity = "E"
		}
		lines = append(lines, severity+alarm.At.UTC().Format("0102 15:04:05.000000")+" 1 mail_dns_job_model.go:1] [maildns] "+alarm.Reason)
	}
	self.hosts.readAlarmCount = len(self.hosts.alarms)
	return strings.Join(lines, "\n") + "\n", nil
}
