//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// One person's mail as the MAIL cases share it: a laptop that receives, an address, a written policy and the
// approvals' vault.

package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

// Sam's network as a MAIL case finds it: his laptop with his mail on, an address of his own, his written policy, and
// the vault in which his devices ask each other for approvals. On Community the laptop is the device that holds his
// network's store.
type userMailHome struct {
	world    *World
	space    *sdk.NetworkSpace
	network  *WorldNetwork
	laptop   *sidecart3.T3Device
	mail     *sidecar.MailClient
	address  string
	domain   string
	settings *WorldMailSettings
	// The session a new app of Sam's signs in with, what it runs beside what the case names, and his admission of it.
	root       string
	components []string
	admit      func(ctx context.Context, t testing.TB, phone *userSdkPhone)
	// The laptop indexes the mail it takes in, as an app does by itself, so Sam can search it.
	searches bool
	// What the case's close asks of a network that keeps its own store. Nil for a hosted one.
	kept func(ctx context.Context, t testing.TB, closing *caseClose)
}

// What Sam's laptop does in a case.
type userMailHomeSettings struct {
	// It takes his mail from outside.
	Receives bool
	// It sends his mail outside, its prover a stand-in that proves at once, and its gate passes each send itself.
	Sends bool
	// How long an address it rotates keeps receiving, and the owner's 30 days where it is not set.
	RotationKeep time.Duration
	// What else the case sets of its mail before it opens. Nil leaves it.
	Mail func(world *World, mail *WorldMailSettings)
}

