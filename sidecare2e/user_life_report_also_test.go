//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// LIFE-1's further cases: a network reported again and again, a report that comes to URnetwork's own abuse@ address, and
// a registrar's notice, which pages the rota. The reports, the staff and the mail that carries them are test-local.

package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/api/handlers"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/pager"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/smtpedgeservice"
)

// How long an edge may still serve a name once its kill is in (§13.9).
const life1KillBound = 5 * time.Second

// Dana, who publishes a page at each of her hosts from one device.
type life1Publisher struct {
	world   *World
	network *WorldNetwork
	zone    *sidecar.DnsZone
	// her signed-in session
	credential string
	// a visitor of each host, by its label
	visitors map[string]*lifeReportVisitor
}

// Dana with a verified network that serves pages at hosts.
func newLife1Publisher(ctx context.Context, t testing.TB, world *World, hosts ...string) *life1Publisher {
	t.Helper()
	network, err := world.AddNetwork(ctx, "life-dana", 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	owner := network.Owner()
	tlsSettings := DefaultWorldTlsSettings()
	if err := world.VerifyNetwork(ctx, network, true, tlsSettings); err != nil {
		t.Fatal(err)
	}
	expires := time.Now().UTC().Add(12 * time.Hour).Format(time.RFC3339)
	grants := []string{}
	for _, host := range hosts {
		grants = append(grants, fmt.Sprintf(`{"src":["autogroup:member"],"dst":["dns:%s","sock:tls/443/%s"],"allow":["publish","listen"],"audience":"public","app_mode":"raw","expires":%q}`,
			host, host, expires))
	}
	if _, err := world.SaveAclPolicy(ctx, network, owner, worldAclPolicy(grants...)); err != nil {
		t.Fatal(err)
	}
	dns, err := owner.Sidecar().Dns()
	if err != nil {
		t.Fatal(err)
	}
	zone, err := dns.Zone(ctx)
	if err != nil || zone == nil || zone.Apex() == "" {
		t.Fatalf("Dana's zone: %+v, %v", zone, err)
	}
	if err := world.IssueTlsCertificateRow(ctx, owner, zone, tlsSettings); err != nil {
		t.Fatal(err)
	}
	if err := world.StartSockets(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := world.InstallApprovalGate(ctx, owner); err != nil {
		t.Fatal(err)
	}
	self := &life1Publisher{
		world: world, network: network, zone: zone, visitors: map[string]*lifeReportVisitor{},
		credential: "Bearer " + session.NewByJwt(network.NetworkId, network.OwnerUserId, network.Name, false, false).Testing_Sign(),
	}
	for _, host := range hosts {
		listener, err := world.Listen(ctx, owner, "tls/443/"+host, &sidecar.SocketListenSettings{AppMode: "raw"}, tlsSettings)
		if err != nil {
			t.Fatalf("publish %s: %v", host, err)
		}
		userVariantCleanup(t, func() { listener.Close() })
		serverName := worldTlsServerName(host, zone.Apex())
		certificate, err := owner.Sidecar().TlsDeviceCertificate([]string{serverName})
		if err != nil {
			t.Fatal(err)
		}
		userVariantCleanup(t, serveLifeReportPage(t, listener, certificate))
		self.visitors[host] = &lifeReportVisitor{world: world, settings: tlsSettings, name: serverName, leaf: certificate.Certificate[0]}
	}
	return self
}

// Reports host's page as phishing, with flagger's key where it is not empty.
func (self *life1Publisher) report(ctx context.Context, t testing.TB, host string, flagger string) {
	t.Helper()
	lifeReportPost(t, ctx, self.world, &handlers.AbuseReportArgs{
		Category: string(model.AbuseCategoryPhishing), Urls: []string{"https://" + self.visitors[host].name + lifeReportPath},
	}, flagger)
}

// Requires that hosts, and no other of hers, answer with their pages and their own certificate, each refusal as for a
// name nobody holds and within life1KillBound of the change.
func (self *life1Publisher) requireServed(ctx context.Context, t testing.TB, hosts ...string) {
	t.Helper()
	deadline := time.Now().Add(life1KillBound)
	for host, visitor := range self.visitors {
		if slices.Contains(hosts, host) {
			visitor.awaitPage(ctx, t).Close()
			continue
		}
		awaitPassiveVaultWithinT3(t, ctx, max(time.Until(deadline), time.Second), "the edge to refuse "+host, func(ctx context.Context) (bool, error) {
			stream, err := visitor.dial(ctx)
			if stream != nil {
				stream.Close()
			}
			return err != nil && strings.Contains(err.Error(), "unrecognized name"), nil
		})
	}
	// a stopped name is still hers, and nobody else's to take
	checkLifeReportOwnership(t, ctx, self.zone, self.network.NetworkId)
}

// Her standing, as her own credential reads it.
func (self *life1Publisher) standing(ctx context.Context, t testing.TB) sidecar.AbuseStanding {
	t.Helper()
	var status sidecar.AbuseStatus
	lifeReportJson(t, ctx, self.world, http.MethodGet, "/abuse/status", self.credential, http.StatusOK, nil, &status)
	return status.Standing
}

// Her cases, as she reads them.
func (self *life1Publisher) cases(ctx context.Context, t testing.TB) []*model.AbuseNetworkCase {
	t.Helper()
	var cases model.AbuseNetworkCasesResult
	body := lifeReportJson(t, ctx, self.world, http.MethodGet, "/abuse/cases", self.credential, http.StatusOK, nil, &cases)
	if strings.Contains(string(body), lifeReportFlagger) {
		t.Error("Dana's cases name who reported her")
	}
	return cases.Cases
}

// The one case about host, and the kinds of its actions in the order they were taken, every one of them in force.
func (self *life1Publisher) caseOf(ctx context.Context, t testing.TB, host string) (server.Id, []model.AbuseActionKind) {
	t.Helper()
	ids := []server.Id{}
	server.Db(ctx, func(conn server.PgConn) {
		rows, err := conn.Query(ctx, `SELECT case_id FROM abuse_case WHERE network_id = $1 AND join_key = $2`, self.network.NetworkId, self.visitors[host].name)
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				var id server.Id
				server.Raise(rows.Scan(&id))
				ids = append(ids, id)
			}
		})
	})
	if len(ids) != 1 {
		t.Fatalf("%d cases stand about %s, want one", len(ids), host)
	}
	kinds := []model.AbuseActionKind{}
	for _, action := range model.GetAbuseCaseActions(ctx, ids[0]) {
		if !action.ByMachine || action.AppliedTime == nil {
			t.Fatalf("the action %s about %s is by machine %t, applied %v", action.Kind, host, action.ByMachine, action.AppliedTime)
		}
		kinds = append(kinds, action.Kind)
	}
	slices.Sort(kinds)
	return ids[0], kinds
}

