//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The world of the managed DMARC cases, MAILDNS-19 to MAILDNS-23 (user_maildns_managed_test.go): the Team acme, whose
// people read DNS setup in the app and change it at their DNS hosts, the world's own dns edge behind those hosts, and
// receivers of acme's mail whose daily aggregates reach the platform listener over SMTP.
//
// Time. The ramp counts days that no case waits for, and api, the devices and the edge all read real time, so a day
// passes by moving what the server keeps of the Team's mail records back by one: when each thing was chosen, checked,
// failed and reported. The check then runs at the present and finds a month behind it. A resolver's answers and the
// check's own schedule age with it. The audit trail stays as it was written, since its rows are chained.

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/dnsservice"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
)

const (
	maildnsManagedAcme = "acme.example"
	maildnsManagedLabs = "acme-labs.example"
	// where the Team already had its reports sent
	maildnsManagedAcmeReports = "dmarc@acme.example"
	// The platform's report host, in a domain of the operators' own beside the root's.
	maildnsManagedReportHost = "rpt.reports.example"

	maildnsManagedDay = 24 * time.Hour
	// What each provider writes in the mail of its reports.
	maildnsManagedReportText = "Questions about this report reach Dorothea at the postmaster desk."
)

// The times and services of a case about a domain whose mail records URnetwork manages.
type maildnsManagedSettings struct {
	CaseTimeout time.Duration
	// how long a resolver may keep an answer of a customer's DNS host, and a little more
	CacheLife time.Duration
	// how long api makes a second Check now wait
	CheckNowInterval time.Duration
	// The most a daily check, and an hourly one, comes after its time: a twentieth of the wait.
	DailyJitter time.Duration
	RetryJitter time.Duration
	// The reports sent at a time: half the 8 sessions the mail edge takes from one sender's network, since a session that
	// ended can still count as the next one opens.
	DeliveryCount int
	// how often a watched domain's policy is read
	WatchInterval time.Duration
	// the reporters beside the world's own internet sender
	ReporterDomains []string
	// the people beside Ana, the Owner: "ben", an Admin, and "cleo", a Member
	People []string
}

// The values the cases run with.
func defaultMaildnsManagedSettings() *maildnsManagedSettings {
	return &maildnsManagedSettings{
		CaseTimeout:      9 * time.Minute,
		CacheLife:        6 * time.Minute,
		CheckNowInterval: time.Minute,
		DailyJitter:      72 * time.Minute,
		RetryJitter:      3 * time.Minute,
		DeliveryCount:    4,
		WatchInterval:    50 * time.Millisecond,
		ReporterDomains:  []string{"mailbox-two.example", "mailbox-three.example"},
	}
}

// One person of the Team, at the app on a device of theirs.
type maildnsManagedPerson struct {
	name string
	// nil in a network of their own
	member *WorldTeamMember
	space  *sdk.NetworkSpace
	phone  *userSdkPhone
	// how often the app was told of an approval or a DNS alarm, which a person answers
	askedCount atomic.Int64
}

// A network whose mail records URnetwork manages at the customer's DNS host, with the people who may change them.
type maildnsManaged struct {
	settings *maildnsManagedSettings
	run      *safeQualification
	world    *World
	hosts    *WorldDnsHosts
	// the network whose domains these are, and "Bearer <jwt>" of its owner
	networkId server.Id
	root      string
	// nil where the network is one person's own
	team *WorldTeam
	ana  *maildnsManagedPerson
	ben  *maildnsManagedPerson
	cleo *maildnsManagedPerson
	// <report token>@<report host>
	reportAddress string
	reporters     []*sidecartest.MailReportsFeed
	reportCount   int
	// reads the domains' policies as a receiver that keeps no answer
	receiver *sidecartest.DmarcReceiver
	// each managed domain's record under the Team's label
	domainOwners map[string]string
	// Time passes without the label's own MTA-STS policy, whose id is the time of its last change: moved, the published
	// record would read as one to repair.
	keepsPolicyId bool
	// the UTC day the reports' days are counted back from
	today time.Time
	// the time that passed, and how many of its days a report was asked for (takeDays)
	passed        time.Duration
	takenDayCount int
}

// Runs one managed DMARC case on hosted: its world, its story, then its close.
func runMaildnsManaged(t *testing.T, caseId string, settings *maildnsManagedSettings, story func(ctx context.Context, t testing.TB, acme *maildnsManaged)) {
	requireUserSdkFixture(t)
	run := newSafeQualification(t, caseId, "hosted", 1)
	t.Cleanup(func() { run.report(t) })
	closing := newCaseClose(t, caseId, nil)
	closing.leaveOut("each step counts the writes of managed records in the zone's journal, which one step moves by one", sidecartest.CaseCheckOnce)
	closing.leaveOut("managing a policy, its checks and the reports it reads draw on no balance", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case changes no signed configuration, and reads the Team's admin events itself", sidecartest.CaseCheckRecord)
	closing.leaveOut("the case holds each view the app reads to the state, the policy and the history it names", sidecartest.CaseCheckScreen)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, closing.join, settings.configureWorld)
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), settings.CaseTimeout)
		defer cancel()
		acme := &maildnsManaged{settings: settings, run: run, world: world, domainOwners: map[string]string{}}
		defer acme.close(t)
		// the report host reads the counts of a report and seals its mail (DESIGN §14.8, D-SMTP-23), so nothing of the
		// servers' may hold what a provider wrote beside them
		const reportText = "the text of a report's mail"
		closing.Plant(closing.currentCapture(), reportText, maildnsManagedReportText)
		closing.settings.Privacy.UnshownKindReasons[reportText] = "a provider sends it to the report host, and the apps show what the reports count"
		acme.open(ctx, t)
		story(ctx, t, acme)
		if acme.reportCount == 0 {
			t.Fatal("no report reached the report host, so the close looks for a text nobody sent")
		}
		closing.finish(ctx, t)
	})
}

