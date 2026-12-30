//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// HOME-8, what our servers do with a network's files once its plan ended and nothing pays: how long each end of a plan
// leaves them, whom the notices reach and when, what each device shows of it, and that nothing goes before its last look.
// The world's clock runs the worker's passes and deletions over the 90 days. The devices and api stay on real time, since
// api judges a device's proofs by it, and the App Store has a clock of its own.

package sidecare2e

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/gkmservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/api/handlers"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecarrestore"
	"github.com/urnetwork/server/sidecart3"
)

const (
	userHome8HostedToStore = "hosted-to-store"
	// how long before each mail is due the worker looks and must send nothing, and how long after it has sent it. The
	// last one gives its whole day, so what it tells of goes at twice this past its day
	userHome8LookAround = 30 * time.Minute
	// how often a device asks api for its limits here, for the 15 minutes of a person's
	userHome8LimitsInterval = 2 * time.Second
	// how long a device may take to show what changed
	userHome8ShownLimit   = time.Minute
	userHome8FilePath     = "planner.txt"
	userHome8PlanDuration = 200 * 24 * time.Hour
)

// HOME-8: Sam cancels Pro, Dana's card fails, Acme's Pro ends for a reason no store gives, the end of Lee's is found late,
// and Ben and Kim keep Pro. Each has files with our servers, which stay readable and take nothing new once nothing pays.
// Sam's go after 30 days and Lee's after 90, both told on the way. Dana and Acme take a compute plan before theirs go,
// Ben's cancellation has 30 days of its own, and Kim, who pays throughout, is told nothing and writes on.
func TestE2eUserHome8(t *testing.T) {
	requireUserSdkFixture(t)
	binary := requireUserTierStorageCli(t)
	run := newUserVariantRun(t, "HOME-8", userHome8HostedToStore)
	closing := newCaseClose(t, "HOME-8", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		graces := model.DefaultNetworkDowngradeGraceSettings()
		graces.SnapshotTtl = 0
		defer model.Testing_SetNetworkDowngradeGraceSettings(graces)()
		world, space := newUserHome8World(t, closing.join)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		journey := newUserHome8Journey(ctx, t, world, closing)
		defer journey.jobs.close()

		note := privacy.Canary("hosted note")
		sam := journey.open(ctx, "sam", note)
		dana := journey.open(ctx, "dana", "Dana's planting plan, kept from before her plan ended.\n")
		acme := journey.open(ctx, "acme", "Acme's price list.\n")
		lee := journey.open(ctx, "lee", "Lee's recipes.\n")
		ben := journey.open(ctx, "ben", "Ben's race times.\n")
		kim := journey.open(ctx, "kim", "Kim's translations.\n")
		phone := journey.openPhone(ctx, space, sam)
		defer phone.close(t)
		cli := newUserPay2CliOf(t, ctx, binary, dana.Owner().Sidecar(), nil)
		for _, method := range sidecar.DaemonStorageMethods(cli.daemon) {
			if err := cli.daemon.RegisterMethod(method); err != nil {
				t.Fatal(err)
			}
		}

		// a person's own app can bring the storage home, as the mails offer it, and without that nobody is told a day
		defer model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{MoveHome: true})()

		// 1. How each plan ends. Sam cancels in the App Store, Dana's card fails and its billing grace runs out, and
		// nothing says why Acme's and Lee's ended. Ben and Kim go on paying.
		store := openUserHome8Store(t, world)
		for _, network := range []*userHome8Network{sam, dana, ben, kim} {
			store.subscribe(ctx, network)
		}
		store.cancel(ctx, sam, server.NowUtc().Add(-time.Hour))
		store.failCard(ctx, dana, server.NowUtc().Add(-time.Hour))
		journey.endUnexplained(ctx, acme, server.NowUtc().Add(-time.Hour))
		journey.endUnexplained(ctx, lee, server.NowUtc().AddDate(0, 0, -85))
		for _, network := range journey.networks {
			journey.count(ctx, network)
		}

		// 2. The worker's first look finds the four that nothing pays for. The days count from it, so Lee, whose plan ended
		// 85 days ago, has the whole 90 too. Of Acme's end the store may still say why, for a day.
		journey.pass(ctx)
		found := journey.looked
		journey.requirePlanEnd(ctx, sam, true, found)
		journey.requirePlanEnd(ctx, dana, false, found)
		journey.requirePlanEnd(ctx, lee, false, found)
		journey.requirePlanEndUnexplained(ctx, acme)
		journey.requireNoPlanEnd(ctx, ben, kim)
		journey.requireMails(ctx)

		// 3. Ben's Pro renews, and nothing is due. Then he cancels it, and his 30 days start with that end. Kim's renews for
		// every month that the case passes.
		store.renew(ctx, ben)
		journey.pass(ctx)
		journey.requireNoPlanEnd(ctx, ben)
		store.cancel(ctx, ben, server.NowUtc().Add(-time.Second))
		for range 3 {
			store.renew(ctx, kim)
		}
		journey.pass(ctx)
		journey.requirePlanEnd(ctx, ben, true, journey.looked)
		journey.requireMails(ctx)
		// none of it is the time that a network has whose storage went home
		journey.requireNoGrace(ctx, journey.networks...)

		// 4. Every device shows the day the worker goes by, and those that are paid for, or have no day yet, show none.
		for _, network := range journey.networks {
			journey.requireShown(ctx, network)
		}
		status := journey.awaitPhone(ctx, phone.app, sam)
		closing.Screens().Showed("phone", "storage", userHome8PlanEndWords(status))
		closing.Screens().Says("phone", "storage", "ended by the owner, kept until "+sam.planEnd.day.Format("January 2, 2006"))
		words, err := runUserCliWithoutTty(cli.command(ctx, cli.executable, "storage", "status"))
		if err != nil || !strings.Contains(string(words), "hosted") || strings.Contains(string(words), "grace:") {
			t.Fatalf("ur storage status tells Dana of the time after a move home, or not where her files are: %v\n%s", err, words)
		}
		closing.Screens().Showed("laptop", "storage status", string(words))
		closing.Screens().Says("laptop", "storage status", "hosted")

		// 5. Our servers take no new file of the five, however little they store, and still answer and tidy what is there. Kim
		// writes.
		if err := world.Restart(WorldBlockEvs); err != nil {
			t.Fatal(err)
		}
		for _, network := range []*userHome8Network{sam, dana, acme, lee, ben} {
			journey.requireReadOnly(ctx, network)
		}
		const meanwhile = "Kim's plan pays."
		requireUserHomeDowngradeWrite(ctx, t, kim.repo, "meanwhile.txt", meanwhile)
		shown := string(userFindRead(ctx, t, phone.app.GetEvs(), userHome8SdkId(t, sam.repo.RepoId()), userHome8FilePath, 0).Data)
		if shown != note {
			t.Fatalf("Sam's phone reads %q from the hosted copy", shown)
		}
		closing.Screens().Showed("phone", userHome8FilePath, shown)

		// 6. A day after Acme's plan ended nobody can say why any more, so it ran out: 90 days, from the worker's first look.
		journey.walk(ctx, acme.fell.Add(24*time.Hour-userHome8LookAround))
		journey.requirePlanEndUnexplained(ctx, acme)
		journey.clock.advanceTo(acme.fell.Add(24*time.Hour + userHome8LookAround))
		journey.pass(ctx)
		journey.requirePlanEnd(ctx, acme, false, found)
		journey.requireMails(ctx)
		journey.requireShown(ctx, acme)

		// 7. Each notice goes out on its day and once, until Sam's and Ben's 30 days end.
		journey.walk(ctx, sam.planEnd.day.Add(-userHome8LookAround))
		journey.requireKept(ctx, journey.networks...)
		if run.Chaos {
			// the shred of what goes next runs on a block that just came back
			if err := world.Restart(WorldBlockGkm); err != nil {
				t.Fatal(err)
			}
			run.AddFaults(1)
		}
		// the site is lost as they end: the days ran on, and nothing goes while the devices restore it
		journey.jobs.siteLost.Store(true)
		journey.clock.advanceTo(slices.MaxFunc([]time.Time{sam.planEnd.day, ben.planEnd.day}, time.Time.Compare).Add(2 * userHome8LookAround))
		journey.pass(ctx)
		journey.requirePlanEndDue(ctx, sam, ben)
		journey.jobs.run(ctx)
		journey.requireKept(ctx, journey.networks...)
		journey.jobs.siteLost.Store(false)
		journey.requireDeleted(ctx, sam, ben)
		journey.requireKept(ctx, dana, acme, lee, kim)
		journey.requireNoPlanEnd(ctx, kim)

		// 8. Acme takes a compute plan before its last notice, which ends its days and that notice with them.
		journey.walk(ctx, acme.planEnd.day.AddDate(0, 0, -2).Add(-2*userHome8LookAround))
		journey.buyHosting(ctx, acme)
		journey.pass(ctx)
		journey.requireNoPlanEnd(ctx, acme)

		// 9. Dana's and Lee's day comes. Both are due when Dana pays again, and the worker looks once more before it deletes.
		journey.walk(ctx, dana.planEnd.day.Add(-userHome8LookAround))
		journey.clock.advanceTo(slices.MaxFunc([]time.Time{dana.planEnd.day, lee.planEnd.day}, time.Time.Compare).Add(2 * userHome8LookAround))
		journey.pass(ctx)
		journey.requirePlanEndDue(ctx, dana, lee)
		journey.requireKept(ctx, dana, acme, lee, kim)
		journey.buyHosting(ctx, dana)
		journey.requireDeleted(ctx, lee)
		journey.pass(ctx)
		journey.requireNoPlanEnd(ctx, dana, acme, kim)
		journey.requireKept(ctx, dana, acme, kim)
		journey.requireStaysDeleted(ctx, sam, ben, lee)
		journey.requireMails(ctx)
		journey.requireNoGrace(ctx, journey.networks...)

		// 10. The three that are paid for write again. What the others have left is the log of what they did, their settings
		// and their devices.
		if err := world.Restart(WorldBlockEvs); err != nil {
			t.Fatal(err)
		}
		statements := []string{"repo_create by laptop", "repo_grant by laptop"}
		expected := []*caseNetwork{}
		for _, network := range []*userHome8Network{dana, acme, kim} {
			const again = "Hosted again."
			requireUserHomeDowngradeWrite(ctx, t, network.repo, "again.txt", again)
			files := []*caseRepoFile{
				{repo: network.repo, path: userHome8FilePath, versions: []*caseFileWrite{{deviceName: "laptop", byteCount: len(network.text)}}},
				{repo: network.repo, path: "again.txt", versions: []*caseFileWrite{{deviceName: "laptop", byteCount: len(again)}}},
			}
			if network == kim {
				files = append(files, &caseRepoFile{repo: network.repo, path: "meanwhile.txt", versions: []*caseFileWrite{{deviceName: "laptop", byteCount: len(meanwhile)}}})
			}
			expected = append(expected, &caseNetwork{
				network: network.T3Network, client: network.Owner().Follower().Client(),
				deviceNames: map[sidecar.Id]string{network.Owner().Sidecar().Identity().SidecarId: "laptop"},
				files:       files, statements: statements,
			})
		}
		for _, network := range journey.networks {
			journey.requireShown(ctx, network)
		}
		for _, network := range []*userHome8Network{sam, lee, ben} {
			deleted := &caseNetwork{
				network: network.T3Network, client: network.Owner().Follower().Client(),
				deviceNames: map[sidecar.Id]string{network.Owner().Sidecar().Identity().SidecarId: "laptop"},
				draws:       map[string]int64{sidecar.QuotaMeterEvs: int64(len(network.text))}, statements: statements,
			}
			if network == sam {
				deleted.deviceNames[phone.app.Core().Identity().SidecarId] = "phone"
				deleted.statements = append(slices.Clone(statements), "sidecar_admit by laptop")
			}
			expected = append(expected, deleted)
		}
		privacy.Check(ctx, t)
		closing.expect(expected...)
		closing.finish(ctx, t)
		run.Complete()
	})
}

