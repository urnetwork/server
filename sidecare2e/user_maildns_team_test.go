//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What MAILDNS-12 to MAILDNS-16 (INTEGRATION.md section 7.17) share: a Team whose own domain is at a DNS host outside
// URnetwork, its admins' apps, and production's check of the domain's records, which reads that host's name servers and
// two validating resolvers. A step of hours or days moves what the check keeps of the network back by as much, so every
// due time, cache life and count of days is the product's own, read on the clock the services run on.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base32"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/dnsservice"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/socketsservice"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
)

const (
	userMaildnsDomain     = "acme.example"
	userMaildnsLabsDomain = "acme-labs.example"
	userMaildnsReportHost = "rpt.reports.example"
	// The name servers of the host with Domain Connect, and of the one without.
	userMaildnsConnectNs1 = "ns1.examplehost.example."
	userMaildnsConnectNs2 = "ns2.examplehost.example."
)

// What a case of a Team's mail records sets of its world.
type userMaildnsSettings struct {
	CaseTimeout time.Duration
	// The services a case needs past the three every device does.
	Blocks []string
	// The certificate authority and the certs worker, for a case whose receivers serve their own policy host.
	Certificates bool
	// The sender that takes the Team's mail outside URnetwork, and sends to it.
	Sender bool
	World  func(settings *WorldSettings)
	Hosts  func(settings *WorldDnsHostsSettings)
	// How often the check comes again while a domain is being set up, and how long it does.
	PollInterval time.Duration
	PollDuration time.Duration
	// Past this no resolver holds an answer of the DNS hosts' from before: longer than their records' five minutes.
	CacheLife time.Duration
	Timeout   time.Duration
	Interval  time.Duration
}

// The values the cases run with.
func defaultUserMaildnsSettings() *userMaildnsSettings {
	check := model.DefaultMailDnsSettings()
	return &userMaildnsSettings{
		CaseTimeout:  9 * time.Minute,
		PollInterval: check.PollInterval,
		PollDuration: check.PollDuration,
		CacheLife:    6 * time.Minute,
		Timeout:      60 * time.Second,
		Interval:     250 * time.Millisecond,
	}
}

// The world of one case with the DNS hosts around it.
type userMaildnsWorld struct {
	*World
	settings *userMaildnsSettings
	space    *sdk.NetworkSpace
	// nil without Certificates
	stack *dnsCertsStack
	hosts *WorldDnsHosts
	// nil for a case without the shared close
	closing *caseClose
	// whether the site's router reports the customers' names, from the first policy host on
	routed bool
}

// A world with the DNS hosts, the certificates and the senders a case of a Team's mail records asks for.
func newUserMaildnsWorld(t testing.TB, closing *caseClose, settings *userMaildnsSettings) *userMaildnsWorld {
	t.Helper()
	certs := defaultDnsCertsSettings()
	certs.PebbleNonceRejectPercent = 0
	certs.CaseTimeout = settings.CaseTimeout
	world, space := newUserSdkWorld(t, closing.join, func(world *WorldSettings) {
		world.NetworkCount = 0
		world.Blocks = slices.Concat([]string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets}, settings.Blocks)
		if !settings.Certificates {
			// else the certificate stack starts these two under its own callers
			world.Blocks = append(world.Blocks, WorldBlockDns, WorldBlockDnsedge)
		}
		world.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		hosts := *world.Hosts
		hosts.CaseTimeout = settings.CaseTimeout
		hosts.SmtpReportHost, hosts.MxReportHost = userMaildnsReportHost, userMaildnsReportHost
		hosts.DnsNsGlue = map[string][]string{"ns1": {"192.0.2.53", "2001:db8::53"}, "ns2": {"198.51.100.53", "2001:db8:1::53"}}
		world.Hosts = &hosts
		if settings.Sender {
			world.Dnssec.Sender = defaultWorldInternetSenderSettings()
		}
		world.AdjustDns = func(settings *dnsservice.DnsSettings) {
			for _, records := range settings.RootRecords {
				records.ReportMx = userMaildnsReportHost + "."
			}
			// the switch dns.yml turns on with custom domains' mail: the edge answers their delegated selectors
			settings.Delegated.Enabled = true
		}
		if settings.World != nil {
			settings.World(world)
		}
	})
	self := &userMaildnsWorld{World: world, settings: settings, space: space, closing: closing}
	hostsSettings := DefaultWorldDnsHostsSettings()
	if settings.Certificates {
		self.stack = startDnsCertsOnWorld(t, certs, world)
		hostsSettings.CheckRoots = self.stack.Pebble.Roots
	}
	if settings.Hosts != nil {
		settings.Hosts(hostsSettings)
	}
	var err error
	if self.hosts, err = world.StartDnsHosts(hostsSettings); err != nil {
		t.Fatal(err)
	}
	// api installs this at its start: without it every network counts as on probation, which claims no alias and has one
	// endpoint
	world.T3().OnClose(itBridgeInstallAbuseStanding(world.T3().Context()))
	return self
}

// The host with Domain Connect, and the one without.
func (self *userMaildnsWorld) connectHost() *sidecartest.FakeDnsHost {
	return self.hosts.Internet().Host(WorldDnsHostConnect)
}

// The DNS host that has no Domain Connect.
func (self *userMaildnsWorld) plainHost() *sidecartest.FakeDnsHost {
	return self.hosts.Internet().Host(WorldDnsHostPlain)
}

// Every resolver forgets what it held, as after a day in which nothing asked it.
func (self *userMaildnsWorld) flush() {
	for _, name := range []string{worldDnsSiteResolver, worldDnsOutsideResolver, worldDnsPublicResolver, worldDnsDeviceResolver} {
		self.hosts.Internet().Resolver(name).Flush(".")
	}
}

// What anyone on the internet reads of name now, each answer record's data, through a resolver that validates.
func (self *userMaildnsWorld) resolve(ctx context.Context, t testing.TB, name string, rrtype uint16) (values []string, rcode int) {
	t.Helper()
	reply, err := self.hosts.Internet().Resolver(worldDnsPublicResolver).Resolve(ctx, strings.TrimSuffix(name, "."), rrtype)
	if err != nil {
		t.Fatalf("resolve %s %s: %v", name, dns.TypeToString[rrtype], err)
	}
	for _, rr := range reply.Answer {
		if rr.Header().Rrtype != rrtype {
			continue
		}
		value := strings.TrimPrefix(rr.String(), rr.Header().String())
		if txt, ok := rr.(*dns.TXT); ok {
			value = strings.Join(txt.Txt, "")
		}
		values = append(values, value)
	}
	return values, reply.Rcode
}

// A Team with its first Owner's laptop and that laptop's mail.
type userMaildnsTeam struct {
	world  *userMaildnsWorld
	team   *WorldTeam
	laptop *sidecart3.T3Device
	mail   *sidecar.MailClient
	// <label>.<root>, without its final dot
	apex  string
	label string
	// what the Team keeps in its store, for the close
	files []*caseRepoFile
}

