//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// sidecartest's outside parties at a World (INTEGRATION.md 10.8, items 5 and 15): what each family's cases call to put
// a company's audit webhook, its identity provider, the mailbox providers' reports or URnetwork's support workspace
// beside the world's own api, listeners and push. Each helper touches the seam production has there and nothing else.
// sidecart3.ScrapeT3Metrics and the monitort3 package are item 15's.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/pushservice"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/smtpedgeservice"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/monitor"
	"github.com/urnetwork/server/monitort3"
	"github.com/urnetwork/server/sidecarhost"
	"github.com/urnetwork/server/sidecart3"
)

// Calls the world's api as authorization, decoding a 200's answer into result.
func worldOutsideApi(ctx context.Context, t testing.TB, world *World, method string, path string, authorization string, args any, result any) {
	t.Helper()
	status, answer, err := world.T3().Api().Call(ctx, method, path, authorization, args)
	if err != nil || status != http.StatusOK {
		t.Fatalf("%s %s answered %d: %v", method, path, status, err)
	}
	if err := json.Unmarshal(answer, result); err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
}

// A company's audit webhook receiver, which api's own HTTPS sender reaches until the test ends. clock is what the
// receiver judges a signature's age by: the test's, moved with the time it gives model.DeliverNetworkAuditWebhooks.
func openWorldAuditSink(t testing.TB, clock sidecar.Clock) *sidecartest.AuditWebhookSink {
	t.Helper()
	sink, err := sidecartest.NewAuditWebhookSink(clock, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sink.Close)
	rootKey := make([]byte, 32)
	if _, err := rand.Read(rootKey); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(model.Testing_SetNetworkAuditWebhookRootKey(rootKey))
	model.SetNetworkAuditWebhookSender(sidecart3.NewT3AuditWebhookSender(sink.Party()))
	t.Cleanup(func() { model.SetNetworkAuditWebhookSender(nil) })
	return sink
}

// Registers sink's URL as the owner at api, and gives sink the key api shows once.
func addWorldAuditWebhook(ctx context.Context, t testing.TB, world *World, sink *sidecartest.AuditWebhookSink, ownerRoot string) server.Id {
	t.Helper()
	added := &model.NetworkAuditWebhookResult{}
	worldOutsideApi(ctx, t, world, http.MethodPost, "/network/audit-webhook", ownerRoot, &model.NetworkAuditWebhookArgs{Url: sink.Url()}, added)
	key, err := base64.RawURLEncoding.DecodeString(added.SigningKey)
	if added.Error != nil || added.WebhookId == nil || err != nil || len(key) == 0 {
		t.Fatalf("api registered no webhook: %v, %v", added.Error, err)
	}
	sink.AddWebhook(added.WebhookId.String(), key)
	return *added.WebhookId
}

// Has api issue the network's directory bearer, which ends the one before it.
func issueWorldScimBearer(ctx context.Context, t testing.TB, world *World, ownerRoot string) *model.NetworkScimTokenResult {
	t.Helper()
	issued := &model.NetworkScimTokenResult{}
	worldOutsideApi(ctx, t, world, http.MethodPost, "/network/scim-token", ownerRoot, &model.NetworkScimTokenArgs{}, issued)
	if issued.Error != nil || !issued.ScimOn || issued.ScimBearer == "" {
		t.Fatalf("api issued no directory bearer: %v", issued.Error)
	}
	return issued
}

// The company's identity provider writing to the network's directory at the world's api, under a bearer of its own.
func openWorldScim(ctx context.Context, t testing.TB, world *World, ownerRoot string) *sidecartest.ScimClient {
	t.Helper()
	issued := issueWorldScimBearer(ctx, t, world, ownerRoot)
	target, err := url.Parse(issued.ScimUrl)
	if err != nil {
		t.Fatal(err)
	}
	// the URL names WARP_DOMAIN's api, which the world serves at its own origin
	return sidecartest.NewScimClient(&sidecartest.ScimClientArgs{HttpClient: world.apiClient(), Url: world.apiOrigin() + target.Path, Bearer: issued.ScimBearer})
}

