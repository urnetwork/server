//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// ENC-4: a team's mail indexer in an enclave, from Ana's create in her app to Cleo's withdrawal, over the world of
// user_enclave_world_test.go with a hosted team and its mail. The enclave's guest runs the release's own indexer
// (Sidecar.StartEnclaveIndexer), and the internet's letters reach it through mxedge.
//
// Each member's device checks the running indexer and tells of it by itself, as a release does. The case fills two seams
// itself, so it is no evidence of them. The indexer's quote (EnclaveIndexerQuoteHost) and its key come from a stand-in
// here; TestComputeEnclaveShippedIndexer runs the release's own. The rules an enclave receives under name its device.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userEnc4Notice = "enclave:cathedral"
	userEnc4Sender = "notices@enc4-sender.example"
	// How long the guests of this case wait before they receive for a team, whose members' devices read a day.
	userEnc4ReceptionDelay = 45 * time.Second
	// A window of the indexer's that takes longer than this one of a few letters does says where it stands.
	userEnc4SlowWindow = 10 * time.Second
)

// One member of the studio with their own computer and address.
type userEnc4Member struct {
	member *WorldTeamMember
	laptop *sidecart3.T3Device
	mail   *sidecar.MailClient
	alias  *sidecar.MailAddressLookup
}

// The studio: its owner, whose computer receives its mail before it has an indexer, Ana, its Admin, and two members.
type userEnc4Studio struct {
	*WorldTeam
	world     *World
	owner     *sidecart3.T3Device
	ana       *sidecart3.T3Device
	cleo, ben *userEnc4Member
	settings  *WorldMailSettings
	mailcfgId sidecar.Id
}

// The rules a network starts with, and who may send and receive its mail.
func userEnc4Grants() []string {
	return append(slices.Clone(defaultWorldSmokeMailSettings().AclGrants),
		`{"src": ["autogroup:member", "autogroup:untagged"], "dst": ["*"], "allow": ["*"]}`,
		`{"src": ["autogroup:member"], "dst": ["model:*"], "allow": ["infer"]}`,
		`{"src": ["autogroup:member"], "dst": ["compute:search"], "allow": ["query"]}`,
		`{"src": ["autogroup:member"], "dst": ["compute:enclave"], "allow": ["create"]}`)
}

// Opens the studio, and answers Ana's own computer as the network the world's desk is on, with her credential.
func openUserEnc4Studio(ctx context.Context, t testing.TB, world *World, configure func(string, *sidecar.SidecarSettings)) (*userEnc4Studio, *WorldNetwork, string) {
	t.Helper()
	settings := DefaultWorldTeamSettings()
	settings.Name, settings.OwnerDeviceCount, settings.Tags = "studio", 1, nil
	settings.Grants, settings.OwnerDeviceSettings = userEnc4Grants(), configure
	settings.SidecarLimits["config_bases_per_min"] = 6000
	team, err := world.AddTeamNetwork(ctx, settings)
	if err != nil {
		world.FailProgress(t, "create the studio", err, nil)
	}
	self := &userEnc4Studio{WorldTeam: team, world: world, owner: team.Owner.Devices()[0], settings: DefaultWorldMailSettings()}
	person, err := world.NewPerson(ctx, "ana")
	if err != nil {
		t.Fatal(err)
	}
	invite, err := team.Invite(ctx, team.Owner, self.owner, person.Email, bridge.MemberRole_MEMBER_ROLE_ADMIN)
	if err != nil {
		t.Fatal(err)
	}
	defer invite.invite.Erase()
	ana, err := team.Accept(ctx, person, invite)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := team.AdmitMember(ctx, self.owner, ana); err != nil {
		t.Fatal(err)
	}
	devices, err := team.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{Root: ana.Root, MemberId: ana.MemberId, Count: 1, Settings: configure})
	if err != nil {
		t.Fatal(err)
	}
	if err := team.AdmitMemberDevices(ctx, ana, invite, devices); err != nil {
		t.Fatal(err)
	}
	self.ana = devices[0]
	if _, err := team.SetAdmins(ctx, self.owner, []*WorldTeamMember{ana}); err != nil {
		t.Fatal(err)
	}
	if err := team.AwaitServerRole(ctx, ana, model.NetworkMemberRoleAdmin); err != nil {
		t.Fatal(err)
	}
	enroll := func(name string) *userEnc4Member {
		member, laptop := enrollUserTeam4Member(ctx, t, world, team, self.owner, name, bridge.MemberRole_MEMBER_ROLE_MEMBER)
		// a laptop indexes the mail it takes in, as its daemon does (sidecar/cli's daemon_clients.go)
		evs, err := laptop.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		if err := laptop.Sidecar().BindSearchWrites(evs); err != nil {
			t.Fatal(err)
		}
		return &userEnc4Member{member: member, laptop: laptop}
	}
	self.cleo, self.ben = enroll("cleo"), enroll("ben")
	if err := worldAgeNetwork(ctx, team.NetworkId, defaultWorldSmokeMailSettings().SenderNetworkAge); err != nil {
		t.Fatal(err)
	}
	return self, &WorldNetwork{T3Network: team.T3Network, Clients: []*sidecart3.T3Device{self.ana}}, strings.TrimPrefix(ana.Root, "Bearer ")
}

