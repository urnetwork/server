//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TIER-22's mail (INTEGRATION.md section 7.10): Sam sends from hi@sam.example on his Community network until its five
// connections a day are used, and a new Community network sends from a domain of its own only once its account is
// verified. Each message is written in an app paired to the network's laptop, which sends it through smtpedge to a mail
// server outside URnetwork. The network's owner reads the first to a new address on his phone and approves it there. That
// server's owner judges each by the records at the customer's own DNS host.

package sidecare2e

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/dnsservice"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/smtpedgeservice"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
)

const (
	userTierPlanNewDomain = "workshop.example"
	// The time the sends to one day's cap take together, so that they fall on one UTC day.
	userTierPlanMailDay = 5 * time.Minute
	// The edge reckons the wait on Redis's clock and the device stamps it when the refusal arrives.
	userTierPlanMailTransit = 2 * time.Second
	// What the app's Send answers before the id of the request that waits for a person.
	userTierPlanMailPending = "approval_pending:"
)

// A Community network that sends from a domain of its own: its laptop's mail, and an app paired to it.
type userTierPlanMail struct {
	world    *World
	hosts    *WorldDnsHosts
	network  *WorldNetwork
	settings *WorldMailSettings
	// the signed-in owner
	root   string
	from   string
	client *sidecar.MailClient
	app    *sdk.SidecarMail
	// The owner, who answers for his laptop's mail on his phone.
	owner *casePerson
	phone *sdk.Sidecar
	// every message's text, and how many messages the owner was asked about
	text       string
	askedCount int
	// ends the apps and the two daemons, before the world they run in
	close func()
}

// A world with a mail edge and no network in it yet.
func newUserTierPlanMailWorld(t testing.TB, closing *caseClose) (*World, *sdk.NetworkSpace, *WorldDnsHosts) {
	t.Helper()
	world, space := newUserSdkWorld(t, func(settings *WorldSettings) {
		closing.join(settings)
		settings.NetworkCount = 0
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockSmtpedge, WorldBlockDns, WorldBlockDnsedge}
		settings.T3.NetworkStore = sidecart3.T3WorldStoreLocal
		settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		settings.Dnssec.Sender = defaultWorldInternetSenderSettings()
		// the switch dns.yml turns on with custom domains' mail: the edge answers their delegated selectors
		settings.AdjustDns = func(settings *dnsservice.DnsSettings) { settings.Delegated.Enabled = true }
		// the edge charges a connection once its verifier has let MAIL through, the record after EHLO's
		settings.SmtpFixtureVerifier = func(context.Context) sidecar.SmtpProofVerifier {
			return sidecartest.NewFakeSmtpProofVerifier(&sidecartest.FakeSmtpProofScript{HoldAfterClientRecords: 3, MailForwardedAtClientRecord: 5})
		}
		// a send that does not go prints why each of its attempts was held, which the sender logs at level 2
		settings.DumpLogLineCount = 200000
		device := *cmp.Or(settings.T3.Sidecar, sidecart3.DefaultT3SidecarSettings())
		device.MaxLogLevel = 2
		settings.T3.Sidecar = &device
	})
	hosts, err := world.StartDnsHosts(nil)
	if err != nil {
		t.Fatal(err)
	}
	return world, space, hosts
}