// The Team keeps a private note in its store, which the close finds nowhere else: no check, setup or fix of its mail
// records has any business with it. Its Owner's laptop is deviceName in the close.
func (self *userMaildnsTeam) keepNote(ctx context.Context, t testing.TB, closing *caseClose, deviceName string) {
	t.Helper()
	note := closing.tierNote(ctx, t, self.team.WorldNetwork)
	for _, version := range note.versions {
		version.deviceName = deviceName
	}
	self.files = append(self.files, note)
}

// adjust may change the Team's settings and the laptop's mail settings, either of which may be nil.
func (self *userMaildnsWorld) addTeam(ctx context.Context, t testing.TB, name string, adjust func(*WorldTeamSettings), mailSettings func(*sidecar.MailSettings)) *userMaildnsTeam {
	t.Helper()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	smoke := defaultWorldSmokeMailSettings()
	settings := DefaultWorldTeamSettings()
	settings.Name = name
	settings.OwnerDeviceCount = 1
	settings.Tags = nil
	settings.Grants = slices.Clone(smoke.AclGrants)
	if self.stack != nil {
		// the Team publishes a site (addSite)
		settings.Grants = append(settings.Grants, self.stack.settings.DnsAclGrant, self.stack.settings.TlsAclGrant(time.Now().Add(self.stack.settings.TlsGrantLife)))
	}
	settings.SidecarLimits["config_bases_per_min"] = 6000
	if adjust != nil {
		adjust(settings)
	}
	team, err := self.AddTeamNetwork(ctx, settings)
	check(err)
	check(worldAgeNetwork(ctx, team.NetworkId, smoke.SenderNetworkAge))
	result := &userMaildnsTeam{world: self, team: team, laptop: team.Owner.Devices()[0]}
	if mailSettings != nil {
		// before anything asks for the laptop's mail, which keeps the settings it was first made with
		laptopSettings, err := self.deviceMailSettings(result.laptop.Name, false, smoke.Mail)
		check(err)
		mailSettings(laptopSettings)
		_, err = result.laptop.Sidecar().MailWith(laptopSettings)
		check(err)
	}
	result.mail, err = self.StartMail(ctx, result.laptop, false, smoke.Mail)
	check(err)
	// Turning the mail on saves the configuration of a Team whose document names tag:mail once more, and with that save
	// the laptop lets go of the log before the one it has, which the close reads.
	check(result.hearLog(ctx))
	_, err = self.EnableMail(ctx, result.laptop, result.mail, smoke.Mail)
	check(err)
	check(result.hearLog(ctx))
	check(worldAgeMailEnable(ctx, team.NetworkId, smoke.SenderMailAge))
	zone, err := worldDeviceZone(ctx, result.laptop)
	check(err)
	result.apex = strings.TrimSuffix(zone.Apex(), ".")
	result.label = zone.Label
	if result.label == "" || result.apex != result.label+"."+strings.TrimSuffix(self.dnssec.root, ".") {
		t.Fatalf("%s's zone is %q under label %q", name, result.apex, result.label)
	}
	return result
}

// Keeps what the Team's laptop holds of its log for the close, if the case has one.
func (self *userMaildnsTeam) hearLog(ctx context.Context) error {
	if self.world.closing == nil {
		return nil
	}
	return self.world.closing.hearLog(ctx, self.laptop.Follower().Client())
}

// A person who joins the Team with a laptop, on which they turn their mail on, and as an Admin where admin is set.
func (self *userMaildnsTeam) addMember(ctx context.Context, t testing.TB, name string, admin bool) *WorldTeamMember {
	t.Helper()
	member := addUserPay6Member(ctx, t, self.team, name, bridge.MemberRole_MEMBER_ROLE_MEMBER, 1)
	if admin {
		if _, err := self.team.SetAdmins(ctx, self.laptop, []*WorldTeamMember{member}); err != nil {
			t.Fatal(err)
		}
		if err := self.team.AwaitServerRole(ctx, member, model.NetworkMemberRoleAdmin); err != nil {
			t.Fatal(err)
		}
	}
	settings := defaultWorldSmokeMailSettings().Mail
	mail, err := self.world.StartMail(ctx, member.Devices()[0], false, settings)
	if err != nil {
		t.Fatalf("start %s's mail: %v", name, err)
	}
	if _, err := self.world.EnableMail(ctx, member.Devices()[0], mail, settings); err != nil {
		t.Fatalf("turn on %s's mail: %v", name, err)
	}
	return member
}

// A new DKIM key: its selector, and its public key as the record's p= holds it.
func newUserMaildnsSelector(t testing.TB) (selector string, public []byte) {
	t.Helper()
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		t.Fatal(err)
	}
	key, err := rsa.GenerateKey(rand.Reader, sidecar.SmtpDkimRsaKeyBitCount)
	if err != nil {
		t.Fatal(err)
	}
	if public, err = x509.MarshalPKIXPublicKey(&key.PublicKey); err != nil {
		t.Fatal(err)
	}
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(random)), public
}

// A public key as a DKIM record has it.
func userMaildnsKeyText(public []byte) string {
	return base64.StdEncoding.EncodeToString(public)
}

// Publishes a DKIM key of the laptop's for domain, as its sender does before its first message, so the domain's
// delegated selectors have one to answer.
func (self *userMaildnsTeam) publishSelector(ctx context.Context, t testing.TB, domain string) (selector string, publicKey string) {
	t.Helper()
	selector, public := newUserMaildnsSelector(t)
	if _, err := (&worldDkimPublisher{world: self.world.World, device: self.laptop}).SmtpDkimKeys(ctx, &sidecar.SmtpDkimKeysArgs{
		Publish: []*sidecar.SmtpDkimKeyPublish{{Selector: selector, Domain: domain, PublicKey: public}},
	}); err != nil {
		t.Fatalf("publish a DKIM key for %s: %v", domain, err)
	}
	key := userMaildnsKeyText(public)
	self.world.awaitSelector(ctx, t, selector+".ur._domainkey."+domain, key)
	return selector, key
}

// Waits until URnetwork's own name servers answer a selector's key.
func (self *userMaildnsWorld) awaitSelector(ctx context.Context, t testing.TB, name, key string) {
	t.Helper()
	if _, err := self.AwaitDnsAnswer(ctx, name, dns.TypeTXT, func(answer *dns.Msg) bool {
		return slices.ContainsFunc(answer.Answer, func(rr dns.RR) bool {
			txt, ok := rr.(*dns.TXT)
			return ok && strings.Contains(strings.Join(txt.Txt, ""), key)
		})
	}, nil); err != nil {
		t.Fatalf("URnetwork's name servers never answered %s: %v", name, err)
	}
}