// Turns the studio's mail on, received by its owner's computer, with an address and one archived letter for Cleo and
// for Ben.
func (self *userEnc4Studio) openMail(ctx context.Context, t testing.TB, letters map[*userEnc4Member]*userEnc4Letter) {
	t.Helper()
	if _, err := self.world.InstallApprovalGate(ctx, self.owner); err != nil {
		t.Fatal(err)
	}
	receiver, err := self.world.StartMail(ctx, self.owner, true, self.settings)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := self.world.EnableMail(ctx, self.owner, receiver, self.settings); err != nil {
		t.Fatal(err)
	}
	self.cleo.mail, self.cleo.alias = openUserEnc4Mailbox(ctx, t, self.world, self.cleo.laptop, "cleo", self.settings)
	self.ben.mail, self.ben.alias = openUserEnc4Mailbox(ctx, t, self.world, self.ben.laptop, "ben", self.settings)
	awaitUserEnc4ReceiverAliases(ctx, t, receiver, self.cleo.alias, self.ben.alias)
	if _, err := self.world.AwaitMailReceiver(ctx, self.owner, receiver, self.settings); err != nil {
		t.Fatal(err)
	}
	acl, err := self.owner.Follower().VerifiedState().Acl()
	if err != nil {
		t.Fatal(err)
	}
	for _, repoId := range acl.RepoIds() {
		if acl.Repo(repoId).GetKind() == protocol.RepoKind_REPO_KIND_MAILCFG {
			self.mailcfgId = repoId
		}
	}
	if self.mailcfgId == (sidecar.Id{}) {
		t.Fatal("the studio's mail has no settings repo")
	}
	for member, letter := range letters {
		self.send(ctx, t, self.owner.Sidecar(), member, letter)
		found, err := self.world.AwaitMailMessage(ctx, member.laptop, member.mail, letter.subject, nil, self.settings)
		if err != nil || found.Read.RepoId != member.alias.MailboxRepoId || strings.TrimSpace(found.Read.Text) != letter.body {
			t.Fatalf("read %q: %v", letter.subject, err)
		}
		evs, err := member.laptop.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		letter.stored = requireUserEnc4StoredMail(ctx, t, evs, member.alias.MailboxRepoId, found, letter.body)
	}
}

// One letter that a member of the studio got.
type userEnc4Letter struct {
	subject string
	body    string
	// Where the member's own device found it.
	stored *sidecar.EvsFileInfo
}

// Delivers a letter from the internet through the receiver on running.
func (self *userEnc4Studio) send(ctx context.Context, t testing.TB, running *sidecar.Sidecar, to *userEnc4Member, letter *userEnc4Letter) {
	t.Helper()
	key, err := running.TlsDeviceKey()
	if err != nil {
		t.Fatal(err)
	}
	_, domain, _ := strings.Cut(to.alias.Address, "@")
	spki := key.SpkiSha256()
	dns, err := self.world.AwaitMailDns(ctx, domain, [][]byte{spki[:]}, nil)
	if err != nil {
		t.Fatalf("the studio's MX for %q: %v", letter.subject, err)
	}
	if err := self.world.AwaitMailDelivery(ctx, &WorldMailDelivery{
		Dns: dns, From: userEnc4Sender, To: []string{to.alias.Address},
		Message: worldMailMessageBytes(userEnc4Sender, to.alias.Address, letter.subject, sidecar.NewId().String()+"@enc4-sender.example", letter.body),
	}, self.settings); err != nil {
		t.Fatalf("deliver %q: %v", letter.subject, err)
	}
}

// Ana's rules for the running indexer: it may receive for the studio's domain and leave mail in both mailboxes, read
// in none. They name its device, which each start replaces.
func (self *userEnc4Studio) admitReceiver(ctx context.Context, t testing.TB, indexer sidecar.Id) {
	t.Helper()
	subject := fmt.Sprintf(`"src": ["sidecar:%s"]`, indexer)
	grants := append(userEnc4Grants(),
		`{`+subject+`, "dst": ["sock:smtp/25/mx"], "allow": ["listen"]}`,
		fmt.Sprintf(`{%s, "dst": ["evs:%s", "evs:%s"], "allow": ["deposit"]}`, subject, self.cleo.alias.MailboxRepoId, self.ben.alias.MailboxRepoId),
		fmt.Sprintf(`{%s, "dst": ["evs:%s"], "allow": ["read"]}`, subject, self.mailcfgId))
	if _, err := self.SaveAclPolicy(ctx, self.ana, self.AclPolicy(grants...)); err != nil {
		t.Fatalf("save the rules the indexer receives under: %v", err)
	}
}

// Closes the computers of everyone but Ana. They take the studio's mail beside the enclave, so the mail edge may be at a
// first handshake with one, and phone, a member's, asks them as it wakes: nobody answers either any more. Nobody else
// asks for them.
func (self *userEnc4Studio) closeLaptops(t testing.TB, closing *caseClose, phone *sidecar.Sidecar) {
	t.Helper()
	askers := []string{regexp.QuoteMeta(phone.Identity().ClientId.String())}
	for _, clientId := range self.world.edgeClientIds("mxedge", e2eMxEdgeSettings(self.world.HostsSettings()).MxEdge.Clients) {
		askers = append(askers, regexp.QuoteMeta(clientId.String()))
	}
	off := []string{}
	for _, device := range []*sidecart3.T3Device{self.owner, self.cleo.laptop, self.ben.laptop} {
		off = append(off, regexp.QuoteMeta(device.Sidecar().Identity().ClientId.String()))
		self.Retire(device)
		device.Close()
	}
	if err := closing.Surprises().Expect("the mail edge or a phone asked a computer that is off for a session", sidecartest.CaseSurpriseError,
		`\] \[tls\](`+strings.Join(askers, "|")+`) client c=false (`+strings.Join(off, "|")+`)`+caseHandshakeUnanswered, 0, 2*len(off)); err != nil {
		t.Fatal(err)
	}
}

// Cleo's phone, which checks the running indexer itself before it lets it read.
type userEnc4Phone struct {
	*userSdkPhone
	core *sidecar.Sidecar
	// Undoes what opening it added, before its app closes.
	remove []func()
}

