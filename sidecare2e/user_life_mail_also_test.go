//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// LIFE-2's other reports (INTEGRATION.md section 11): forged ones, which touch nobody, and one about a burner, which
// stops that burner and nothing else of its network. The networks, their mail and the loop operator are LIFE-2's.

package sidecare2e

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/api/handlers"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/smtpedgeservice"
)

// Two networks that share a sending address, and the loop operator that reports their mail.
type life2ReportWorld struct {
	world    *World
	space    *sdk.NetworkSpace
	settings *mailReportSealSettings
	ctx      context.Context
	networks []*mailNetwork
	// where each network's reports go, in networks' order
	routes []*mailReportNetwork
	since  time.Time
	cursor model.AbuseSmtpComplaintCursor
}

// The settings of a world whose mail reaches the world's own MX, and whose reports come back from it.
func life2AdjustWorld(settings *mailReportSealSettings) func(*WorldSettings) {
	return func(worldSettings *WorldSettings) {
		worldSettings.Blocks = DefaultWorldSettings().Blocks
		worldSettings.NetworkCount = settings.Mail.NetworkCount
		worldSettings.ClientsPerNetwork = settings.Mail.ClientsPerNetwork
		worldSettings.Hosts.CaseTimeout = settings.Mail.CaseTimeout
		worldSettings.mailFeedbackLoop = true
		worldSettings.SmtpFixtureVerifier = func(context.Context) sidecar.SmtpProofVerifier {
			// the stand-in prover writes EHLO and MAIL as its fourth and fifth records
			return sidecartest.NewFakeSmtpProofVerifier(&sidecartest.FakeSmtpProofScript{HoldAfterClientRecords: 3, MailForwardedAtClientRecord: 5})
		}
	}
}

// The mail world of LIFE-2's reports, with its networks set up. The test's end closes it.
func newLife2ReportWorld(t testing.TB, configure ...func(*WorldSettings)) *life2ReportWorld {
	t.Helper()
	settings := defaultMailReportSealSettings()
	settings.Mail.Aliases = []string{"inbox"}
	settings.ReporterLocalPart = "fbl"
	world, space := newUserSdkWorld(t, append([]func(*WorldSettings){life2AdjustWorld(settings)}, configure...)...)
	userVariantCleanup(t, world.Close)
	hosts := world.HostsSettings()
	userVariantCleanup(t, server.Testing_PushAbuseConfig(fmt.Sprintf(
		"protected_names: {roots: [%q], platform: [platform.fixture.example]}\n", hosts.SmtpRoot)))
	userVariantCleanup(t, server.Config.PushSimpleResource("smtpedge.yml", fmt.Appendf(nil,
		"root: %s\nreport_host: %s\nhelo_domain: %s\nsending_addresses:\n  - {address: %s, helo: %s}\n",
		hosts.SmtpRoot, hosts.SmtpReportHost, hosts.SmtpHeloDomain, hosts.SmtpAddress, hosts.SmtpHeloName)))
	userVariantCleanup(t, controller.InstallAbuseEffects())
	userVariantCleanup(t, controller.SetAbuseRecordMailer(&life2AbuseRecords{}))
	ctx, cancel := world.StepContext(t.Context(), settings.Mail.CaseTimeout)
	userVariantCleanup(t, cancel)
	self := &life2ReportWorld{world: world, space: space, settings: settings, ctx: ctx}
	self.networks = setUpMailNetworks(ctx, t, world, settings.Mail, addMailNetworks(ctx, t, world, settings.Mail))
	for _, network := range self.networks {
		self.routes = append(self.routes, life2ReportNetwork(ctx, t, world, network))
	}
	self.since = server.NowUtc().Add(-time.Minute)
	return self
}

// Delivers report to route's network and requires what the intake made of it.
func (self *life2ReportWorld) deliver(t testing.TB, route *mailReportNetwork, report []byte, want smtpedgeservice.SmtpReportOutcome) {
	t.Helper()
	before := self.world.PlatformReportOutcomes()[want]
	if err := mailReportAwaitDelivery(self.ctx, self.world, self.settings, &sync.RWMutex{}, route.Recipient, report); err != nil {
		t.Fatalf("deliver a report: %v", err)
	}
	if outcomes := self.world.PlatformReportOutcomes(); outcomes[want] != before+1 {
		t.Fatalf("the intake did not end the report as %s: %v", want, outcomes)
	}
}

