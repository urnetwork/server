//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// TEAM-8 as its people meet it. Ana and Ben change who signs in and who administers, in their apps and at Ana's own
// terminal, and Gil, an Auditor, reads on his phone who did each thing. A company log system receives the same events
// through an outage of most of a day, and Ana and Ben are each mailed once about every new way in.
//
// The rules and the service settings are signed heads of the network's own log (DESIGN.md 7.9), which the server cannot
// read and so logs no admin event for: Gil's device reads who signed those there. A person's yes to an agent is no admin
// event either: it is an entry of the member's own record, whose copy in the team's record Gil's agent reads.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/server/task"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	userTeam8Domain    = "audited.example"
	userTeam8ServerTag = "ci"
	// where the devices' calls to api come from, which no event may name
	userTeam8ClientAddress = "198.51.100.84"
	// the effect the close holds to one event for each act
	userTeam8AdminEffect = "admin action"
	// how long the company's log system is down, inside the 24 hours a delivery is retried
	userTeam8SinkOutage = 23 * time.Hour
	// the most delivery passes an outage may take
	userTeam8DeliveryPassMaxCount = 512
)

// One act of Ana's or Ben's, as the admin log must hold it.
type userTeam8Act struct {
	// what the person did
	what      string
	action    string
	actorKind string
	actorId   server.Id
	// nil where the target is an id the act does not show
	targetId *server.Id
}

// One event on Gil's Team screen.
type userTeam8AppEvent struct {
	Seq         int64  `json:"seq"`
	EventMillis int64  `json:"event_millis"`
	ActorKind   string `json:"actor_kind"`
	ActorId     string `json:"actor_id"`
	Action      string `json:"action"`
	TargetId    string `json:"target_id"`
	Result      string `json:"result"`
	PrevSha256  string `json:"prev_sha256"`
	ChainSha256 string `json:"chain_sha256"`
}

// One security notice as its reader opens it.
type userTeam8Notice struct {
	recipient, template, subject, text string
}

// Takes the API's mail in place of a provider, and renders the security notices.
type userTeam8Mailbox struct {
	stateLock sync.Mutex
	notices   []*userTeam8Notice
}

// Keeps the two security notices as their reader sees them. Any other mail is taken and forgotten.
func (self *userTeam8Mailbox) SendAccountMessageTemplate(recipient string, template controller.Template, _ ...any) error {
	if name := template.Name(); name != model.SecurityAuthKeyTemplateName && name != model.SecurityNetworkAuthorityTemplateName {
		return nil
	}
	subject, _, text, err := controller.RenderEmailTemplate(template)
	if err != nil {
		return err
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.notices = append(self.notices, &userTeam8Notice{recipient: recipient, template: template.Name(), subject: subject, text: text})
	return nil
}

// Delivers what networkId owes, its coalescing window over, and answers the security notices sent since the last call.
func (self *userTeam8Mailbox) deliver(ctx context.Context, t testing.TB, networkId server.Id) []*userTeam8Notice {
	t.Helper()
	window := model.DefaultSecurityNoticeSettings().CoalesceWindow
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `
			UPDATE account_message_outbox SET deliver_time = deliver_time - make_interval(secs => $2)
			WHERE network_id = $1 AND deliver_time IS NOT NULL
		`, networkId, window.Seconds()))
	})
	mail := session.Testing_CreateClientSession(ctx, nil)
	defer mail.Cancel()
	for more := true; more; {
		result, err := controller.DeliverAccountMessages(&controller.DeliverAccountMessagesArgs{}, mail)
		if err != nil || result == nil || result.RetryCount != 0 || result.AbandonCount != 0 {
			t.Fatalf("deliver the account messages: %+v, %v", result, err)
		}
		more = result.More
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	notices := self.notices
	self.notices = nil
	return notices
}

// The team, its people's devices, and what the admin log must hold of what they do.
type userTeam8People struct {
	closing *caseClose
	world   *World
	team    *WorldTeam
	mailbox *userTeam8Mailbox

	ana, benLaptop, benSpare, gilLaptop *sidecart3.T3Device
	ben, gil                            *WorldTeamMember
	anaPhone, benPhone, gilPhone        *sdk.Sidecar
	anaTerminal, benTerminal            *userVariantNative

	// the seq of the newest event before the first act
	after int64
	acts  []*userTeam8Act
}