// A Community network named name, past the week and the day a new network and new mail wait, with domain verified and
// its records copied to its DNS host. Its app and laptop are ready to send as localPart@domain, the laptop through the
// sender its own mail runs, and its owner's phone to be asked.
func newUserTierPlanMail(ctx context.Context, t testing.TB, closing *caseClose, world *World, space *sdk.NetworkSpace, hosts *WorldDnsHosts, name, localPart, domain string) *userTierPlanMail {
	t.Helper()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	smoke := defaultWorldSmokeMailSettings()
	// The laptop's own mail sends, on a stand-in for its prover's hardware.
	network, err := world.AddNetworkBeforeMove(ctx, name, 2, func(_ string, device *sidecar.SidecarSettings) {
		measure := smoke.Prover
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
	})
	check(err)
	self := &userTierPlanMail{
		world: world, hosts: hosts, network: network, settings: smoke.Mail, from: localPart + "@" + domain,
		owner: newCasePerson(closing, name, nil),
	}
	capture := world.T3().Net().Capture()
	self.text = "The rehearsal room is free on Thursday. " + capture.CanaryText(name+"'s message")
	if tier := model.NetworkTierOfFresh(ctx, network.NetworkId); tier != model.NetworkTierFree {
		t.Fatalf("%s is on %s, not Community", name, tier)
	}
	check(worldAgeNetwork(ctx, network.NetworkId, smoke.SenderNetworkAge))
	root, signIn, err := model.MintNetworkSignIn(ctx, network.OwnerUserId, network.NetworkId, "password", false)
	check(err)
	if signIn == nil || root == "" {
		t.Fatalf("%s's owner did not sign in", name)
	}
	self.root = "Bearer " + root

	laptop := network.Owner()
	_, err = world.SaveAclPolicy(ctx, network, laptop, worldAclPolicy(smoke.AclGrants...))
	check(err)
	// The owner's yes to his address stands in here. His mail waits for him.
	standIn, err := world.InstallDeviceGate(ctx, laptop, sidecar.SidecarActionAliasCreate)
	check(err)
	// before anything asks for the laptop's mail, whose sender would otherwise look for public resolvers
	anchors, err := world.dnssec.Anchors()
	check(err)
	mailSettings := sidecar.DefaultMailSettings()
	mailSettings.CheckInterval, mailSettings.UnboundCheckInterval = self.settings.CheckInterval, self.settings.UnboundCheckInterval
	mailSettings.Receive.Enabled = false
	mailSettings.Send.ResolverFactory = func() (*sidecar.MailSenderResolver, error) {
		return &sidecar.MailSenderResolver{Doh: world.dnssec, Anchors: anchors, DialAuthority: world.dnssec.DialAuthority}, nil
	}
	_, err = laptop.Sidecar().MailWith(mailSettings)
	check(err)
	ends := []func(){}
	self.close = sync.OnceFunc(func() {
		for _, end := range slices.Backward(ends) {
			end()
		}
	})
	t.Cleanup(self.close)
	directory, err := os.MkdirTemp("", "ur-tier22-")
	check(err)
	ends = append(ends, func() { os.RemoveAll(directory) })
	appSettings := sdk.DefaultSidecarSettings()
	appSettings.Instance, appSettings.DaemonSocketDir = name, directory
	_, stopDaemon := openHome9MailDaemon(t, ctx, directory, name, laptop.Sidecar())
	ends = append(ends, stopDaemon)
	app, err := sdk.NewSidecarRemote(nil, appSettings)
	check(err)
	ends = append(ends, app.Close)
	device := pairHome9MailPhone(t, ctx, world, space, app, network, laptop)
	ends = append(ends, func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := device.CloseAndWait(closeCtx); err != nil {
			t.Errorf("close %s's phone connection: %v", name, err)
		}
	})
	if self.app = app.GetMail(); self.app == nil {
		t.Fatalf("%s's app shows no mail", name)
	}

	self.client, err = world.StartMail(ctx, laptop, false, self.settings)
	check(err)
	_, err = world.EnableMail(ctx, laptop, self.client, self.settings)
	check(err)
	check(worldAgeMailEnable(ctx, network.NetworkId, smoke.SenderMailAge))
	check(hosts.AddVerifiedDomain(ctx, self.root, domain, WorldDnsHostPlain, sidecartest.FakeDnsHostZoneSettings{Signed: true}))
	copyUserTierPlanRecords(t, ctx, world, hosts, self.root, domain, "")
	alias, err := self.client.CreateAlias(ctx, &sidecar.MailAliasCreateArgs{LocalPart: localPart})
	check(err)
	if alias == nil || !alias.Known {
		t.Fatalf("%s's address %s did not open", name, localPart)
	}
	// from here on the laptop's gate is a daemon's own: whether a person approved a correspondent before is read under
	// the state of the installed approval gate, which a gate in front of it hides
	laptop.Sidecar().InstallGate(standIn.next)
	check(world.AwaitSockets(ctx, laptop, nil))

	// the phone asks the owner for his laptop, over the record that each device's daemon keeps running in his vault
	vaultId, err := createWorldMemberVault(ctx, network)
	check(err)
	phone := network.Clients[1]
	_, err = phone.Follower().Client().WaitFor(ctx, laptop.Follower().Client().Pin().GetVersion())
	check(err)
	for _, device := range []*sidecart3.T3Device{laptop, phone} {
		record := bindUserMailApprovalRecord(ctx, t, device, vaultId)
		runCtx, stop := context.WithCancel(ctx)
		var running sync.WaitGroup
		running.Go(func() { record.Run(runCtx) })
		ends = append(ends, func() {
			stop()
			running.Wait()
		})
	}
	phoneDirectory, err := os.MkdirTemp("", "ur-tier22-")
	check(err)
	ends = append(ends, func() { os.RemoveAll(phoneDirectory) })
	phoneSettings := sdk.DefaultSidecarSettings()
	phoneSettings.Instance, phoneSettings.DaemonSocketDir = name+"-phone", phoneDirectory
	phoneDaemon, stopPhoneDaemon := openHome9MailDaemon(t, ctx, phoneDirectory, phoneSettings.Instance, phone.Sidecar())
	ends = append(ends, stopPhoneDaemon)
	for _, method := range append(sidecar.DaemonApprovalsAppMethods(), sidecar.DaemonApprovalListMethod(userPendingApprovals(phone.Sidecar()))) {
		check(phoneDaemon.RegisterMethod(method))
	}
	self.phone, err = sdk.NewSidecarRemote(nil, phoneSettings)
	check(err)
	ends = append(ends, self.phone.Close)
	check(s5Wait(ctx, func() error {
		if self.phone.GetSidecarId() == nil {
			return errors.New("the phone's app has not read its device")
		}
		return nil
	}))
	return self
}