// The worker's mail pass over what arrived, as it runs once a complaint's grace is over.
func (self *life2ReportWorld) pass(t testing.TB) *controller.AbuseMailPassResult {
	t.Helper()
	settings := controller.DefaultAbuseMailSettings()
	result := controller.RunAbuseMailPass(self.ctx, self.cursor, server.NowUtc().Add(settings.ComplaintGrace+time.Second), settings)
	if result.FailedCount != 0 || result.More {
		t.Fatalf("the mail pass left work behind: %+v", result)
	}
	self.cursor = result.Next
	return result
}

// Requires that nothing is held against the network at index: no halt, complaint or case.
func (self *life2ReportWorld) requireUntouched(t testing.TB, index int, what string) {
	t.Helper()
	network, route := self.networks[index], self.routes[index]
	if status := life2Status(self.ctx, t, self.world, network); len(status.Halts) != 0 {
		t.Errorf("%s halted %s: %+v", what, network.Name, status.Halts[0])
	}
	if page := life2ReadReports(self.ctx, t, self.world, self.settings, route, self.since); len(page.Complaints) != 0 || len(page.Aggregates) != 0 {
		t.Errorf("%s left %s %d complaints", what, network.Name, len(page.Complaints))
	}
	if count := life2CaseCount(self.ctx, network.NetworkId, route.Domain); count != 0 {
		t.Errorf("%s opened %d cases about %s", what, count, network.Name)
	}
}