// The mailbox provider behind the world's internet sender: its reports are signed by the sender's key, which the
// world's DNS publishes, and go over SMTP to the platform listener as any outside MTA's do.
func openWorldMailReports(t testing.TB, world *World, settings *mailReportSealSettings) *sidecartest.MailReportsFeed {
	t.Helper()
	sender := world.dnssec.sender
	if sender == nil {
		t.Fatal("the world serves no internet sender to report")
	}
	return sidecartest.NewMailReportsFeed(&sidecartest.MailReportsFeedArgs{
		Domain: sender.Domain(),
		Sign: func(ctx context.Context, message []byte) ([]byte, error) {
			return signWorldMailReport(ctx, sender, settings.ReporterLocalPart, message)
		},
		Deliver: func(ctx context.Context, recipient string, raw []byte) error {
			return mailReportDeliver(ctx, world, settings, recipient, raw)
		},
	})
}

// URnetwork's support workspace beside a world: each event wakes the member's devices through the world's own push, by
// sidecar id, as the feedback block does.
type worldSupport struct {
	*sidecartest.FakeSupport
	push *pushservice.HintWriter

	stateLock        sync.Mutex
	memberSidecarIds map[sidecar.Id][]connect.Id
	hintErrs         []error
}

// The world's push as a support workspace wakes devices through it, by sidecar id. A sleeping device is woken through
// wake too, as support's service does; nil wakes nobody.
func newWorldSupportPush(t testing.TB, world *World, wake *pushservice.WakeEnqueuer) *pushservice.HintWriter {
	t.Helper()
	resolver, err := server.NewSidecarIdentityClientsResolver(&server.SidecarIdentityClientsResolverArgs{
		ApiUrl: world.apiOrigin(), Bearer: world.bearer(server.InternalGateCallerGkm), HttpClient: world.apiClient(),
	})
	if err != nil {
		t.Fatal(err)
	}
	push, err := pushservice.NewWakingHintWriter(world.T3().Host().Redis, nil, resolver, nil, wake)
	if err != nil {
		t.Fatal(err)
	}
	return push
}

func openWorldSupport(ctx context.Context, t testing.TB, world *World, host string) *worldSupport {
	t.Helper()
	return openWorldSupportWithWakes(ctx, t, world, host, nil)
}