// The app sends one message from the network's own domain to the correspondent outside URnetwork. While the laptop holds
// it for the owner, he reads it on his phone and approves it there, and the app sends the same draft again.
func (self *userTierPlanMail) send(ctx context.Context, t testing.TB, subject string) *sdk.SidecarResult {
	t.Helper()
	recipient := self.world.dnssec.sender.Address("orders")
	draft := home9MailDraft(self.from, recipient, subject, self.text)
	first := sendHome9MailSdk(t, ctx, self.app, draft)
	approvalId, waits := strings.CutPrefix(first.Value, userTierPlanMailPending)
	if !waits {
		return first
	}
	if first.Ok {
		t.Fatalf("the app says %q went while it waits for its owner: %+v", subject, first)
	}
	self.askedCount++
	card := self.owner.approve(ctx, t, self.network.Name+"'s phone", self.phone, &casePersonCard{
		Kind: sdk.SidecarApprovalKindRequest, Action: "mail_send", Reads: []string{subject, recipient, self.text},
	})
	if card.ApprovalId.String() != approvalId {
		t.Fatalf("the owner approved %s, not the %s that %q waits for", card.ApprovalId, approvalId, subject)
	}
	waitCtx, cancel := context.WithTimeout(ctx, self.settings.Timeout)
	defer cancel()
	for {
		again := sendHome9MailSdk(t, waitCtx, self.app, draft)
		if again.Value != first.Value {
			return again
		}
		select {
		case <-waitCtx.Done():
			t.Fatalf("the laptop never took its owner's yes to %q: %v", subject, waitCtx.Err())
		case <-time.After(self.settings.RetryInterval):
		}
	}
}