// How many notices of caseId wait in her account's mail: of what was done and of what was lifted, each with the way to
// appeal and none with who reported her.
func (self *life1Publisher) notices(ctx context.Context, t testing.TB, caseId server.Id) (taken int, lifted int) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		rows, err := conn.Query(ctx, `
			SELECT template_json::text FROM account_message_outbox WHERE network_id = $1 AND template_name = 'abuse_action_notice'
		`, self.network.NetworkId)
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				var raw string
				server.Raise(rows.Scan(&raw))
				notice := &controller.AbuseActionNoticeTemplate{}
				server.Raise(json.Unmarshal([]byte(raw), notice))
				if notice.CaseId != caseId.String() {
					continue
				}
				if notice.Category != string(model.AbuseCategoryPhishing) || notice.Target == "" || strings.Contains(raw, lifeReportFlagger) {
					t.Errorf("Dana is told of case %s: %s", caseId, raw)
				}
				if notice.Lift() {
					lifted++
				} else {
					taken++
					if notice.AppealUrl == "" {
						t.Errorf("the notice of case %s names no way to appeal", caseId)
					}
				}
			}
		})
	})
	return taken, lifted
}

// One of the staff upholds each step the machine took on caseId, Dana appeals, and another of them lifts what it did.
func (self *life1Publisher) appeal(ctx context.Context, t testing.TB, caseId server.Id, first string, second string) {
	t.Helper()
	for _, action := range model.GetAbuseCaseActions(ctx, caseId) {
		lifeReportStaffCall(t, ctx, self.world, first, http.StatusOK, map[string]any{
			"kind": "review", "case_id": caseId, "action_id": action.ActionId, "decision": "uphold",
			"reason": "The fixture report needs a second review.",
		}, nil)
	}
	var appeal model.AbuseAppealResult
	lifeReportJson(t, ctx, self.world, http.MethodPost, "/abuse/appeal", self.credential, http.StatusOK,
		&model.AbuseAppealArgs{CaseId: caseId, Reason: "The page is Dana's harmless fixture publication."}, &appeal)
	lifeReportStaffCall(t, ctx, self.world, second, http.StatusOK, map[string]any{
		"kind": "decide_appeal", "appeal_id": appeal.AppealId, "decision": "granted", "reason": "The publication is harmless.",
	}, nil)
}