// The same, whose hints wake a sleeping device through wake too, as support's service does, or wake nobody when nil.
func openWorldSupportWithWakes(ctx context.Context, t testing.TB, world *World, host string, wake *pushservice.WakeEnqueuer) *worldSupport {
	t.Helper()
	self := &worldSupport{push: newWorldSupportPush(t, world, wake), memberSidecarIds: map[sidecar.Id][]connect.Id{}}
	settings := sidecartest.DefaultFakeSupportSettings()
	settings.Host = host
	var err error
	self.FakeSupport, err = sidecartest.NewFakeSupport(&sidecartest.FakeSupportArgs{
		// the feedback tokens the world's api signs, as the feedback block verifies them, beside those a test admits
		Authenticator: sidecarhost.NewAuthenticatorWithVerifier(world.T3().ServiceTokens()),
		Hint:          func(hint *sidecartest.FakeSupportHint) { self.hint(ctx, hint) },
		Settings:      settings,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(self.FakeSupport.Close)
	return self
}

// Lets device in under token, as api's service token names it, and wakes it with its member's others.
func (self *worldSupport) admitDevice(device *sidecart3.T3Device, token string) {
	self.admit(device.Sidecar().Identity(), device.MemberId, token)
}

// Lets the device of identity in under token, as one of memberId's.
func (self *worldSupport) admit(identity *sidecar.SidecarIdentity, memberId sidecar.Id, token string) {
	self.Admit(token, sidecartest.FakeSupportDevice(identity.NetworkId, memberId, identity.SidecarId, time.Now().Add(time.Hour)))
	self.wakeSidecar(memberId, identity.SidecarId)
}

// Wakes sidecarId with memberId's other devices from now on: what the feedback block reads from its member's rows.
func (self *worldSupport) wakeSidecar(memberId sidecar.Id, sidecarId sidecar.Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.memberSidecarIds[memberId] = append(self.memberSidecarIds[memberId], connect.Id(sidecarId))
}

func (self *worldSupport) hint(ctx context.Context, hint *sidecartest.FakeSupportHint) {
	if hint.MemberId == nil {
		return
	}
	err := func() error {
		clientHint, err := sidecar.NewSupportClientHint(sidecar.SupportProductUrnetwork, hint.Entry, hint.Seq, uint64(time.Now().UnixMilli()))
		if err != nil {
			return err
		}
		self.stateLock.Lock()
		sidecarIds := slices.Clone(self.memberSidecarIds[*hint.MemberId])
		self.stateLock.Unlock()
		if sender := connect.Id(hint.SenderSidecarId); hint.IsSenderTagged && !slices.Contains(sidecarIds, sender) {
			// a tagged sender hears of its own items, as the feedback block wakes it
			sidecarIds = append(sidecarIds, sender)
		}
		return self.push.HintSidecars(ctx, sidecarIds, clientHint)
	}()
	if err != nil {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.hintErrs = append(self.hintErrs, err)
	}
}

// How many wakes the world's push took, and what it refused.
func (self *worldSupport) wakes() (uint64, []error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.push.Stats().HintedCount, slices.Clone(self.hintErrs)
}

// What device's push holds of the support topic, oldest first: all that a wake says.
func (self *worldSupport) deviceHints(ctx context.Context, t testing.TB, world *World, device *sidecart3.T3Device) []*protocol.PushHint {
	t.Helper()
	return worldSupportHints(ctx, t, world, device.Sidecar().Identity().ClientId)
}

// What the push of the client clientId holds of the support topic, oldest first.
func worldSupportHints(ctx context.Context, t testing.TB, world *World, clientId sidecar.Id) []*protocol.PushHint {
	t.Helper()
	redis := world.T3().Host().Redis
	entries, err := redis.StreamRange(ctx, pushservice.HintStreamKey(connect.Id(clientId)), "", pushservice.DefaultHintWriterSettings().StreamMaxLength)
	if err != nil {
		t.Fatal(err)
	}
	hints := []*protocol.PushHint{}
	for _, entry := range entries {
		hint, err := pushservice.ParseHintEntry(entry)
		if err != nil {
			t.Fatal(err)
		}
		if hint.Topic == sidecar.PushTopicSupport {
			hints = append(hints, hint)
		}
	}
	return hints
}

// The company's side of a Team against the real api: its directory writes and is cut off with its bearer, and its
// webhook receives the whole audit through an outage, signed and chained.
func TestE2eOutsidePartiesTeam(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		teamSettings := DefaultWorldTeamSettings()
		teamSettings.Name = "outside"
		teamSettings.OwnerDeviceCount = 1
		teamSettings.Tags = nil
		team, err := world.AddTeamNetwork(ctx, teamSettings)
		if err != nil {
			t.Fatal(err)
		}

		clock := sidecartest.NewFakeClock(server.NowUtc())
		sink := openWorldAuditSink(t, clock)
		webhookId := addWorldAuditWebhook(ctx, t, world, sink, team.Owner.Root)

		scim := openWorldScim(ctx, t, world, team.Owner.Root)
		if config, err := scim.ProviderConfig(ctx); err != nil || config == nil {
			t.Fatalf("the directory's configuration: %v", err)
		}
		dee, err := world.NewPerson(ctx, "dee")
		if err != nil {
			t.Fatal(err)
		}
		created, err := scim.CreateUser(ctx, sidecartest.NewScimUser(dee.Email, "Dee Fixture", "dee-directory-id"))
		if err != nil || created.Id == "" {
			t.Fatalf("the provider created %+v: %v", created, err)
		}
		// a provider that repeats itself is told the person waits already, and finds them by name
		if _, err := scim.CreateUser(ctx, sidecartest.NewScimUser(dee.Email, "Dee Fixture", "dee-directory-id")); sidecartest.ScimStatusOf(err) != http.StatusConflict {
			t.Fatalf("a provider's repeat: %v", err)
		}
		if found, err := scim.FindUser(ctx, dee.Email); err != nil || found == nil || found.Id != created.Id {
			t.Fatalf("the provider finds %+v: %v", found, err)
		}
		owner := team.Owner.MemberId.String()
		staff, err := scim.CreateGroup(ctx, "staff", owner)
		if err != nil {
			t.Fatal(err)
		}
		audit, err := scim.CreateGroup(ctx, "audit")
		if err != nil {
			t.Fatal(err)
		}
		if err := scim.MoveMember(ctx, owner, staff.Id, audit.Id); err != nil {
			t.Fatal(err)
		}
		for id, want := range map[string]int{staff.Id: 0, audit.Id: 1} {
			group, err := scim.Group(ctx, id)
			if err != nil || len(group.Members) != want {
				t.Fatalf("group %s holds %+v: %v", id, group, err)
			}
		}
		changes := &model.GetNetworkScimChangesResult{}
		worldOutsideApi(ctx, t, world, http.MethodGet, "/network/scim-changes", team.Owner.Root, nil, changes)
		if !slices.ContainsFunc(changes.Changes, func(change *model.NetworkScimChange) bool {
			return change.Kind == model.NetworkScimChangeKindUserCreate && change.ChangeId.String() == created.Id
		}) {
			t.Fatalf("Dee does not wait for the owner among %d changes", len(changes.Changes))
		}
		next := issueWorldScimBearer(ctx, t, world, team.Owner.Root)
		if _, err := scim.Groups(ctx); sidecartest.ScimStatusOf(err) != http.StatusUnauthorized {
			t.Fatalf("the replaced bearer: %v", err)
		}
		scim.SetBearer(next.ScimBearer)
		if groups, err := scim.Groups(ctx); err != nil || len(groups) != 2 {
			t.Fatalf("the new bearer lists %d groups: %v", len(groups), err)
		}
		// the rest of what a provider sends: a group renamed and one deleted, and a person written whole, then switched
		// off before anybody invited them, whom a delete finds gone
		if err := scim.RenameGroup(ctx, audit.Id, "auditors"); err != nil {
			t.Fatal(err)
		}
		if err := scim.DeleteGroup(ctx, staff.Id); err != nil {
			t.Fatal(err)
		}
		if renamed, err := scim.FindGroup(ctx, "auditors"); err != nil || renamed == nil || renamed.Id != audit.Id || len(renamed.Members) != 1 {
			t.Fatalf("the renamed group is %+v: %v", renamed, err)
		}
		if groups, err := scim.Groups(ctx); err != nil || len(groups) != 1 {
			t.Fatalf("after one was deleted the directory lists %d groups: %v", len(groups), err)
		}
		if replaced, err := scim.ReplaceUser(ctx, created); err != nil || replaced.Id != created.Id || !replaced.IsActive {
			t.Fatalf("the person written whole is %+v: %v", replaced, err)
		}
		if users, err := scim.Users(ctx); err != nil || len(users) != 2 {
			t.Fatalf("the directory lists %d people: %v", len(users), err)
		}
		if withdrawn, err := scim.SetUserActive(ctx, created.Id, false); err != nil || withdrawn.IsActive {
			t.Fatalf("the person switched off is %+v: %v", withdrawn, err)
		}
		if _, err := scim.User(ctx, created.Id); sidecartest.ScimStatusOf(err) != http.StatusNotFound {
			t.Fatalf("a person nobody waits for any more: %v", err)
		}
		if err := scim.DeleteUser(ctx, created.Id); sidecartest.ScimStatusOf(err) != http.StatusNotFound {
			t.Fatalf("a delete of them: %v", err)
		}

		// the receiver is down for an hour, then takes the page and loses its answer
		webhookSettings := model.DefaultNetworkAuditWebhookSettings()
		down := sink.Party().AddFault(sidecartest.OutsidePartyFaultArgs{Kind: sidecartest.OutsidePartyFaultRefuse, Until: clock.Now().Add(time.Hour)})
		if result := model.DeliverNetworkAuditWebhooks(ctx, clock.Now(), nil, webhookSettings); result.FailedCount != 1 || down.ActedCount() != 1 {
			t.Fatalf("the outage failed %d deliveries and acted %d times", result.FailedCount, down.ActedCount())
		}
		clock.Advance(time.Hour)
		lost := sink.Party().AddFault(sidecartest.OutsidePartyFaultArgs{Kind: sidecartest.OutsidePartyFaultLoseAnswer, Count: 1})
		for range 2 {
			model.DeliverNetworkAuditWebhooks(ctx, clock.Now(), nil, webhookSettings)
			clock.Advance(webhookSettings.RetryMaxDelay)
		}
		if lost.ActedCount() != 1 || sink.Siem().RepeatCount() == 0 {
			t.Fatalf("the lost answer acted %d times and brought %d repeats", lost.ActedCount(), sink.Siem().RepeatCount())
		}
		if err := sink.Check(); err != nil {
			t.Fatal(err)
		}
		if err := sink.Siem().Check(); err != nil {
			t.Fatal(err)
		}
		shown := &model.GetNetworkAdminEventsResult{}
		worldOutsideApi(ctx, t, world, http.MethodGet, "/network/admin-events?limit=100", team.Owner.Root, nil, shown)
		held := sink.Siem().Audit(team.NetworkId.String())
		webhook := model.GetNetworkAuditWebhook(ctx, webhookId)
		if len(held) == 0 || webhook == nil || webhook.DeliveredSeq != held[len(held)-1].Seq {
			t.Fatalf("the log system holds %d events and api's cursor is %+v", len(held), webhook)
		}
		for _, event := range held {
			if !slices.ContainsFunc(shown.Events, func(listed *model.NetworkAdminEventResult) bool {
				return listed.Seq == event.Seq && listed.ChainSha256 == event.ChainSha256
			}) {
				t.Errorf("the log system's event %d is not api's", event.Seq)
			}
		}
	})
}