// A world with the mail and DNS blocks, dns.yml's custom domains on, and a report host outside the root, whose
// authorization the operators' own DNS host publishes.
func (self *maildnsManagedSettings) configureWorld(settings *WorldSettings) {
	settings.NetworkCount = 0
	settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockMxedge, WorldBlockMxedgePlatform, WorldBlockDns, WorldBlockDnsedge}
	settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
	// the check reads each mx host's A and AAAA
	settings.LbIpv6Router = true
	hosts := *settings.Hosts
	hosts.CaseTimeout = self.CaseTimeout
	hosts.MxReportHost, hosts.SmtpReportHost = maildnsManagedReportHost, maildnsManagedReportHost
	hosts.DnsNsGlue = map[string][]string{"ns1": {"192.0.2.53", "2001:db8::53"}, "ns2": {"198.51.100.53", "2001:db8:1::53"}}
	settings.Hosts = &hosts
	settings.AdjustDns = func(dnsSettings *dnsservice.DnsSettings) {
		for _, records := range dnsSettings.RootRecords {
			records.ReportMx = maildnsManagedReportHost + "."
		}
		// the switch dns.yml turns on with custom domains' mail
		dnsSettings.Delegated.Enabled = true
	}
}

// Opens the Team, its mail, its people's apps, the DNS hosts and the reporters.
func (self *maildnsManaged) open(ctx context.Context, t testing.TB) {
	t.Helper()
	var err error
	if self.hosts, err = self.world.StartDnsHosts(nil); err != nil {
		t.Fatal(err)
	}
	teamSettings := DefaultWorldTeamSettings()
	teamSettings.Name = "acme"
	teamSettings.OwnerDeviceCount = 1
	teamSettings.Tags = nil
	teamSettings.Grants = defaultWorldSmokeMailSettings().AclGrants
	teamSettings.SidecarLimits["config_bases_per_min"] = 6000
	if self.team, err = self.world.AddTeamNetwork(ctx, teamSettings); err != nil {
		t.Fatal(err)
	}
	self.networkId, self.root = self.team.NetworkId, self.team.Owner.Root
	laptop := self.team.Owner.Devices()[0]
	mail, err := self.world.StartMail(ctx, laptop, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := self.world.EnableMail(ctx, laptop, mail, nil); err != nil {
		t.Fatal(err)
	}
	self.ana = self.openPerson(ctx, t, "ana", self.team.Owner.Root, laptop)
	self.ana.member = self.team.Owner
	for _, name := range self.settings.People {
		role, person := bridge.MemberRole_MEMBER_ROLE_MEMBER, &self.cleo
		if name == "ben" {
			role, person = bridge.MemberRole_MEMBER_ROLE_ADMIN, &self.ben
		}
		member, device := enrollUserTeam4Member(ctx, t, self.world, self.team, laptop, name, role)
		if role == bridge.MemberRole_MEMBER_ROLE_ADMIN {
			if _, err := self.team.SetAdmins(ctx, laptop, []*WorldTeamMember{member}); err != nil {
				t.Fatalf("make %s an Admin: %v", name, err)
			}
			if err := self.team.AwaitServerRole(ctx, member, model.NetworkMemberRoleAdmin); err != nil {
				t.Fatal(err)
			}
		}
		*person = self.openPerson(ctx, t, name, member.Root, device)
		(*person).member = member
	}
	self.openOutside(ctx, t)
}

// The parties outside URnetwork: who reports the domains' mail to the network's own address, and a receiver of it.
func (self *maildnsManaged) openOutside(ctx context.Context, t testing.TB) {
	t.Helper()
	token, err := worldNetworkReportToken(ctx, self.networkId, self.world.dnssec.root)
	if err != nil {
		t.Fatal(err)
	}
	self.reportAddress = token + "@" + maildnsManagedReportHost
	self.openReporters(t)
	self.receiver = self.hosts.NewReceiver(sidecartest.DmarcRfc9989, func(settings *sidecartest.DmarcReceiverSettings) {
		settings.Resolve = self.hosts.Internet().Resolver(worldDnsDeviceResolver).Resolve
	})
	self.today = maildnsManagedUtcDay()
}

// Closes each person's phone and space.
func (self *maildnsManaged) close(t testing.TB) {
	for _, person := range []*maildnsManagedPerson{self.cleo, self.ben, self.ana} {
		if person != nil {
			person.phone.close(t)
			person.space.Close()
		}
	}
}

// name's app on a new device their first one admits, signed in to the network with their credential.
func (self *maildnsManaged) openPerson(ctx context.Context, t testing.TB, name string, credential string, device *sidecart3.T3Device) *maildnsManagedPerson {
	t.Helper()
	root := strings.TrimPrefix(credential, "Bearer ")
	space := newUserStart5EntryPhoneSpace(t, self.world)
	person := &maildnsManagedPerson{name: name, space: space}
	person.phone = openUserSdkPhoneWithRoot(ctx, t, space, root, sdk.SidecarComponentEvs, sdk.SidecarComponentMail)
	// the device registered with this space; the person's sign-in is what the Team's routes take
	space.GetApi().SetByJwt(root)
	person.phone.app.Team().SetApi(space.GetApi())
	userFindAdmitPhone(ctx, t, device, person.phone.app)
	subscription := person.phone.app.AddEventListener(userSdkEventListener(func(event *sdk.SidecarEvent) {
		switch sidecar.SidecarEventKind(event.Kind) {
		case sidecar.SidecarEventApprovalPending, sidecar.SidecarEventDnsAlarm:
			person.askedCount.Add(1)
		}
	}))
	t.Cleanup(subscription.Close)

	person.awaitRecords(ctx, t)
	return person
}

// Waits until the person's app reads the network's mail records: its mail binds once the device's admission stands,
// with no event for it.
func (self *maildnsManagedPerson) awaitRecords(ctx context.Context, t testing.TB) {
	t.Helper()
	mailSettings := DefaultWorldMailSettings()
	bindCtx, cancel := context.WithTimeout(ctx, mailSettings.Timeout)
	defer cancel()
	for {
		answer := self.readRecords(bindCtx, t, self.phone.app.GetMail().GetMailRecords)
		if answer.Ok {
			return
		}
		select {
		case <-bindCtx.Done():
			t.Fatalf("%s's app never read the network's mail records: %s (%s)", self.name, answer.Message, answer.Code)
		case <-time.After(mailSettings.RetryInterval):
		}
	}
}

// The world's internet sender and the settings' others, each a mailbox provider at its own domain that signs what it
// sends to a policy's report address.
func (self *maildnsManaged) openReporters(t testing.TB) {
	t.Helper()
	delivery := defaultMailReportSealSettings()
	self.reporters = []*sidecartest.MailReportsFeed{openWorldMailReports(t, self.world, delivery)}
	internet := self.hosts.Internet()
	attempts := &sync.RWMutex{}
	for _, domain := range self.settings.ReporterDomains {
		feed := sidecartest.NewMailReportsFeed(&sidecartest.MailReportsFeedArgs{
			Domain: domain,
			Deliver: func(ctx context.Context, recipient string, raw []byte) error {
				return mailReportAwaitDelivery(ctx, self.world, delivery, attempts, recipient, raw)
			},
		})
		if err := internet.AddDomain(domain, WorldDnsHostPlain, sidecartest.FakeDnsHostZoneSettings{Signed: true}); err != nil {
			t.Fatal(err)
		}
		name, record := feed.DkimRecord()
		if err := internet.Host(WorldDnsHostPlain).AddRecord(domain, dns.Fqdn(name), "TXT", record); err != nil {
			t.Fatal(err)
		}
		self.reporters = append(self.reporters, feed)
	}
}

// Verifies domain for the Team at host, with the DMARC record it has already, if any.
func (self *maildnsManaged) addDomain(ctx context.Context, t testing.TB, domain string, host string, policy string) {
	t.Helper()
	if err := self.hosts.AddVerifiedDomain(ctx, self.root, domain, host, sidecartest.FakeDnsHostZoneSettings{Signed: true}); err != nil {
		t.Fatal(err)
	}
	if policy == "" {
		return
	}
	if err := self.hosts.Internet().Host(host).AddRecord(domain, "_dmarc."+domain+".", "TXT", policy); err != nil {
		t.Fatal(err)
	}
}

// Lets a func take the app's answer about the mail records.
type maildnsManagedRecordsCallback func(records *sdk.SidecarMailRecords, err error)

// Hands the records to the function.
func (self maildnsManagedRecordsCallback) Result(records *sdk.SidecarMailRecords, err error) {
	self(records, err)
}

// One answer of the app's mail records.
func (self *maildnsManagedPerson) readRecords(ctx context.Context, t testing.TB, read func(check bool, callback sdk.SidecarMailRecordsCallback)) *sdk.SidecarMailRecords {
	t.Helper()
	answers := make(chan *sdk.SidecarMailRecords, 1)
	read(false, maildnsManagedRecordsCallback(func(records *sdk.SidecarMailRecords, err error) {
		if err != nil {
			records = &sdk.SidecarMailRecords{Message: err.Error()}
		}
		answers <- records
	}))
	select {
	case records := <-answers:
		return records
	case <-ctx.Done():
		t.Fatalf("%s's app gave no mail records: %v", self.name, ctx.Err())
		return nil
	}
}

// The Team's mail domains as the person's app shows them now.
func (self *maildnsManagedPerson) records(ctx context.Context, t testing.TB) *sdk.SidecarMailRecords {
	t.Helper()
	records := self.readRecords(ctx, t, self.phone.app.GetMail().GetMailRecords)
	if !records.Ok {
		t.Fatalf("%s's app reads no mail records: %s (%s)", self.name, records.Message, records.Code)
	}
	return records
}

// domain's card in the person's app, or nil.
func (self *maildnsManagedPerson) card(ctx context.Context, t testing.TB, domain string) *maildnsManagedCard {
	t.Helper()
	records := self.records(ctx, t)
	for i := range records.Domains.Len() {
		if item := records.Domains.Get(i); item.Domain == domain {
			return &maildnsManagedCard{SidecarMailDomain: item, reader: self.name}
		}
	}
	return nil
}

// domain's card, which the person's app must show.
func (self *maildnsManagedPerson) wantCard(ctx context.Context, t testing.TB, domain string) *maildnsManagedCard {
	t.Helper()
	card := self.card(ctx, t, domain)
	if card == nil {
		t.Fatalf("%s's app shows no %s", self.name, domain)
	}
	return card
}

// One domain as an app shows it.
type maildnsManagedCard struct {
	*sdk.SidecarMailDomain
	reader string
}

// The domain's _dmarc row, of whichever type is expected there.
func (self *maildnsManagedCard) dmarc() *sdk.SidecarMailRecord {
	var row *sdk.SidecarMailRecord
	for i := range self.Records.Len() {
		record := self.Records.Get(i)
		// a change shows the record it asks for beside the one the last check read
		if record.Owner == "_dmarc."+self.Domain+"." && (row == nil || record.State == "propagating") {
			row = record
		}
	}
	return row
}

// The actions of the domain's history, newest first.
func (self *maildnsManagedCard) actions() []string {
	// what the checks read is in the same list, each change as check.<state>
	return slices.DeleteFunc(self.lines(), func(action string) bool { return strings.HasPrefix(action, "check.") })
}

// The newest action of the domain's history, or "" where the card shows none.
func (self *maildnsManagedCard) newest() string {
	if actions := self.actions(); 0 < len(actions) {
		return actions[0]
	}
	return ""
}

// Every line of the domain's history, newest first.
func (self *maildnsManagedCard) lines() []string {
	lines := []string{}
	for i := range self.History.Len() {
		lines = append(lines, self.History.Get(i).Action)
	}
	return lines
}

// The card as text, for a failure's words.
func (self *maildnsManagedCard) String() string {
	text := fmt.Sprintf("%s in %s's app: management %q, stage %q, hold %q, prompt %q, departed %d, history %v",
		self.Domain, self.reader, self.Management, self.Stage, self.Hold, self.Prompt, self.Departed, self.lines())
	if row := self.dmarc(); row != nil {
		text += fmt.Sprintf(", %s %s %s/%s want %q have %q", row.Owner, row.Type, row.State, row.Reason, row.Want, row.Have)
	}
	return text
}

// Holds the card to a management state, a stage and a hold, its _dmarc row to a type, a state and a reason, and its
// newest history line to action.
func (self *maildnsManagedCard) want(t testing.TB, what string, management string, stage string, hold string, record string, action string) {
	t.Helper()
	row := self.dmarc()
	got := ""
	if row != nil {
		got = row.Type + " " + row.State + " " + row.Reason
	}
	newest := self.newest()
	if self.Management != management || self.Stage != stage || self.Hold != hold || strings.TrimSpace(got) != record || newest != action {
		t.Fatalf("%s: want management %q, stage %q, hold %q, _dmarc %q and history %q first: %s", what, management, stage, hold, record, action, self)
	}
}

// What the app answers to a change of a domain (sdk's ChangeMailDomain).
type maildnsManagedChange struct {
	Ok       bool                     `json:"ok"`
	Code     string                   `json:"code"`
	Message  string                   `json:"message"`
	Domain   string                   `json:"domain"`
	ApplyUrl string                   `json:"apply_url"`
	Provider string                   `json:"provider"`
	Records  []*sdk.SidecarMailRecord `json:"records"`
}

// The person's one choice in DNS setup, as their app sends it.
func (self *maildnsManagedPerson) change(t testing.TB, request map[string]any) *maildnsManagedChange {
	t.Helper()
	body, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	reply, err := self.phone.app.Team().ChangeMailDomain(self.member.MemberId.String(), string(body))
	if err != nil {
		t.Fatalf("%s sends %s: %v", self.name, body, err)
	}
	change := &maildnsManagedChange{}
	if err := json.Unmarshal([]byte(reply), change); err != nil {
		t.Fatalf("%s's app answers %s: %v", self.name, reply, err)
	}
	return change
}

// change, which must be taken with one record to host.
func (self *maildnsManagedPerson) mustChange(t testing.TB, request map[string]any) *maildnsManagedChange {
	t.Helper()
	change := self.change(t, request)
	if !change.Ok || change.ApplyUrl == "" && len(change.Records) != 1 {
		t.Fatalf("%s asks for %v: %+v", self.name, request, change)
	}
	return change
}

// Everything the Team's admin events say of its mail records, oldest first, without their mail.records. prefix.
func (self *maildnsManagedPerson) mailEvents(t testing.TB) []string {
	t.Helper()
	actions := []string{}
	for after := int64(0); ; {
		reply, err := self.phone.app.Team().AdminEvents(fmt.Sprintf(`{"after":%d}`, after))
		if err != nil {
			t.Fatal(err)
		}
		page := struct {
			Ok     bool   `json:"ok"`
			Code   string `json:"code"`
			More   bool   `json:"more"`
			Events []struct {
				Seq    int64  `json:"seq"`
				Action string `json:"action"`
			} `json:"events"`
		}{}
		if err := json.Unmarshal([]byte(reply), &page); err != nil || !page.Ok {
			t.Fatalf("%s's app reads the Team's admin events as %s: %v", self.name, reply, err)
		}
		for _, event := range page.Events {
			after = event.Seq
			if action, ok := strings.CutPrefix(event.Action, "mail.records."); ok {
				actions = append(actions, action)
			}
		}
		if !page.More || len(page.Events) == 0 {
			return actions
		}
	}
}

// Holds that nothing asked the Team's people anything of a policy since the case began: no approval waits, no app was
// told of one or of an alarm, and none offers a DMARC record to fix.
func (self *maildnsManaged) wantUnasked(ctx context.Context, t testing.TB, what string) {
	t.Helper()
	for _, person := range []*maildnsManagedPerson{self.ana, self.ben, self.cleo} {
		if person == nil {
			continue
		}
		if count := person.askedCount.Load(); count != 0 {
			t.Fatalf("%s: %s's app was told %d times of something to decide", what, person.name, count)
		}
		if pending := person.phone.app.GetApprovals().GetPending(); pending == nil || pending.Len() != 0 {
			t.Fatalf("%s: %s's app holds an approval", what, person.name)
		}
		for _, fix := range person.fixes(ctx, t) {
			if strings.HasPrefix(fix, "_dmarc.") {
				t.Fatalf("%s: %s's app offers %q", what, person.name, fix)
			}
		}
	}
}

// The fixes the person's app offers them, each "<name> <type>  <have> → <want>".
func (self *maildnsManagedPerson) fixes(ctx context.Context, t testing.TB) []string {
	t.Helper()
	records := self.records(ctx, t)
	fixes := []string{}
	for i := range records.Fixes.Len() {
		fixes = append(fixes, records.Fixes.Get(i))
	}
	return fixes
}

// The start of today in UTC.
func maildnsManagedUtcDay() time.Time {
	return time.Now().UTC().Truncate(maildnsManagedDay)
}

// Runs act on the server's tables.
func maildnsManagedTx(ctx context.Context, t testing.TB, what string, act func(tx server.PgTx)) {
	t.Helper()
	var returnErr error
	server.HandleError(func() { server.Tx(ctx, act) }, func(err error) { returnErr = err })
	if returnErr != nil {
		t.Fatalf("%s: %v", what, returnErr)
	}
}

// Moves the reports' days by count, in two steps since the day is in the tables' keys, where a row may not take the
// day another still holds.
func (self *maildnsManaged) shiftReportDays(ctx context.Context, tx server.PgTx, count int) {
	const aside = 100000
	for _, table := range []string{"smtp_dmarc_source", "smtp_dmarc_daily"} {
		server.RaisePgResult(tx.Exec(ctx, `UPDATE `+table+` SET day = day + $2::int WHERE network_id = $1`, self.networkId, count-aside))
		server.RaisePgResult(tx.Exec(ctx, `UPDATE `+table+` SET day = day + $2::int WHERE network_id = $1`, self.networkId, aside))
	}
}

// A case that runs past midnight keeps its reports as many days back as it sent them.
func (self *maildnsManaged) keepReportDays(ctx context.Context, t testing.TB) {
	t.Helper()
	today := maildnsManagedUtcDay()
	if count := int(today.Sub(self.today) / maildnsManagedDay); count != 0 {
		maildnsManagedTx(ctx, t, "keep the reports' days", func(tx server.PgTx) { self.shiftReportDays(ctx, tx, count) })
		self.today = today
	}
}

// The days that passed since the last call, counted back from today: those whose reports are still to come.
func (self *maildnsManaged) takeDays() []int {
	dayCount := int(self.passed / maildnsManagedDay)
	days := maildnsManagedDays(1, dayCount-self.takenDayCount)
	self.takenDayCount = dayCount
	return days
}

// Lets whole days pass until domain has been at its step for days.
func (self *maildnsManaged) elapseToAge(ctx context.Context, t testing.TB, domain string, days int) {
	t.Helper()
	var since time.Time
	maildnsManagedTx(ctx, t, "read the step's day", func(tx server.PgTx) {
		server.Raise(tx.QueryRow(ctx, `SELECT dmarc_since FROM network_domain WHERE network_id = $1 AND domain = $2`,
			self.networkId, domain).Scan(&since))
	})
	age := int(server.NowUtc().Sub(since) / maildnsManagedDay)
	if days <= age {
		t.Fatalf("%s has been at its step for %d days, past %d", domain, age, days)
	}
	self.elapse(ctx, t, time.Duration(days-age)*maildnsManagedDay)
}

// Lets duration pass for the Team's mail records (the file's header).
func (self *maildnsManaged) elapse(ctx context.Context, t testing.TB, duration time.Duration) {
	t.Helper()
	self.keepReportDays(ctx, t)
	days := int((self.passed+duration)/maildnsManagedDay) - int(self.passed/maildnsManagedDay)
	self.passed += duration
	maildnsManagedTx(ctx, t, "let time pass", func(tx server.PgTx) {
		for table, columns := range map[string][]string{
			"network_domain":       {"verify_time", "dmarc_since", "mail_poll_until", "mail_delegation_time"},
			"network_dns_zone":     {"mail_records_due", "mail_records_request", "mail_records_backfilled", "mail_policy_change"},
			"network_dns_record":   {"create_time"},
			"mail_dns_check":       {"first_fail_time", "last_check_time", "last_pass_time", "fixed_time", "grace_until", "depart_time", "repair_pass"},
			"mail_dns_observation": {"checked_at"},
			"smtp_dmarc_daily":     {"arrival_time"},
		} {
			sets := []string{}
			for _, column := range columns {
				if column == "mail_policy_change" && self.keepsPolicyId {
					continue
				}
				sets = append(sets, column+" = "+column+" - make_interval(secs => $2)")
			}
			server.RaisePgResult(tx.Exec(ctx, `UPDATE `+table+` SET `+strings.Join(sets, ", ")+` WHERE network_id = $1`, self.networkId, duration.Seconds()))
		}
		if 0 < days {
			self.shiftReportDays(ctx, tx, -days)
		}
	})
	if self.settings.CacheLife <= duration {
		for _, name := range []string{worldDnsSiteResolver, worldDnsOutsideResolver, worldDnsPublicResolver} {
			self.hosts.Internet().Resolver(name).Flush(".")
		}
	}
}

// Runs the task worker's mail records job, for which the Team's check must be due.
func (self *maildnsManaged) check(ctx context.Context, t testing.TB) {
	t.Helper()
	self.keepReportDays(ctx, t)
	now := time.Now()
	if err := self.hosts.RunCheck(ctx, now); err != nil {
		t.Fatalf("the mail records job: %v", err)
	}
	var last, due time.Time
	maildnsManagedTx(ctx, t, "read the check's time", func(tx server.PgTx) {
		server.Raise(tx.QueryRow(ctx, `
			SELECT coalesce(max(c.last_check_time), 'epoch'), max(z.mail_records_due) FROM network_dns_zone z
			LEFT JOIN mail_dns_check c ON c.network_id = z.network_id WHERE z.network_id = $1 AND z.root = $2
		`, self.networkId, self.world.dnssec.root).Scan(&last, &due))
	})
	// every other check of the case is at least Check now's minute older
	if last.Before(now.UTC().Add(-time.Second)) {
		t.Fatalf("the job at %s left out the Team's check, last made at %s and due at %s", now.UTC(), last, due)
	}
}

// Lets the time until the Team's next check pass, at most within, then runs it.
func (self *maildnsManaged) nextCheck(ctx context.Context, t testing.TB, within time.Duration) {
	t.Helper()
	var due time.Time
	maildnsManagedTx(ctx, t, "read when the check is due", func(tx server.PgTx) {
		server.Raise(tx.QueryRow(ctx, `SELECT mail_records_due FROM network_dns_zone WHERE network_id = $1 AND root = $2`,
			self.networkId, self.world.dnssec.root).Scan(&due))
	})
	if wait := due.Sub(server.NowUtc()); 0 < wait {
		if within < wait {
			t.Fatalf("the Team's next check is due in %s, not within %s", wait, within)
		}
		self.elapse(ctx, t, wait)
	}
	self.check(ctx, t)
}

// Check now, a minute after the last one, in the person's app, and the job it asks for.
func (self *maildnsManaged) checkNow(ctx context.Context, t testing.TB, person *maildnsManagedPerson) {
	t.Helper()
	self.elapse(ctx, t, self.settings.CheckNowInterval+time.Second)
	answer := person.readRecords(ctx, t, func(_ bool, callback sdk.SidecarMailRecordsCallback) {
		person.phone.app.GetMail().CheckMailRecords(callback)
	})
	if !answer.Ok {
		t.Fatalf("%s's Check now: %s (%s)", person.name, answer.Message, answer.Code)
	}
	self.check(ctx, t)
}

// The tags of a DMARC record, by name. sp and np are what they come to where the record leaves them out.
func maildnsManagedTags(text string) map[string]string {
	tagValues := map[string]string{}
	for field := range strings.SplitSeq(text, ";") {
		if tag, value, ok := strings.Cut(strings.TrimSpace(field), "="); ok {
			tagValues[tag] = value
		}
	}
	if tagValues["sp"] == "" {
		tagValues["sp"] = tagValues["p"]
	}
	if tagValues["np"] == "" {
		tagValues["np"] = tagValues["sp"]
	}
	return tagValues
}

// How strict a policy is: 0 for none, -1 for no policy.
func maildnsManagedLevel(policy string) int {
	return slices.Index([]string{"none", "quarantine", "reject"}, policy)
}

// The TXT record at name in answer, or "".
func maildnsManagedTxt(answer *dns.Msg) string {
	if answer == nil {
		return ""
	}
	for _, rr := range answer.Answer {
		if txt, ok := rr.(*dns.TXT); ok {
			return strings.Join(txt.Txt, "")
		}
	}
	return ""
}

// domain's managed record as the dns edge answers it now, or "".
func (self *maildnsManaged) managedPolicy(ctx context.Context, t testing.TB, domain string) string {
	t.Helper()
	answer, err := self.world.DnsQuery(ctx, self.domainOwners[domain], dns.TypeTXT, nil)
	if err != nil {
		t.Fatalf("the managed record of %s: %v", domain, err)
	}
	return maildnsManagedTxt(answer)
}

// Waits until the dns edge answers domain's managed record at policy, "" once it is gone, and answers its text: the
// strict alignment and the Team's reporting are in every one.
func (self *maildnsManaged) awaitManagedPolicy(ctx context.Context, t testing.TB, domain string, policy string) string {
	t.Helper()
	answer, err := self.world.AwaitDnsAnswer(ctx, self.domainOwners[domain], dns.TypeTXT, func(answer *dns.Msg) bool {
		text := maildnsManagedTxt(answer)
		return maildnsManagedTags(text)["p"] == policy && (text == "") == (policy == "") &&
			(answer.Rcode == dns.RcodeSuccess || answer.Rcode == dns.RcodeNameError)
	}, nil)
	if err != nil {
		t.Fatalf("the managed record of %s never read p=%q: %v", domain, policy, err)
	}
	text := maildnsManagedTxt(answer)
	if policy != "" {
		tagValues := maildnsManagedTags(text)
		if tagValues["v"] != "DMARC1" || tagValues["sp"] != policy || tagValues["np"] != policy || tagValues["adkim"] != "s" ||
			!slices.Contains(strings.Split(tagValues["rua"], ","), "mailto:"+self.reportAddress) {
			t.Fatalf("the managed record of %s is not p=%s throughout, strict, with the Team's reports: %s", domain, policy, text)
		}
	}
	return text
}

// How many times a managed record of the network was written or taken away, from the zone's journal: the people's devices
// write keys of theirs into the same zone at any time.
func (self *maildnsManaged) policyWriteCount(ctx context.Context, t testing.TB) int {
	t.Helper()
	var writeCount int
	maildnsManagedTx(ctx, t, "count the policies written", func(tx server.PgTx) {
		server.Raise(tx.QueryRow(ctx, `
			SELECT count(*) FROM dns_zone_journal WHERE network_id = $1 AND root = $2 AND strpos(diff::text, '._dmarc.') > 0
		`, self.networkId, self.world.dnssec.root).Scan(&writeCount))
	})
	return writeCount
}

// Reads domain's policy again and again as a receiver of its mail that keeps no answer. stop ends it, and holds that
// the domain always had a record, at least as strict as floor. The read underway at stop is finished first, so even the
// shortest watch holds one.
func (self *maildnsManaged) watchPolicy(ctx context.Context, t testing.TB, domain string, floor string) (stop func()) {
	t.Helper()
	stopping := make(chan struct{})
	ended := make(chan struct{})
	readCount := 0
	faults := []string{}
	go func() {
		defer close(ended)
		for {
			found, err := self.receiver.Discover(ctx, domain)
			switch {
			case ctx.Err() != nil:
				return
			case err != nil:
				faults = append(faults, err.Error())
			case found.PolicyDomain != domain || maildnsManagedLevel(found.Policy) < maildnsManagedLevel(floor):
				faults = append(faults, fmt.Sprintf("policy %q of %q: %q", found.Policy, found.PolicyDomain, found.Record))
			}
			readCount++
			select {
			case <-ctx.Done():
				return
			case <-stopping:
				return
			case <-time.After(self.settings.WatchInterval):
			}
		}
	}()
	return func() {
		t.Helper()
		close(stopping)
		<-ended
		if readCount == 0 || len(faults) != 0 {
			t.Fatalf("%s was not always at %s or stricter: %d of %d reads: %v", domain, floor, len(faults), readCount, faults)
		}
	}
}

// The policy a receiver of domain's mail finds now, by following whatever is at _dmarc.
func (self *maildnsManaged) discover(ctx context.Context, t testing.TB, domain string) *sidecartest.DmarcDiscovery {
	t.Helper()
	found, err := self.receiver.Discover(ctx, domain)
	if err != nil {
		t.Fatalf("a receiver's DMARC lookup for %s: %v", domain, err)
	}
	return found
}

// Puts domain under Manage for me at person's choice, from its card to the check that finds the CNAME: at the host
// with Domain Connect by its consent screen, at the other by hand. Answers the managed record.
func (self *maildnsManaged) manage(ctx context.Context, t testing.TB, person *maildnsManagedPerson, domain string, host string, policy string) string {
	t.Helper()
	self.checkNow(ctx, t, person)
	change := person.mustChange(t, map[string]any{"domain": domain, "manage": true})
	self.domainOwners[domain] = change.Records[0].Want
	text := self.awaitManagedPolicy(ctx, t, domain, policy)
	self.host(ctx, t, person, domain, host)
	self.elapse(ctx, t, self.settings.CacheLife)
	self.checkNow(ctx, t, person)
	person.wantCard(ctx, t, domain).want(t, "Manage for me", "managed", policy, "", "CNAME ok", "manage."+policy)
	return text
}

// person puts the CNAME DNS setup asks for at domain's host. Answers the consent screen, nil where there is none.
func (self *maildnsManaged) host(ctx context.Context, t testing.TB, person *maildnsManagedPerson, domain string, host string) *sidecartest.FakeDnsHostConsentScreen {
	t.Helper()
	at := self.hosts.Internet().Host(host)
	change := person.mustChange(t, map[string]any{"domain": domain, "groups": []string{"managed"}})
	if (change.ApplyUrl != "") != (host == WorldDnsHostConnect) {
		t.Fatalf("%s at %s is offered %+v", domain, host, change)
	}
	if change.ApplyUrl == "" {
		record := change.Records[0]
		if record.Owner != "_dmarc."+domain+"." || record.Type != "CNAME" || record.Want != self.domainOwners[domain] {
			t.Fatalf("the record to copy for %s is %+v, not a CNAME to %s", domain, record, self.domainOwners[domain])
		}
		if records, err := at.Records(domain); err != nil {
			t.Fatal(err)
		} else if slices.ContainsFunc(records, func(text string) bool { return strings.HasPrefix(text, record.Owner) }) {
			if err := at.RemoveRecord(domain, record.Owner, "TXT"); err != nil {
				t.Fatal(err)
			}
		}
		if err := at.AddRecord(domain, record.Owner, record.Type, record.Want); err != nil {
			t.Fatal(err)
		}
		return nil
	}
	consent, err := at.OpenApply(ctx, change.ApplyUrl, at.Account(domain))
	if err != nil {
		t.Fatalf("the DNS host refuses the request for %s: %v", domain, err)
	}
	if err := consent.Approve(ctx); err != nil {
		t.Fatal(err)
	}
	return consent.Screen
}

// Days first to last, counted back from today.
func maildnsManagedDays(first int, last int) []int {
	days := []int{}
	for day := first; day <= last; day++ {
		days = append(days, day)
	}
	return days
}

// What each of the first reporterCount reporters says of domain's mail on each of days, counted back from today: one
// report a day each, of records' rows.
func (self *maildnsManaged) report(ctx context.Context, t testing.TB, domain string, days []int, reporterCount int,
	records func(day int, reporter int) []*sidecartest.SmtpFixtureDmarcRecord) {
	t.Helper()
	self.keepReportDays(ctx, t)
	type delivery struct {
		feed *sidecartest.MailReportsFeed
		args *sidecartest.DmarcReportArgs
	}
	deliveries := make(chan *delivery, len(days)*reporterCount)
	for _, day := range days {
		for reporter, feed := range self.reporters[:reporterCount] {
			self.reportCount++
			deliveries <- &delivery{feed: feed, args: &sidecartest.DmarcReportArgs{
				Recipient: self.reportAddress, ReportId: fmt.Sprintf("maildns-%s-%d", domain, self.reportCount),
				Begin: self.today.AddDate(0, 0, -day), Records: records(day, reporter), Text: maildnsManagedReportText,
			}}
		}
	}
	close(deliveries)
	errs := make(chan error, self.settings.DeliveryCount)
	for range self.settings.DeliveryCount {
		go func() {
			errs <- func() error {
				for next := range deliveries {
					report, err := next.feed.Dmarc(ctx, next.args)
					if err == nil {
						err = next.feed.Send(ctx, report)
					}
					if err != nil {
						return fmt.Errorf("report %s: %w", next.args.ReportId, err)
					}
				}
				return nil
			}()
		}()
	}
	var err error
	for range self.settings.DeliveryCount {
		err = errors.Join(err, <-errs)
	}
	if err != nil {
		t.Fatalf("the reports of %s: %v", domain, err)
	}
}

// The mail a domain's own senders sent: count messages from the Team's sending address, all signed.
func maildnsManagedSigned(domain string, count int) *sidecartest.SmtpFixtureDmarcRecord {
	return sidecartest.DmarcRecordOf(domain, "192.0.2.10", "abcdefghijklmnopqrstuvwxyz", count, "pass")
}

// How many of the reports a receiver sent are kept for domain's ramp, as days, reporters and messages.
func (self *maildnsManaged) reported(ctx context.Context, t testing.TB, domain string) string {
	t.Helper()
	var days, reporters, messages int64
	maildnsManagedTx(ctx, t, "read the ramp's reports", func(tx server.PgTx) {
		server.Raise(tx.QueryRow(ctx, `
			SELECT count(DISTINCT day), count(DISTINCT reporter), coalesce(sum(message_count), 0)::bigint
			FROM smtp_dmarc_source WHERE network_id = $1 AND domain = $2 AND day >= $3::date - 30 AND day < $3::date
		`, self.networkId, domain, self.today).Scan(&days, &reporters, &messages))
	})
	return fmt.Sprintf("%d days, %d reporters, %d messages", days, reporters, messages)
}

// In a chaos run, the dns edge starts again on its feed, and answers the managed records it answered before.
func (self *maildnsManaged) outage(ctx context.Context, t testing.TB, domain string) {
	t.Helper()
	self.run.passThrough(t, 0, func() {
		before := self.managedPolicy(ctx, t, domain)
		if err := self.world.Restart(WorldBlockDnsedge); err != nil {
			self.world.FailProgress(t, "the dns edge starts again", err, nil)
		}
		if after := self.awaitManagedPolicy(ctx, t, domain, maildnsManagedTags(before)["p"]); after != before {
			t.Fatalf("after its restart the dns edge answers %s as %q, not %q", domain, after, before)
		}
	})
}