// With chaos, one block of the world goes away and comes back on its stores, and the case goes on over it.
func life1Cut(t testing.TB, run *userVariantRun, world *World, name string) {
	t.Helper()
	if !run.Chaos {
		return
	}
	before := world.Block(name).RunCount()
	if err := world.Restart(name); err != nil {
		t.Fatalf("restart %s: %v", name, err)
	}
	if count := world.Block(name).RunCount(); count != before+1 {
		t.Fatalf("%s ran %d times, want %d", name, count, before+1)
	}
	run.AddFaults(1)
}

// A trusted flagger reports three of Dana's pages within the month. The first costs her that host, the second her whole
// name and her mail, and the third suspends the network, each at once, by itself and told to her. A page already stopped
// costs nothing when it is reported again. Her appeals then lift each step alone, the last first, and the pages return
// with the certificates they had.
func TestE2eUserLife1RepeatOffence(t *testing.T) {
	run := newUserVariantRun(t, "LIFE-1", userVariantHosted)
	closing := newLife1Close(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockTlsedge, WorldBlockDns}
		settings.T3 = sidecart3.DefaultT3WorldSettings()
		closing.join(settings)
		world := NewWorld(t, settings)
		// after the pages, which close first
		userVariantCleanup(t, world.Close)
		ctx, cancel := world.StepContext(t.Context(), settings.Hosts.CaseTimeout)
		defer cancel()
		defer server.Testing_PushAbuseConfig(fmt.Sprintf(
			"protected_names: {roots: [%q], platform: [platform.fixture.example]}\ntrusted_flaggers: [{id: %q}]\nappeal_url: https://appeals.fixture.example/case\n",
			strings.TrimSuffix(world.HostsSettings().TlsEdgeRoot, "."), lifeReportFlagger,
		))()
		flagger, reviewer, second := installLifeReportCredentials(t)
		defer controller.InstallAbuseEffects()()
		defer controller.SetAbuseRecordMailer(&lifeReportMailbox{})()

		dana := newLife1Publisher(ctx, t, world, "page", "shop", "notes")
		// past its first days, whose probation stands before any restriction (QD-194)
		if err := worldAgeNetwork(ctx, dana.network.NetworkId, model.DefaultAbuseSettings().ProbationAge+time.Hour); err != nil {
			t.Fatal(err)
		}
		life1PlantPage(world)
		dana.requireServed(ctx, t, "page", "shop", "notes")
		steps := []struct {
			host     string
			kinds    []model.AbuseActionKind
			standing sidecar.AbuseStanding
			// the hosts that still answer
			served []string
		}{
			{host: "page", kinds: []model.AbuseActionKind{model.AbuseActionKindHostKill}, standing: sidecar.AbuseStandingRestricted, served: []string{"shop", "notes"}},
			{host: "shop", kinds: []model.AbuseActionKind{model.AbuseActionKindLabelKill, model.AbuseActionKindMailHalt}, standing: sidecar.AbuseStandingRestricted},
			{host: "notes", kinds: []model.AbuseActionKind{model.AbuseActionKindNetworkSuspend}, standing: sidecar.AbuseStandingSuspended},
		}
		caseIds := []server.Id{}
		for _, step := range steps {
			dana.report(ctx, t, step.host, flagger)
			dana.requireServed(ctx, t, step.served...)
			caseId, kinds := dana.caseOf(ctx, t, step.host)
			if want := slices.Sorted(slices.Values(step.kinds)); !slices.Equal(kinds, want) {
				t.Fatalf("the report of %s led to %v, want %v", step.host, kinds, want)
			}
			if standing := dana.standing(ctx, t); standing != step.standing {
				t.Errorf("after the report of %s Dana's standing is %s, want %s", step.host, standing, step.standing)
			}
			if taken, lifted := dana.notices(ctx, t, caseId); taken != len(step.kinds) || lifted != 0 {
				t.Errorf("Dana was told %d times of the report of %s and %d of a lift, want %d and none", taken, step.host, lifted, len(step.kinds))
			}
			caseIds = append(caseIds, caseId)
			if len(caseIds) == 1 {
				// what is stopped stays stopped at an edge that starts again
				life1Cut(t, run, world, WorldBlockTlsedge)
				dana.requireServed(ctx, t, step.served...)
			}
			// the same page again, which is no new offence
			dana.report(ctx, t, step.host, flagger)
			if _, again := dana.caseOf(ctx, t, step.host); !slices.Equal(again, kinds) {
				t.Errorf("reporting %s again took %v beside %v", step.host, again, kinds)
			}
		}
		if cases := dana.cases(ctx, t); len(cases) != len(steps) {
			t.Fatalf("Dana reads %d cases, want %d", len(cases), len(steps))
		}

		// each lift gives back what its own case took, and no more
		lifts := []struct {
			standing sidecar.AbuseStanding
			served   []string
		}{
			{standing: sidecar.AbuseStandingRestricted, served: []string{"shop", "notes"}},
			{served: []string{"page", "shop", "notes"}},
		}
		dana.appeal(ctx, t, caseIds[2], reviewer, second)
		dana.requireServed(ctx, t)
		if standing := dana.standing(ctx, t); standing != sidecar.AbuseStandingRestricted {
			t.Errorf("with the suspension lifted Dana's standing is %s", standing)
		}
		for index, lift := range lifts {
			dana.appeal(ctx, t, caseIds[1-index], reviewer, second)
			dana.requireServed(ctx, t, lift.served...)
			if standing := dana.standing(ctx, t); lift.standing != "" && standing != lift.standing {
				t.Errorf("after lift %d Dana's standing is %s, want %s", index+2, standing, lift.standing)
			}
		}
		if standing := dana.standing(ctx, t); standing == sidecar.AbuseStandingRestricted || standing == sidecar.AbuseStandingSuspended {
			t.Errorf("with every step lifted as wrong Dana's standing is still %s", standing)
		}
		for index, caseId := range caseIds {
			if _, lifted := dana.notices(ctx, t, caseId); lifted == 0 {
				t.Errorf("Dana was not told that the step about %s was lifted", steps[index].host)
			}
		}
		for _, each := range dana.cases(ctx, t) {
			if each.State != model.AbuseCaseStateClosed || each.Appeal == nil || each.Appeal.State != model.AbuseAppealStateGranted {
				t.Errorf("Dana reads case %s as %s after its lift", each.CaseId, each.State)
			}
		}
		closing.finish(ctx, t)
		run.Complete()
	})
}