// The real support client on two of a person's devices against the workspace: a message whose answer was lost arrives
// once, the workspace's answers wake both devices through the world's push without a word of them, and both read them.
func TestE2eOutsidePartiesSupport(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "outside-support", 2, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, device := range network.Clients {
			if _, err := device.EvsClient(); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := createWorldMemberVault(ctx, network); err != nil {
			t.Fatal(err)
		}
		policy, registry := userHelpPolicy(t)
		support := openWorldSupport(ctx, t, world, userHelpHost)
		clients := []*sidecar.SupportClient{}
		for i, name := range []string{"laptop", "phone"} {
			device := network.Clients[i]
			support.admitDevice(device, "fixture-"+name)
			acks, check := userHelpDisclosure(t, device, registry)
			if i == 0 {
				if err := acks.Ack(ctx, &sidecar.ComputeDisclosureAckArgs{Id: sidecar.SupportDisclosureId, Version: 1, Origin: sidecar.SidecarActConfirmed}); err != nil {
					t.Fatal(err)
				}
			}
			client, _ := openUserHelpClient(t, ctx, device.Sidecar(), policy, check, support.HttpClient(), name)
			defer client.Close()
			clients = append(clients, client)
		}
		laptop, phone := clients[0], clients[1]

		lost := support.Party().AddFault(sidecartest.OutsidePartyFaultArgs{Kind: sidecartest.OutsidePartyFaultLoseAnswer, Method: http.MethodPost, Count: 1})
		sent, err := laptop.Send(ctx, &sidecar.SupportSendArgs{Surface: sidecar.SupportSurfacePerson, Text: "The synthetic panel stops at the last step.", Kind: "bug"})
		if err != nil || sent.Outcome != sidecar.SupportOutcomeQueued {
			t.Fatalf("the person's message: %+v, %v", sent, err)
		}
		awaitUserHelp(t, ctx, "send the message again after its answer was lost", func() bool {
			// the pass that lost the answer ends in that error, and the one that is through in none
			err := laptop.Wake(ctx)
			return err == nil && 2 <= support.AttemptCount(sent.ClientRef)
		})
		message := support.Message(sent.ClientRef)
		if lost.ActedCount() != 1 || len(support.Messages()) != 1 || message == nil || message.Tier != sidecar.SupportTierHuman || message.Body.Text != "The synthetic panel stops at the last step." {
			t.Fatalf("the workspace holds %d messages, %+v", len(support.Messages()), message)
		}

		desk := support.Desk("Rae Fixture")
		if _, err := desk.Reply(ctx, message.Entry, "A person at support is looking."); err != nil {
			t.Fatal(err)
		}
		if _, err := desk.MarkFixed(ctx, message.Entry, "1.4.0", "Fixed in the release."); err != nil {
			t.Fatal(err)
		}
		shown, err := desk.Show(ctx, message.Entry)
		if err != nil {
			t.Fatal(err)
		}
		if wakes, errs := support.wakes(); len(errs) != 0 || wakes != uint64(2*len(shown.Events)) {
			t.Fatalf("%d wakes of two devices for %d events: %v", wakes, len(shown.Events), errs)
		}
		// a wake is an event's place and nothing else: not a word of it, nor who wrote it
		for i, device := range network.Clients[:2] {
			hints := support.deviceHints(ctx, t, world, device)
			if len(hints) != len(shown.Events) {
				t.Fatalf("device %d was woken %d times for %d events", i, len(hints), len(shown.Events))
			}
			for j, hint := range hints {
				want, err := sidecar.NewSupportClientHint(sidecar.SupportProductUrnetwork, message.Entry, uint32(j+1), hint.Version)
				if err != nil {
					t.Fatal(err)
				}
				if hint.Kind != want.Kind || !bytes.Equal(hint.Hint, want.Body) {
					t.Errorf("device %d's wake %d says %d bytes of kind %d beside its event's place", i, j+1, len(hint.Hint), hint.Kind)
				}
			}
		}
		for i, client := range []*sidecar.SupportClient{laptop, phone} {
			if err := client.Wake(ctx); err != nil {
				t.Fatal(err)
			}
			read, err := client.Read(ctx, &sidecar.SupportReadArgs{Entry: message.Entry})
			if err != nil || read.Status != "fixed" || read.FixedIn != "1.4.0" || !read.Final {
				t.Fatalf("device %d reads %+v: %v", i, read, err)
			}
			replies := []string{}
			for _, message := range read.Messages {
				if message.Reply {
					replies = append(replies, message.Text)
				}
			}
			if strings.Join(replies, "|") != "A person at support is looking.|Fixed in the release." {
				t.Fatalf("device %d reads the replies %q", i, replies)
			}
		}
		if len(support.TriageReads()) != 0 {
			t.Fatal("a model read the message")
		}
		if err := support.Party().Check(); err != nil {
			t.Fatal(err)
		}
	})
}