// Somebody who wants the innocent network stopped forges reports of fraud, the one kind that stops a network at once.
// He writes one himself, changes one the operator signed, and hands the operator mail that the network never sent, or
// sent on another day, to report in good faith. None of them touches anybody. A true report of the same kind, about the
// other network's mail, stops that network at once and leaves the innocent one sending.
func TestE2eUserLife2ForgedReport(t *testing.T) {
	run := newUserVariantRun(t, "LIFE-2", userVariantHosted)
	closing := newLife2Close(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		mail := newLife2ReportWorld(t, closing.join)
		ctx, world := mail.ctx, mail.world
		sender, innocent := mail.networks[0], mail.networks[1]
		capture := world.T3().Net().Capture()
		spam := life2Send(ctx, t, world, mail.settings.Mail, sender, "spam", capture.CanaryText("spam"))
		letter := life2Send(ctx, t, world, mail.settings.Mail, innocent, "letter", capture.CanaryText("letter"))
		if letter.row.SendingAddress != spam.row.SendingAddress {
			t.Fatal("the two networks do not share a sending address")
		}

		const fraud = smtpedgeservice.SmtpComplaintTypeFraud
		sign := func(report []byte) []byte {
			t.Helper()
			signed, err := signWorldMailReport(ctx, world.dnssec.sender, "fbl", report)
			if err != nil {
				t.Fatal(err)
			}
			return signed
		}
		change := func(raw []byte, from, to string) []byte {
			t.Helper()
			if from == to || bytes.Count(raw, []byte(from)) != 1 {
				t.Fatalf("a forgery has nothing to change: %d places", bytes.Count(raw, []byte(from)))
			}
			return bytes.Replace(raw, []byte(from), []byte(to), 1)
		}
		// the same reference with its last character, a part of its MAC, another one
		invented := letter.ref[:len(letter.ref)-1] + "a"
		if invented == letter.ref {
			invented = letter.ref[:len(letter.ref)-1] + "b"
		}
		sentTime := letter.row.EndTime
		for _, forgery := range []struct {
			what   string
			report []byte
			want   smtpedgeservice.SmtpReportOutcome
		}{
			{
				what:   "a report nobody signed",
				report: life2FeedbackText(world, letter, letter.raw, sentTime, fraud, false),
				want:   smtpedgeservice.SmtpReportOutcomeUnverified,
			},
			{
				what: "a report changed after it was signed",
				report: change(life2Feedback(ctx, t, world, letter, smtpedgeservice.SmtpComplaintTypeAbuse, false),
					"Feedback-Type: "+smtpedgeservice.SmtpComplaintTypeAbuse, "Feedback-Type: "+fraud),
				want: smtpedgeservice.SmtpReportOutcomeUnverified,
			},
			{
				what:   "another's mail with the network's reference pasted in",
				report: sign(life2FeedbackText(world, letter, change(spam.raw, spam.ref, letter.ref), sentTime, fraud, false)),
				want:   smtpedgeservice.SmtpReportOutcomeUnattributed,
			},
			{
				what:   "mail with an invented reference",
				report: sign(life2FeedbackText(world, letter, change(letter.raw, letter.ref, invented), sentTime, fraud, false)),
				want:   smtpedgeservice.SmtpReportOutcomeUnattributed,
			},
			{
				what:   "the network's mail as if sent on another day",
				report: sign(life2FeedbackText(world, letter, letter.raw, sentTime.Add(-72*time.Hour), fraud, false)),
				want:   smtpedgeservice.SmtpReportOutcomeUnattributed,
			},
		} {
			mail.deliver(t, mail.routes[1], forgery.report, forgery.want)
			if result := mail.pass(t); result.ComplaintCaseCount != 0 || result.HaltRecordedCount != 0 || result.SuspendedCount != 0 {
				t.Errorf("%s left the mail pass work: %+v", forgery.what, result)
			}
			for index := range mail.networks {
				mail.requireUntouched(t, index, forgery.what)
			}
		}

		life1Cut(t, run, world, WorldBlockMxedgePlatform)
		mail.deliver(t, mail.routes[0], life2Feedback(ctx, t, world, spam, fraud, false), smtpedgeservice.SmtpReportOutcomeComplaint)
		status := life2Status(ctx, t, world, sender)
		if len(status.Halts) != 1 || status.Halts[0].Label != "" || status.Halts[0].Trigger != smtpedgeservice.SmtpHaltTriggerFraud {
			t.Fatalf("the true report of fraud did not stop its network: %+v", status.Halts)
		}
		halt := status.Halts[0]
		life2AwaitEdgeHalt(ctx, t, world, mail.settings, sender.NetworkId, "", halt.EndTime)
		life2CheckHaltedSend(ctx, t, world, mail.settings.Mail, sender, halt.EndTime)
		if result := mail.pass(t); result.HaltRecordedCount != 1 || result.SuspendedCount != 0 {
			t.Errorf("the mail pass recorded the true report as %+v", result)
		}
		if count := life2CaseCount(ctx, sender.NetworkId, mail.routes[0].Domain); count != 1 {
			t.Errorf("the true report opened %d cases, want one for a person to review", count)
		}
		mail.requireUntouched(t, 1, "the other network's halt")
		life2Send(ctx, t, world, mail.settings.Mail, innocent, "another-letter", capture.CanaryText("another letter"))
		closing.finish(ctx, t)
		run.Complete()
	})
}

// The sends an app heard about, each time it heard.
type life2SendEvents struct {
	stateLock sync.Mutex
	sendIds   []string
	changed   chan struct{}
}

// Keeps the id of each send, and wakes who waits for one.
func (self *life2SendEvents) add(event *sdk.SidecarEvent) {
	if event.Kind != string(sidecar.SidecarEventMailSend) || event.SendId == nil {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.sendIds = append(self.sendIds, event.SendId.String())
	close(self.changed)
	self.changed = make(chan struct{})
}

// Waits until the app heard of the send.
func (self *life2SendEvents) await(ctx context.Context, t testing.TB, sendId sidecar.Id, timeout time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		heard, changed := func() (bool, chan struct{}) {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			return slices.Contains(self.sendIds, sendId.String()), self.changed
		}()
		if heard {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the phone never heard of a send from the laptop: %v", ctx.Err())
		case <-changed:
		}
	}
}