// The mail world of a report to URnetwork's own addresses: LIFE-2's, with api asked of each role mail if it is a notice.
type life1MailWorld struct {
	world    *World
	settings *mailReportSealSettings
	ctx      context.Context
}

// LIFE-1's mail world, for networkCount networks. The test's end closes it.
func newLife1MailWorld(t testing.TB, closing *caseClose, networkCount int) *life1MailWorld {
	t.Helper()
	settings := defaultMailReportSealSettings()
	settings.Mail.NetworkCount = networkCount
	settings.Mail.Aliases = []string{"inbox"}
	settings.ReporterLocalPart = "witness"
	worldSettings := DefaultWorldSettings()
	life2AdjustWorld(settings)(worldSettings)
	worldSettings.roleMailNotices = true
	closing.join(worldSettings)
	world := NewWorld(t, worldSettings)
	userVariantCleanup(t, world.Close)
	ctx, cancel := world.StepContext(t.Context(), settings.Mail.CaseTimeout)
	userVariantCleanup(t, cancel)
	userVariantCleanup(t, controller.InstallAbuseEffects())
	userVariantCleanup(t, controller.SetAbuseRecordMailer(&life2AbuseRecords{}))
	return &life1MailWorld{world: world, settings: settings, ctx: ctx}
}

// The lines of abuse.yml every case here starts from.
func (self *life1MailWorld) names() string {
	return fmt.Sprintf("protected_names: {roots: [%q], platform: [platform.fixture.example]}\n", self.world.HostsSettings().SmtpRoot)
}