// Ana and Ben act, Gil reads. Each act is in the log once, in order, under who did it, and the same chain reaches the
// company's log system through its outage. Ana's terminal turns on what the team must record, and Ben's says so.
func TestE2eUserTeam8GilReadsEveryAct(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := qualifyUserTeam(t, "TEAM-8", 2, "")
	closing := newCaseClose(t, "TEAM-8", nil)
	closing.leaveOut("the case changes a team's authority and moves no metered file", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case reads who signed each statement in the admin log and in the network's own log", sidecartest.CaseCheckRecord)
	e2eTestEnv().Run(t, func(t testing.TB) {
		variant := DefaultUserVariantSettings(userVariantHosted)
		variant.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		variant.Configure = append(variant.Configure, func(settings *WorldSettings) {
			settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
			settings.T3.Sidecar.RemoteAddr = userTeam8ClientAddress + ":4000"
		})
		base := newUserVariantBase(t, variant)
		people := &userTeam8People{closing: closing, world: base.World, mailbox: &userTeam8Mailbox{}}
		previousSender := controller.GetAWSMessageSender()
		controller.SetMessageSender(people.mailbox)
		defer controller.SetMessageSender(previousSender)
		ctx, cancel := people.world.StepContext(t.Context(), 6*time.Minute)
		defer cancel()

		defer people.open(ctx, t, base)()

		clock := sidecartest.NewFakeClock(server.NowUtc())
		sink := openWorldAuditSink(t, clock)
		webhookId := people.changeRoles(ctx, t, sink)
		people.startCheckout(ctx, t)
		people.openWaysIn(ctx, t, qualification)
		rules, settings := people.changeWhatIsSigned(ctx, t)
		people.readSignedAsGil(ctx, t, rules, settings)
		people.revokeSpare(ctx, t, qualification)

		events := people.readAsGil(ctx, t)
		people.checkSink(ctx, t, clock, sink, webhookId, events)
		people.checkNotices(ctx, t)
		people.checkBensNextRun(ctx, t)

		closing.finish(ctx, t)
		qualification.finish(t)
	})
}

// Ana's team with Ben and Gil still ordinary members, a laptop, a phone and a stock ur of hers, and the same but for
// the phone of Ben's. Answers what closes the phones.
func (self *userTeam8People) open(ctx context.Context, t testing.TB, base *userVariantWorld) func() {
	t.Helper()
	settings := DefaultWorldTeamSettings()
	settings.Name, settings.OwnerDeviceCount, settings.Tags = "audited-team", 1, []string{userTeam8ServerTag}
	settings.SidecarLimits["config_bases_per_min"] = 6000
	team, err := self.world.AddTeamNetwork(ctx, settings)
	if err != nil {
		self.world.FailProgress(t, "create the team", err, nil)
	}
	self.team, self.ana = team, team.Owner.Devices()[0]
	self.ben = joinTeamAuditMember(ctx, t, self.world, team, self.ana, "ben", bridge.MemberRole_MEMBER_ROLE_MEMBER, 2)
	self.benLaptop, self.benSpare = self.ben.Devices()[0], self.ben.Devices()[1]
	self.gil = joinTeamAuditMember(ctx, t, self.world, team, self.ana, "gil", bridge.MemberRole_MEMBER_ROLE_MEMBER, 1)
	self.gilLaptop = self.gil.Devices()[0]

	phone, closePhone := openUserDecTeamPhone(ctx, t, self.world, strings.TrimPrefix(team.Owner.Root, "Bearer "))
	userFindAdmitPhone(ctx, t, self.ana, phone.app)
	self.anaPhone = phone.app
	for _, each := range []struct {
		native   **userVariantNative
		name     string
		member   *WorldTeamMember
		approver *sidecart3.T3Device
	}{
		{native: &self.anaTerminal, name: "ana-laptop", member: team.Owner, approver: self.ana},
		{native: &self.benTerminal, name: "ben-laptop", member: self.ben, approver: self.benLaptop},
	} {
		handles := *base
		handles.Network, handles.Credential = team.T3Network, strings.TrimPrefix(each.member.Root, "Bearer ")
		native := handles.openNative(ctx, t, each.name)
		approveUserStartSelectionDevice(ctx, t, each.approver, native.Binding, each.member.MemberId)
		native.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
		*each.native = native
	}
	// what joining owed goes out by itself, and what follows is counted from here: the events of the statements so far
	// follow them by the log's one task, which is pending from before a statement lands until it has run
	effects := task.RunOnce("config_log_effects", team.NetworkId).String()
	userRecoveryWait(ctx, t, "the admin events of the team's making", func() (bool, error) {
		return !task.PendingRunOnceKeys(ctx, []string{effects})[effects], nil
	})
	self.mailbox.deliver(ctx, t, team.NetworkId)
	events := self.events(ctx, t, team.Owner.Root, 0)
	self.after = events[len(events)-1].Seq
	return closePhone
}

// The admin events after seq, as api answers the bearer of root.
func (self *userTeam8People) events(ctx context.Context, t testing.TB, root string, after int64) []*model.NetworkAdminEventResult {
	t.Helper()
	page := &model.GetNetworkAdminEventsResult{}
	worldOutsideApi(ctx, t, self.world, http.MethodGet, fmt.Sprintf("/network/admin-events?after=%d&limit=1000", after), root, nil, page)
	if page.More {
		t.Fatal("the team's admin events do not fit one page")
	}
	return page.Events
}

// Records that a person did act, and waits until the log holds it: a signed statement's event follows its entry by a
// task, and the next act's event has to come after it.
func (self *userTeam8People) did(ctx context.Context, t testing.TB, act *userTeam8Act) {
	t.Helper()
	self.acts = append(self.acts, act)
	self.closing.Effects().Did(userTeam8AdminEffect, act.what)
	userRecoveryWait(ctx, t, "the admin event of "+act.what, func() (bool, error) {
		events := self.events(ctx, t, self.team.Owner.Root, self.after)
		if len(self.acts) < len(events) {
			return false, fmt.Errorf("%d acts wrote %d events, the last %s", len(self.acts), len(events), events[len(events)-1].Action)
		}
		return len(events) == len(self.acts), nil
	})
}

// What the admin log must hold of something Ana did.
func (self *userTeam8People) byAna(what, action string, targetId *server.Id) *userTeam8Act {
	return &userTeam8Act{what: what, action: action, actorKind: model.AdminEventActorUser, actorId: self.team.Owner.UserId, targetId: targetId}
}

// What the admin log must hold of something Ben did.
func (self *userTeam8People) byBen(what, action string, targetId *server.Id) *userTeam8Act {
	return &userTeam8Act{what: what, action: action, actorKind: model.AdminEventActorUser, actorId: self.ben.UserId, targetId: targetId}
}

// A statement one of Ana's devices signed, whose event names the device.
func (self *userTeam8People) signedBy(what, action string, sidecarId sidecar.Id, targetId server.Id) *userTeam8Act {
	return &userTeam8Act{what: what, action: action, actorKind: model.AdminEventActorSidecar, actorId: server.Id(sidecarId), targetId: &targetId}
}

// Ana makes Ben an Admin and Gil an Auditor, and gives the company's log system its webhook. Both then sign in anew, on
// phones of their own.
func (self *userTeam8People) changeRoles(ctx context.Context, t testing.TB, sink *sidecartest.AuditWebhookSink) server.Id {
	t.Helper()
	anaId := self.ana.Sidecar().Identity().SidecarId
	if _, err := self.team.ChangeRole(ctx, self.ana, self.ben, bridge.MemberRole_MEMBER_ROLE_ADMIN); err != nil {
		t.Fatalf("make Ben an Admin: %v", err)
	}
	self.did(ctx, t, self.signedBy("Ana makes Ben an Admin", "config.admin_set", anaId, self.team.NetworkId))
	if _, err := self.team.ChangeRole(ctx, self.ana, self.gil, bridge.MemberRole_MEMBER_ROLE_AUDITOR); err != nil {
		t.Fatalf("make Gil an Auditor: %v", err)
	}
	self.did(ctx, t, self.signedBy("Ana makes Gil an Auditor", "config.member_admit", anaId, self.team.NetworkId))
	for _, each := range []struct {
		member *WorldTeamMember
		role   model.NetworkMemberRole
		laptop *sidecart3.T3Device
		app    **sdk.Sidecar
	}{
		{member: self.ben, role: model.NetworkMemberRoleAdmin, laptop: self.benLaptop, app: &self.benPhone},
		{member: self.gil, role: model.NetworkMemberRoleAuditor, laptop: self.gilLaptop, app: &self.gilPhone},
	} {
		if err := self.team.AwaitServerRole(ctx, each.member, each.role); err != nil {
			t.Fatal(err)
		}
		userTeam8OpenSession(ctx, t, self.team.NetworkId, each.member, each.role)
		phone, closePhone := openUserDecTeamPhone(ctx, t, self.world, strings.TrimPrefix(each.member.Root, "Bearer "))
		t.Cleanup(closePhone)
		userFindAdmitPhone(ctx, t, each.laptop, phone.app)
		*each.app = phone.app
	}

	answer, err := self.anaPhone.Team().AddAuditWebhook(fmt.Sprintf(`{"url":%q}`, sink.Url()))
	added := &struct {
		userDecTeamAnswer
		WebhookId  string `json:"webhook_id"`
		SigningKey string `json:"signing_key"`
	}{}
	if err != nil || json.Unmarshal([]byte(answer), added) != nil || !added.Ok {
		t.Fatalf("Ana's app adds the webhook: code %q, %s, %v", added.Code, added.Message, err)
	}
	webhookId, idErr := server.ParseId(added.WebhookId)
	key, keyErr := base64.RawURLEncoding.DecodeString(added.SigningKey)
	if idErr != nil || keyErr != nil || len(key) != 32 {
		t.Fatalf("the app shows no signing key for the webhook: %v, %v", idErr, keyErr)
	}
	sink.AddWebhook(webhookId.String(), key)
	self.did(ctx, t, self.byAna("Ana adds the webhook", model.AdminEventActionAuditWebhookAdd, &webhookId))
	if listed, err := self.anaPhone.Team().AuditWebhooks(); err != nil || !strings.Contains(listed, webhookId.String()) || strings.Contains(listed, added.SigningKey) {
		t.Errorf("Ana's app lists the webhook as %s, %v", listed, err)
	}
	// an Auditor reads the log and changes nothing
	if answer, err := self.gilPhone.Team().AddAuditWebhook(fmt.Sprintf(`{"url":%q}`, sink.Url())); err != nil || strings.Contains(answer, `"ok":true`) {
		t.Errorf("Gil's app added a webhook: %s, %v", answer, err)
	}
	return webhookId
}

// Ana opens a checkout of the Team plan in her app, which is the change of billing the server makes for her.
func (self *userTeam8People) startCheckout(ctx context.Context, t testing.TB) {
	t.Helper()
	customers := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"cus_fixture_audited_team","object":"customer"}`)
	}))
	defer customers.Close()
	origin, err := url.Parse(customers.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport := &http.Transport{}
	defer transport.CloseIdleConnections()
	store := &computeLedgerStripeFixture{route: &computeLedgerStripeRoute{api: origin, fake: origin, local: transport}}
	private := startUserPay6TeamStripe(store, self.team.NetworkId, make(chan url.Values, 1), make(chan map[string]any, 1))
	defer private.Close()
	defer server.Vault.PushSimpleResource("stripe.yml", []byte("api:\n  token: sk_test_audited_team\n"))()
	defer installUserPay6Stripe(t, private)()
	defer model.Testing_SetEscrowDrawOrder(true)()
	defer model.Testing_SetTeamPrices(model.Testing_TeamPrices{
		BaseUsd: userPay6MonthlyCents / 100, SeatUsd: userPay6MonthlyCents / 100, IncludedSeats: userPay6IncludedSeats,
	})()
	answer, err := self.anaPhone.Team().Checkout(`{}`)
	opened := &struct {
		userDecTeamAnswer
		CheckoutUrl string `json:"checkout_url"`
	}{}
	if err != nil || json.Unmarshal([]byte(answer), opened) != nil || !opened.Ok || !strings.HasSuffix(opened.CheckoutUrl, userPay6StripeSession) {
		t.Fatalf("Ana's app opens the checkout: %s, %v", answer, err)
	}
	self.did(ctx, t, self.byAna("Ana opens the Team plan's checkout", model.AdminEventActionBillingCheckout, nil))
}

// Every kind of way in: a provider, a domain, a delegation, a key and a person.
func (self *userTeam8People) openWaysIn(ctx context.Context, t testing.TB, qualification *userTeamQualification) {
	t.Helper()
	idp := newUserTeamIdp(t, self.world)
	request, err := json.Marshal(&model.CreateNetworkIdpArgs{
		Issuer: idp.issuer.Issuer(), ClientId: "synthetic-team-client", ClientAuth: model.NetworkIdpClientAuthClientSecret, ClientSecret: idp.secret,
	})
	if err != nil {
		t.Fatal(err)
	}
	answer, err := self.anaPhone.Team().AddIdp(string(request))
	added := &struct {
		userDecTeamAnswer
		IdpId string `json:"idp_id"`
	}{}
	if err != nil || json.Unmarshal([]byte(answer), added) != nil || !added.Ok || strings.Contains(answer, idp.secret) {
		t.Fatalf("Ana's app adds the provider: code %q, %s, %v", added.Code, added.Message, err)
	}
	idpId, err := server.ParseId(added.IdpId)
	if err != nil {
		t.Fatal(err)
	}
	self.did(ctx, t, self.byAna("Ana adds the sign-in provider", model.AdminEventActionIdpAdd, &idpId))

	proof := startUserTeamDomainProof(t, model.NetworkDomainChallengeName(userTeam8Domain))
	model.SetNetworkDomainResolver(proof)
	defer model.SetNetworkDomainResolver(nil)
	domain := func(what string, answer string, err error) (string, bool) {
		t.Helper()
		shown := &struct {
			userDecTeamAnswer
			Domain struct {
				Verified bool   `json:"verified"`
				TxtValue string `json:"txt_value"`
			} `json:"domain"`
		}{}
		if err != nil || json.Unmarshal([]byte(answer), shown) != nil || !shown.Ok {
			t.Fatalf("Ana's app %s: code %q, %s, %v", what, shown.Code, shown.Message, err)
		}
		return shown.Domain.TxtValue, shown.Domain.Verified
	}
	name := fmt.Sprintf(`{"domain":%q}`, userTeam8Domain)
	answer, err = self.anaPhone.Team().AddDomain(name)
	txt, verified := domain("adds the domain", answer, err)
	if txt == "" || verified {
		t.Fatalf("the app shows no record to publish: %s", answer)
	}
	self.did(ctx, t, self.byAna("Ana adds the domain", model.AdminEventActionDomainAdd, nil))
	proof.publish(txt)
	// api verifies the domain and its answer is lost: her app says that it does not know, and verifying it again writes no
	// second event
	if qualification.falls() {
		lost := qualification.put(t, self.world, sidecart3.T3ApiFault{Method: http.MethodPost, PathPrefix: "/network/domain-verify", Count: 1})
		answer, err := self.anaPhone.Team().VerifyDomain(name)
		lost()
		if unanswered := userDecTeamAct(t, "the domain nobody answered for", answer, err); unanswered.Ok || unanswered.Message == "" {
			t.Fatalf("Ana's app verifies the domain and no answer comes: %s", answer)
		}
	}
	answer, err = self.anaPhone.Team().VerifyDomain(name)
	if _, verified := domain("verifies the domain", answer, err); !verified {
		t.Fatalf("the published domain is not verified: %s", answer)
	}
	self.did(ctx, t, self.byAna("Ana verifies the domain", model.AdminEventActionDomainVerify, nil))

	tagId, ok := self.team.TagId(userTeam8ServerTag)
	if !ok {
		t.Fatal("the team's rules name no tag to delegate")
	}
	key, err := bridge.NewSigningKey(bytes.Repeat([]byte{0x38}, 32))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := self.team.FileStatement(ctx, self.ana, bridge.SignedType_SIGNED_DELEGATION, &protocol.Delegation{
		Pubkey: key.PublicKey(), ReaderXwingPublicKey: bytes.Repeat([]byte{0x5a}, 1216), MaxAdmits: 1,
		NotAfter: time.Now().Add(24 * time.Hour).UnixMilli(), TagIds: [][]byte{tagId.Bytes()},
	}); err != nil {
		t.Fatalf("delegate the servers' tag: %v", err)
	}
	self.did(ctx, t, self.signedBy("Ana delegates the servers' tag", "config.delegation", self.ana.Sidecar().Identity().SidecarId, self.team.NetworkId))

	answer, err = self.benPhone.Team().CreateAuthKey(`{"duration_seconds":600,"max_uses":1}`)
	made := userDecTeamAct(t, "Ben's new key", answer, err)
	keyId, err := server.ParseId(made.AuthKeyId)
	if err != nil || !made.Ok || made.AuthKey == "" {
		t.Fatalf("Ben's app made no key: code %q, %s, %v", made.Code, made.Message, err)
	}
	self.did(ctx, t, self.byBen("Ben makes a key", model.AdminEventActionAuthKeyCreate, &keyId))
	guest, err := self.world.NewPerson(ctx, "dee")
	if err != nil {
		t.Fatal(err)
	}
	invite, err := self.team.Invite(ctx, self.ben, self.benLaptop, guest.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
	if err != nil {
		t.Fatalf("Ben invites Dee: %v", err)
	}
	invite.invite.Erase()
	self.did(ctx, t, self.byBen("Ben invites Dee", model.AdminEventActionMemberInviteCreate, nil))
}

// One signed head of the network's log: its position and the device that signed it.
type userTeam8Signed struct {
	version  uint64
	signerId sidecar.Id
}

// Ana changes the team's rules, and at her own terminal what it must record. Neither is an admin event.
func (self *userTeam8People) changeWhatIsSigned(ctx context.Context, t testing.TB) (rules *userTeam8Signed, settings *userTeam8Signed) {
	t.Helper()
	pin, err := self.team.SaveAclPolicy(ctx, self.ana, `{"tagOwners": {"tag:ci": ["autogroup:admin"], "tag:backup": ["autogroup:admin"]}, "grants": []}`)
	if err != nil {
		t.Fatalf("change the team's rules: %v", err)
	}
	rules = &userTeam8Signed{version: pin.GetVersion(), signerId: self.ana.Sidecar().Identity().SidecarId}
	self.anaTerminal.AwaitConfig(ctx, t, pin.GetVersion())

	declined := self.anaTerminal.Terminal(ctx, t, "admin", "settings", "--record-required=on")
	declined.Await("Sign the network's ServiceSettings with record_required on?")
	declined.Await("[y/N] ")
	declined.Answer("no")
	if words, err := declined.End(); err == nil || !strings.Contains(words, "nothing was signed") {
		t.Errorf("Ana's no: %v\n%s", err, words)
	}
	setting := self.anaTerminal.Terminal(ctx, t, "admin", "settings", "--record-required=on")
	setting.Await("[y/N] ")
	setting.Answer("yes")
	words := setting.Finish()
	self.closing.Screens().Showed("ana's laptop", "ur admin settings", words)
	self.closing.Screens().Says("ana's laptop", "ur admin settings", "ServiceSettings filed", "record_required: on")
	if err := self.ana.Follower().Client().CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	version := self.ana.Follower().Client().Pin().GetVersion()
	if version <= rules.version {
		t.Fatalf("the settings landed at %d, not after the rules at %d", version, rules.version)
	}
	self.benTerminal.AwaitConfig(ctx, t, version)
	status, err := self.benTerminal.run(ctx, "status")
	if err != nil {
		t.Fatalf("Ben's ur status: %v\n%s", err, status)
	}
	self.closing.Screens().Showed("ben's laptop", "ur status", status)
	self.closing.Screens().Says("ben's laptop", "ur status", "record_required on: ur install writes fail-closed hooks")
	return rules, &userTeam8Signed{version: version, signerId: self.anaTerminal.Binding.SidecarId}
}

// Ben revokes the laptop he lost at his terminal, which takes no other member's device: ur admin removes a member.
func (self *userTeam8People) revokeSpare(ctx context.Context, t testing.TB, qualification *userTeamQualification) {
	t.Helper()
	spare := self.benSpare.Sidecar().Identity()
	spareId := spare.SidecarId
	expectUserStartGone(t, self.closing, "Ben's lost laptop", spare.ClientId.String())
	self.team.Retire(self.benSpare)
	revoking := self.benTerminal.Terminal(ctx, t, "devices", "revoke", spareId.String())
	revoking.AnswerOrdinaryRemoval()
	revoking.Await("Revoke it?")
	revoking.Await("[y/N] ")
	// or api's answer to his signature is lost: his terminal posts it again, and the log has one event of it
	done, lost := "device "+spareId.String()+" revoked at entry ", func() {}
	if qualification.falls() {
		done = "signed: the network's answer was lost, so the same statements are sent again until they land"
		lost = qualification.put(t, self.world, userLostStatement(self.benTerminal.Binding.ClientId))
	}
	revoking.Answer("yes")
	words := revoking.Finish()
	lost()
	if !strings.Contains(words, done) {
		t.Fatalf("ur devices revoke does not say %q: %q", done, words)
	}
	self.did(ctx, t, self.signedBy("Ben revokes his lost laptop", "config.sidecar_revoke", self.benTerminal.Binding.SidecarId, server.Id(spareId)))
}

// Gil pages through the log on his phone. It names every act once, in order, under who did it, and no address, and its
// chain is the one api's own answer verifies.
func (self *userTeam8People) readAsGil(ctx context.Context, t testing.TB) []*model.NetworkAdminEventResult {
	t.Helper()
	shown := []*userTeam8AppEvent{}
	for after, more := self.after, true; more; {
		answer, err := self.gilPhone.Team().AdminEvents(fmt.Sprintf(`{"after":%d,"limit":4}`, after))
		page := &struct {
			userDecTeamAnswer
			Events []*userTeam8AppEvent `json:"events"`
			More   bool                 `json:"more"`
		}{}
		if err != nil || json.Unmarshal([]byte(answer), page) != nil || !page.Ok || len(page.Events) == 0 {
			t.Fatalf("Gil's app reads the log after %d: code %q, %s, %v", after, page.Code, page.Message, err)
		}
		if strings.Contains(answer, userTeam8ClientAddress) {
			t.Errorf("the log names a client's address: %s", answer)
		}
		self.closing.Screens().Showed("gil's phone", "the team's audit", answer)
		shown = append(shown, page.Events...)
		after, more = page.Events[len(page.Events)-1].Seq, page.More
	}
	if len(shown) != len(self.acts) {
		t.Fatalf("Gil's phone shows %d events of %d acts", len(shown), len(self.acts))
	}
	words := []string{}
	for i, act := range self.acts {
		event := shown[i]
		if event.Seq != self.after+int64(i)+1 || event.Action != act.action || event.ActorKind != act.actorKind || event.ActorId != act.actorId.String() ||
			event.Result != model.AdminEventResultOk || event.EventMillis == 0 || act.targetId != nil && event.TargetId != act.targetId.String() {
			t.Errorf("event %d is not what %q did: %+v", i, act.what, event)
		}
		words = append(words, act.action)
	}
	self.closing.Screens().Says("gil's phone", "the team's audit", words...)
	self.closing.Effects().Read(userTeam8AdminEffect, func(context.Context) ([]string, error) {
		keys := []string{}
		for i, event := range self.events(ctx, t, self.gil.Root, self.after) {
			key := "an unexpected " + event.Action
			if i < len(self.acts) && self.acts[i].action == event.Action {
				key = self.acts[i].what
			}
			keys = append(keys, key)
		}
		return keys, nil
	})

	events := self.events(ctx, t, self.gil.Root, 0)
	if err := model.VerifyNetworkAdminEventResults(self.team.NetworkId, events); err != nil {
		t.Fatalf("the chain Gil reads does not verify: %v", err)
	}
	checkTeamAuditChainRejections(t, self.team.NetworkId, events)
	for i, event := range events[len(events)-len(shown):] {
		if event.Seq != shown[i].Seq || event.ChainSha256 != shown[i].ChainSha256 || event.PrevSha256 != shown[i].PrevSha256 {
			t.Errorf("event %d on Gil's phone has another chain than api's", event.Seq)
		}
	}
	return events
}

// Gil's own replica of the network's log names who signed the rules and the settings, which api never opens.
// Read before anything else is signed: a log keeps its two newest heads, and a writer files the next one by itself.
func (self *userTeam8People) readSignedAsGil(ctx context.Context, t testing.TB, heads ...*userTeam8Signed) {
	t.Helper()
	if err := self.gilLaptop.Follower().Client().CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	entries, err := self.gilLaptop.Sidecar().AclLog()
	if err != nil {
		t.Fatalf("Gil reads who signed the rules: %v", err)
	}
	for _, head := range heads {
		if !slices.ContainsFunc(entries, func(entry sidecar.AclLogEntry) bool {
			return entry.N == head.version && entry.SignerSidecarId == head.signerId
		}) {
			t.Errorf("Gil's laptop does not name %s as the signer of the head at %d: %+v", head.signerId, head.version, entries)
		}
	}
}

// The company's log system is down for most of a day from its first event. Each is retried until it is through, none is
// skipped, every signature verifies, and what it holds is Gil's chain.
func (self *userTeam8People) checkSink(ctx context.Context, t testing.TB, clock *sidecartest.FakeClock, sink *sidecartest.AuditWebhookSink, webhookId server.Id, events []*model.NetworkAdminEventResult) {
	t.Helper()
	settings := model.DefaultNetworkAuditWebhookSettings()
	last := events[len(events)-1].Seq
	start := clock.Now()
	down := sink.Party().AddFault(sidecartest.OutsidePartyFaultArgs{Kind: sidecartest.OutsidePartyFaultRefuse, Until: start.Add(userTeam8SinkOutage)})
	for pass := 0; ; pass++ {
		if pass == userTeam8DeliveryPassMaxCount {
			t.Fatalf("the log system had not caught up after %d passes, %s in", pass, clock.Now().Sub(start))
		}
		model.DeliverNetworkAuditWebhooks(ctx, clock.Now(), nil, settings)
		webhook := model.GetNetworkAuditWebhook(ctx, webhookId)
		if webhook == nil {
			t.Fatal("the outage removed the webhook")
		}
		if last <= webhook.DeliveredSeq {
			break
		}
		if webhook.NextTime != nil && clock.Now().Before(*webhook.NextTime) {
			clock.Advance(webhook.NextTime.Sub(clock.Now()))
		}
	}
	if down.ActedCount() < 2 || clock.Now().Sub(start) < userTeam8SinkOutage || 24*time.Hour <= clock.Now().Sub(start) {
		t.Fatalf("the outage refused %d deliveries and ended after %s", down.ActedCount(), clock.Now().Sub(start))
	}
	if err := sink.Check(); err != nil {
		t.Fatal(err)
	}
	if err := sink.Siem().Check(); err != nil {
		t.Fatal(err)
	}
	held := sink.Siem().Audit(self.team.NetworkId.String())
	// its own adding is the first event a webhook is sent
	want := events[slices.IndexFunc(events, func(event *model.NetworkAdminEventResult) bool {
		return event.Action == model.AdminEventActionAuditWebhookAdd
	}):]
	if len(held) != len(want) {
		t.Fatalf("the log system holds %d events, want the %d since the webhook was added", len(held), len(want))
	}
	for i, event := range held {
		if event.Seq != want[i].Seq || event.ChainSha256 != want[i].ChainSha256 {
			t.Errorf("the log system's event %d is not the one Gil reads", event.Seq)
		}
	}
}

// Ana and Ben are each told once of every change of who may administer or come in, in mail that names the team, and
// nobody else is told of any.
func (self *userTeam8People) checkNotices(ctx context.Context, t testing.TB) {
	t.Helper()
	notices := self.mailbox.deliver(ctx, t, self.team.NetworkId)
	network := "your URnetwork network " + self.team.networkName
	told := map[string]string{}
	for _, notice := range notices {
		if !strings.Contains(notice.subject, network) || !strings.Contains(notice.text, network) {
			t.Errorf("a notice to %s does not name %s: %q\n%s", notice.recipient, self.team.networkName, notice.subject, notice.text)
		}
		told[notice.recipient] += notice.subject + "\n" + notice.text + "\n"
	}
	if len(told) != 2 {
		t.Errorf("security notices went to %d people, want Ana and Ben", len(told))
	}
	for name, address := range map[string]string{"Ana": self.team.Owner.Email, "Ben": self.ben.Email} {
		for _, words := range []string{
			"The network's admins changed",
			"A webhook that receives the network's admin events was added",
			"A sign-in provider was added",
			"A domain was added for verification",
			"A domain was verified",
			"A delegation that admits devices was added",
			"A person was invited to join the network",
			"An auth key was created for " + network + "\n",
		} {
			if count := strings.Count(told[address], words); count != 1 {
				t.Errorf("%s is told %d times that %q:\n%s", name, count, words, told[address])
			}
		}
	}
	if again := self.mailbox.deliver(ctx, t, self.team.NetworkId); len(again) != 0 {
		t.Errorf("%d notices went out twice", len(again))
	}
}

// One row of the team's record as Gil's agent is given it.
type userTeam8RecordRow struct {
	Kind     string         `json:"kind"`
	Writer   string         `json:"writer"`
	ActionId string         `json:"action_id"`
	Body     map[string]any `json:"body"`
}

// Ben's next run goes to the team's record under what Ana set. Gil's agent reads it there and finds nothing of what Ben
// said in it; checkTeamAuditRecord holds that Gil's laptop is refused Ben's own record.
func (self *userTeam8People) checkBensNextRun(ctx context.Context, t testing.TB) {
	t.Helper()
	awaitWorldMemberVault(ctx, t, self.benLaptop.Follower(), self.ben.MemberId)
	privateTitle, _ := checkTeamAuditRecord(ctx, t, self.team, self.ana, self.ben, self.gilLaptop, false)
	const kind = "a session's title"
	self.closing.settings.Privacy.UnshownKindReasons[kind] = "it is in Ben's own vault, and the case reads what Gil is shown, which must not hold it"
	self.closing.Plant(self.closing.currentCapture(), kind, privateTitle)
	mcp, _, _, closeMcp := userCalendarMcp(ctx, t, self.gilLaptop)
	defer closeMcp()
	var page struct {
		Rows []*userTeam8RecordRow `json:"rows"`
	}
	readUserRecordMcp(ctx, t, mcp, "record_query", map[string]any{"log": "team"}, &page)
	writer := fmt.Sprintf("%x", self.benLaptop.Sidecar().Identity().SidecarId.Bytes())
	if !slices.ContainsFunc(page.Rows, func(row *userTeam8RecordRow) bool {
		return row.Writer == writer && row.Body["harness"] == "claude-code"
	}) {
		t.Errorf("Gil's agent finds no run of Ben's in the team's record: %+v", page.Rows)
	}
	shown, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(shown), privateTitle) {
		t.Errorf("the team's record shows what Ben's session said: %s", shown)
	}
	self.approveBensAgent(ctx, t, mcp)
}

// Ben's agent asks to put back a file its shell changed, and Ben approves that on his phone. Gil's agent finds the ask,
// Ben's one yes and its one use in the team's record, each once and under the device that wrote it, and Gil's laptop
// verifies the key that signed the yes.
func (self *userTeam8People) approveBensAgent(ctx context.Context, t testing.TB, gilAgent *mcpclient.ClientSession) {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("the agent works in a git worktree: %v", err)
	}
	records := []*sidecar.SidecarRecord{}
	for _, device := range []*sidecar.Sidecar{self.benLaptop.Sidecar(), self.benPhone.Core(), self.ana.Sidecar(), self.gilLaptop.Sidecar()} {
		record, err := device.Record()
		if err != nil {
			t.Fatal(err)
		}
		records = append(records, record)
	}
	benRecord, phoneRecord, anaRecord, gilRecord := records[0], records[1], records[2], records[3]
	restores := newUserRestoreMcp(t, self.benLaptop, git)
	defer restores.ingest.Close(ctx)
	_, _, approvalId := userRestoreApproveShell(ctx, t, self.world, self.benLaptop, self.benPhone, restores, benRecord, phoneRecord, git)

	logs := sidecar.NewRecordAuthView(self.ana.Follower().VerifiedState()).Logs()
	if logs == nil || logs.TeamRecordId == nil {
		t.Fatal("the team keeps no record")
	}
	teamLogId := *logs.TeamRecordId
	laptopId, phoneId := self.benLaptop.Sidecar().Identity().SidecarId, self.benPhone.Core().Identity().SidecarId
	writers := map[sidecar.RecordKind]sidecar.Id{
		sidecar.RecordKindApproval: laptopId, sidecar.RecordKindApprovalDecision: phoneId, sidecar.RecordKindApprovalUse: laptopId,
	}
	// what Ben's devices send to the team's record, which his role does not let them write, Ana's laptop lands there
	var decision *sidecar.StoredApprovalDecision
	var decided *sidecar.RecordReadEntry
	awaitPassiveVaultT3(t, ctx, "Ben's yes in the team's record", func(wait context.Context) (bool, error) {
		for _, record := range []*sidecar.SidecarRecord{benRecord, phoneRecord} {
			if err := record.Flush(wait); err != nil {
				return false, err
			}
		}
		if err := anaRecord.Ingester().Ingest(wait, teamLogId); err != nil {
			return false, err
		}
		if err := anaRecord.Flush(wait); err != nil {
			return false, err
		}
		if err := gilRecord.Reader().Sync(wait, teamLogId); err != nil {
			return false, err
		}
		if _, err := gilRecord.Reader().FetchBodies(wait, teamLogId, nil); err != nil {
			return false, err
		}
		used := false
		entries, _ := gilRecord.Reader().EntriesOfKinds(teamLogId, 0, sidecar.RecordKindApprovalDecision, sidecar.RecordKindApprovalUse)
		for _, entry := range entries {
			switch entry.Kind() {
			case sidecar.RecordKindApprovalDecision:
				read, err := sidecar.ParseStoredApprovalDecision(entry.Body)
				if err != nil {
					return false, err
				}
				if bytes.Equal(read.Decision.GetApprovalId(), approvalId.Bytes()) {
					decision, decided = read, entry
				}
			case sidecar.RecordKindApprovalUse:
				used = used || decided != nil && bytes.Equal(entry.Header.Header.GetActionId(), decided.Header.Header.GetActionId())
			}
		}
		return decided != nil && used, nil
	})
	at, err := self.gilLaptop.Follower().Client().State().StateAt(decision.Decision.GetAuthPin())
	if err != nil {
		t.Fatalf("Gil's laptop follows the network's log to where Ben decided: %v", err)
	}
	if err := decision.Verify(bridge.SignedKeyAlgDouble, at.IdentityKey(phoneId)); err != nil {
		t.Errorf("the yes in the team's record is not signed by Ben's phone: %v", err)
	}
	if !bytes.Equal(decision.Decision.GetApproverMemberId(), self.ben.MemberId.Bytes()) || decision.Decision.GetUses() != 1 {
		t.Errorf("the team's record holds another yes than Ben's to one use: %+v", decision.Decision)
	}

	var page struct {
		Rows []*userTeam8RecordRow `json:"rows"`
	}
	readUserRecordMcp(ctx, t, gilAgent, "record_query", map[string]any{
		"log": "team", "action": fmt.Sprintf("%x", decided.Header.Header.GetActionId()),
	}, &page)
	shown := map[string]string{}
	for _, row := range page.Rows {
		if !strings.HasPrefix(row.Kind, "approval") {
			continue
		}
		if writer, ok := shown[row.Kind]; ok {
			t.Errorf("Gil's agent finds %s twice, by %s and by %s", row.Kind, writer, row.Writer)
		}
		shown[row.Kind] = row.Writer
	}
	if len(shown) != len(writers) {
		t.Errorf("Gil's agent finds %v of the approval, want the ask, the yes and its use", shown)
	}
	for kind, writerId := range writers {
		if want := fmt.Sprintf("%x", writerId.Bytes()); shown[kind.String()] != want {
			t.Errorf("Gil's agent reads %s as written by %q, want %s", kind, shown[kind.String()], want)
		}
	}
	t.Log("Gil read the agent's ask, Ben's signed yes and its one use in the team's record")
}