// Opens Sam's laptop.
func openUserMailHome(ctx context.Context, t testing.TB, world *World, space *sdk.NetworkSpace, name string, settings *userMailHomeSettings) *userMailHome {
	t.Helper()
	self := newUserMailHome(world, space, settings)
	fixture := defaultWorldSmokeMailSettings()
	network, err := world.AddNetwork(ctx, name, 1, func(_ string, deviceSettings *sidecar.SidecarSettings) {
		if settings.Sends {
			proveUserMail(deviceSettings)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	self.network, self.laptop, self.root = network, network.Owner(), userMailRoot(network)
	self.admit = func(ctx context.Context, t testing.TB, phone *userSdkPhone) {
		userFindAdmitPhone(ctx, t, self.laptop, phone.app)
	}
	if err := worldAgeNetwork(ctx, network.NetworkId, fixture.SenderNetworkAge); err != nil {
		t.Fatal(err)
	}
	if err := world.VerifyNetwork(ctx, network, true, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := world.SaveAclPolicy(ctx, network, self.laptop, worldAclPolicy(fixture.AclGrants...)); err != nil {
		t.Fatal(err)
	}
	vaultId, err := createWorldMemberVault(ctx, network)
	if err != nil {
		t.Fatal(err)
	}
	bindUserMailApprovalRecord(ctx, t, self.laptop, vaultId)
	if _, err := world.InstallDeviceGate(ctx, self.laptop, settings.passes()...); err != nil {
		t.Fatal(err)
	}
	if settings.Sends || 0 < settings.RotationKeep {
		self.openMail(t, settings)
	}
	if self.mail, err = world.StartMail(ctx, self.laptop, settings.Receives, self.settings); err != nil {
		t.Fatal(err)
	}
	if _, err := world.EnableMail(ctx, self.laptop, self.mail, self.settings); err != nil {
		t.Fatal(err)
	}
	self.makeAddress(ctx, t, settings)
	return self
}

// The home of a world before it has a device.
func newUserMailHome(world *World, space *sdk.NetworkSpace, settings *userMailHomeSettings) *userMailHome {
	self := &userMailHome{world: world, space: space, settings: DefaultWorldMailSettings()}
	if settings.Mail != nil {
		settings.Mail(world, self.settings)
	}
	return self
}

// The journey's last step, while its devices are still open.
func (self *userMailHome) finish(ctx context.Context, t testing.TB, closing *caseClose) {
	t.Helper()
	if self.kept != nil {
		self.kept(ctx, t, closing)
	}
	closing.finish(ctx, t)
}

// What the laptop's gate passes by itself, as Sam's standing yes there.
func (self *userMailHomeSettings) passes() []sidecar.SidecarActionKind {
	passes := []sidecar.SidecarActionKind{sidecar.SidecarActionAliasCreate}
	if self.Sends {
		passes = append(passes, sidecar.SidecarActionMail)
	}
	return passes
}

// Gives a device the stand-in prover, which proves at once.
func proveUserMail(deviceSettings *sidecar.SidecarSettings) {
	prover := defaultWorldSmokeMailSettings().Prover
	proverSettings := sidecartest.SmtpSendWorldProver(prover.DataProofByteCount)
	proverSettings.Measure = &sidecar.SmtpProverMeasure{
		DataProofBytes: prover.DataProofByteCount, DataBytesPerSecond: prover.DataBytesPerSecond,
		MeasureTime: time.Now(), UnitTime: prover.UnitTime, HeadByteCount: prover.HeadByteCount,
		HeaderRecordByteCount: prover.HeaderRecordByteCount, EnvelopeGroupCount: prover.EnvelopeGroupCount,
	}
	deviceSettings.Connect.SmtpProver = sidecartest.NewFakeSmtpProver(proverSettings)
	deviceSettings.Connect.SmtpSender.OutboxPollInterval = time.Second
}

// Sam's own address, made on the laptop once his mail is on, and the laptop ready for what the case has it do.
func (self *userMailHome) makeAddress(ctx context.Context, t testing.TB, settings *userMailHomeSettings) {
	t.Helper()
	if settings.Sends {
		if err := worldAgeMailEnable(ctx, self.network.NetworkId, defaultWorldSmokeMailSettings().SenderMailAge); err != nil {
			t.Fatal(err)
		}
	}
	alias, err := self.mail.CreateAlias(ctx, &sidecar.MailAliasCreateArgs{LocalPart: "sam"})
	if err != nil || alias == nil || !alias.Known {
		t.Fatalf("Sam's address: %+v, %v", alias, err)
	}
	self.address = alias.Address
	_, self.domain, _ = strings.Cut(alias.Address, "@")
	if settings.Receives {
		if _, err := self.world.AwaitMailReceiver(ctx, self.laptop, self.mail, self.settings); err != nil {
			t.Fatal(err)
		}
	}
	if settings.Sends {
		awaitBurnerSender(ctx, t, self.mail, self.settings)
	}
}

// Makes the laptop's mail with what the case sets of it. StartMail then runs the client made here.
func (self *userMailHome) openMail(t testing.TB, settings *userMailHomeSettings) {
	t.Helper()
	mail, err := self.deviceMail(self.laptop.Name, settings)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := self.laptop.Sidecar().MailWith(mail); err != nil {
		t.Fatal(err)
	}
}

// The mail settings of the home's own device, called name.
func (self *userMailHome) deviceMail(name string, settings *userMailHomeSettings) (*sidecar.MailSettings, error) {
	mail, err := self.world.deviceMailSettings(name, settings.Receives, self.settings)
	if err != nil {
		return nil, err
	}
	if settings.Sends {
		anchors, err := self.world.dnssec.Anchors()
		if err != nil {
			return nil, err
		}
		mail.Send.ResolverFactory = func() (*sidecar.MailSenderResolver, error) {
			return &sidecar.MailSenderResolver{Doh: self.world.dnssec, Anchors: anchors, DialAuthority: self.world.dnssec.DialAuthority}, nil
		}
	}
	if 0 < settings.RotationKeep {
		mail.Burner = sidecar.DefaultMailBurnerSettings()
		mail.Burner.RotationKeep = settings.RotationKeep
	}
	return mail, nil
}

// The MX a sender resolves for domain, whose receiver is the device that holds core.
func (self *userMailHome) route(ctx context.Context, t testing.TB, core *sidecar.Sidecar, domain string) *WorldMailDns {
	t.Helper()
	key, err := core.TlsDeviceKey()
	if err != nil {
		t.Fatal(err)
	}
	pin := key.SpkiSha256()
	route, err := self.world.AwaitMailDns(ctx, domain, [][]byte{pin[:]}, nil)
	if err != nil {
		t.Fatalf("the MX of %s: %v", domain, err)
	}
	return route
}

// Sends one message to address as the shop's own server does, and tries again as that server would.
func (self *userMailHome) deliver(ctx context.Context, t testing.TB, route *WorldMailDns, local, address, subject, messageId, body string) {
	t.Helper()
	self.deliverDuring(ctx, t, route, local, address, subject, messageId, body, nil)
}

// As deliver, with what happens once the receiver has taken the envelope and before it has the message. Nil is nothing.
func (self *userMailHome) deliverDuring(ctx context.Context, t testing.TB, route *WorldMailDns, local, address, subject, messageId, body string, during func() error) {
	t.Helper()
	sender := self.world.dnssec.sender
	from := sender.Address(local)
	message, err := sender.Message(ctx, worldSenderAligned, from, address, subject, messageId, body)
	if err != nil {
		t.Fatal(err)
	}
	source := *self.settings
	source.SenderAddress, source.SenderHelo = sender.Source(worldSenderAligned), sender.settings.MtaHost
	deliverOfflineMailBeforeDataRetries(t, ctx, self.world, &WorldMailDelivery{Dns: route, From: from, To: []string{address}, Message: message, AfterRcpt: during}, &source)
}

// A new phone of Sam's, admitted from his laptop, on which he turned on approvals by his face. The answer ends the
// phone's gate and closes it.
func (self *userMailHome) openPhone(ctx context.Context, t testing.TB, components ...string) (*userSdkPhone, func()) {
	t.Helper()
	face := newUserHumanAuthenticator(t)
	phone := openUserSdkPhoneWithApp(ctx, t, self.space, self.root, func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
		phone.presence = face
		app, err := sdk.NewSidecarLocalWithCoreSettingsForTest(t, phone.space, phone.keyStore, phone.presence, phone.settings,
			func(settings *sidecar.SidecarSettings) {
				// the phone indexes what it writes to a store that takes storage format 2
				settings.Storage.Format2 = self.searches
			})
		if err != nil {
			t.Fatalf("open the SDK app: %v", err)
		}
		hearCaseApp(t, app)
		return app
	}, slices.Concat(components, self.components)...)
	opened := false
	defer func() {
		if !opened {
			phone.close(t)
		}
	}()
	self.admit(ctx, t, phone)
	awaitUserMailShopSdkMail(t, ctx, phone.app.Core())
	awaitUserMailKeys(ctx, t, phone.app.Core())
	_, ungate := gateUserDecPhone(ctx, t, phone.app.Core())
	(&userHumanWorld{phone: phone, owner: self.laptop, person: face}).registerPresence(ctx, t)
	opened = true
	return phone, func() {
		ungate()
		phone.close(t)
	}
}

// Waits until a device just admitted holds the keys of its person's mail, which another of their devices sends it. Until
// then its app answers that the mail is not there yet.
func awaitUserMailKeys(ctx context.Context, t testing.TB, core *sidecar.Sidecar) {
	t.Helper()
	sidecarId := core.Identity().SidecarId
	acl, err := core.ConfigFollower().VerifiedState().Acl()
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, repoId := range acl.RepoIds() {
		kind := acl.Repo(repoId).GetKind()
		if kind != protocol.RepoKind_REPO_KIND_MAILCFG && kind != protocol.RepoKind_REPO_KIND_MAILBOX {
			continue
		}
		count++
		userRecoveryWait(ctx, t, "the new device's key to a repo of "+kind.String(), func() (bool, error) {
			// a ref's name is sealed, so deriving it takes the repo's key
			_, err := core.EvsClient().Repo(repoId).RefIdOf(ctx, sidecar.RecordStreamRefName(sidecarId))
			return err == nil, err
		})
	}
	if count < 2 {
		t.Fatalf("the new device's configuration names %d mail repos", count)
	}
}

// Opens an app of a mail case as an iOS app that receives while it is open, over the world's own DNS.
func userMailPhoneOpener(world *World, name string, settings *WorldMailSettings) func(testing.TB, *userSdkPhone) *sdk.Sidecar {
	return func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
		t.Helper()
		app, err := sdk.NewSidecarLocalWithMailSettingsForTest(t, phone.space, phone.keyStore, phone.presence, phone.settings, nil,
			func() (*sidecar.MailSettings, error) {
				mail, err := world.deviceMailSettings(name, true, settings)
				if err != nil {
					return nil, err
				}
				mail.Profile = sidecar.MailHostProfileIos
				return mail, nil
			})
		if err != nil {
			t.Fatalf("open %s's app: %v", name, err)
		}
		hearCaseApp(t, app)
		return app
	}
}

// The owner's sign-in, as openUserSdkPhone makes it.
func userMailRoot(network *WorldNetwork) string {
	return session.NewByJwt(network.NetworkId, network.OwnerUserId, "sam", false, false).Testing_Sign()
}

// What an app's inbox calls answer: a page, a message or a refusal.
type userMailInboxAnswer struct {
	Ok       bool
	Code     string
	Message  string
	Messages []*sidecar.MailInboxMessage
	Read     *sidecar.MailInboxRead
}

// The app's answer to a call about the inbox.
func userMailInbox(t testing.TB, call func() (string, error)) *userMailInboxAnswer {
	t.Helper()
	answer := &userMailInboxAnswer{}
	userMailAnswer(t, answer, call)
	return answer
}

// Reads one of the app's JSON answers into answer. An app's call errors only on a request it cannot parse.
func userMailAnswer(t testing.TB, answer any, call func() (string, error)) string {
	t.Helper()
	text, err := call()
	if err != nil {
		t.Fatalf("the app's mail refused its request: %v", err)
	}
	if err := json.Unmarshal([]byte(text), answer); err != nil {
		t.Fatalf("the app's mail answered %q: %v", text, err)
	}
	return text
}

// The value as JSON text.
func userMailJson(t testing.TB, value any) string {
	t.Helper()
	text, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}

// One address a category has had, as the app shows it.
type userMailCategoryAddress struct {
	Address       string
	Label         string
	Current       bool
	State         string
	RotatedMillis int64 `json:"rotated_millis"`
	EndsAtMs      int64 `json:"ends_at_ms"`
}

// One site's card in a category, without its secrets.
type userMailCategorySite struct {
	EntryId     string `json:"entry_id"`
	Address     string
	Title       string
	Urls        []string
	HasPassword bool `json:"has_password"`
	HasNotes    bool `json:"has_notes"`
	HasTotp     bool `json:"has_totp"`
	HasPasskey  bool `json:"has_passkey"`
	State       string
}

// One category as the app's Burner shows it.
type userMailCategory struct {
	Label          string
	Domain         string
	Addresses      []string
	State          string
	Replying       bool
	Sites          []*userMailCategorySite
	CurrentAddress string                     `json:"current_address"`
	AddressHistory []*userMailCategoryAddress `json:"address_history"`
}

// What an app's book answers: its state's parts, an action's result, an entry or codes.
type userMailBookAnswer struct {
	Ok              bool
	Code            string
	Message         string
	ApprovalId      string `json:"approval_id"`
	Address         string
	Label           string
	PreviousAddress string `json:"previous_address"`
	EndsAtMs        int64  `json:"ends_at_ms"`
	EntryId         string `json:"entry_id"`
	NoVaultEntry    bool   `json:"no_vault_entry"`
	Password        string
	Entry           *struct {
		EntryId  string `json:"entry_id"`
		Address  string
		Title    string
		Username string
		Password string
		Notes    string
		HasTotp  bool `json:"has_totp"`
		Passkey  *struct {
			CredentialId string `json:"credential_id"`
			RpId         string `json:"rp_id"`
		}
	}
	Codes []*struct {
		Code      string
		Source    string
		EntryId   string `json:"entry_id"`
		MessageId string `json:"message_id"`
		Address   string
	}
	Categories json.RawMessage
	Accounts   *sidecar.MailFillLogins
	Credential *struct {
		EntryId     string `json:"entry_id"`
		Origin      string
		Username    string
		Password    string
		OneTimeCode string `json:"one_time_code"`
	}
	Unavailable []*struct{ Part, Code, Message string }
}

// The answer to a call of the app's address book.
func userMailBook(t testing.TB, call func() (string, error)) *userMailBookAnswer {
	t.Helper()
	answer := &userMailBookAnswer{}
	userMailAnswer(t, answer, call)
	return answer
}

// The categories the app shows, and nil while a part of its Burner does not read.
func userMailCategories(t testing.TB, app *sdk.Sidecar) []*userMailCategory {
	t.Helper()
	state := userMailBook(t, app.GetMail().Book().State)
	for _, part := range state.Unavailable {
		if part.Part == "categories" || part.Part == "vault" || part.Part == "addresses" {
			return nil
		}
	}
	categories := []*userMailCategory{}
	if err := json.Unmarshal(state.Categories, &categories); err != nil {
		t.Fatalf("the app's categories do not read: %v", err)
	}
	return categories
}

// Waits until the app shows the category of label with count sites.
func awaitUserMailCategory(ctx context.Context, t testing.TB, app *sdk.Sidecar, label string, siteCount int) *userMailCategory {
	t.Helper()
	var found *userMailCategory
	userRecoveryWait(ctx, t, fmt.Sprintf("category %s with %d sites", label, siteCount), func() (bool, error) {
		categories := userMailCategories(t, app)
		index := slices.IndexFunc(categories, func(category *userMailCategory) bool { return category.Label == label })
		if index < 0 {
			return false, fmt.Errorf("the app shows %d categories", len(categories))
		}
		found = categories[index]
		return len(found.Sites) == siteCount, fmt.Errorf("the category has %d sites", len(found.Sites))
	})
	return found
}

// Has the person make a category for site on app: the app asks, they read the request and approve it by their face,
// and the app's same tap goes through.
func makeUserMailCategory(ctx context.Context, t testing.TB, sam *casePerson, device string, app *sdk.Sidecar, site, name string) *userMailBookAnswer {
	t.Helper()
	return approveUserMailBook(ctx, t, sam, device, app, name, func() (string, error) {
		return app.GetMail().Book().CreateCategory(userMailJson(t, map[string]string{"site": site}))
	})
}

// One outward act of the app's Burner, held for the person's yes and then done.
func approveUserMailBook(ctx context.Context, t testing.TB, sam *casePerson, device string, app *sdk.Sidecar, reads string, act func() (string, error)) *userMailBookAnswer {
	t.Helper()
	held := userMailBook(t, act)
	if held.Ok || held.ApprovalId == "" || held.Address != "" {
		t.Fatalf("the act on %s did not wait for the person: %+v", device, held)
	}
	sam.approve(ctx, t, device, app, &casePersonCard{Kind: sdk.SidecarApprovalKindRequest, Action: "alias_create", Reads: []string{reads}})
	var done *userMailBookAnswer
	userRecoveryWait(ctx, t, "the approved act on "+device, func() (bool, error) {
		done = userMailBook(t, act)
		if !done.Ok && done.ApprovalId != held.ApprovalId {
			t.Fatalf("the approved act answered %+v", done)
		}
		return done.Ok, nil
	})
	return done
}

// The app's mail once its component is up.
func awaitUserMailApp(ctx context.Context, t testing.TB, app *sdk.Sidecar) *sdk.SidecarMail {
	t.Helper()
	var mail *sdk.SidecarMail
	awaitPassiveVaultT3(t, ctx, "the app's mail", func(context.Context) (bool, error) {
		mail = app.GetMail()
		return mail != nil, nil
	})
	return mail
}

// The message with subject in one list of the app's inbox, once it is there.
func awaitUserMailRow(ctx context.Context, t testing.TB, inbox *sdk.SidecarMailInbox, request, subject string) *sidecar.MailInboxMessage {
	t.Helper()
	var row *sidecar.MailInboxMessage
	awaitPassiveVaultT3(t, ctx, fmt.Sprintf("%q in the app's list %s", subject, request), func(context.Context) (bool, error) {
		answer := userMailInbox(t, func() (string, error) { return inbox.List(request) })
		for _, message := range answer.Messages {
			if message.Subject == subject {
				row = message
				return true, nil
			}
		}
		return false, nil
	})
	return row
}

// The subjects one list of the app's inbox shows, sorted.
func userMailSubjects(t testing.TB, inbox *sdk.SidecarMailInbox, request string) []string {
	t.Helper()
	answer := userMailInbox(t, func() (string, error) { return inbox.List(request) })
	if !answer.Ok {
		t.Fatalf("the app's list %s answered %s", request, answer.Code)
	}
	subjects := []string{}
	for _, message := range answer.Messages {
		subjects = append(subjects, message.Subject)
	}
	slices.Sort(subjects)
	return subjects
}

// Waits until the app's own receiver serves.
func awaitUserMailReceiver(ctx context.Context, t testing.TB, app *sdk.Sidecar) {
	t.Helper()
	last := ""
	defer func() {
		if t.Failed() {
			t.Logf("the app's receiver last read %s", last)
		}
	}()
	awaitPassiveVaultT3(t, ctx, "the app's receiver to serve", func(ctx context.Context) (bool, error) {
		mail, err := app.Core().Mail()
		if err != nil {
			last = err.Error()
			return false, nil
		}
		status, err := mail.Status(ctx)
		last = fmt.Sprintf("%+v, %v", status, err)
		return err == nil && status.Receiver.Running && status.Receiver.Listening && status.Receiver.Serving, nil
	})
}

// The answer of one mail call, a refusal included.
func sidecarMailResult(ctx context.Context, t testing.TB, call func(sdk.SidecarResultCallback)) *sdk.SidecarResult {
	t.Helper()
	replies := make(chan *sdk.SidecarResult, 1)
	call(s12SdkCallback(func(result *sdk.SidecarResult, err error) {
		if err != nil {
			result = &sdk.SidecarResult{Message: err.Error()}
		}
		replies <- result
	}))
	select {
	case result := <-replies:
		return result
	case <-ctx.Done():
		t.Fatalf("a mail call did not answer: %v", ctx.Err())
		return nil
	}
}

// The world of a MAIL case with phones: the mail blocks and the internet's sender, held to the case's close.
func newUserMailSdkWorld(t testing.TB, closing *caseClose, adjust func(*WorldSettings)) (*World, *sdk.NetworkSpace) {
	t.Helper()
	return newUserSdkWorld(t, func(settings *WorldSettings) {
		settings.Blocks = userMailWorldBlocks()
		settings.Dnssec.Sender = defaultWorldInternetSenderSettings()
		if adjust != nil {
			adjust(settings)
		}
		joinUserMailWorld(closing, settings)
	})
}

// Where a chaos run of a MAIL case loses one of the services it uses: one restart, at one of the case's points, the
// point and the service picked by the seed.
type userMailCut struct {
	run    *userVariantRun
	world  *World
	points int
	blocks []string
	passed int
}

// One point of the case, a restart there on the chaos run whose seed picks it.
func (self *userMailCut) point(t testing.TB) {
	t.Helper()
	index := self.passed
	self.passed++
	points := uint64(self.points)
	if !self.run.Chaos || uint64(index) != self.run.Seed%points {
		return
	}
	name := self.blocks[self.run.Seed/points%uint64(len(self.blocks))]
	block := self.world.Block(name)
	before := block.RunCount()
	if err := self.world.Restart(name); err != nil {
		t.Fatalf("restart %s at point %d: %v", name, index, err)
	}
	if after := block.RunCount(); after != before+1 {
		t.Fatalf("%s ran %d times at point %d and %d times after its restart", name, before, index, after)
	}
	self.run.AddFaults(1)
	t.Logf("%s restarted at point %d for seed %d", name, index, self.run.Seed)
}

// How long the owner's decision keeps a rotated address.
const userMailRotationKeep = 30 * 24 * time.Hour