// What the app shows of a send once wanted.
func (self *userTierPlanMail) awaitSend(ctx context.Context, t testing.TB, sendId string, wanted func(domain *sdk.SidecarSendDomain) bool) *sdk.SidecarSendDomain {
	t.Helper()
	id, err := sdk.ParseId(sendId)
	if err != nil {
		t.Fatalf("the app's send has no id: %v", err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, self.settings.Timeout)
	defer cancel()
	var last *sdk.SidecarSendDomain
	for {
		callback, replies := connect.NewBlockingApiCallback[*sdk.SidecarSendResult](waitCtx)
		self.app.GetSendResult(id, callback)
		select {
		case reply := <-replies:
			if result := reply.Result; reply.Error == nil && result != nil && result.Ok && result.Domains.Len() == 1 {
				last = result.Domains.Get(0)
				if wanted(last) {
					return last
				}
			}
		case <-waitCtx.Done():
		}
		select {
		case <-waitCtx.Done():
			lines := slices.DeleteFunc(self.world.SidecarLogLines(self.network.Owner().Name), func(line string) bool { return !strings.Contains(line, "[smtp]") })
			t.Fatalf("the app's send stayed at %+v: %v; today %+v, %d connections to the correspondent\n%s", last, waitCtx.Err(),
				self.status(ctx, t).Today, self.world.dnssec.sender.Mx().Connections(), strings.Join(lines, "\n"))
		case <-time.After(self.settings.RetryInterval):
		}
	}
}

// Sends one message, which the correspondent's server takes once. By the customer's own records it is his: signed
// under a key at his domain, and aligned with the address he sent it from.
func (self *userTierPlanMail) deliver(ctx context.Context, t testing.TB, subject string) {
	t.Helper()
	shop := self.world.dnssec.sender
	before := len(shop.Mx().Transactions())
	sent := self.send(ctx, t, subject)
	if !sent.Ok {
		t.Fatalf("the app could not send %q from %s: %s (%s)", subject, self.from, sent.Message, sent.Code)
	}
	outcome := self.awaitSend(ctx, t, sent.Value, func(domain *sdk.SidecarSendDomain) bool { return domain.Outcome == sdk.SidecarSendOutcomeSent })
	if outcome.Domain != shop.Domain() {
		t.Fatalf("%q went to %+v", subject, outcome)
	}
	transactions := shop.Mx().Transactions()[before:]
	if len(transactions) != 1 || !transactions[0].Secure || !slices.Equal(transactions[0].Recipients, []string{"<" + shop.Address("orders") + ">"}) ||
		!bytes.Contains(transactions[0].Message, []byte(subject)) {
		t.Fatalf("the correspondent's server took %q in %d transactions", subject, len(transactions))
	}
	receiver := self.hosts.NewReceiver(sidecartest.DmarcRfc9989, nil)
	verdict, err := receiver.Judge(ctx, &sidecartest.DmarcMail{
		Source: netip.MustParseAddr("203.0.113.25"), Helo: "mail.outbound.example",
		MailFrom: strings.Trim(transactions[0].Sender, "<>"), Message: transactions[0].Message,
	})
	if err != nil || !verdict.DkimAligned || verdict.Discovery == nil || "@"+verdict.Discovery.AuthorDomain != self.from[strings.Index(self.from, "@"):] {
		t.Fatalf("the correspondent does not find %q signed by the domain of %s: %+v, %v", subject, self.from, verdict, err)
	}
}

// The network's caps and today's counts, as its device reads them.
func (self *userTierPlanMail) status(ctx context.Context, t testing.TB) *model.SmtpStatusResult {
	t.Helper()
	status := userTeamDomainCall[model.SmtpStatusResult](t, ctx, self.world, http.MethodGet, "/smtp/status", self.network.Owner().Bearer(), nil)
	if status.Today == nil || !status.Enforced || status.Tier != string(model.NetworkTierFree) {
		t.Fatalf("the network's mail status is not an enforced Community's: %+v", status)
	}
	return status
}

// Waits until today's connections are count, and fails past it.
func (self *userTierPlanMail) awaitConnectionCount(ctx context.Context, t testing.TB, count int64) *model.SmtpStatusResult {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(ctx, self.settings.Timeout)
	defer cancel()
	for {
		status := self.status(waitCtx, t)
		if status.Today.ConnectionCount == count {
			return status
		}
		if count < status.Today.ConnectionCount {
			t.Fatalf("%d sends counted as %d connections", count, status.Today.ConnectionCount)
		}
		select {
		case <-waitCtx.Done():
			t.Fatalf("%d sends counted as %d connections: %v", count, status.Today.ConnectionCount, waitCtx.Err())
		case <-time.After(self.settings.RetryInterval):
		}
	}
}

// Holds that no message is left to send.
func (self *userTierPlanMail) checkOutboxEmpty(ctx context.Context, t testing.TB) {
	t.Helper()
	mailbox, err := self.client.SmtpMailbox()
	if err != nil {
		t.Fatal(err)
	}
	if entries, err := mailbox.ListOutbox(ctx); err != nil || len(entries) != 0 {
		t.Fatalf("%d messages wait in the outbox: %v", len(entries), err)
	}
}

// Takes back the verification of the owner's one sign-in address, as an address added and never proven stands, and
// answers it.
func unverifyUserTierPlanAccount(ctx context.Context, t testing.TB, network *WorldNetwork) string {
	t.Helper()
	address := ""
	server.Tx(ctx, func(tx server.PgTx) {
		server.Raise(tx.QueryRow(ctx, `
			UPDATE network_user_auth_password SET verified = false WHERE user_id = $1 RETURNING user_auth
		`, network.OwnerUserId).Scan(&address))
	})
	if address == "" || model.UpdateNetworkVerified(ctx, network.NetworkId) {
		t.Fatal("the new network's account still reads as verified")
	}
	return address
}

// The owner asks for a code in his account, reads it in his mail and enters it, still signed in.
func (self *userTierPlanMail) verifyAccount(ctx context.Context, t testing.TB, address string) {
	t.Helper()
	mailbox := &userTeamDomainSignupMailbox{address: address, codes: make(chan string, 1)}
	previous := controller.GetAWSMessageSender()
	controller.SetMessageSender(mailbox)
	defer controller.SetMessageSender(previous)
	sent := userTeamDomainCall[controller.AuthVerifySendResult](t, ctx, self.world, http.MethodPost, "/auth/verify-send", self.root,
		&controller.AuthVerifySendArgs{UserAuth: address, UseNumeric: true})
	if sent.Error != nil {
		t.Fatalf("the account's code was not sent: %+v", sent.Error)
	}
	var code string
	select {
	case code = <-mailbox.codes:
	default:
		t.Fatal("no code reached the owner's mail")
	}
	verified := userTeamDomainCall[model.AuthVerifyResult](t, ctx, self.world, http.MethodPost, "/auth/verify", self.root,
		&model.AuthVerifyArgs{UserAuth: address, VerifyCode: code})
	if verified.Error != nil || verified.Network == nil || verified.Network.ByJwt == "" {
		t.Fatalf("the code did not verify the account: %+v", verified.Error)
	}
}

// The edge's quota clock.
func userTierPlanRedisTime(ctx context.Context, t testing.TB) time.Time {
	t.Helper()
	var now time.Time
	var readErr error
	if recovered := server.HandleError(func() {
		server.Redis(ctx, func(client server.RedisClient) { now, readErr = client.Time(ctx).Result() })
	}); recovered != nil || readErr != nil {
		t.Fatalf("read the quota's clock: %v, %v", readErr, recovered)
	}
	return now.UTC()
}

// The end of the UTC day the case's sends fall on, once enough of it is left for all of them.
func awaitUserTierPlanMailDay(ctx context.Context, t testing.TB) time.Time {
	t.Helper()
	for {
		now := userTierPlanRedisTime(ctx, t)
		end := now.Truncate(24 * time.Hour).Add(24 * time.Hour)
		if userTierPlanMailDay < end.Sub(now) {
			return end
		}
		select {
		case <-time.After(end.Sub(now) + time.Second):
		case <-ctx.Done():
			t.Fatalf("wait for the next UTC day: %v", ctx.Err())
		}
	}
}

// How many preambles smtpedge refused for reason.
func userTierPlanQuotaRefusals(t testing.TB, reason string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	count := 0.0
	for _, family := range families {
		if family.GetName() != "urnetwork_smtpedge_quota_refusals_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "reason" && label.GetValue() == reason {
					count += metric.GetCounter().GetValue()
				}
			}
		}
	}
	return count
}