// Waits until the app shows one domain for the send, as wanted.
func life2AwaitShown(ctx context.Context, t testing.TB, mail *sdk.SidecarMail, settings *WorldMailSettings, sendId sidecar.Id, wanted func(domain *sdk.SidecarSendDomain) bool) *sdk.SidecarSendDomain {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	id, err := sdk.ParseId(sendId.String())
	if err != nil {
		t.Fatal(err)
	}
	last := "no answer"
	for {
		callback, replies := connect.NewBlockingApiCallback[*sdk.SidecarSendResult](ctx)
		mail.GetSendResult(id, callback)
		select {
		case reply := <-replies:
			switch result := reply.Result; {
			case reply.Error != nil || result == nil:
				last = fmt.Sprint(reply.Error)
			case !result.Ok || result.Domains.Len() != 1:
				last = fmt.Sprintf("ok %t, code %q", result.Ok, result.Code)
			default:
				domain := result.Domains.Get(0)
				if wanted(domain) {
					return domain
				}
				last = fmt.Sprintf("%s, tried again at %d", domain.Outcome, domain.RetryAtMillis)
			}
		case <-ctx.Done():
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the phone never showed the send as wanted, last %s: %v", last, ctx.Err())
		case <-time.After(settings.RetryInterval):
		}
	}
}

// Queues a reply from the burner, and answers it with the token its subject carries.
func life2QueueReply(ctx context.Context, t testing.TB, world *World, settings *mailConcurrencySettings, network *mailNetwork, burner *sidecar.MailBurnerCreated, name string) (*sidecar.MailSendResult, string) {
	t.Helper()
	capture := world.T3().Net().Capture()
	token, text := "life2-"+name+"-"+capture.CanaryText(name+" subject"), capture.CanaryText(name)
	lifeShowed(world, network.Name, "the reply she writes", token, text)
	queued, err := network.ReaderMail.Reply(ctx, &sidecar.MailReplyArgs{
		From: burner.Address, To: []string{world.dnssec.sender.Address(settings.InternetTo)},
		Subject: mailSubjectPrefix + token, Text: text,
	})
	if err != nil || queued == nil || !queued.SentCopy {
		t.Fatalf("queue the burner's %s: %v", name, err)
	}
	network.WakeProver()
	return queued, token
}