// Mail from local at the Internet sender's domain to URnetwork's abuse@, its parts past the header as given.
func (self *life1MailWorld) message(local string, subject string, rest ...string) []byte {
	sender := self.world.dnssec.sender
	lines := append([]string{
		"From: <" + sender.Address(local) + ">",
		"To: <" + self.role() + ">",
		"Subject: " + subject,
		"Date: " + time.Now().UTC().Format(time.RFC1123Z),
		"Message-ID: <" + server.NewId().String() + "@" + sender.Domain() + ">",
		"MIME-Version: 1.0",
	}, rest...)
	return []byte(strings.Join(lines, "\r\n") + "\r\n")
}

// The address that abuse is reported to.
func (self *life1MailWorld) role() string {
	return "abuse@" + strings.TrimSuffix(self.world.HostsSettings().SmtpRoot, ".")
}

// Signs a report as the outside sender's domain does.
func (self *life1MailWorld) sign(t testing.TB, local string, message []byte) []byte {
	t.Helper()
	signed, err := signWorldMailReport(self.ctx, self.world.dnssec.sender, local, message)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

// Delivers raw to abuse@ until it is answered for good, nil for taken.
func (self *life1MailWorld) deliver(raw []byte) error {
	return mailReportAwaitDelivery(self.ctx, self.world, self.settings, &sync.RWMutex{}, self.role(), raw)
}

// The open cases of a reporter class, each row as JSON.
func (self *life1MailWorld) cases(class model.AbuseReporterClass) map[server.Id]string {
	cases := map[server.Id]string{}
	server.Db(self.ctx, func(conn server.PgConn) {
		rows, err := conn.Query(self.ctx, `SELECT case_id, row_to_json(c)::text FROM abuse_case c WHERE reporter_class = $1`, string(class))
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				var id server.Id
				var row string
				server.Raise(rows.Scan(&id, &row))
				cases[id] = row
			}
		})
	})
	return cases
}