// A person's app, signed in as root and admitted to the Team by a device of the same person. openApp nil opens the app
// as the stores ship it.
func (self *userMaildnsTeam) openApp(ctx context.Context, t testing.TB, root string, admitter *sidecart3.T3Device,
	openApp func(testing.TB, *userSdkPhone) *sdk.Sidecar) *userMaildnsApp {
	t.Helper()
	root = strings.TrimPrefix(root, "Bearer ")
	if openApp == nil {
		openApp = openUserSdkApp
	}
	space := newUserStart5EntryPhoneSpace(t, self.world.World)
	phone := openUserSdkPhoneWithApp(ctx, t, space, root, openApp, sdk.SidecarComponentEvs, sdk.SidecarComponentMail)
	// the phone's own client registered with this space; the person's sign-in is what the Team routes take
	space.GetApi().SetByJwt(root)
	phone.app.Team().SetApi(space.GetApi())
	result := &userMaildnsApp{team: self, phone: phone, memberId: admitter.MemberId.String(), close: func() {
		phone.close(t)
		space.Close()
	}}
	opened := false
	defer func() {
		if !opened {
			result.close()
		}
	}()
	userFindAdmitPhone(ctx, t, admitter, phone.app)
	awaitUserMailShopSdkMail(t, ctx, phone.app.Core())
	if phone.app.GetMail() == nil {
		t.Fatal("the app shows no mail")
	}
	opened = true
	return result
}

// One person's app on one of their devices.
type userMaildnsApp struct {
	team     *userMaildnsTeam
	phone    *userSdkPhone
	memberId string
	close    func()
}

// What the app shows of one domain.
type userMaildnsView struct {
	*sdk.SidecarMailDomain
	// "<type> <owner>" to its record, the owner without its final dot
	records map[string]*sdk.SidecarMailRecord
	// the list of fixes the whole screen offers
	fixes []string
}

// "<state> <reason>" of a record, or "none" where the app lists none.
func (self *userMaildnsView) state(record string) string {
	found := self.records[record]
	if found == nil {
		return "none"
	}
	return strings.TrimSpace(found.State + " " + found.Reason)
}

// The view as text, for a failure's words.
func (self *userMaildnsView) String() string {
	if self.SidecarMailDomain == nil {
		return "no such domain"
	}
	lines := []string{fmt.Sprintf("%s kind=%s prompt=%s checked=%d departed=%d", self.Domain, self.Kind, self.Prompt, self.Checked, self.Departed)}
	for name, record := range self.records {
		lines = append(lines, fmt.Sprintf("%s  %s  have %q want %q", name, self.state(name), record.Have, record.Want))
	}
	slices.Sort(lines[1:])
	return strings.Join(lines, "\n  ")
}

// One of the app's reads or changes of the mail records.
func (self *userMaildnsApp) records(ctx context.Context, t testing.TB, what string, call func(mail *sdk.SidecarMail, callback sdk.SidecarMailRecordsCallback)) *sdk.SidecarMailRecords {
	t.Helper()
	answers := make(chan *sdk.SidecarMailRecords, 1)
	call(self.phone.app.GetMail(), userTierPlanRecordsCallback(func(records *sdk.SidecarMailRecords, err error) {
		if err != nil {
			records = &sdk.SidecarMailRecords{Message: err.Error()}
		}
		answers <- records
	}))
	select {
	case records := <-answers:
		if !records.Ok {
			t.Fatalf("%s in the app: %s (%s)", what, records.Message, records.Code)
		}
		return records
	case <-ctx.Done():
		t.Fatalf("%s in the app: %v", what, ctx.Err())
		return nil
	}
}

// What the app shows of domain, whose SidecarMailDomain is nil where it lists none.
func (self *userMaildnsApp) view(ctx context.Context, t testing.TB, domain string) *userMaildnsView {
	t.Helper()
	records := self.records(ctx, t, "the mail records", func(mail *sdk.SidecarMail, callback sdk.SidecarMailRecordsCallback) {
		mail.GetMailRecords(false, callback)
	})
	view := &userMaildnsView{records: map[string]*sdk.SidecarMailRecord{}}
	for index := range records.Fixes.Len() {
		view.fixes = append(view.fixes, records.Fixes.Get(index))
	}
	for index := range records.Domains.Len() {
		listed := records.Domains.Get(index)
		if listed.Domain != domain {
			continue
		}
		view.SidecarMailDomain = listed
		for recordIndex := range listed.Records.Len() {
			record := listed.Records.Get(recordIndex)
			view.records[record.Type+" "+strings.TrimSuffix(record.Owner, ".")] = record
		}
	}
	return view
}

// The person presses Fix: the app shows what it would change, and changes that much once they approve it. It returns what
// was shown.
func (self *userMaildnsApp) pressFix(ctx context.Context, t testing.TB) []string {
	t.Helper()
	shown := self.records(ctx, t, "what Fix would change", func(mail *sdk.SidecarMail, callback sdk.SidecarMailRecordsCallback) {
		mail.FixMailRecords(true, callback)
	})
	fixes := []string{}
	for index := range shown.Fixes.Len() {
		fixes = append(fixes, shown.Fixes.Get(index))
	}
	if shown.CanApply {
		self.records(ctx, t, "Fix", func(mail *sdk.SidecarMail, callback sdk.SidecarMailRecordsCallback) {
			mail.FixMailRecords(false, callback)
		})
	}
	return fixes
}

// The person presses Check now, the check runs once, and the app shows what it found.
func (self *userMaildnsApp) checkNow(ctx context.Context, t testing.TB, domain string) *userMaildnsView {
	t.Helper()
	// a press within a minute of the last starts nothing
	self.team.age(ctx, t, self.team.world.checkSettings().NowInterval)
	self.records(ctx, t, "Check now", func(mail *sdk.SidecarMail, callback sdk.SidecarMailRecordsCallback) {
		mail.CheckMailRecords(callback)
	})
	self.team.runCheck(ctx, t)
	return self.view(ctx, t, domain)
}

// What the app shows of domain once the check has seen what its DNS host changed and every cache's old answer has run
// out, before which a changed record only reads that it spreads.
func (self *userMaildnsApp) settled(ctx context.Context, t testing.TB, domain string) *userMaildnsView {
	t.Helper()
	self.checkNowAfter(ctx, t, self.team.world.settings.CacheLife, domain)
	return self.checkNowAfter(ctx, t, self.team.world.settings.CacheLife, domain)
}

// checkNow once by has passed since the last check.
func (self *userMaildnsApp) checkNowAfter(ctx context.Context, t testing.TB, by time.Duration, domain string) *userMaildnsView {
	t.Helper()
	self.team.age(ctx, t, by)
	return self.checkNow(ctx, t, domain)
}

// The check that comes by itself once by has passed, then what the app shows.
func (self *userMaildnsApp) after(ctx context.Context, t testing.TB, by time.Duration, domain string) *userMaildnsView {
	t.Helper()
	self.team.age(ctx, t, by)
	self.team.runCheck(ctx, t)
	return self.view(ctx, t, domain)
}