// A shop reports the mail of one burner. That burner stops, for a day from the report, and its owner's phone says when
// its waiting reply goes. Her own address, and the other network, send on, and the phone follows them. When the shop
// takes the report back the burner is hers again.
func TestE2eUserLife2BurnerReported(t *testing.T) {
	requireUserSdkFixture(t)
	run := newUserVariantRun(t, "LIFE-2", userVariantHosted)
	closing := newLife2Close(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		mail := newLife2ReportWorld(t, closing.join)
		ctx, world, settings := mail.ctx, mail.world, mail.settings.Mail
		sender, neighbor, route := mail.networks[0], mail.networks[1], mail.routes[0]
		capture := world.T3().Net().Capture()

		phone := openUserSdkPhone(ctx, t, mail.space, sender.NetworkId, sender.OwnerUserId, sdk.SidecarComponentEvs, sdk.SidecarComponentMail)
		userVariantCleanup(t, func() { phone.close(t) })
		events := &life2SendEvents{changed: make(chan struct{})}
		listener := phone.app.AddEventListener(userSdkEventListener(events.add))
		userVariantCleanup(t, listener.Close)
		userFindAdmitPhone(ctx, t, sender.Owner(), phone.app)
		awaitUserMailShopSdkMail(t, ctx, phone.app.Core())
		phoneMail := phone.app.GetMail()
		if phoneMail == nil {
			t.Fatal("the enrolled phone has no mail view")
		}
		isSent := func(domain *sdk.SidecarSendDomain) bool { return domain.Outcome == sdk.SidecarSendOutcomeSent }

		burner, err := sender.ReaderMail.CreateBurner(ctx, &sidecar.MailBurnerCreateArgs{Site: "https://notebook-shop.example/account"})
		if err != nil || burner == nil || burner.Info == nil {
			t.Fatalf("create the shop's burner: %v", err)
		}
		_, burnerDomain, _ := strings.Cut(burner.Address, "@")
		if burner.Label == "" || burnerDomain != burner.Label+"."+sender.Domain {
			t.Fatalf("the burner's domain %q is not its network's own", burnerDomain)
		}
		queued, token := life2QueueReply(ctx, t, world, settings, sender, burner, "reply")
		reply := life2AwaitSent(ctx, t, world, settings, sender, "reply", queued, token)
		life2AwaitShown(ctx, t, phoneMail, settings.Mail, reply.sendId, isSent)

		mail.deliver(t, route, life2Feedback(ctx, t, world, reply, smtpedgeservice.SmtpComplaintTypeAbuse, true), smtpedgeservice.SmtpReportOutcomeComplaint)
		status := life2Status(ctx, t, world, sender)
		if len(status.Halts) != 1 || status.Halts[0].Label != burner.Label || status.Halts[0].Trigger != smtpedgeservice.SmtpHaltTriggerLabelComplaint ||
			status.Halts[0].EndTime-status.Halts[0].StartTime != smtpedgeservice.SmtpHaltDuration.Milliseconds() {
			t.Fatalf("the report did not stop the burner %s alone for a day: %+v", burner.Label, status.Halts)
		}
		halt := status.Halts[0]
		life2AwaitEdgeHalt(ctx, t, world, mail.settings, sender.NetworkId, burner.Label, halt.EndTime)
		held, heldToken := life2QueueReply(ctx, t, world, settings, sender, burner, "held-reply")
		life2RequireHeld(ctx, t, world, settings, sender, held, heldToken, halt.EndTime)
		shown := life2AwaitShown(ctx, t, phoneMail, settings.Mail, held.SendId, func(domain *sdk.SidecarSendDomain) bool {
			return domain.Outcome == sdk.SidecarSendOutcomeDeferred
		})
		if retry := time.UnixMilli(shown.RetryAtMillis); time.Minute < retry.Sub(time.UnixMilli(halt.EndTime)).Abs() {
			t.Errorf("the phone says the held reply goes at %s, and the halt ends at %s", retry.UTC(), time.UnixMilli(halt.EndTime).UTC())
		}

		// everything else of hers, and everything of the other network, from an edge that may have started again
		life1Cut(t, run, world, WorldBlockSmtpedge)
		own := life2Send(ctx, t, world, settings, sender, "own", capture.CanaryText("own mail"))
		events.await(ctx, t, own.sendId, settings.Mail.Timeout)
		life2AwaitShown(ctx, t, phoneMail, settings.Mail, own.sendId, isSent)
		mail.requireUntouched(t, 1, "the burner's halt")
		life2Send(ctx, t, world, settings, neighbor, "neighbor", capture.CanaryText("neighbor's mail"))

		if result := mail.pass(t); result.HaltRecordedCount != 1 || result.SuspendedCount != 0 {
			t.Errorf("the mail pass recorded the burner's halt as %+v", result)
		}
		action := model.GetAbuseAction(ctx, halt.HaltId)
		if action == nil || action.Kind != model.AbuseActionKindMailLabelHalt || action.Target != burnerDomain ||
			action.NetworkId == nil || *action.NetworkId != sender.NetworkId {
			t.Errorf("the burner's halt is recorded as %+v", action)
		}
		if standing, found := model.GetNetworkAbuseStanding(ctx, sender.NetworkId, server.NowUtc()); found && standing.Standing == model.AbuseStandingSuspended {
			t.Error("one burner's report suspended its network")
		}

		mail.deliver(t, route, life2Feedback(ctx, t, world, reply, smtpedgeservice.SmtpComplaintTypeNotSpam, true), smtpedgeservice.SmtpReportOutcomeComplaint)
		var appeal handlers.SmtpAppealResult
		life2Json(t, ctx, world, http.MethodPost, "/smtp/appeal", life2OwnerCredential(sender), http.StatusOK, &handlers.SmtpAppealArgs{HaltId: &halt.HaltId}, &appeal)
		if len(appeal.Halts) != 1 || appeal.Halts[0].HaltId != halt.HaltId || !appeal.Halts[0].Lifted {
			t.Fatalf("the corrected report still holds the burner: %+v", appeal.Halts)
		}
		life2AwaitEdgeHalt(ctx, t, world, mail.settings, sender.NetworkId, burner.Label, 0)
		queued, token = life2QueueReply(ctx, t, world, settings, sender, burner, "reply-again")
		again := life2AwaitSent(ctx, t, world, settings, sender, "reply-again", queued, token)
		life2AwaitShown(ctx, t, phoneMail, settings.Mail, again.sendId, isSent)
		closing.finish(ctx, t)
		run.Complete()
	})
}