// A world whose networks keep their store on their devices, with the notices and deletions after a plan on.
func newUserHome8World(t testing.TB, configure ...func(*WorldSettings)) (*World, *sdk.NetworkSpace) {
	t.Helper()
	return newUserSdkWorld(t, append(configure, func(settings *WorldSettings) {
		settings.NetworkCount = 0
		settings.T3.NetworkStore = sidecart3.T3WorldStoreLocal
		settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  downgrade_grace: {mode: on}")
		// evs restarts before a network's files are deleted, and the stores are then held to what is left of them
		settings.EvsPurgeDrainTimeout = 0
	})...)
}

// One network of the case and its owner's laptop, with one file in the hosted store.
type userHome8Network struct {
	*WorldNetwork
	repo *sidecar.EvsRepo
	text string
	ack  *sidecar.EvsWriteResult
	// where its owner reads his account's mail
	address  string
	purchase *computetest.FakeAppleTransaction
	// when its Pro ended, zero while it has it
	fell time.Time

	// its files with our servers after its plan, nil while something pays for them
	planEnd *userPlanEnd
	// since its storage went home, the window until what is left of the old one goes, "" for none, and when that is
	kind string
	end  time.Time
	// where its store said that a payment failed
	reason string
	// every mail its owner must have been sent by now, oldest first
	told []*userHome8Told
	// it moved home, and evs freed what it had in the hosted store
	freed bool
}