// A change of one mail domain, as the app's own screens ask for it: what it answered, decoded.
type userMaildnsChange struct {
	Ok       bool   `json:"ok"`
	Code     string `json:"code"`
	Message  string `json:"message"`
	Domain   string `json:"domain"`
	ApplyUrl string `json:"apply_url"`
	Provider string `json:"provider"`
	Records  []*struct {
		Owner string `json:"owner"`
		Type  string `json:"type"`
		Want  string `json:"want"`
		Have  string `json:"have"`
	} `json:"records"`

	// the review of a policy host
	State      string `json:"state"`
	Host       string `json:"host"`
	Owner      string `json:"owner"`
	Challenge  string `json:"challenge"`
	Disclosure string `json:"disclosure"`

	// a suggested step of the domain's own policy
	Current string `json:"current"`
	Next    string `json:"next"`
	Record  string `json:"record"`
}

// "<type> <owner>" of every record listed, sorted, the owner without its final dot.
func (self *userMaildnsChange) names() []string {
	names := []string{}
	for _, record := range self.Records {
		names = append(names, record.Type+" "+strings.TrimSuffix(record.Owner, "."))
	}
	slices.Sort(names)
	return names
}

// Asks the app for a change of the mail domain, and answers what it said.
func (self *userMaildnsApp) change(t testing.TB, request map[string]any) *userMaildnsChange {
	t.Helper()
	body, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	reply, err := self.phone.app.Team().ChangeMailDomain(self.memberId, string(body))
	if err != nil {
		t.Fatalf("the app's change %s: %v", body, err)
	}
	answer := &userMaildnsChange{}
	if err := json.Unmarshal([]byte(reply), answer); err != nil {
		t.Fatalf("the app's change %s answered %s: %v", body, reply, err)
	}
	return answer
}

// The person removes the domain from the Team in the app.
func (self *userMaildnsApp) removeDomain(t testing.TB, domain string) {
	t.Helper()
	body, err := json.Marshal(map[string]string{"domain": domain})
	if err != nil {
		t.Fatal(err)
	}
	reply, err := self.phone.app.Team().RemoveDomain(string(body))
	answer := &struct {
		Ok      bool   `json:"ok"`
		Message string `json:"message"`
	}{}
	if err != nil || json.Unmarshal([]byte(reply), answer) != nil || !answer.Ok {
		t.Fatalf("remove %s in the app: %s, %v", domain, reply, err)
	}
}

// Every value the app's rows of a domain hold as wanted.
func (self *userMaildnsView) wants() []string {
	wants := []string{}
	for _, record := range self.records {
		wants = append(wants, record.Want)
	}
	return wants
}

// The app asks for the records of groups: a signed request to approve at the DNS host, or records to copy.
func (self *userMaildnsApp) connect(t testing.TB, domain string, groups ...string) *userMaildnsChange {
	t.Helper()
	answer := self.change(t, map[string]any{"domain": domain, "groups": groups})
	if !answer.Ok {
		t.Fatalf("the app got no records of %v for %s: %s (%s)", groups, domain, answer.Message, answer.Code)
	}
	return answer
}

// Every admin event the Team's app lists, oldest first, as its action.
func (self *userMaildnsApp) adminActions(t testing.TB) []string {
	t.Helper()
	actions := []string{}
	after := int64(0)
	for {
		reply, err := self.phone.app.Team().AdminEvents(fmt.Sprintf(`{"after":%d}`, after))
		if err != nil {
			t.Fatalf("the app's admin events: %v", err)
		}
		page := &struct {
			Ok      bool   `json:"ok"`
			Message string `json:"message"`
			Events  []*struct {
				Seq    int64  `json:"seq"`
				Action string `json:"action"`
			} `json:"events"`
			More bool `json:"more"`
		}{}
		if err := json.Unmarshal([]byte(reply), page); err != nil || !page.Ok {
			t.Fatalf("the app's admin events answered %s: %v", reply, err)
		}
		for _, event := range page.Events {
			actions = append(actions, event.Action)
			after = max(after, event.Seq)
		}
		if !page.More || len(page.Events) == 0 {
			return actions
		}
	}
}

// How many of actions are action.
func userMaildnsCount(actions []string, action string) int {
	count := 0
	for _, each := range actions {
		if each == action {
			count++
		}
	}
	return count
}

// The checks' settings as the product ships them.
func (self *userMaildnsWorld) checkSettings() *model.MailDnsSettings {
	return model.DefaultMailDnsSettings()
}

// How long after a check the next comes by itself where the wait is delay: the domains are spread over a part of it.
func (self *userMaildnsWorld) comesAfter(delay time.Duration) time.Duration {
	check := self.checkSettings()
	return delay + time.Duration(check.JitterBuckets)*(delay/time.Duration(check.JitterScale))
}

// Time passes for the Team: each time the check keeps of it moves back by by, and past the life of an answer every
// resolver forgets what it held.
func (self *userMaildnsTeam) age(ctx context.Context, t testing.TB, by time.Duration) {
	t.Helper()
	ageUserMaildnsNetwork(ctx, t, self.team.NetworkId, by)
	if self.world.settings.CacheLife <= by {
		self.world.flush()
	}
}

// The times the check, the domains and their reports keep of one network, each by back.
func ageUserMaildnsNetwork(ctx context.Context, t testing.TB, networkId server.Id, by time.Duration) {
	t.Helper()
	if err := server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			for _, table := range []struct {
				name    string
				columns []string
			}{
				{name: "mail_dns_check", columns: []string{"first_fail_time", "last_check_time", "last_pass_time", "fixed_time", "grace_until", "depart_time"}},
				{name: "network_dns_zone", columns: []string{"mail_records_due", "mail_records_request"}},
				{name: "network_domain", columns: []string{"verify_time", "check_time", "fail_time", "mail_poll_until", "mail_delegation_time", "dmarc_since"}},
				{name: "network_dns_custom_host", columns: []string{"mail_policy_departure"}},
				{name: "mail_dns_observation", columns: []string{"checked_at"}},
				{name: "smtp_complaint", columns: []string{"arrival_time"}},
				{name: "smtp_dmarc_daily", columns: []string{"arrival_time"}},
			} {
				sets := []string{}
				for _, column := range table.columns {
					sets = append(sets, fmt.Sprintf("%s = %s - $2 * INTERVAL '1 millisecond'", column, column))
				}
				server.RaisePgResult(tx.Exec(ctx, "UPDATE "+table.name+" SET "+strings.Join(sets, ", ")+" WHERE network_id = $1", networkId, by.Milliseconds()))
			}
			// a report's day is a date, which moves by whole days
			server.RaisePgResult(tx.Exec(ctx, "UPDATE smtp_dmarc_daily SET day = day - $2::int WHERE network_id = $1", networkId, int64(by/(24*time.Hour))))
		})
	}); err != nil {
		t.Fatalf("pass %s for the Team's records: %v", by, err)
	}
}