// See the file's comment.
func runUserTier22Mail(t testing.TB, closing *caseClose, run *userTierStorageQualification) {
	world, space, hosts := newUserTierPlanMailWorld(t, closing)
	defer world.Close()
	ctx, cancel := world.StepContext(t.Context(), 9*time.Minute)
	defer cancel()
	shop := world.dnssec.sender

	// The new network's owner has a domain and mail, and an address on his account that he never proved.
	fresh := newUserTierPlanMail(ctx, t, closing, world, space, hosts, "workshop", "hello", userTierPlanNewDomain)
	defer fresh.close()
	address := unverifyUserTierPlanAccount(ctx, t, fresh.network)
	if refused := fresh.send(ctx, t, "Opening hours"); refused.Ok || refused.Value != "" {
		t.Fatalf("a network whose account isn't verified sent from its own domain: %+v", refused)
	}
	if fresh.askedCount != 0 {
		t.Fatal("the owner was asked to approve a message his network may not send")
	}
	fresh.checkOutboxEmpty(ctx, t)
	if status := fresh.status(ctx, t); status.Today.ConnectionCount != 0 || shop.Mx().Connections() != 0 {
		t.Fatalf("the refused send made %d connections", status.Today.ConnectionCount)
	}
	fresh.verifyAccount(ctx, t, address)
	fresh.deliver(ctx, t, "Opening hours")
	if fresh.askedCount != 1 {
		t.Fatalf("the owner was asked %d times about the network's first message", fresh.askedCount)
	}
	if run != nil && run.chaos {
		if err := world.Restart(WorldBlockSmtpedge); err != nil {
			t.Fatalf("restart the mail edge: %v", err)
		}
		run.faults++
	}

	// Sam's five sends of the day go out, and the sixth is Community's cap.
	sam := newUserTierPlanMail(ctx, t, closing, world, space, hosts, "sam", "hi", userTierPlanDomain)
	defer sam.close()
	dayEnd := awaitUserTierPlanMailDay(ctx, t)
	limit := sam.status(ctx, t).Limits[smtpedgeservice.SmtpLimitConnectionsPerDay]
	if limit != 5 {
		t.Fatalf("Community sends %d connections a day, not 5", limit)
	}
	for _, subject := range []string{"Set list", "Stage plan", "Load-in", "Ticket count", "Parking"} {
		sam.deliver(ctx, t, subject)
	}
	used := sam.awaitConnectionCount(ctx, t, limit)
	if used.Limits[smtpedgeservice.SmtpLimitRecipientsPerDay] <= used.Today.RecipientCount || used.Limits[smtpedgeservice.SmtpLimitBytesPerDay] <= used.Today.ByteCount {
		t.Fatalf("another of Community's daily caps is used too: %+v of %v", used.Today, used.Limits)
	}
	connections, refusals := shop.Mx().Connections(), userTierPlanQuotaRefusals(t, "connections_per_day")
	sixth := sam.send(ctx, t, "Encore")
	if !sixth.Ok {
		t.Fatalf("the app did not take Sam's sixth message: %s (%s)", sixth.Message, sixth.Code)
	}
	held := sam.awaitSend(ctx, t, sixth.Value, func(domain *sdk.SidecarSendDomain) bool {
		until := time.UnixMilli(domain.RetryAtMillis).Sub(dayEnd)
		return domain.Outcome == sdk.SidecarSendOutcomeDeferred && until.Abs() <= userTierPlanMailTransit
	})
	// it names the cap, and says when the message goes
	if held.TlsLevel != 0 || held.ReplyCode != 0 || !strings.Contains(held.Copy, "limit of 5 sends a day") || !strings.Contains(held.Copy, "Sending again at ") {
		t.Fatalf("the app shows the sixth send as %+v", held)
	}
	closing.Screens().Showed("sam's app", "the sixth send", held.Copy)
	if userTierPlanQuotaRefusals(t, "connections_per_day") <= refusals {
		t.Fatal("the edge did not refuse the sixth send for the day's connections")
	}
	after := sam.status(ctx, t)
	if after.Today.ConnectionCount != limit || after.Today.RecipientCount != used.Today.RecipientCount || shop.Mx().Connections() != connections {
		t.Fatalf("the sixth send reached the correspondent or counted: %+v, %d connections of %d", after.Today, shop.Mx().Connections(), connections)
	}
	if end := userTierPlanRedisTime(ctx, t).Truncate(24 * time.Hour).Add(24 * time.Hour); !end.Equal(dayEnd) {
		t.Fatal("the sends crossed into the next UTC day")
	}

	// Sam's cap is his own: the other network still sends.
	fresh.deliver(ctx, t, "Closing hours")
	// a person who approved one message to an address is not asked about the next (owner decision 280)
	if sam.askedCount != 1 || fresh.askedCount != 1 {
		t.Fatalf("Sam was asked about %d of his six messages, and the other owner about %d of two", sam.askedCount, fresh.askedCount)
	}
	closing.finish(ctx, t)
}