// Admits Cleo's phone from her laptop, and opens it with her vault, where her choice of indexer lives.
func openUserEnc4Phone(ctx context.Context, t testing.TB, world *userEncWorld, studio *userEnc4Studio) *userEnc4Phone {
	t.Helper()
	cleo := studio.cleo
	phone := &userEnc4Phone{userSdkPhone: openUserSdkPhoneWithRoot(ctx, t, world.space, strings.TrimPrefix(cleo.member.Root, "Bearer "),
		sdk.SidecarComponentEvs, sdk.SidecarComponentMail)}
	phone.core = phone.app.Core()
	userFindAdmitPhone(ctx, t, cleo.laptop, phone.app)
	// her choice lives in her vault
	vaultId, err := createDeviceMemberVault(ctx, cleo.laptop.Sidecar(), cleo.member.MemberId)
	if err != nil {
		t.Fatalf("create Cleo's vault: %v", err)
	}
	if _, err := worldKeysAwaitGeneration(ctx, cleo.laptop, vaultId, 1, defaultWorldKeysSettings()); err != nil {
		t.Fatal(err)
	}
	if _, err := phone.core.ConfigFollower().Client().WaitFor(ctx, cleo.laptop.Follower().Client().Pin().GetVersion()); err != nil {
		t.Fatal(err)
	}
	policy, err := world.compute.fakePolicy.NewDevice(&computetest.FakePolicyDeviceArgs{Release: world.compute.policy, Sources: []sidecar.ComputePolicySource{world.compute.tickets}})
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(policy.Fetcher.Fetch(ctx), sidecar.InstallComputePolicyForTest(phone.core, policy.Store, policy.Gate)); err != nil {
		t.Fatal(err)
	}
	awaitUserMailShopSdkMail(t, ctx, phone.core)
	return phone
}

// Undoes what opening the phone added, the newest first, and closes its app.
func (self *userEnc4Phone) leave(t testing.TB) {
	t.Helper()
	for _, remove := range slices.Backward(self.remove) {
		remove()
	}
	self.close(t)
}