// A person writes to URnetwork's abuse@ about a mail she got from Dana's network. With the message enclosed it becomes a
// case about the network that sent it, and the case holds nothing of the person, of what she wrote or of the message.
// Without it nobody reads her mail, and the refusal says so at once.
func TestE2eUserLife1RoleMailbox(t *testing.T) {
	run := newUserVariantRun(t, "LIFE-1", userVariantHosted)
	closing := newLife1Close(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		mail := newLife1MailWorld(t, closing, 2)
		ctx, world := mail.ctx, mail.world
		defer server.Testing_PushAbuseConfig(mail.names())()
		networks := setUpMailNetworks(ctx, t, world, mail.settings.Mail, addMailNetworks(ctx, t, world, mail.settings.Mail))
		sender, neighbor := networks[0], networks[1]
		reported := life2ReportNetwork(ctx, t, world, sender)
		capture := world.T3().Net().Capture()
		words, body := capture.CanaryText("reporter's words"), capture.CanaryText("reported message")
		const witness = "witness-of-dana"
		lifeShowed(world, "the witness", "her mail to abuse@", words)
		sent := life2Send(ctx, t, world, mail.settings.Mail, sender, "reported", body)

		// words and a link, with no message enclosed
		if err := mail.deliver(mail.message(witness, "Spam "+words, "Content-Type: text/plain; charset=utf-8", "",
			"Someone at https://"+sender.Domain+"/ sent me "+words+".")); !mailReportPermanent(err) {
			t.Fatalf("mail to abuse@ that names no message was not refused for good: %v", err)
		}
		if count := life2CaseCount(ctx, sender.NetworkId, reported.Domain); count != 0 {
			t.Fatalf("the unread mail opened %d cases", count)
		}

		life1Cut(t, run, world, WorldBlockMxedgePlatform)
		forward := append(mail.message(witness, "Fwd: "+words,
			`Content-Type: multipart/mixed; boundary="`+sidecartest.SmtpFixtureBoundary+`"`, "",
			"--"+sidecartest.SmtpFixtureBoundary, "Content-Type: text/plain; charset=utf-8", "", "I never asked for this: "+words, "",
			"--"+sidecartest.SmtpFixtureBoundary, "Content-Type: message/rfc822", "Content-Disposition: attachment", ""),
			append(life2Received(world, sent, sent.raw, sent.row.EndTime), "\r\n--"+sidecartest.SmtpFixtureBoundary+"--\r\n"...)...)
		if err := mail.deliver(forward); err != nil {
			t.Fatalf("the forwarded message was not taken: %v", err)
		}
		if outcomes := world.PlatformReportOutcomes(); outcomes[smtpedgeservice.SmtpReportOutcomeCase] != 1 {
			t.Fatalf("the intake made no case of the forwarded message: %v", outcomes)
		}
		if count := life2CaseCount(ctx, sender.NetworkId, reported.Domain); count != 1 {
			t.Fatalf("the forwarded message opened %d cases about its sender, want one", count)
		}
		cases := mail.cases(model.AbuseReporterClassRoleMail)
		if len(cases) != 1 {
			t.Fatalf("the mail left %d cases of the role mailbox", len(cases))
		}
		for caseId, row := range cases {
			for _, excluded := range []string{witness, world.dnssec.sender.Domain(), words, body, sent.ref} {
				if strings.Contains(row, excluded) {
					t.Errorf("the case keeps %q of the mail that opened it", excluded)
				}
			}
			// a report is a person's to act on, whoever it came from
			if actions := model.GetAbuseCaseActions(ctx, caseId); len(actions) != 0 {
				t.Errorf("a stranger's mail took %d actions", len(actions))
			}
		}
		for _, each := range []*mailNetwork{sender, neighbor} {
			if status := life2Status(ctx, t, world, each); len(status.Halts) != 0 {
				t.Errorf("a stranger's mail halted %s", each.Name)
			}
		}
		life2Send(ctx, t, world, mail.settings.Mail, sender, "after-the-report", capture.CanaryText("mail after the report"))
		closing.finish(ctx, t)
		run.Complete()
	})
}

// The pages the rota got, one to a key as its service opens them.
type life1Pager struct {
	stateLock sync.Mutex
	pages     []pager.Page
}

var _ pager.Sink = (*life1Pager)(nil)

// Opens a page once for each key.
func (self *life1Pager) Trigger(_ context.Context, page pager.Page) error {
	if err := page.Validate(); err != nil {
		return err
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !slices.ContainsFunc(self.pages, func(open pager.Page) bool { return open.DedupKey == page.DedupKey }) {
		self.pages = append(self.pages, page)
	}
	return nil
}

// The page stays for the case to read.
func (self *life1Pager) Resolve(context.Context, string) error { return nil }

// The pages opened so far.
func (self *life1Pager) opened() []pager.Page {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.pages)
}