// A mailbox provider's reports through the world's SMTP listener: each kind counts once, a repeat counts nothing more,
// and a forgery nothing at all.
func TestE2eOutsidePartiesMailReports(t *testing.T) {
	settings := defaultMailReportSealSettings()
	settings.Mail.NetworkCount = 1
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newMailWorld(t, settings.Mail)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), settings.PhaseTimeout)
		defer cancel()
		network, err := setUpMailReportNetwork(ctx, world, settings, addMailNetworks(ctx, t, world, settings.Mail)[0])
		if err != nil {
			t.Fatal(err)
		}
		feed := openWorldMailReports(t, world, settings)
		since := time.Now().UTC().Truncate(24 * time.Hour)
		source := world.HostsSettings().SmtpAddress.String()
		dmarc, err := feed.Dmarc(ctx, &sidecartest.DmarcReportArgs{Recipient: network.Recipient, ReportId: "outside-dmarc", Begin: since, Records: []*sidecartest.SmtpFixtureDmarcRecord{
			sidecartest.DmarcRecordOf(network.Domain, source, settings.RecordDkimSelector, 7, "pass"),
			sidecartest.DmarcRecordOf(network.Domain, source, settings.RecordDkimSelector, 2, "fail"),
		}})
		if err != nil {
			t.Fatal(err)
		}
		tls, err := feed.Tls(ctx, &sidecartest.TlsReportArgs{Recipient: network.Recipient, ReportId: "outside-tls", Begin: since, Policies: []*sidecartest.SmtpFixtureTlsRptPolicy{
			{PolicyType: "sts", PolicyDomain: network.Domain, SuccessCount: 9, FailureCount: 3, ResultType: "sts-policy-fetch-error", SendingMtaIp: "198.51.100.33"},
		}})
		if err != nil {
			t.Fatal(err)
		}
		for _, report := range []*sidecartest.MailReport{dmarc, tls} {
			if err := mailReportAwaitDelivery(ctx, world, settings, &sync.RWMutex{}, report.Recipient, report.Raw); err != nil {
				t.Fatal(err)
			}
			if err := feed.Repeat(ctx, report, 2); err != nil {
				t.Fatal(err)
			}
		}
		// the listener's answer to a forgery is its own; what counts is that nothing of it does
		for _, forged := range []*sidecartest.MailReport{dmarc.Unsigned(), dmarc.Tampered()} {
			feed.Send(ctx, forged)
		}
		outcomes := world.PlatformReportOutcomes()
		if outcomes[smtpedgeservice.SmtpReportOutcomeCounted] != 2 || outcomes[smtpedgeservice.SmtpReportOutcomeDuplicate] != 4 || outcomes[smtpedgeservice.SmtpReportOutcomeUnverified] != 2 {
			t.Fatalf("the listener took the reports as %v", outcomes)
		}
		read, err := mailReportsRead(ctx, world, settings, network, since)
		if err != nil {
			t.Fatal(err)
		}
		reportIds := map[string]int{}
		for _, aggregate := range read.Aggregates {
			reportIds[aggregate.ReportId] += 1
		}
		if len(reportIds) != 2 || reportIds["outside-dmarc"] == 0 || reportIds["outside-tls"] == 0 || len(feed.Sent()) != 6 {
			t.Fatalf("the owner reads reports %v after %d sends", reportIds, len(feed.Sent()))
		}
	})
}