// When the check last read any record of the Team's.
func (self *userMaildnsTeam) lastCheck(ctx context.Context, t testing.TB) time.Time {
	t.Helper()
	var last *time.Time
	if err := server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT max(last_check_time) FROM mail_dns_check WHERE network_id = $1`, self.team.NetworkId).Scan(&last))
		})
	}); err != nil {
		t.Fatalf("read the check's last time: %v", err)
	}
	if last == nil {
		return time.Time{}
	}
	return *last
}

// One pass of production's check, which must have found the Team due.
func (self *userMaildnsTeam) runCheck(ctx context.Context, t testing.TB) {
	t.Helper()
	before := self.lastCheck(ctx, t)
	if err := self.world.hosts.RunCheck(ctx, server.NowUtc()); err != nil {
		t.Fatalf("the check of mail records: %v", err)
	}
	if after := self.lastCheck(ctx, t); !after.After(before) {
		t.Fatalf("the check found the Team's records not due: last read %s, then %s", before, after)
	}
}

// One pass that comes before the Team is due, and reads nothing of it.
func (self *userMaildnsTeam) runEarlyCheck(ctx context.Context, t testing.TB) {
	t.Helper()
	before := self.lastCheck(ctx, t)
	if err := self.world.hosts.RunCheck(ctx, server.NowUtc()); err != nil {
		t.Fatalf("the check of mail records: %v", err)
	}
	if after := self.lastCheck(ctx, t); !after.Equal(before) {
		t.Fatalf("the check read the Team's records again before they were due: %s, then %s", before, after)
	}
}

// The Team's DNS console.
func (self *userMaildnsTeam) console(ctx context.Context, t testing.TB) *sidecar.NetworkDns {
	t.Helper()
	return userTeamDomainCall[sidecar.NetworkDns](t, ctx, self.world.World, http.MethodGet, "/network/dns", self.team.Owner.Root, nil)
}

// The Team's own domain at host, registered, proven and checked.
func (self *userMaildnsTeam) addDomain(ctx context.Context, t testing.TB, domain, host string) {
	t.Helper()
	if err := self.world.hosts.AddVerifiedDomain(ctx, self.team.Owner.Root, domain, host, sidecartest.FakeDnsHostZoneSettings{Signed: true}); err != nil {
		t.Fatal(err)
	}
}

// The Team's site at www.<domain>, mapped in its console and led to it at host. Only a device that publishes a site of
// the domain may hold the domain's account at the certificate authority, and the certificate of the domain's policy host
// is ordered under that account.
func (self *userMaildnsTeam) addSite(ctx context.Context, t testing.TB, domain string, host *sidecartest.FakeDnsHost) {
	t.Helper()
	console := self.console(ctx, t)
	index := slices.IndexFunc(console.CustomDomains, func(shown sidecar.DnsCustomDomain) bool { return shown.Domain == domain })
	if index < 0 || console.CustomDomains[index].AcmeChallengeTarget == "" {
		t.Fatalf("the console shows no challenge name for %s: %+v", domain, console.CustomDomains)
	}
	owner := self.world.stack.settings.TlsHost + "." + self.apex + "."
	mapped := userTeamDomainCall[sidecar.DnsCustomHostAnswer](t, ctx, self.world.World, http.MethodPost, "/network/dns/custom-host-add", self.team.Owner.Root,
		&sidecar.DnsCustomHostAddRequest{Host: "www." + domain, Owner: owner, Mode: sidecar.DnsCustomHostModeWeak, WeakDisclosureAccepted: true})
	if mapped.CustomHost == nil || mapped.CustomHost.State != sidecar.DnsCustomHostStateActive {
		t.Fatalf("the console mapped www.%s as %+v", domain, mapped.CustomHost)
	}
	for name, target := range map[string]string{"www": owner, "_acme-challenge.www": dns.Fqdn(console.CustomDomains[index].AcmeChallengeTarget)} {
		if err := host.AddRecord(domain, name, "CNAME", target); err != nil {
			t.Fatal(err)
		}
	}
}

// Claims the Team's name as its alias. api answers 503 until it has loaded the Team's standing, which the first claim
// asks for, so it is asked again until then.
func (self *userMaildnsTeam) claimAlias(ctx context.Context, t testing.TB, name string) (status int, answer *sidecar.DnsAliasAnswer) {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(ctx, self.world.settings.Timeout)
	defer cancel()
	for {
		status, body, err := self.world.T3().Api().Call(waitCtx, http.MethodPost, "/network/dns/alias-claim", self.team.Owner.Root, &sidecar.DnsAliasClaimRequest{Name: name})
		if err != nil {
			t.Fatalf("claim the alias %s: %v", name, err)
		}
		if status == http.StatusServiceUnavailable {
			select {
			case <-waitCtx.Done():
				t.Fatalf("api never loaded the standing a claim of %s asks for: %s", name, body)
			case <-time.After(self.world.settings.Interval):
			}
			continue
		}
		if status != http.StatusOK {
			return status, nil
		}
		answer = &sidecar.DnsAliasAnswer{}
		if err := json.Unmarshal(body, answer); err != nil {
			t.Fatalf("read the answer to the claim of %s: %v", name, err)
		}
		return status, answer
	}
}

// Another network takes over a domain that is at host already, as after a sale: it registers the domain, its owner
// replaces the ownership record at the DNS host, and api verifies it. unproven, which may be nil, runs between.
func (self *userMaildnsTeam) takeDomain(ctx context.Context, t testing.TB, domain string, host *sidecartest.FakeDnsHost, unproven func()) {
	t.Helper()
	args := &model.NetworkDomainArgs{Domain: domain}
	added := userTeamDomainCall[model.NetworkDomainResult](t, ctx, self.world.World, http.MethodPost, "/network/domain-add", self.team.Owner.Root, args)
	if added.Error != nil || added.Domain == nil || added.Domain.Verified || added.Domain.TxtValue == "" {
		t.Fatalf("register %s: %+v", domain, added)
	}
	if unproven != nil {
		unproven()
	}
	if err := host.ReplaceRecord(domain, dns.Fqdn(added.Domain.TxtName), "TXT", added.Domain.TxtValue); err != nil {
		t.Fatal(err)
	}
	self.world.flush()
	verified := userTeamDomainCall[model.NetworkDomainResult](t, ctx, self.world.World, http.MethodPost, "/network/domain-verify", self.team.Owner.Root, args)
	if verified.Error != nil || verified.Domain == nil || !verified.Domain.Verified {
		t.Fatalf("verify %s: %+v", domain, verified)
	}
}

// Adds the records an app listed to copy, by hand at host, but those whose "<type> <owner>" skip holds.
func (self *userMaildnsWorld) copyRecords(t testing.TB, host *sidecartest.FakeDnsHost, change *userMaildnsChange, skip ...string) {
	t.Helper()
	for _, record := range change.Records {
		if slices.Contains(skip, record.Type+" "+strings.TrimSuffix(record.Owner, ".")) {
			continue
		}
		for _, value := range strings.Split(record.Want, "\n") {
			if err := host.AddRecord(change.Domain, record.Owner, record.Type, value); err != nil {
				t.Fatalf("copy %s %s %q to the DNS host: %v", record.Owner, record.Type, value, err)
			}
		}
	}
}

// A device of the Team's that takes its mail and serves its policy host, holding the Team's own certificate.
type userMaildnsReceiver struct {
	device    *sidecart3.T3Device
	mail      *sidecar.MailClient
	publisher *dnsCertsPublisher
}

// Adds a device of the Team that receives its mail and serves its policy host.
func (self *userMaildnsTeam) addReceiver(ctx context.Context, t testing.TB, name string) *userMaildnsReceiver {
	t.Helper()
	world, stack := self.world, self.world.stack
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	check(world.VerifyNetwork(ctx, self.team.WorldNetwork, false, stack.settings.Tls))
	devices, err := self.team.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{Count: 1, Name: name, Settings: func(_ string, settings *sidecar.SidecarSettings) {
		settings.Tls.CertsResource = world.T3().Api().ServiceOrigin("certs")
	}})
	check(err)
	device := devices[0]
	check(self.team.AdmitMemberDevices(ctx, self.team.Owner, nil, devices))
	mailSettings, err := world.deviceMailSettings(device.Name, true, DefaultWorldMailSettings())
	check(err)
	// it asks to serve the policy host again soon after a certificate or an address was still on its way
	mailSettings.Receive.MtaSts.RetryInterval = time.Second
	_, err = device.Sidecar().MailWith(mailSettings)
	check(err)
	_, err = world.InstallApprovalGate(ctx, device)
	check(err)
	mail, err := world.StartMail(ctx, device, true, nil)
	check(err)
	_, err = world.AwaitMailReceiver(ctx, device, mail, nil)
	check(err)
	return &userMaildnsReceiver{device: device, mail: mail, publisher: certifyUserTeamDomainPublisher(t, ctx, stack, self.team.WorldNetwork, device)}
}

// A device of the Team's that takes its mail alone, on settings or the world's where nil. It has published its key's
// records soon after, and serves once they have been readable long enough.
func (self *userMaildnsTeam) addPlainReceiver(ctx context.Context, t testing.TB, name string, settings *WorldMailSettings) (*sidecart3.T3Device, *sidecar.MailClient) {
	t.Helper()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	devices, err := self.team.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{Count: 1, Name: name})
	check(err)
	check(self.team.AdmitMemberDevices(ctx, self.team.Owner, nil, devices))
	_, err = self.world.InstallApprovalGate(ctx, devices[0])
	check(err)
	mail, err := self.world.StartMail(ctx, devices[0], true, settings)
	check(err)
	return devices[0], mail
}

// Waits until the Team's receivers have published count keys.
func (self *userMaildnsTeam) awaitHostKeys(ctx context.Context, t testing.TB, count int) {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(ctx, self.world.settings.Timeout)
	defer cancel()
	for {
		published := 0
		if err := server.HandleError(func() {
			server.Db(waitCtx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(waitCtx, `SELECT count(*) FROM mail_host_key WHERE network_id = $1 AND state = $2`,
					self.team.NetworkId, string(model.MailHostKeyStatePublished)).Scan(&published))
			})
		}); err != nil {
			t.Fatalf("read the receivers' keys: %v", err)
		}
		if published == count {
			return
		}
		select {
		case <-waitCtx.Done():
			t.Fatalf("the Team's receivers published %d keys, not %d", published, count)
		case <-time.After(self.world.settings.Interval):
		}
	}
}

// An admin reviews the policy host in the app and agrees to it, and the receiver orders its certificate through the
// challenge name the domain's DNS host leads to URnetwork's.
func (self *userMaildnsApp) servePolicyHost(ctx context.Context, t testing.TB, receiver *userMaildnsReceiver, domain string) {
	t.Helper()
	// The app holds a review to the Team's configuration as it stood, and its own phone still files repos in its first
	// seconds. A review or an approval that a change overtakes answers session_changed or unavailable and changes nothing:
	// the admin reviews again, and nothing is approved yet.
	reviewBy := time.Now().Add(self.team.world.settings.Timeout)
	overtaken := func(answer *userMaildnsChange) bool {
		if answer.Code != "session_changed" && answer.Code != "unavailable" || !time.Now().Before(reviewBy) {
			return false
		}
		t.Logf("the Team's configuration moved during the review of %s's policy host (%s); Ana reviews it again", domain, answer.Message)
		select {
		case <-ctx.Done():
			return false
		case <-time.After(self.team.world.settings.Interval):
			return true
		}
	}
	for {
		review := self.change(t, map[string]any{"domain": domain, "mail_policy": "preview"})
		if overtaken(review) {
			continue
		}
		if !review.Ok || review.State != "review" || review.Challenge == "" || review.Disclosure == "" ||
			strings.TrimSuffix(review.Host, ".") != "mta-sts."+domain || strings.TrimSuffix(review.Owner, ".") != "mta-sts."+self.team.apex {
			t.Fatalf("the app's review of %s's policy host: %+v", domain, review)
		}
		approved := self.change(t, map[string]any{
			"domain": domain, "mail_policy": "accept", "host": review.Host, "owner": review.Owner, "challenge": review.Challenge, "accepted": true,
		})
		if overtaken(approved) {
			continue
		}
		if !approved.Ok || approved.State != "approved" {
			t.Fatalf("the app's approval of %s's policy host: %+v", domain, approved)
		}
		break
	}
	self.team.world.routeCustomHosts(ctx, t)
	stack := self.team.world.stack
	ctx, cancel := context.WithTimeout(ctx, stack.settings.OrderTimeout)
	defer cancel()
	orderer, _ := newUserTeamDomainOrderer(t, ctx, stack, receiver.publisher, self.team.team.Owner.MemberId, domain)
	issueUserTeamDomainLeaf(t, ctx, stack, receiver.publisher, orderer, "mta-sts."+domain)
}

// The site's router takes the newest map of the customers' names and reports it, as lbmap and the edges' probes do, and
// goes on with it until the world closes: a router that says nothing for two minutes leads no name (DESIGN 13.4), and a
// domain that leaves then keeps no policy host. The world stands in for the router with a relay, which has no map, and no
// device orders the certificate of a policy host, nor serves it, before every router leads its name to the edges.
func (self *userMaildnsWorld) routeCustomHosts(ctx context.Context, t testing.TB) {
	t.Helper()
	hosts, judgment, err := self.reportCustomHosts(ctx)
	if err != nil {
		t.Fatalf("the router's map of the customers' names: %v", err)
	}
	if hosts == nil || len(hosts.Hosts) == 0 {
		t.Fatal("the router's map holds none of the customers' names")
	}
	if !judgment.Ready[hosts.Version] {
		t.Fatalf("the router's map %d is not in use: %+v, waiting for %v", hosts.Version, judgment.Ready, judgment.Pending[hosts.Version])
	}
	if self.routed {
		return
	}
	self.routed = true
	settings := dnsservice.DefaultDnsSettings()
	interval := time.Duration(settings.Map.HoldSeconds) * time.Second
	routeCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	ended := make(chan struct{})
	self.closes = append(self.closes, func() {
		cancel()
		<-ended
	})
	go func() {
		defer close(ended)
		for {
			select {
			case <-routeCtx.Done():
				return
			case <-time.After(interval):
			}
			if _, _, err := self.reportCustomHosts(routeCtx); err != nil && routeCtx.Err() == nil {
				t.Logf("the router's map of the customers' names was not reported: %v", err)
			}
		}
	}()
}

// One round of the router: it loads the newest map, reports it for each of its interfaces with the edges' probes passed,
// and the dns API judges by that which names lead to the edges. It returns the map and the judgment, nil before any map.
func (self *userMaildnsWorld) reportCustomHosts(ctx context.Context) (hosts *dnsservice.DnsCustomHostMap, judgment *dnsservice.DnsMapJudgment, returnErr error) {
	root, settings := self.dnssec.root, dnsservice.DefaultDnsSettings()
	// the interfaces of the dns API's own inventory: it removes the reports of any other at its next round
	routers := []string{}
	for _, lbInterface := range self.lbInterfaces() {
		routers = append(routers, lbInterface.Name)
	}
	if err := server.HandleError(func() {
		server.Raise(model.SyncDnsCustomHostMapInterfaces(ctx, routers))
		var err error
		hosts, err = model.GetDnsCustomHostMap(ctx, root)
		server.Raise(err)
		if hosts == nil {
			return
		}
		now := server.NowUtc()
		probes := &dnsservice.DnsRouteProbeReport{Format: dnsservice.DnsFormat}
		for _, router := range routers {
			server.Raise(model.RecordDnsCustomHostMapReportForRoot(ctx, root, &dnsservice.DnsCustomHostMapReport{
				Format: dnsservice.DnsFormat, Interface: router, Version: hosts.Version, Digest: hosts.Digest,
				Master: &dnsservice.DnsMapMaster{Pid: 100, StartTimeMillis: 1}, Added: hosts.Hosts,
			}, now, settings.Probe.RouteHostCount, settings.Map.ReportHostMaxCount))
			probed := dnsservice.DnsRouteProbeResult{
				Name: router, Version: hosts.Version, ProbeName: dnsservice.DnsCustomHostMapProbeName(hosts.Digest), ProbePassed: true,
			}
			for _, host := range hosts.Hosts {
				probed.Hosts = append(probed.Hosts, dnsservice.DnsRouteProbeHost{Host: host, Passed: true})
			}
			probes.Interfaces = append(probes.Interfaces, probed)
		}
		server.Raise(model.RecordDnsRouteProbes(ctx, probes, now))
		state, err := model.GetDnsCustomHostMapState(ctx, root)
		server.Raise(err)
		judgment = settings.Map.Judge(state, now)
		server.Raise(model.SetDnsCustomHostReadiness(ctx, root, judgment.Ready, now))
	}); err != nil {
		return nil, nil, fmt.Errorf("%v", err)
	}
	return hosts, judgment, nil
}

// Fetches domain's MTA-STS policy as a mail server outside does: its own address lookup, HTTPS to the policy host at
// that address and the certificate checked against the public roots.
func (self *userMaildnsWorld) fetchPolicy(ctx context.Context, domain string) (string, error) {
	var transport http.RoundTripper
	self.hosts.NewMta(netip.MustParseAddrPort("198.51.100.26:40026"), func(settings *sidecartest.RetryingMtaSettings) { transport = settings.PolicyTransport })
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://mta-sts."+domain+"/.well-known/mta-sts.txt", nil)
	if err != nil {
		return "", err
	}
	reply, err := transport.RoundTrip(request)
	if err != nil {
		return "", err
	}
	defer reply.Body.Close()
	body, err := io.ReadAll(io.LimitReader(reply.Body, 64*1024))
	if err != nil {
		return "", err
	}
	if reply.StatusCode != http.StatusOK {
		return "", fmt.Errorf("the policy host answered %s", reply.Status)
	}
	return string(body), nil
}

// Waits until domain's policy host answers what want accepts, and returns it. The sockets service lets a receiver answer for
// a customer's name at the heartbeat after it has read the network's certificates again, which it keeps for a minute.
func (self *userMaildnsWorld) awaitPolicy(ctx context.Context, t testing.TB, domain string, want func(policy string, err error) bool) string {
	t.Helper()
	reread := socketsservice.DefaultTlsNamespaceSettings().FactsRefreshInterval + 2*sidecar.DefaultSidecarSettings().Sockets.HeartbeatInterval
	waitCtx, cancel := context.WithTimeout(ctx, reread+self.settings.Timeout)
	defer cancel()
	for {
		policy, err := self.fetchPolicy(waitCtx, domain)
		if want(policy, err) {
			return policy
		}
		select {
		case <-waitCtx.Done():
			t.Fatalf("%s's policy host last answered %q, %v", domain, policy, err)
		case <-time.After(self.settings.Interval):
		}
	}
}

// The lines of an MTA-STS policy, in order.
func userMaildnsPolicyLines(policy string) []string {
	return strings.Split(strings.TrimSuffix(policy, "\r\n"), "\r\n")
}

// Every value the record rows, links and policies of one network may name under URnetwork's root is under that
// network's own label or its own challenge name; those that are not.
func (self *userMaildnsTeam) foreignNames(acmeTarget string, values ...string) []string {
	root := strings.TrimSuffix(self.world.dnssec.root, ".")
	shared := []string{"ns1." + root, "ns2." + root, "_spf." + root}
	foreign := []string{}
	for _, value := range values {
		for _, field := range strings.FieldsFunc(value, func(r rune) bool { return strings.ContainsRune(" \t\n\r;,=:@\"", r) }) {
			name := strings.TrimSuffix(strings.ToLower(field), ".")
			if name != root && !strings.HasSuffix(name, "."+root) {
				continue
			}
			if name != self.apex && !strings.HasSuffix(name, "."+self.apex) && name != strings.TrimSuffix(strings.ToLower(acmeTarget), ".") && !slices.Contains(shared, name) {
				foreign = append(foreign, name)
			}
		}
	}
	return foreign
}

// Makes the Team's laptop send its mail itself, on a stand-in for its prover's hardware, and ask soon again after a
// name or a peer that did not answer yet. adjust, which may be nil, has the last word on its sender.
func userMaildnsSends(adjust func(sender *sidecar.SmtpSenderSettings)) func(*WorldTeamSettings) {
	return func(settings *WorldTeamSettings) {
		settings.OwnerDeviceSettings = func(_ string, device *sidecar.SidecarSettings) {
			measure := defaultWorldSmokeMailSettings().Prover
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
			if adjust != nil {
				adjust(sender)
			}
		}
	}
}

// The world a Team sends from: smtpedge, whose verifier follows the stand-in prover's script.
func userMaildnsSendWorld(settings *WorldSettings) {
	settings.SmtpFixtureVerifier = func(context.Context) sidecar.SmtpProofVerifier {
		return sidecartest.NewFakeSmtpProofVerifier(&sidecartest.FakeSmtpProofScript{HoldAfterClientRecords: 3, MailForwardedAtClientRecord: 5})
	}
}

// The laptop's sender reads names as every device of the world does, through the world's own resolver.
func (self *userMaildnsWorld) sendSettings(t testing.TB) func(*sidecar.MailSettings) {
	t.Helper()
	anchors, err := self.dnssec.Anchors()
	if err != nil {
		t.Fatal(err)
	}
	return func(settings *sidecar.MailSettings) {
		settings.Send.ResolverFactory = func() (*sidecar.MailSenderResolver, error) {
			return &sidecar.MailSenderResolver{Doh: self.dnssec, Anchors: anchors, DialAuthority: self.dnssec.DialAuthority}, nil
		}
	}
}

// Opens the Team's address localPart, which the laptop's person agrees to there, as to each message it sends.
func (self *userMaildnsTeam) openSender(ctx context.Context, t testing.TB, localPart string) {
	t.Helper()
	if _, err := self.world.InstallDeviceGate(ctx, self.laptop, sidecar.SidecarActionAliasCreate, sidecar.SidecarActionMail); err != nil {
		t.Fatal(err)
	}
	alias, err := self.mail.CreateAlias(ctx, &sidecar.MailAliasCreateArgs{LocalPart: localPart})
	if err != nil || alias == nil || !alias.Known {
		t.Fatalf("the Team's address %s did not open: %+v, %v", localPart, alias, err)
	}
	if err := self.world.AwaitSockets(ctx, self.laptop, nil); err != nil {
		t.Fatal(err)
	}
}

// A message as the correspondent's server took it, and the selector its signature by the sending domain names.
type userMaildnsDelivery struct {
	sender   string
	message  []byte
	selector string
}

// Sends a message from an address of the Team to an outside mailbox.
func (self *userMaildnsTeam) send(ctx context.Context, t testing.TB, from, subject string) sidecar.Id {
	t.Helper()
	sent, err := self.mail.Send(ctx, &sidecar.MailSendArgs{
		From: from, To: []string{self.world.dnssec.sender.Address("orders")}, Subject: subject, Text: "The parcel leaves on Thursday.",
	})
	if err != nil {
		t.Fatalf("send %q from %s: %v", subject, from, err)
	}
	return sent.SendId
}

// How the send stands, or nil while it says nothing yet.
func (self *userMaildnsTeam) sendOutcome(ctx context.Context, t testing.TB, sendId sidecar.Id) *sidecar.SmtpDomainOutcome {
	t.Helper()
	result, err := self.mail.SendResult(ctx, sendId)
	if err != nil {
		t.Fatalf("read the send's result: %v", err)
	}
	if result == nil || len(result.Domains) == 0 {
		return nil
	}
	return result.Domains[0]
}

// Waits until the correspondent's server has taken the send, once.
func (self *userMaildnsTeam) awaitDelivery(ctx context.Context, t testing.TB, sendId sidecar.Id, from, subject string) *userMaildnsDelivery {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(ctx, self.world.settings.Timeout)
	defer cancel()
	var outcome *sidecar.SmtpDomainOutcome
	for outcome == nil || outcome.Outcome != sidecar.SmtpOutcomeSent {
		outcome = self.sendOutcome(ctx, t, sendId)
		if outcome != nil && outcome.Outcome == sidecar.SmtpOutcomeSent {
			break
		}
		select {
		case <-waitCtx.Done():
			t.Fatalf("%q from %s stayed at %+v: %v", subject, from, outcome, waitCtx.Err())
		case <-time.After(self.world.settings.Interval):
		}
	}
	found := []*userMaildnsDelivery{}
	for _, transaction := range self.world.dnssec.sender.Mx().Transactions() {
		if bytes.Contains(transaction.Message, []byte("Subject: "+subject+"\r\n")) {
			found = append(found, &userMaildnsDelivery{sender: strings.Trim(transaction.Sender, "<>"), message: transaction.Message})
		}
	}
	if len(found) != 1 {
		t.Fatalf("the correspondent's server took %q %d times", subject, len(found))
	}
	_, domain, _ := strings.Cut(from, "@")
	found[0].selector = userMaildnsSelectorOf(found[0].message, domain)
	if found[0].selector == "" {
		t.Fatalf("%q carries no signature of %s:\n%s", subject, domain, found[0].message)
	}
	return found[0]
}

// The s= of the message's DKIM signature by domain, or nothing.
func userMaildnsSelectorOf(message []byte, domain string) string {
	head, _, _ := strings.Cut(string(message), "\r\n\r\n")
	head = strings.NewReplacer("\r\n ", " ", "\r\n\t", " ").Replace(head)
	for _, line := range strings.Split(head, "\r\n") {
		name, value, _ := strings.Cut(line, ":")
		if !strings.EqualFold(name, "DKIM-Signature") {
			continue
		}
		tags := map[string]string{}
		for _, field := range strings.Split(value, ";") {
			tag, tagValue, _ := strings.Cut(strings.TrimSpace(field), "=")
			tags[strings.TrimSpace(tag)] = strings.TrimSpace(tagValue)
		}
		if tags["d"] == domain {
			return tags["s"]
		}
	}
	return ""
}

// The correspondent judges the message by the records anyone reads for its domain: signed by the domain it says it is
// from, and passing that domain's own policy.
func (self *userMaildnsWorld) judge(ctx context.Context, t testing.TB, delivery *userMaildnsDelivery, domain string) {
	t.Helper()
	verdict, err := self.hosts.NewReceiver(sidecartest.DmarcRfc9989, nil).Judge(ctx, &sidecartest.DmarcMail{
		Source: netip.MustParseAddr("203.0.113.25"), Helo: "mail.outbound.example", MailFrom: delivery.sender, Message: delivery.message,
	})
	if err != nil || verdict.Discovery == nil || verdict.Discovery.AuthorDomain != domain || !verdict.DkimAligned || !verdict.Pass || verdict.Temporary {
		t.Fatalf("the correspondent does not find the message %s's own: %+v, %v", domain, verdict, err)
	}
}