// One mail its owner must have been sent: a notice of the day after a plan's end, or once the storage is home a warning
// about what is left of the old one.
type userHome8Told struct {
	notice  *userPlanEndNotice
	warning *userHome8Warning
}

// One warning before the rest of an old store goes, as the mail states it.
type userHome8Warning struct {
	kind     string
	reason   string
	leadDays int
	end      time.Time
	// nothing was left to delete when it went out
	freed bool
}

// The world with its clock, its worker and its mail.
type userHome8Journey struct {
	t        testing.TB
	world    *World
	clock    *caseWorldClock
	jobs     *userHome8Jobs
	mailbox  *userHome8Mailbox
	networks []*userHome8Network
	// when the worker last looked
	looked time.Time
}

// A journey on the case's clock, with the mails that api would send kept in place of going out.
func newUserHome8Journey(ctx context.Context, t testing.TB, world *World, closing *caseClose) *userHome8Journey {
	t.Helper()
	clock := newCaseWorldClock(t, closing)
	self := &userHome8Journey{t: t, world: world, clock: clock, jobs: newUserHome8Jobs(ctx, t, world, clock), mailbox: &userHome8Mailbox{mails: map[string][]*userHome8Mail{}}}
	previous := controller.GetAWSMessageSender()
	controller.SetMessageSender(self.mailbox)
	t.Cleanup(func() { controller.SetMessageSender(previous) })
	return self
}

// A network whose laptop wrote text to the hosted store while a plan kept it there.
func (self *userHome8Journey) open(ctx context.Context, name string, text string) *userHome8Network {
	t := self.t
	t.Helper()
	network, err := self.world.AddNetworkBeforeMove(ctx, name, 1, func(_ string, settings *sidecar.SidecarSettings) {
		settings.Storage.Device.LimitsRefreshInterval = userHome8LimitsInterval
	})
	if err != nil {
		self.world.FailProgress(t, "open "+name+"'s network", err, nil)
	}
	opened := &userHome8Network{WorldNetwork: network, text: text}
	self.hosted(ctx, network, func() {
		self.awaitHostedInUse(ctx, name+"'s laptop", network.Owner().Sidecar())
		repoId, err := network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		if err != nil {
			t.Fatalf("%s's repo: %v", name, err)
		}
		opened.repo = userHomeDowngradeRepo(t, network.Owner(), repoId)
		opened.ack = requireUserHomeDowngradeWrite(ctx, t, opened.repo, userHome8FilePath, text)
	})
	self.follow(ctx, opened)
	return opened
}