// A registrar writes to abuse@ about a name under the root. Its mail pages both of the rota at once, because its domain
// signed it and URnetwork lists that domain, and its text is read by neither the intake nor the page. The same words
// unsigned, or signed by a domain nobody listed, page nobody.
func TestE2eUserLife1RegistrarNotice(t *testing.T) {
	run := newUserVariantRun(t, "LIFE-1", userVariantHosted)
	closing := newLife1Close(t)
	lifeCloseNoDevice(closing, "no network of the case has a device to store by, and a notice leaves a case and a page")
	e2eTestEnv().Run(t, func(t testing.TB) {
		mail := newLife1MailWorld(t, closing, 0)
		world := mail.world
		rota := &life1Pager{}
		defer controller.SetAbuseNoticePager(rota)()
		words := world.T3().Net().Capture().CanaryText("registrar's words")
		lifeShowed(world, "the registrar", "its notice", words)
		notice := mail.message("compliance", "Notice "+words, "Content-Type: text/plain; charset=utf-8", "",
			"Suspend the name within the hour: "+words)

		// a domain nobody listed, however well it signs
		restore := server.Testing_PushAbuseConfig(mail.names())
		if err := mail.deliver(mail.sign(t, "compliance", notice)); !mailReportPermanent(err) {
			t.Errorf("a notice of a domain that is not listed was not refused: %v", err)
		}
		restore()
		defer server.Testing_PushAbuseConfig(mail.names() + fmt.Sprintf("notice_senders: {%s: registrar}\n", world.dnssec.sender.Domain()))()
		// the listed domain's name on mail it did not sign, and on mail changed after it signed
		if err := mail.deliver(notice); !mailReportPermanent(err) {
			t.Errorf("an unsigned notice was not refused: %v", err)
		}
		forged := append(mail.sign(t, "compliance", notice), "And the next one.\r\n"...)
		if err := mail.deliver(forged); !mailReportPermanent(err) {
			t.Errorf("a changed notice was not refused: %v", err)
		}
		if pages, cases := rota.opened(), mail.cases(model.AbuseReporterClassRegistrar); len(pages) != 0 || len(cases) != 0 {
			t.Fatalf("mail that is no notice paged %d times and opened %d cases", len(pages), len(cases))
		}

		life1Cut(t, run, world, WorldBlockMxedgePlatform)
		sentTime := time.Now()
		if err := mail.deliver(mail.sign(t, "compliance", notice)); err != nil {
			t.Fatalf("the registrar's notice was not taken: %v", err)
		}
		cases, pages := mail.cases(model.AbuseReporterClassRegistrar), rota.opened()
		if len(cases) != 1 || len(pages) != 1 {
			t.Fatalf("the registrar's notice opened %d cases and %d pages, want one of each", len(cases), len(pages))
		}
		page := pages[0]
		if !page.BothAtOnce || page.Class != pager.NoticePageClass || !strings.Contains(page.Summary, "("+string(pager.NoticeKindRegistrar)+")") || page.Time.Before(sentTime.Add(-time.Minute)) {
			t.Errorf("the rota's page is %+v", page)
		}
		shown := page.DedupKey + " " + page.Summary
		for caseId, row := range cases {
			if !strings.Contains(shown, caseId.String()) {
				t.Errorf("the page does not say which case it is about: %s", shown)
			}
			for _, excluded := range []string{words, "compliance", world.dnssec.sender.Domain()} {
				if strings.Contains(row, excluded) || strings.Contains(shown, excluded) {
					t.Errorf("the case or its page keeps %q of the registrar's mail", excluded)
				}
			}
			if actions := model.GetAbuseCaseActions(mail.ctx, caseId); len(actions) != 0 {
				t.Errorf("the notice took %d actions before a person read it", len(actions))
			}
		}
		closing.finish(mail.ctx, t)
		run.Complete()
	})
}