// While stop has not run, the phone finds the indexer at another provider. None but Cathedral runs one here, so the
// phone's own check, which is what every other step of this case uses, is replaced by one that says so.
func (self *userEnc4Phone) moves(t testing.TB, provider string) (stop func()) {
	t.Helper()
	stop, err := self.core.InstallEnclaveIndexerVerification(sidecar.EnclaveIndexerVerification{
		Services: sidecar.ConfigIndexerServicesOpener(func(generation uint64) *sidecar.EvsRepoKey {
			repoId, err := sidecar.IdFromBytes(self.core.ConfigFollower().Client().State().Genesis().GetConfigRepoId())
			if err != nil {
				return nil
			}
			return self.core.GkmHeldKey(repoId, generation)
		}),
		Receives: func(sidecar.Id) bool { return true },
		Verify: func(_ context.Context, enclaveId sidecar.Id, _ sidecar.Id) (sidecar.EnclaveIndexerConsent, error) {
			return sidecar.EnclaveIndexerConsent{EnclaveId: enclaveId, Provider: provider, Label: "synthetic"}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return stop
}

// What a member's device told of the indexer, or fails: which enclave, who set it up, and that it reads from a day after
// its designation. named is whether the device can say who runs it.
func requireUserEnc4Notice(t testing.TB, whose string, notice *sidecar.MailIndexerNotice, target sidecar.EnclaveLifecycleTarget, signer sidecar.Id, named bool) {
	t.Helper()
	if notice == nil || notice.EnclaveId != target.EnclaveId || notice.SetUpBy != signer || !strings.Contains(notice.MailAccess, "every member's new mail") ||
		time.Duration(notice.ReadsFromMillis-notice.DesignatedMillis)*time.Millisecond != 24*time.Hour {
		t.Errorf("%s device tells of the indexer %+v", whose, notice)
		return
	}
	if named && (notice.Provider != sidecar.EnclaveProviderCathedral || notice.Disclosure == "") {
		t.Errorf("%s device does not say who runs the indexer: %+v", whose, notice)
	}
}

// Starts mail at Ana's desk, as ur's own daemon does for each network, and has it answer mail.status for her terminal
// and her desktop app.
func openUserEnc4DeskMail(ctx context.Context, t testing.TB, desk *userToolDesk) {
	t.Helper()
	mail, err := desk.core.StartMail()
	if err != nil {
		t.Fatal(err)
	}
	awaitPassiveVaultT3(t, ctx, "mail to open at Ana's desk", func(ctx context.Context) (bool, error) {
		status, err := mail.Status(ctx)
		return err == nil && status.Enabled, err
	})
	if err := desk.daemon.RegisterMethod(&sidecar.DaemonMethod{Name: "mail.status", Handler: func(ctx context.Context, _ *sidecar.DaemonCall) (any, error) {
		status, err := mail.Status(ctx)
		if err != nil {
			return nil, err
		}
		return sidecar.NewDaemonMailStatus(status), nil
	}}); err != nil {
		t.Fatal(err)
	}
}

// The same as an app's inbox gives it, whole, with the words it shows.
func requireUserEnc4AppNotice(t testing.TB, whose string, app *sdk.Sidecar, target sidecar.EnclaveLifecycleTarget, signer sidecar.Id) {
	t.Helper()
	var told struct {
		Status struct {
			IndexerNotice *struct {
				sidecar.MailIndexerNotice
				Text string `json:"text"`
			} `json:"indexer_notice"`
		} `json:"status"`
	}
	shown, err := app.GetMail().Inbox().Status()
	if err != nil {
		t.Fatalf("%s mail status: %v", whose, err)
	}
	if err := json.Unmarshal([]byte(shown), &told); err != nil || told.Status.IndexerNotice == nil {
		t.Fatalf("%s inbox tells of no indexer: %s, %v", whose, shown, err)
	}
	notice := told.Status.IndexerNotice
	requireUserEnc4Notice(t, whose, &notice.MailIndexerNotice, target, signer, true)
	if !strings.Contains(notice.Text, notice.Disclosure) || !strings.Contains(notice.Text, "every member's new mail") {
		t.Errorf("%s inbox says of the indexer %q", whose, notice.Text)
	}
}

// Cleo's phone joined once her mail was on, and is an admin of her mailbox with nothing turned on there: each consented
// device files that itself once it is seated (DESIGN 15.7). Only an admin ends a grant (QD-1972).
func (self *userEnc4Phone) administers(ctx context.Context, t testing.TB, mailbox sidecar.Id) {
	t.Helper()
	phoneId := self.core.Identity().SidecarId
	// A phone whose first look came before its seat looks again only after this interval.
	limit := sidecar.DefaultMailSettings().UnboundCheckInterval + 30*time.Second
	awaitPassiveVaultWithinT3(t, ctx, limit, "Cleo's phone to be an admin of her mailbox", func(context.Context) (bool, error) {
		state := self.core.ConfigFollower().Client().State()
		return slices.ContainsFunc(state.Repo(mailbox).GetAdmins(), func(admin *protocol.AclRepoAdminRow) bool {
			return bytes.Equal(admin.GetSidecarId(), phoneId.Bytes()) && sidecar.AclRepoAdminStands(admin)
		}), nil
	})
}

// What the app shows before Cleo grants or withdraws. A sheet opened over one of other terms is refused once.
func (self *userEnc4Phone) plan(t testing.TB, on bool) *sidecar.EnclaveMailboxPlan {
	t.Helper()
	shown, err := self.app.Enclaves().MailboxPlan(on)
	if err != nil {
		shown, err = self.app.Enclaves().MailboxPlan(on)
	}
	plan := &sidecar.EnclaveMailboxPlan{}
	if err != nil || json.Unmarshal([]byte(shown), plan) != nil {
		t.Fatalf("Cleo's review of the indexer, on %t: %s, %v", on, shown, err)
	}
	return plan
}

// Cleo reads what it may read, and agrees.
func (self *userEnc4Phone) grant(t testing.TB, target sidecar.EnclaveLifecycleTarget, mailbox sidecar.Id) {
	t.Helper()
	plan := self.plan(t, true)
	if plan.MailboxId != mailbox || plan.SidecarId != target.SidecarId || plan.Consent.EnclaveId != target.EnclaveId ||
		plan.Consent.Provider != sidecar.EnclaveProviderCathedral || !plan.NeedsDisclosure || plan.Revoke {
		t.Fatalf("Cleo is asked to grant %+v", plan)
	}
	if err := self.app.Enclaves().GrantMailbox(true); err == nil {
		t.Error("Cleo's grant stood before she read who runs the indexer")
	}
	if shown, err := self.app.Disclosures(); err != nil || !strings.Contains(shown, userEnc4Notice) {
		t.Fatalf("Cleo's app shows no %s: %s, %v", userEnc4Notice, shown, err)
	}
	if err := self.app.AckDisclosure(userEnc4Notice); err != nil {
		t.Fatalf("Continue on %s: %v", userEnc4Notice, err)
	}
	if plan = self.plan(t, true); plan.NeedsDisclosure {
		t.Fatalf("the notice Cleo read is still asked: %+v", plan)
	}
	if err := self.app.Enclaves().GrantMailbox(true); err != nil {
		t.Fatalf("Cleo grants her mailbox: %v", err)
	}
}

// Waits until the phone's inbox lists a letter, and reads it there.
func (self *userEnc4Phone) reads(ctx context.Context, t testing.TB, letter *userEnc4Letter) string {
	t.Helper()
	var id string
	awaitPassiveVaultWithinT3(t, ctx, time.Minute, "the letter "+letter.subject+" on the phone", func(step context.Context) (bool, error) {
		listed, err := self.app.GetMail().Inbox().List(`{"folder":"all","limit":50}`)
		page := readUserDecInbox(t, "Cleo's phone", listed, err)
		for _, message := range page.Messages {
			if message.Subject == letter.subject {
				id = message.Id
				return true, nil
			}
		}
		return false, step.Err()
	})
	opened, err := self.app.GetMail().Inbox().Read(id)
	if err != nil || !strings.Contains(opened, letter.body) {
		t.Errorf("Cleo's phone opened %q as %s: %v", letter.subject, opened, err)
	}
	return opened
}

// Whose shares of a mailbox the phone reads in the log.
func (self *userEnc4Phone) readers(repoId sidecar.Id) []sidecar.Id {
	return userEnc4Readers(self.core, repoId)
}

// Whose shares of a mailbox a device reads in the log.
func userEnc4Readers(core *sidecar.Sidecar, repoId sidecar.Id) []sidecar.Id {
	readers := []sidecar.Id{}
	state := core.ConfigFollower().Client().State()
	acl, aclErr := state.Acl()
	for _, share := range state.Repo(repoId).GetShares() {
		id, err := sidecar.IdFromBytes(share.GetSubject())
		if err != nil {
			continue
		}
		// a share's row outlives the incarnation it names, which reads nothing once its admission ended
		if aclErr == nil && !acl.EvsAccess(sidecar.AclSidecarSubject(id), repoId, sidecar.AclTokenAudienceEvs, time.Now()).Rights.Has(sidecar.AclEvsRead) {
			continue
		}
		readers = append(readers, id)
	}
	return readers
}

// Turns search on the studio's indexers on, on Cleo's phone. The room is no device of hers, so her search first names it
// and asks it nothing; she allows it, as the notice's button does, which answers for every room Ana sponsors.
func (self *userEnc4Phone) allowsSearch(ctx context.Context, t testing.TB, guest *sidecar.Sidecar, mailbox sidecar.Id, word string, letter *userEnc4Letter) {
	t.Helper()
	search := self.app.GetSearch()
	search.SetForeground(true)
	search.SetConditions(true, false, false)
	s12SdkResult(ctx, t, "let Cleo's phone ask the studio's indexers", func(callback sdk.SidecarResultCallback) { search.SetRemote(sdk.SidecarSearchRemoteOn, callback) })
	self.searches(ctx, t, guest, word, "name the indexer it would ask", func(hits []sidecar.SearchHit, progress sidecar.SearchProgress) bool {
		return progress.Remote == sidecar.SearchRemoteStateNotice && !userEnc4Found(hits, mailbox, letter)
	})
	sponsorId, known := self.core.ConfigFollower().Client().State().Sponsor(guest.Identity().SidecarId)
	if !known {
		t.Fatal("Cleo's phone names nobody who answers for the indexer")
	}
	memberId, err := sdk.IdFromBytes(sponsorId.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	awaitUserEnc4Index(ctx, t, guest, mailbox)
	s12SdkResult(ctx, t, "allow the studio's indexer", func(callback sdk.SidecarResultCallback) { search.AcknowledgeIndexer(memberId, true, callback) })
}

// Prints where the windows and rounds of the devices' indexes and the leases of these stand, which log nothing while
// they wait.
func tellUserEnc4Rounds(t testing.TB) {
	t.Helper()
	tellUserEncStacks(t, "SearchSync).runRef", "subscribeOnceKeyed", "RunSearchBackgroundSync")
}

// The answer of `ur search sync` on guest for the mailbox: the round alone, not the policy that a person sets beside it.
func askUserEnc4Round(ctx context.Context, guest *sidecar.Sidecar, mailbox sidecar.Id) (any, error) {
	params, err := json.Marshal(&sidecar.DaemonSearchSyncParams{Repo: mailbox.String()})
	if err != nil {
		return nil, err
	}
	for _, method := range sidecar.DaemonSearchSyncMethods() {
		if method.Name == sidecar.DaemonMethodSearchSync {
			return method.Handler(ctx, &sidecar.DaemonCall{Sidecar: guest, Params: params})
		}
	}
	return nil, errors.New("no daemon method syncs the search")
}

// Asks for a round of the mailbox's index, as `ur search sync` on the indexer would, which first waits for the one under
// way.
func syncUserEnc4Round(ctx context.Context, guest *sidecar.Sidecar, mailbox sidecar.Id) error {
	_, err := askUserEnc4Round(ctx, guest, mailbox)
	return err
}

// Prints what a round of the mailbox's index answers now, as `ur search sync` on the indexer would: none synced and none
// failed means the indexer follows no index of it.
func tellUserEnc4Round(ctx context.Context, t testing.TB, guest *sidecar.Sidecar, mailbox sidecar.Id) {
	t.Helper()
	reply, err := askUserEnc4Round(ctx, guest, mailbox)
	answer, _ := json.Marshal(reply)
	t.Logf("a round of the mailbox's index answers %s, %v", answer, err)
}

// Waits until the indexer holds the index of a mailbox it was let into: one asked before that refuses the mailbox, and
// the phone then asks it for that one no more for ten minutes (RemoteRefusedTimeout). The indexer searches a member's
// mailbox for her devices alone, so its own searches name none.
func awaitUserEnc4Index(ctx context.Context, t testing.TB, guest *sidecar.Sidecar, mailbox sidecar.Id) {
	t.Helper()
	cache, err := guest.SearchCache()
	if err != nil {
		t.Fatal(err)
	}
	guest.SetSearchConditions(true, true, false)
	guest.SetSearchForeground(true)
	windows, first, last, told := 0, "", "", sync.Once{}
	defer func() {
		t.Logf("the indexer's index after %d windows: at first %s; at last %s", windows, first, last)
		if !t.Failed() {
			return
		}
		status, statusErr := guest.GetSearchStatus(&mailbox)
		t.Logf("the indexer says of the mailbox %+v, %v, and holds its first key: %t", status, statusErr, guest.GkmHeldKey(mailbox, 1) != nil)
		tellUserEnc4Rounds(t)
		looked, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		tellUserEnc4Round(looked, t, guest, mailbox)
		refs, refsErr := guest.EvsClient().Repo(mailbox).ListRefs(looked, &sidecar.EvsListRefsArgs{})
		t.Logf("the indexer lists the mailbox's refs as %+v, %v", refs, refsErr)
		if acl, err := guest.ConfigFollower().Client().State().Acl(); err != nil {
			t.Logf("the indexer's rules: %v", err)
		} else {
			access := acl.EvsAccess(sidecar.AclSidecarSubject(guest.Identity().SidecarId), mailbox, sidecar.AclTokenAudienceEvs, time.Now())
			t.Logf("the indexer's rules let it at the mailbox as %+v; its row is %+v", access, acl.Repo(mailbox))
		}
	}()
	awaitPassiveVaultWithinT3(t, ctx, 2*time.Minute, "the indexer to hold the index of the mailbox", func(step context.Context) (bool, error) {
		window, cancel := context.WithTimeout(step, 20*time.Second)
		defer cancel()
		began := time.Now()
		slow := time.AfterFunc(userEnc4SlowWindow, func() { told.Do(func() { tellUserEnc4Rounds(t) }) })
		synced := guest.RunSearchBackgroundSync(window)
		slow.Stop()
		held, err := cache.HeldRepoIds()
		last = fmt.Sprintf("it holds %d repos, %v, after a sync that ended with %v in %s", len(held), err, synced, time.Since(began))
		if windows += 1; windows == 1 {
			first = last
		}
		if synced != nil || err != nil || !slices.Contains(held, mailbox) {
			return false, nil
		}
		// A window may end while another's round still reads, and the cache holds the ref from that round's start. The
		// next round waits for it, and is then refused inside a non-writer's interval.
		return true, syncUserEnc4Round(step, guest, mailbox)
	})
}

// Searches Cleo's older mail from the phone while the indexer catches up, until it answers with the letter.
func (self *userEnc4Phone) finds(ctx context.Context, t testing.TB, guest *sidecar.Sidecar, mailbox sidecar.Id, word string, letter *userEnc4Letter) {
	t.Helper()
	self.searches(ctx, t, guest, word, "answer from the indexer", func(hits []sidecar.SearchHit, progress sidecar.SearchProgress) bool {
		return progress.Remote == sidecar.SearchRemoteStateAnswered && userEnc4Found(hits, mailbox, letter)
	})
}

// Whether an indexer answered with the letter of the mailbox.
func userEnc4Found(hits []sidecar.SearchHit, mailbox sidecar.Id, letter *userEnc4Letter) bool {
	return slices.ContainsFunc(hits, func(hit sidecar.SearchHit) bool {
		return hit.Repo == mailbox && hit.By != "" && tierSearchSubject(hit) == letter.subject
	})
}

// Searches from the phone, the indexer syncing beside it, until the search names the indexer and is as wanted.
func (self *userEnc4Phone) searches(ctx context.Context, t testing.TB, guest *sidecar.Sidecar, word string, does string, wanted func(hits []sidecar.SearchHit, progress sidecar.SearchProgress) bool) {
	t.Helper()
	client, err := self.core.Mail()
	if err != nil {
		t.Fatal(err)
	}
	guest.SetSearchConditions(true, true, false)
	guest.SetSearchForeground(true)
	last := ""
	step, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	for {
		window, done := context.WithTimeout(step, 10*time.Second)
		synced := guest.RunSearchBackgroundSync(window)
		hits, progress, err := searchUserEnc4(window, client, word)
		done()
		last = fmt.Sprintf("%d hits, %+v, %v, the indexer's sync %v", len(hits), progress, err, synced)
		if err == nil && progress.RemoteBy != nil && *progress.RemoteBy == guest.Identity().SidecarId && wanted(hits, progress) {
			return
		}
		select {
		case <-step.Done():
			t.Errorf("Cleo's search for %q did not %s: %s", word, does, last)
			return
		case <-time.After(time.Second):
		}
	}
}

// Reads a search to its end, with more asked for wherever it stops for that.
func searchUserEnc4(ctx context.Context, client *sidecar.MailClient, word string) ([]sidecar.SearchHit, sidecar.SearchProgress, error) {
	stream, err := client.Search(ctx, &sidecar.MailSearchArgs{Text: word, More: true})
	if err != nil {
		return nil, sidecar.SearchProgress{}, err
	}
	defer stream.Close()
	var hits []sidecar.SearchHit
	for {
		page, progress, done, err := stream.Next()
		if err != nil {
			return hits, progress, err
		}
		hits = append(hits, page...)
		if done {
			return hits, progress, nil
		}
	}
}

// The planned case, which waits for what no release has. TestE2eUserEnc4Indexer runs all else of it.
func TestE2eUserEnc4(t *testing.T) {
	t.Skip("not run: the broker rents from one enclave provider, no offer of it says that a volume outlives a restart, and no app counts down a " +
		"balance, so nothing can move, roll back or run out. TestE2eUserEnc4Indexer runs all else of the case")
}

// Ana gives the studio an indexer that receives with every computer off. Cleo lets it read her mailbox and finds an old
// letter from her phone, and Ben does not. It starts again as another machine while her phone is away, which reads
// nothing until the phone is back and has checked it, by itself. Once she withdraws it reads nothing new.
func TestE2eUserEnc4Indexer(t *testing.T) {
	qualification := newUserVariantRun(t, "ENC-4", "default")
	settings := newUserEncSettings("studio")
	closing := newCaseClose(t, "ENC-4", nil)
	closing.leaveOut(userEncLetterMoney, sidecartest.CaseCheckMoney)
	settings.Timeout, settings.Shape = 9*time.Minute, "cpu-1"
	settings.ConfigureWorld = func(world *WorldSettings) {
		closing.join(world)
		world.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockMxedge, WorldBlockDns, WorldBlockDnsedge}
		world.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
	}
	settings.Guest = func(guest *sidecar.SidecarSettings) { guest.Enclave.IndexerTeamReceptionDelay = userEnc4ReceptionDelay }
	var studio *userEnc4Studio
	settings.Person = func(ctx context.Context, t testing.TB, world *computeLedgerWorld, configure func(string, *sidecar.SidecarSettings)) (*WorldNetwork, string) {
		opened, network, root := openUserEnc4Studio(ctx, t, world.World, configure)
		studio = opened
		world.awaitApiProjection(ctx, opened.ana)
		return network, root
	}
	settings.StartIndexer = func(ctx context.Context, room *enclaveRoom, joined *sidecar.EnclaveGuestJoined, address netip.Addr) (*sidecar.EnclaveDaemonIndexer, error) {
		running := room.guest.Sidecar()
		mail, err := studio.world.deviceMailSettings(room.guest.Name, true, studio.settings)
		if err != nil {
			return nil, err
		}
		if _, err := running.MailWith(mail); err != nil {
			return nil, err
		}
		return running.StartEnclaveIndexer(ctx, joined, address)
	}
	runUserEncWorld(t, settings, func(ctx context.Context, t testing.TB, world *userEncWorld) {
		const name = "studio-mail"
		desk, rooms, cleo, ben := world.desk, world.enclaves.rooms, studio.cleo, studio.ben
		archived := &userEnc4Letter{subject: "The marjoram booking", body: "The marjoram canary: the blue rehearsal folder is on the second shelf."}
		private := &userEnc4Letter{subject: "The workshop ledger", body: "The lovage canary: the workshop ledger is for Ben alone."}
		world.public.expectImportWindows(closing)
		studio.openMail(ctx, t, map[*userEnc4Member]*userEnc4Letter{cleo: archived, ben: private})
		phone := openUserEnc4Phone(ctx, t, world, studio)
		openUserEnc4DeskMail(ctx, t, desk)
		defer phone.leave(t)
		cleoReads := func(letter *userEnc4Letter, canary string) {
			t.Helper()
			userEncShowed(closing, "Cleo's phone", letter.subject, phone.reads(ctx, t, letter), map[string]string{"letter " + letter.subject: canary})
		}
		cleoReads(archived, "marjoram canary")
		phone.administers(ctx, t, cleo.alias.MailboxRepoId)

		// 1. Ana's app offers the one room for the studio's mail with what it costs, and asks her to read who runs it.
		app := desk.app.Enclaves()
		world.source.offerIndexer(2)
		shape, err := app.IndexerShape()
		if err != nil || shape != settings.Shape {
			t.Fatalf("Ana's app offers the indexer's room %q: %v", shape, err)
		}
		plan := func() (string, *sidecar.EnclaveLaunchReview) {
			t.Helper()
			spec, err := json.Marshal(&sidecar.EnclaveLaunchSpec{Name: name, Shape: shape, Provider: sidecar.EnclaveProviderCathedral, Role: "indexer"})
			if err != nil {
				t.Fatal(err)
			}
			shown, err := app.LaunchPlan(string(spec))
			planned := &userEncLaunch{}
			if err != nil || json.Unmarshal([]byte(shown), planned) != nil || planned.Review == nil {
				t.Fatalf("Ana reviews the indexer: %s, %v", shown, err)
			}
			return shown, planned.Review
		}
		hour := world.enclaves.hourNanoUsd()
		month, err := sidecar.DefaultComputeEnclaveMonthSettings().Quote(hour)
		if err != nil {
			t.Fatal(err)
		}
		if _, review := plan(); !review.NeedsDisclosure || review.HourNanoUsd != hour || !review.ReserveMonth || review.ReserveNanoUsd != uint64(month) || review.Role != "indexer" {
			t.Errorf("Ana's review of the indexer: %+v", review)
		}
		world.readsNotice(t, userEnc4Notice)
		reviewed, _ := plan()
		world.followLedger()
		world.makeOwn(func() { _, err = app.Create(reviewed) })
		if err != nil {
			t.Fatalf("Ana creates the indexer: %v\n%s", err, rooms.describe())
		}
		card := world.takeCards(t, userImportCreateCard)[0]
		if warning := "Cathedral and anyone with URnetwork's account key can read this mail, including password reset messages."; !strings.Contains(card.Text, warning) {
			t.Errorf("Ana's phone does not say who can read the mail:\n%s", card.Text)
		}
		made := []*userImportRoom{}
		indexer := func(incarnation uint64) (sidecar.EnclaveLifecycleTarget, *enclaveRoom) {
			t.Helper()
			target := world.sponsor.requireRunningAs(ctx, world.file(ctx, t, name).EnclaveId, incarnation, true)
			room := rooms.of(target.SidecarId)
			if room == nil {
				t.Fatalf("incarnation %d of the indexer has no room\n%s", incarnation, rooms.describe())
			}
			own := world.madeRoom(room, target)
			made = append(made, own)
			// the owner's, Cleo's and Ben's laptops, Ana's computer and her app, and Cleo's phone
			world.expectRoomEndsOf(closing, 6, own)
			return target, room
		}
		target, room := indexer(1)
		guest := room.guest.Sidecar()

		// A network has one, no login reaches it, and every member is told a day before it receives.
		count := len(rooms.all())
		if shown, err := app.IndexerShape(); err == nil {
			t.Errorf("Ana's app offers a second indexer of %s", shown)
		}
		if refused := desk.cli.converse(ctx, nil, "enclave", "create", "second-mail", "--role=indexer", "--shape="+shape, "--provider="+sidecar.EnclaveProviderCathedral); refused.err == nil || strings.Contains(refused.output, "Request approval") || len(rooms.all()) != count {
			t.Errorf("a second indexer: %v and %d rooms\n%s", refused.err, len(rooms.all())-count, refused.output)
		}
		for _, login := range []string{"agent", "root"} {
			if refused := desk.cli.converse(ctx, nil, "ssh", "--user="+login, name, "id"); refused.err == nil || strings.Contains(refused.output, "Connect as") {
				t.Errorf("a login as %s is offered at the indexer:\n%s", login, refused.output)
			}
		}
		studio.admitReceiver(ctx, t, target.SidecarId)
		signer := desk.core.Identity().SidecarId
		for whose, device := range map[string]*sidecart3.T3Device{"the owner's": studio.owner, "Cleo's": cleo.laptop, "Ben's": ben.laptop} {
			mail, err := device.Sidecar().Mail()
			if err != nil {
				t.Fatal(err)
			}
			status, err := mail.Status(ctx)
			if err != nil {
				t.Fatalf("%s mail status: %v", whose, err)
			}
			requireUserEnc4Notice(t, whose, status.IndexerNotice, target, signer, false)
			if devices := device.Follower().VerifiedState().Indexers(); len(devices) != 0 {
				t.Errorf("%s device counts %d devices as indexers beside the enclave", whose, len(devices))
			}
		}
		// Cleo's phone shows it, and Ana's desktop app and terminal
		requireUserEnc4AppNotice(t, "Cleo's phone's", phone.app, target, signer)
		requireUserEnc4AppNotice(t, "Ana's desktop app's", desk.app, target, signer)
		if printed := desk.mustRun(ctx, "mail", "status"); !strings.Contains(printed, "every member's new mail") || !strings.Contains(printed, "at "+sidecar.EnclaveProviderCathedral) ||
			!strings.Contains(printed, signer.String()) {
			t.Errorf("ur mail status tells Ana\n%s", printed)
		}

		// Every computer of the members' is off. After the wait the enclave alone takes the studio's mail.
		studio.closeLaptops(t, closing, phone.core)
		arrived := &userEnc4Letter{subject: "The dress rehearsal", body: "The chervil canary: it moves to Thursday at seven."}
		studio.send(ctx, t, guest, cleo, arrived)
		designation, known := desk.core.ConfigFollower().Client().State().EnclaveIndexer(time.Now().UnixMilli(), userEnc4ReceptionDelay, nil)
		if !known || !designation.Receiving {
			t.Errorf("the indexer took mail before it might: %+v", designation)
		}
		studio.send(ctx, t, guest, ben, &userEnc4Letter{subject: "The workshop key", body: "The lovage canary, again: the key is with the porter."})
		cleoReads(arrived, "chervil canary")
		userEncRestartVaults(t, world.World, qualification)

		// It reads no mailbox it was not given. Cleo's phone checks it and gives it hers, and it finds her old letter.
		cleosMail, bensMail := cleo.alias.MailboxRepoId, ben.alias.MailboxRepoId
		refuseUserEnc4Mail(ctx, t, guest.EvsClient(), cleosMail, archived.stored, false)
		phone.grant(t, target, cleosMail)
		if readers := phone.readers(cleosMail); !slices.Equal(readers, []sidecar.Id{target.SidecarId}) {
			t.Errorf("Cleo's mailbox is shared with %v", readers)
		}
		if readers := phone.readers(bensMail); len(readers) != 0 {
			t.Errorf("Ben's mailbox is shared with %v", readers)
		}
		phone.allowsSearch(ctx, t, guest, cleosMail, "marjoram", archived)
		phone.finds(ctx, t, guest, cleosMail, "marjoram", archived)
		refuseUserEnc4Mail(ctx, t, guest.EvsClient(), bensMail, private.stored, false)

		// 2. It starts again as another machine under the same designation, while Cleo's phone is in her pocket. It is
		// given nothing until the phone checked it.
		phone.app.SetForeground(false)
		awaitPassiveVaultT3(t, ctx, "Cleo's phone to rest", func(step context.Context) (bool, error) {
			return phone.app.GetPaused(), step.Err()
		})
		if stopped := desk.cli.converse(ctx, []userFlAnswer{{question: "Stop " + name, reply: "y"}}, "enclave", "stop", name); stopped.err != nil {
			t.Fatalf("stop the indexer: %v\n%s", stopped.err, stopped.output)
		}
		world.sponsor.awaitState(ctx, target.EnclaveId, protocol.EnclaveState_ENCLAVE_STATE_STOPPED)
		<-room.done
		var started *userFlTerminal
		world.followLedger()
		world.makeOwn(func() {
			started = desk.cli.converse(ctx, []userFlAnswer{{question: "Request approval for this launch?", reply: "y"}}, "enclave", "start", name)
		})
		if started.err != nil || !strings.Contains(started.output, "incarnation 2 started") {
			t.Fatalf("start the indexer: %v\n%s\n%s", started.err, started.output, rooms.describe())
		}
		world.takeCards(t, userImportCreateCard)
		next, replaced := indexer(2)
		if next.EnclaveId != target.EnclaveId || next.SidecarId == target.SidecarId {
			t.Fatalf("the start gave %+v after %+v", next, target)
		}
		guest = replaced.guest.Sidecar()
		studio.admitReceiver(ctx, t, next.SidecarId)
		refuseUserEnc4Mail(ctx, t, guest.EvsClient(), cleosMail, archived.stored, false)
		if readers := userEnc4Readers(studio.ana.Sidecar(), cleosMail); len(readers) != 0 {
			t.Errorf("Cleo's mailbox is shared with %v while no device of hers checked the replacement", readers)
		}
		// Cleo takes her phone out again. It checks the replacement and lets it in by the grant she gave, and asks her
		// nothing.
		phone.app.SetForeground(true)
		awaitPassiveVaultWithinT3(t, ctx, 2*time.Minute, "Cleo's phone to let the replacement read", func(step context.Context) (bool, error) {
			return slices.Equal(phone.readers(cleosMail), []sidecar.Id{next.SidecarId}), step.Err()
		})
		if plan := phone.plan(t, true); plan.NeedsDisclosure || plan.SidecarId != next.SidecarId || plan.Consent.EnclaveId != next.EnclaveId {
			t.Errorf("Cleo's grant after the restart reads %+v", plan)
		}
		later := &userEnc4Letter{subject: "The second rehearsal", body: "The savory canary: bring the green folder."}
		studio.send(ctx, t, guest, cleo, later)
		cleoReads(later, "savory canary")
		awaitUserEnc4Index(ctx, t, guest, cleosMail)
		phone.finds(ctx, t, guest, cleosMail, "marjoram", archived)

		// At another provider her agreement no longer stands, and she is asked again after reading of that one.
		back := phone.moves(t, "reference")
		moved, err := phone.core.EnclaveIndexerGrant()
		if err != nil {
			t.Fatal(err)
		}
		if held, err := moved.Mailbox(ctx); err == nil {
			t.Errorf("Cleo's agreement went with the indexer to another provider: %+v", held)
		}
		if plan := phone.plan(t, true); !plan.NeedsDisclosure || plan.Consent.Provider != "reference" {
			t.Errorf("after the move Cleo is asked %+v", plan)
		}
		back()

		// Cleo withdraws. The indexer still receives, and reads none of what comes.
		before := userEncGeneration(phone.core, cleosMail)
		if plan := phone.plan(t, false); !plan.Revoke || plan.Consent.EnclaveId != next.EnclaveId {
			t.Fatalf("Cleo is asked to withdraw %+v", plan)
		}
		if err := phone.app.Enclaves().GrantMailbox(false); err != nil {
			t.Fatalf("Cleo withdraws her mailbox: %v", err)
		}
		if readers := phone.readers(cleosMail); len(readers) != 0 {
			t.Errorf("after her withdrawal Cleo's mailbox is shared with %v", readers)
		}
		if after := userEncGeneration(phone.core, cleosMail); after <= before {
			t.Errorf("Cleo's mailbox kept generation %d of its keys", after)
		}
		withdrawn := &userEnc4Letter{subject: "The last rehearsal", body: "The sorrel canary: nobody but Cleo reads this."}
		studio.send(ctx, t, guest, cleo, withdrawn)
		cleoReads(withdrawn, "sorrel canary")
		client, err := phone.core.Mail()
		if err != nil {
			t.Fatal(err)
		}
		found, err := world.AwaitMailMessage(ctx, cleo.laptop, client, withdrawn.subject, nil, studio.settings)
		if err != nil {
			t.Fatal(err)
		}
		withdrawn.stored = requireUserEnc4StoredMail(ctx, t, phone.core.EvsClient(), cleosMail, found, withdrawn.body)
		refuseUserEnc4Mail(ctx, t, guest.EvsClient(), cleosMail, withdrawn.stored, true)

		userEncShowed(closing, "Ana's laptop", "ur enclave ls", desk.mustRun(ctx, "enclave", "ls"), map[string]string{"indexer's name": name})
		// Ben's laptop, which read his letter as it came, is off
		closing.currentCapture().Forbid("Ben's letters", []byte("lovage canary"))
		world.finishClose(ctx, t, closing, made...)
		qualification.Complete()
	})
}