// Has the journey hold the network, its owner's mail among it.
func (self *userHome8Journey) follow(ctx context.Context, network *userHome8Network) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT user_auth FROM network_user_auth_password WHERE user_id = $1`, network.OwnerUserId).Scan(&network.address))
	})
	self.networks = append(self.networks, network)
}

// Runs act while the network's store is still the hosted one.
func (self *userHome8Journey) hosted(ctx context.Context, network *WorldNetwork, act func()) {
	self.t.Helper()
	if err := worldNameHostedStore(ctx, network.NetworkId, true); err != nil {
		self.t.Fatal(err)
	}
	act()
	if err := worldNameHostedStore(ctx, network.NetworkId, false); err != nil {
		self.t.Fatal(err)
	}
}

// Waits until a device uses the hosted store by api's own answer: one that has not asked yet would take the plan's next
// store for the one its content is in.
func (self *userHome8Journey) awaitHostedInUse(ctx context.Context, device string, core *sidecar.Sidecar) {
	self.t.Helper()
	if err := controlPlaneAwait(ctx, userHome8ShownLimit, 100*time.Millisecond, func() (bool, error) {
		_, known := core.StorageLimits()
		current, inUse := core.StorageStoreRefs()
		return known && current.Mode == sidecar.StorageModeHosted && inUse.Mode == sidecar.StorageModeHosted, nil
	}); err != nil {
		self.t.Fatalf("%s did not take the hosted store: %v", device, err)
	}
}

// The owner's phone, admitted while the store was hosted.
func (self *userHome8Journey) openPhone(ctx context.Context, space *sdk.NetworkSpace, network *userHome8Network) (phone *userSdkPhone) {
	self.t.Helper()
	root := session.NewByJwt(network.NetworkId, network.OwnerUserId, network.Name, false, false).Testing_Sign()
	self.hosted(ctx, network.WorldNetwork, func() {
		phone = openUserSdkPhoneWithApp(ctx, self.t, space, root, func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
			t.Helper()
			app, err := sdk.NewSidecarLocalWithCoreSettingsForTest(t, phone.space, phone.keyStore, phone.presence, phone.settings, func(settings *sidecar.SidecarSettings) {
				settings.Storage.Device.LimitsRefreshInterval = userHome8LimitsInterval
			})
			if err != nil {
				t.Fatalf("open the SDK app: %v", err)
			}
			hearCaseApp(t, app)
			return app
		}, sdk.SidecarComponentEvs)
		userFindAdmitPhone(ctx, self.t, network.Owner(), phone.app)
		self.awaitHostedInUse(ctx, network.Name+"'s phone", phone.app.Core())
		awaitWorldRepoKeys(self.t, ctx, self.world, network.WorldNetwork, network.repo.RepoId())
	})
	return phone
}

// The network's Pro, which no store sold, ends at fell.
func (self *userHome8Journey) endUnexplained(ctx context.Context, network *userHome8Network, fell time.Time) {
	self.t.Helper()
	if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, 30*24*time.Hour); err != nil {
		self.t.Fatal(err)
	}
	network.fell = fell.Truncate(time.Millisecond)
	if err := worldEndQuotaProBalance(ctx, network.NetworkId, network.fell); err != nil {
		self.t.Fatal(err)
	}
	model.Testing_ExpireNetworkTierCache(ctx, network.NetworkId)
	model.UpdateProNetwork(ctx, network.NetworkId)
	requireUserHomeDowngradeTier(ctx, self.t, network.NetworkId, model.NetworkTierFree)
}

// The night's count of the network's hosted bytes.
func (self *userHome8Journey) count(ctx context.Context, network *userHome8Network) {
	self.t.Helper()
	nightly, err := newWorldNightlyCount(self.world)
	if err != nil {
		self.t.Fatal(err)
	}
	defer nightly.close()
	stored, err := nightly.storedByteCount(ctx, network.NetworkId)
	if err != nil || stored < int64(len(network.text)) {
		self.t.Fatalf("%s's hosted copy counts %d bytes: %v", network.Name, stored, err)
	}
	if err := model.SetNetworkStoredByteCount(ctx, network.NetworkId, stored); err != nil {
		self.t.Fatal(err)
	}
}

// One look of the worker's hourly pass now, to the millisecond, which the rows keep exactly.
func (self *userHome8Journey) pass(ctx context.Context) {
	self.t.Helper()
	self.looked = self.clock.Now().UTC().Truncate(time.Millisecond)
	if err := self.clock.passGrace(ctx, self.looked); err != nil {
		self.t.Fatal(err)
	}
}

// The network, whose storage went home, is in the window the case says, which its warnings then follow.
func (self *userHome8Journey) requireGrace(ctx context.Context, network *userHome8Network, kind string, end time.Time) {
	self.t.Helper()
	grace, err := model.GetNetworkDowngradeGrace(ctx, network.NetworkId)
	if err != nil || grace == nil || grace.EffectiveKind() != kind || time.Minute < grace.EndTime.Sub(end).Abs() {
		self.t.Fatalf("%s's grace is %+v (%v), want a %s to %s", network.Name, grace, err, kind, end)
	}
	if network.kind == kind && !grace.EndTime.Equal(network.end) {
		self.t.Fatalf("%s's %s moved its end from %s to %s", network.Name, kind, network.end, grace.EndTime)
	}
	network.kind, network.end = kind, grace.EndTime
}

// No network is in a window since a move home.
func (self *userHome8Journey) requireNoGrace(ctx context.Context, networks ...*userHome8Network) {
	self.t.Helper()
	for _, network := range networks {
		if grace, err := model.GetNetworkDowngradeGrace(ctx, network.NetworkId); err != nil || grace != nil {
			self.t.Fatalf("%s's grace goes on as %+v, %v", network.Name, grace, err)
		}
		network.kind, network.end = "", time.Time{}
	}
}

// When the device's own rule warns of the network's end after at, with the days each gives.
func (self *userHome8Network) nextWarning(at time.Time) (due time.Time, leadDays int) {
	if self.kind == "" {
		return time.Time{}, 0
	}
	for _, lead := range sidecar.StorageGraceWarningLeads(self.kind) {
		if due := self.end.Add(-lead); at.Before(due) {
			return due, int(lead / (24 * time.Hour))
		}
	}
	return time.Time{}, 0
}

// When the owner's next mail after at is due, zero for none.
func (self *userHome8Network) nextMail(at time.Time) time.Time {
	due, _ := self.nextWarning(at)
	if notice := self.planEnd.nextNotice(at); due.IsZero() || !notice.IsZero() && notice.Before(due) {
		return notice
	}
	return due
}

// Adds what the owner is told by now.
func (self *userHome8Network) tell(now time.Time) {
	if self.kind != "" {
		for _, lead := range sidecar.StorageGraceWarningLeads(self.kind) {
			days := int(lead / (24 * time.Hour))
			sent := slices.ContainsFunc(self.told, func(told *userHome8Told) bool {
				return told.warning != nil && told.warning.kind == self.kind && told.warning.leadDays == days
			})
			if !sent && !now.Before(self.end.Add(-lead)) {
				self.told = append(self.told, &userHome8Told{warning: &userHome8Warning{kind: self.kind, reason: self.reason, leadDays: days, end: self.end, freed: self.freed}})
			}
		}
	}
	if self.planEnd == nil || self.planEnd.deleted {
		return
	}
	for index, lead := range self.planEnd.leads() {
		sent := slices.ContainsFunc(self.told, func(told *userHome8Told) bool {
			return told.notice != nil && told.notice.unpaid.Equal(self.planEnd.unpaid) && told.notice.leadDays == lead
		})
		if !sent && !now.Before(self.planEnd.due(index)) {
			self.told = append(self.told, &userHome8Told{notice: self.planEnd.notice(self.NetworkId, "", self.fell, index)})
		}
	}
}

// Delivers the account's mail and holds every owner's to what was due by the worker's last look: each mail once, in order,
// naming the days left and the day.
func (self *userHome8Journey) requireMails(ctx context.Context) {
	t := self.t
	t.Helper()
	deliverUserAccountMail(ctx, t)
	for _, network := range self.networks {
		network.tell(self.looked)
		mails := self.mailbox.mails[network.address]
		if len(mails) != len(network.told) {
			t.Fatalf("at %s %s has %d mails, want %d: %+v", self.looked, network.Name, len(mails), len(network.told), mails)
		}
		for index, want := range network.told {
			if want.notice != nil {
				// what these networks have is far less than 1 MiB
				want.notice.check(t, mails[index].notice, int64(len(network.text)))
				continue
			}
			self.requireWarning(network, index, mails[index], want.warning)
		}
	}
}

// Holds one mail to the warning its owner was due: the days left, the day, that the files are at home already, and what
// ended the plan only where a store said that a payment failed.
func (self *userHome8Journey) requireWarning(network *userHome8Network, index int, mail *userHome8Mail, want *userHome8Warning) {
	t := self.t
	t.Helper()
	sent := mail.warning
	if sent == nil || sent.Kind != want.kind || sent.LeadDays != want.leadDays || !sent.DeletionTime.Equal(want.end) || want.freed != (sent.HostedByteCount == 0) {
		t.Fatalf("%s's mail %d is %+v, want the warning %+v", network.Name, index+1, sent, want)
	}
	left := fmt.Sprintf("in %d days", want.leadDays)
	if want.leadDays == 1 {
		left = "tomorrow"
	}
	for _, part := range []string{
		"You brought your storage home. Your files are on your own device, and nothing changes there.",
		"Our servers still have what is left of your old storage with us", "We delete it on " + want.end.UTC().Format("January 2, 2006") + ".",
	} {
		if !strings.Contains(mail.body, part) {
			t.Fatalf("%s's warning does not say %q:\n%s", network.Name, part, mail.body)
		}
	}
	if mail.subject != "The rest of your old storage is deleted "+left {
		t.Fatalf("%s's warning is headed %q", network.Name, mail.subject)
	}
	// only where the store told the server that a payment failed
	blames := strings.Contains(mail.body, "Your Pro plan ended because the payment didn't go through.")
	if text := strings.ToLower(mail.body); blames != (want.reason != "") || !blames && (strings.Contains(text, "payment") || strings.Contains(text, "card")) {
		t.Fatalf("%s's warning, whose reason is %q, says:\n%s", network.Name, want.reason, mail.body)
	}
}

// Steps from mail to mail until until, the worker's pass and its jobs just before each and just after it.
func (self *userHome8Journey) walk(ctx context.Context, until time.Time) {
	self.t.Helper()
	for {
		now := self.clock.Now()
		next := until
		for _, network := range self.networks {
			if due := network.nextMail(now); !due.IsZero() && due.Before(next) {
				next = due
			}
		}
		looks := []time.Time{next.Add(-userHome8LookAround), next.Add(userHome8LookAround)}
		if next.Equal(until) {
			looks = []time.Time{until}
		}
		for _, at := range looks {
			self.clock.advanceTo(at)
			self.pass(ctx)
			self.jobs.run(ctx)
			self.requireMails(ctx)
		}
		if next.Equal(until) {
			return
		}
	}
}

// The reason its devices show beside its window since a move home.
func (self *userHome8Network) shownReason() string {
	if self.kind == "" {
		return ""
	}
	return self.reason
}

// The network's laptop shows what the worker goes by: the day after a plan's end, or since a move home the window with its
// kind, its end and the next warning.
func (self *userHome8Journey) requireShown(ctx context.Context, network *userHome8Network) {
	self.t.Helper()
	var state *sidecar.SidecarStorageState
	shows := func() bool {
		state = network.Owner().Sidecar().StorageStatus()
		due, _ := network.nextWarning(time.Now())
		return state.GraceKind == network.kind && state.GraceReason == network.shownReason() && userHome8Millis(state.GraceEnd) == userHome8Millis(network.end) &&
			userHome8Millis(state.GraceWarning) == userHome8Millis(due) && network.planEnd.shows(state.PlanEnd, network.fell)
	}
	if err := controlPlaneAwait(ctx, userHome8ShownLimit, time.Second, func() (bool, error) { return shows(), nil }); err != nil {
		self.t.Fatalf("%s's laptop shows a grace of %q (%q) to %s, the next warning at %s, and after the plan %+v; want %q (%q) to %s, and %+v: %v",
			network.Name, state.GraceKind, state.GraceReason, state.GraceEnd, state.GraceWarning, state.PlanEnd, network.kind, network.shownReason(), network.end, network.planEnd, err)
	}
}

// The same on the owner's phone.
func (self *userHome8Journey) awaitPhone(ctx context.Context, app *sdk.Sidecar, network *userHome8Network) *sdk.SidecarStorageStatus {
	self.t.Helper()
	var status *sdk.SidecarStorageStatus
	due, _ := network.nextWarning(time.Now())
	if err := controlPlaneAwait(ctx, userHome8ShownLimit, time.Second, func() (bool, error) {
		answer := make(chan error, 1)
		app.Storage().Status(userHome5StatusCallback(func(answered *sdk.SidecarStorageStatus, err error) {
			status = answered
			answer <- err
		}))
		select {
		case err := <-answer:
			return err == nil && status.GraceKind == network.kind && status.GraceReason == network.shownReason() && status.GraceEndMillis == userHome8Millis(network.end) &&
				status.GraceWarningMillis == userHome8Millis(due) && network.appShowsPlanEnd(status), err
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}); err != nil {
		self.t.Fatalf("%s's phone shows %+v, want %q to %s, the next warning at %s, and after the plan %+v: %v", network.Name, status, network.kind, network.end, due, network.planEnd, err)
	}
	return status
}

// A time as the wire has it, zero for none.
func userHome8Millis(at time.Time) int64 {
	if at.IsZero() {
		return 0
	}
	return at.UnixMilli()
}

// The hosted store refuses the network a new file and says that a plan would take it, since what it stores is already all
// it may, leaves nothing of the file, and still answers the one it holds.
func (self *userHome8Journey) requireReadOnly(ctx context.Context, network *userHome8Network) {
	t := self.t
	t.Helper()
	const path, text = "new.txt", "A file the hosted copy takes no more."
	ack, err := network.repo.Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: strings.NewReader(text), Size: int64(len(text))})
	refused, ok := sidecar.EvsErrorOf(err)
	if ack != nil || !ok || refused.Status != http.StatusPaymentRequired || refused.Code != protocol.EvsRefusalCode_EVS_REFUSAL_QUOTA_PAYMENT ||
		refused.Quota == nil || refused.Quota.GetLimitKey() != "storage" || refused.Quota.GetLimit() < int64(len(network.text)) ||
		refused.Quota.GetUsed() != refused.Quota.GetLimit() || !refused.Quota.GetUpgrade() || refused.Quota.GetRetryAfterMs() != 0 {
		t.Fatalf("the hosted store did not refuse %s a new file: %+v, %v", network.Name, ack, err)
	}
	assertUserHomeUpgradeAbsent(ctx, t, network.repo, path)
	self.requireRead(ctx, network)
}

// Holds that the network still reads its file, which nothing touches before its day, and returns what its laptop read.
func (self *userHome8Journey) requireRead(ctx context.Context, network *userHome8Network) string {
	self.t.Helper()
	return requireUserHomeDowngradeRead(ctx, self.t, network.repo, userHome8FilePath, network.text, network.ack, network.Owner().Sidecar().Identity().SidecarId)
}

// The networks' hosted logs and repos stand, and the laptops read them.
func (self *userHome8Journey) requireKept(ctx context.Context, networks ...*userHome8Network) {
	self.t.Helper()
	for _, network := range networks {
		head, err := model.GetNetworkAclHead(ctx, network.NetworkId)
		if state := self.jobs.repo(ctx, network).GetState(); err != nil || head == nil || state != protocol.EvsRepoState_EVS_REPO_ACTIVE {
			self.t.Fatalf("%s's hosted copy is gone early: its repo is %s and its log's head %+v, %v", network.Name, state, head, err)
		}
		self.requireRead(ctx, network)
	}
}

// The network takes a compute plan, which keeps its hosted store. The plan starts on real time, and runs long enough to
// be in force on the world's day too.
func (self *userHome8Journey) buyHosting(ctx context.Context, network *userHome8Network) {
	self.t.Helper()
	if err := sidecart3.GrantComputePlan(ctx, network.NetworkId, userHome8PlanDuration); err != nil {
		self.t.Fatal(err)
	}
}

// The App Store that sells the case's Pro, on a clock its months pass on, and api's verifier and Server API client for it.
type userHome8Store struct {
	t        testing.TB
	world    *World
	clock    *sidecartest.FakeClock
	apple    *computetest.FakeAppStore
	settings *computetest.FakeAppStoreSettings
}

// The App Store and its notices, on a clock that the case moves.
func openUserHome8Store(t testing.TB, world *World) *userHome8Store {
	t.Helper()
	settings := computetest.DefaultFakeStoresSettings()
	app := settings.AppStore
	app.NamesExpirationIntent = true
	clock := sidecartest.NewFakeClock(server.NowUtc())
	stores, err := computetest.NewFakeStores(&computetest.FakeStoresArgs{Settings: settings, Seed: t.Name(), Clock: clock, BearerClock: sidecar.RealClock{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stores.Close)
	key, err := stores.AppStore.ApiKeyPem()
	if err != nil {
		t.Fatal(err)
	}
	config, err := yaml.Marshal(map[string]any{
		"app_store_server_api_key_id": stores.AppStore.ApiKeyId(), "issuer_id": stores.AppStore.IssuerId(), "private_key": string(key),
		"app_store_notifications": map[string]any{
			"bundle_id": app.BundleId, "app_apple_id": app.AppAppleId, "product_ids": []string{userPay6ProductId}, "environments": []string{app.Environment},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, restore := range []func(){
		server.Vault.PushSimpleResource("apple.yml", config),
		handlers.Testing_InstallAppleComputeVerifierAt(clock.Now, stores.AppStore.RootCertificate(), app.BundleId, app.AppAppleId, app.Environment, userPay6ProductId),
		controller.Testing_UseAppleServerApi(t, stores.AppStore.Url()),
	} {
		t.Cleanup(restore)
	}
	return &userHome8Store{t: t, world: world, clock: clock, apple: stores.AppStore, settings: app}
}

// The owner subscribes to Pro and his app reports it. What our servers have of his storage stays with them, and where his
// devices keep it themselves it stays there.
func (self *userHome8Store) subscribe(ctx context.Context, network *userHome8Network) {
	t := self.t
	t.Helper()
	purchase, err := self.apple.Subscribe(&computetest.FakeApplePurchase{
		ProductId: userPay6ProductId, SubscriptionGroupId: self.settings.ProGroupId, AppAccountToken: network.NetworkId.String(), Payer: network.Name + " fixture buyer", Price: 9990,
	})
	if err != nil {
		t.Fatal(err)
	}
	signed, err := self.apple.SignedTransaction(purchase.TransactionId)
	if err != nil {
		t.Fatal(err)
	}
	root := "Bearer " + session.NewByJwt(network.NetworkId, network.OwnerUserId, network.Name, false, false).Testing_Sign()
	status, body, err := self.world.T3().Api().Call(ctx, http.MethodPost, "/subscription/verify-apple-transaction", root, &controller.VerifyAppleTransactionArgs{SignedTransaction: signed})
	report := &controller.VerifyStorePurchaseResult{}
	if err != nil || status != http.StatusOK || json.Unmarshal(body, report) != nil || report.Status != controller.VerifyPurchaseStatusCredited {
		t.Fatalf("report %s's App Store purchase: HTTP %d, %q, %v", network.Name, status, report.Status, err)
	}
	local, _, err := model.NetworkLogLocal(ctx, network.NetworkId)
	if err != nil {
		t.Fatal(err)
	}
	if plan := model.GetNetworkStoragePlan(ctx, network.NetworkId); plan.Tier != model.NetworkTierPro || plan.Hosted || plan.OnCredits == local {
		t.Fatalf("after the purchase %s's storage plan is %+v, with its log on its own devices %t", network.Name, plan, local)
	}
	network.purchase = purchase
}

// Sends the store's last notice of kind to api.
func (self *userHome8Store) notify(ctx context.Context, kind string) {
	self.t.Helper()
	notice := self.apple.Notifications().Last(kind)
	if notice == nil {
		self.t.Fatalf("the App Store sent no %s", kind)
	}
	postUserHomeDowngradeAppleEvent(ctx, self.t, self.world, notice)
}

// The owner turns renewal off, his last month runs out on the store's clock, and Pro ends at fell.
func (self *userHome8Store) cancel(ctx context.Context, network *userHome8Network, fell time.Time) {
	t := self.t
	t.Helper()
	original := network.purchase.OriginalTransactionId
	if err := self.apple.TurnOffRenewal(original); err != nil {
		t.Fatal(err)
	}
	self.notify(ctx, "DID_CHANGE_RENEWAL_STATUS/AUTO_RENEW_DISABLED")
	requireUserHomeDowngradeTier(ctx, t, network.NetworkId, model.NetworkTierPro)
	self.reach(network.purchase.ExpiresDate)
	if err := self.apple.Expire(original); err != nil {
		t.Fatal(err)
	}
	self.notify(ctx, "EXPIRED/VOLUNTARY")
	self.endPro(ctx, network, fell)
}

// The owner's card fails at the renewal and until the store's billing grace is over, which ends Pro at fell.
func (self *userHome8Store) failCard(ctx context.Context, network *userHome8Network, fell time.Time) {
	t := self.t
	t.Helper()
	self.reach(network.purchase.ExpiresDate)
	if err := self.apple.FailRenewal(network.purchase.OriginalTransactionId); err != nil {
		t.Fatal(err)
	}
	self.notify(ctx, "DID_FAIL_TO_RENEW/GRACE_PERIOD")
	requireUserHomeDowngradeTier(ctx, t, network.NetworkId, model.NetworkTierPro)
	self.reach(network.purchase.ExpiresDate.Add(self.settings.BillingGrace))
	self.endPro(ctx, network, fell)
	network.reason = sidecar.StorageGraceReasonPaymentFailed
}

// The owner's Pro renews for its next month.
func (self *userHome8Store) renew(ctx context.Context, network *userHome8Network) {
	self.t.Helper()
	self.reach(network.purchase.ExpiresDate)
	renewed, err := self.apple.Renew(network.purchase.OriginalTransactionId)
	if err != nil {
		self.t.Fatal(err)
	}
	before := userProEnd(ctx, network.NetworkId)
	self.notify(ctx, "DID_RENEW")
	if after := userProEnd(ctx, network.NetworkId); !before.Before(after) {
		self.t.Fatalf("%s's renewal left Pro's end at %s", network.Name, after)
	}
	network.purchase = renewed
}

// The store's clock reaches at, or stays where another subscription already took it past.
func (self *userHome8Store) reach(at time.Time) {
	if self.clock.Now().Before(at) {
		self.clock.AdvanceTo(at)
	}
}

// api reads a plan's end on real time, so what paid for Pro moves back by as much as the store's clock ran ahead.
func (self *userHome8Store) endPro(ctx context.Context, network *userHome8Network, fell time.Time) {
	t := self.t
	t.Helper()
	if err := worldAgeProRows(ctx, network.NetworkId, userProEnd(ctx, network.NetworkId).Sub(fell)); err != nil {
		t.Fatal(err)
	}
	requireUserHomeDowngradeTier(ctx, t, network.NetworkId, model.NetworkTierFree)
	network.fell = requireUserHomeDowngradeExit(ctx, t, network.NetworkId, model.NetworkTierPro)
}

// The owners' account mail, as the mail provider was given it.
type userHome8Mailbox struct {
	mails map[string][]*userHome8Mail
}

// One mail as it was sent: a notice of the day after a plan's end, or a warning about the rest of an old store.
type userHome8Mail struct {
	notice  *userPlanEndMail
	warning *model.StorageGraceWarning
	subject string
	body    string
}

// See controller.MessageSender. The notices and warnings are kept, and other account mail goes nowhere.
func (self *userHome8Mailbox) SendAccountMessageTemplate(recipient string, template controller.Template, _ ...any) error {
	notice, err := readUserPlanEndMail(recipient, template)
	if err != nil {
		return err
	}
	if notice != nil {
		self.mails[recipient] = append(self.mails[recipient], &userHome8Mail{notice: notice, subject: notice.subject, body: notice.body})
		return nil
	}
	warning, ok := template.(*controller.StorageGraceWarningTemplate)
	if !ok {
		return nil
	}
	subject, _, body, err := controller.RenderEmailTemplate(warning)
	if err != nil {
		return err
	}
	self.mails[recipient] = append(self.mails[recipient], &userHome8Mail{
		warning: &warning.StorageGraceWarning, subject: strings.TrimSpace(subject), body: strings.Join(strings.Fields(body), " "),
	})
	return nil
}

// The worker's queue with the deletion after a plan's end and after a move home, evs's shred, its daily reconciler and its
// hourly evacuation of the shared batches in it, on the world's clock.
type userHome8Jobs struct {
	t      testing.TB
	clock  *caseWorldClock
	worker *evsConcurrencyWorker
	host   sidecar.ServiceHost
	tasks  *sidecartest.FakeTasks
	// what ends the queue's gate, its quota and its write budget
	closes []func()
	// the stores were restored and the devices are putting their logs back, which holds every deletion
	siteLost atomic.Bool
	// the jobs' own errors, which the queue would only retry
	runErrors []error
}

// Starts the queue with the deletion's chain in it, as a taskworker's start does, and lets the grace pass queue it again.
func newUserHome8Jobs(ctx context.Context, t testing.TB, world *World, clock *caseWorldClock) *userHome8Jobs {
	t.Helper()
	worker, err := newEvsConcurrencyWorker(world)
	if err != nil {
		t.Fatal(err)
	}
	gate, closeGate, err := world.T3().AddGate("home8-jobs")
	if err != nil {
		t.Fatal(err)
	}
	quota, endQuota, err := world.blockQuota(server.InternalGateCallerEvs)
	if err != nil {
		t.Fatal(err)
	}
	budget, stopBudget := userStoreRetentionBudget(ctx, t, worker)
	self := &userHome8Jobs{t: t, clock: clock, worker: worker, host: *worker.host, closes: []func(){stopBudget, endQuota, closeGate},
		tasks: sidecartest.NewFakeTasks(clock, sidecartest.NewFaultQueue(), nil)}
	self.host.Clock, self.host.Tasks, self.host.Budget, self.host.Quota = clock, self.tasks, budget, quota
	// the evacuation runs weeks ahead of evs, which would hold every later push for one from before a fence
	self.host.Blobs = newWorldFenceBlobs(self.host.Blobs)
	first, err := self.host.Blobs.FirstCluster()
	if err != nil {
		t.Fatal(err)
	}
	shred := &evsservice.EvsShredDeps{
		Deletions: evsservice.NewAclEvsAuthState(gate, nil),
		ShredGroup: func(ctx context.Context, cluster sidecar.BlobCluster, repoId sidecar.Id, final bool) error {
			return gkmservice.ShredGroup(ctx, &self.host, cluster, repoId, final, nil)
		},
	}
	self.register(evsservice.EvsShredTaskName, func(ctx context.Context, args []byte) error {
		_, err := evsservice.RunShred(ctx, &self.host, shred, args)
		return err
	})
	reconcile := &sidecar.TaskRequest{Name: evsservice.EvsReconcileTaskName, OnceKey: evsservice.EvsReconcileTaskName, RunAt: clock.Now()}
	self.register(reconcile.Name, func(ctx context.Context, args []byte) error {
		next := *reconcile
		next.RunAt = clock.Now().Add(24 * time.Hour)
		if err := self.tasks.Schedule(ctx, &next); err != nil {
			return err
		}
		_, err := evsservice.RunReconcile(ctx, &self.host, &evsservice.EvsReconcileDeps{Deletions: shred.Deletions})
		return err
	})
	self.register(evsservice.EvsEvacuateTaskName, self.evacuate)
	sequencer := model.NewConfigLogSequencer(first, nil, nil)
	serveUserStorageReads(t, &self.host, sequencer)
	deletion := &sidecarrestore.DowngradeGraceDeleteDeps{
		PlanEnd: &sidecarrestore.PlanEndDeleteDeps{Host: &self.host, Evs: evsservice.DefaultEvsSettings()},
		Blobs:   self.host.Blobs, Tasks: self.tasks, Budget: self.host.Budget, Clock: clock,
		Sequencer: sequencer,
		Mode:      func() server.SidecarDowngradeGraceMode { return server.CurrentSidecarConfig().DowngradeGraceMode() },
		Paused:    self.siteLost.Load,
	}
	self.register(sidecarrestore.DowngradeGraceDeleteJobName, func(ctx context.Context, args []byte) error {
		return sidecarrestore.RunDowngradeGraceDeleteJob(ctx, deletion, args)
	})
	for _, first := range []*sidecar.TaskRequest{
		reconcile, evsservice.EvsEvacuateStartTaskRequest(clock.Now()), sidecarrestore.DowngradeGraceDeleteStartRequest(clock.Now()),
	} {
		if err := self.tasks.Schedule(ctx, first); err != nil {
			t.Fatal(err)
		}
	}
	model.SetDowngradeGraceDeleteQueue(func(ctx context.Context, _ server.PgTx, _ server.Id, _ *model.NetworkDowngradeGrace) error {
		return self.tasks.Schedule(ctx, sidecarrestore.DowngradeGraceDeleteStartRequest(clock.Now()))
	})
	t.Cleanup(func() { model.SetDowngradeGraceDeleteQueue(nil) })
	return self
}

// One run of evs's evacuation as taskworker binds it: the hourly start, or one cluster's batches a day old.
func (self *userHome8Jobs) evacuate(ctx context.Context, args []byte) error {
	settings := evsservice.DefaultEvsSettings()
	settings.InstanceFormat = sidecar.EvsRepoFormat2
	deps := &evsservice.EvacuatorDeps{EvsSettings: settings, Format2: evsservice.NewFormat2Gate(&self.host)}
	if len(args) == 0 {
		_, err := evsservice.RunEvacuation(ctx, &self.host, deps, args)
		return err
	}
	usage, err := sidecar.NewQuotaUsageBatcher(ctx, &self.host, sidecar.QuotaProducerTaskworker, nil)
	if err != nil {
		return err
	}
	defer usage.Close()
	deps.Usage = usage
	if deps.Drops, err = evsservice.NewDropTable(&self.host, evsservice.NewBudgetedBlobs(self.host.Blobs), nil, nil); err != nil {
		return err
	}
	result, err := evsservice.RunEvacuation(ctx, &self.host, deps, args)
	if err != nil {
		return err
	}
	if err := self.worker.fenceNow(ctx, result); err != nil {
		return err
	}
	return usage.Drain(ctx)
}

// Registers a job, and keeps the error of a run that fails.
func (self *userHome8Jobs) register(name string, run sidecar.TaskFunction) {
	self.tasks.Register(name, func(ctx context.Context, args []byte) error {
		err := run(ctx, args)
		if err != nil {
			self.runErrors = append(self.runErrors, fmt.Errorf("%s: %w", name, err))
		}
		return err
	})
}

// Ends what the jobs opened, and then their worker.
func (self *userHome8Jobs) close() {
	for _, end := range self.closes {
		end()
	}
	self.worker.close()
}

// Runs every job due now.
func (self *userHome8Jobs) run(ctx context.Context) {
	self.t.Helper()
	if _, err := self.tasks.RunDue(ctx); err != nil {
		self.t.Fatal(err)
	}
	if err := errors.Join(self.runErrors...); err != nil {
		self.t.Fatalf("a deletion job failed: %v", err)
	}
}

// When the next job runs.
func (self *userHome8Jobs) nextRun() time.Time {
	self.t.Helper()
	pending := self.tasks.Pending()
	if len(pending) == 0 {
		self.t.Fatal("the worker has no job left")
	}
	return slices.MinFunc(pending, func(a, b *sidecar.TaskRequest) int { return cmp.Compare(a.RunAt.UnixNano(), b.RunAt.UnixNano()) }).RunAt
}

// The object of the network's repo as its cluster holds it.
func (self *userHome8Jobs) repo(ctx context.Context, network *userHome8Network) *protocol.EvsRepoObject {
	self.t.Helper()
	return self.placed(ctx, network, network.repo.RepoId())
}

// The same of any repo of the network.
func (self *userHome8Jobs) placed(ctx context.Context, network *userHome8Network, repoId sidecar.Id) *protocol.EvsRepoObject {
	self.t.Helper()
	first, err := self.host.Blobs.FirstCluster()
	if err != nil {
		self.t.Fatal(err)
	}
	read, err := sidecarrestore.ReadPlacedRepo(ctx, self.host.Blobs, first, network.NetworkId, repoId)
	if err != nil || read.Object == nil {
		self.t.Fatalf("read the object of %s's repo: %+v, %v", network.Name, read, err)
	}
	return read.Object
}