// The monitor as a role that may only read: with nothing to report it says nothing, and a table it may not read is a
// visibility alert that ends when it may again.
func TestE2eOutsidePartiesMonitor(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		sourceSettings := monitort3.DefaultT3MonitorSourceSettings()
		if sourceSettings.AdminUrl == "" {
			t.Skip("not run: " + monitort3.T3MonitorAdminUrlVariable + " names no administrator of this Postgres, who alone may make the monitor's read-only role")
		}
		source, err := monitort3.NewT3MonitorSource(ctx, sourceSettings)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := source.Close(context.WithoutCancel(ctx)); err != nil {
				t.Error(err)
			}
		}()
		if rows, err := source.PostgreSQL(ctx, "SELECT current_user::text, count(*), true, NULL FROM compute_charge"); err != nil || len(rows) != 1 ||
			!strings.HasPrefix(rows[0][0], "t3_monitor_") || strings.Join(rows[0][1:], "|") != "0|t|" {
			t.Fatalf("the monitor reads %q: %v", rows, err)
		}
		if _, err := source.PostgreSQL(ctx, "DELETE FROM compute_charge"); err == nil {
			t.Fatal("the monitor wrote")
		}
		slack, err := sidecartest.NewFakeSlack(nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer slack.Close()
		signalSettings := monitor.DefaultInferenceOverrunsSettings()
		signalSettings.Cadence = 50 * time.Millisecond
		slackSettings := monitor.DefaultSlackAlertNotifierSettings()
		slackSettings.WebhookUrl = slack.WebhookUrl()
		slackSettings.Environment = "synthetic"
		slackSettings.StartDigestHold = 100 * time.Millisecond
		slackSettings.StartWindow = 100 * time.Millisecond
		slackSettings.PostInterval = 10 * time.Millisecond
		slackSettings.SummaryInterval = 50 * time.Millisecond
		loop := monitort3.StartT3Monitor(ctx, &monitort3.T3MonitorArgs{
			Source: source, Signals: []monitor.Signal{monitor.NewInferenceOverrunsSignalWithSettings(signalSettings)}, Slack: slackSettings,
		})
		// the two queries of a whole pass, some passes over: the source works and there is nothing to say
		asked := len(source.Queries())
		awaitPassiveVaultT3(t, ctx, "the monitor's quiet passes", func(context.Context) (bool, error) {
			return asked+8 <= len(source.Queries()), nil
		})
		if messages := slack.Messages(); len(messages) != 0 {
			t.Fatalf("with nothing to report the monitor said %q", messages[0].Text)
		}
		if err := source.SetReadable(ctx, "compute_charge", false); err != nil {
			t.Fatal(err)
		}
		if _, err := slack.AwaitMessage(ctx, "WARN", "cannot-observe", "pg/inference-overruns"); err != nil {
			t.Fatal(err)
		}
		if err := source.SetReadable(ctx, "compute_charge", true); err != nil {
			t.Fatal(err)
		}
		if _, err := slack.AwaitMessage(ctx, "[CLEARED]", "pg/inference-overruns"); err != nil {
			t.Fatal(err)
		}
		if err := loop.Close(ctx); err != nil {
			t.Fatal(err)
		}
		if err := slack.Party().Check(); err != nil {
			t.Fatal(err)
		}
	})
}
