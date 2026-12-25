//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// HOME-8's move home, which ends a window before anything goes, and its two stores on credits: a Team's once the Team
// ended, and one whose balance ran out.

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/work"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
)

// HOME-8's "Move everything": Sam cancelled Pro and Dana's card failed, each with a repo and the network's log in the
// hosted store, and each moves home from a phone once the first warning is out. ST14's Move waits on the phone with its
// reason. The phone takes the repo with its history and the log with it, goes on from the position api stopped at, and
// api's stays there. Nobody is warned again, and the day the copy would have gone passes with everything at home.
func TestE2eUserHome8MoveDown(t *testing.T) {
	requireUserSdkFixture(t)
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
		sam := journey.open(ctx, "sam", privacy.Canary("hosted note"))
		dana := journey.open(ctx, "dana", privacy.Canary("planting plan"))
		phones := map[*userHome8Network]*userSdkPhone{}
		for _, network := range journey.networks {
			phone := journey.openPhone(ctx, space, network)
			defer func() {
				phone.close(t)
				closing.readHeldStores(network.Name+"'s phone", phone.settings.StateDir)
			}()
			phones[network] = phone
		}
		// a fallen network's log goes to the store its device holds
		defer model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{CommunityLocal: true})()
		store := openUserHome8Store(t, world)
		for _, network := range journey.networks {
			store.subscribe(ctx, network)
		}
		store.cancel(ctx, sam, server.NowUtc().Add(-time.Hour))
		store.failCard(ctx, dana, server.NowUtc().Add(-time.Hour))
		for _, network := range journey.networks {
			journey.count(ctx, network)
		}
		journey.pass(ctx)
		journey.requireGrace(ctx, sam, model.NetworkDowngradeGraceKindChosen, sam.fell.AddDate(0, 0, 30))
		journey.requireGrace(ctx, dana, model.NetworkDowngradeGraceKindLapse, dana.fell.AddDate(0, 0, 90))

		expected := []*caseNetwork{}
		for _, moving := range []struct {
			network *userHome8Network
			reason  sidecar.SidecarMigrationReason
			lead    int
		}{
			{network: sam, reason: sidecar.SidecarMigrationDowngrade, lead: 7},
			{network: dana, reason: sidecar.SidecarMigrationLapse, lead: 30},
		} {
			// the first warning goes out, and the move is made the day after
			network, end := moving.network, moving.network.end
			journey.walk(ctx, end.AddDate(0, 0, 1-moving.lead))
			if len(network.warnings) != 1 {
				t.Fatalf("%s moves after %d warnings, not one", network.Name, len(network.warnings))
			}
			app := phones[network].app
			status := journey.awaitPhone(ctx, app, network)
			closing.Screens().Showed("phone", "storage", fmt.Sprintf("%s until %s", status.GraceKind, time.UnixMilli(status.GraceEndMillis).UTC().Format("January 2, 2006")))
			closing.Screens().Says("phone", "storage", network.kind, end.UTC().Format("January 2, 2006"))
			if run.Chaos {
				// evs goes and comes back under the move that waits
				if err := world.Restart(WorldBlockEvs); err != nil {
					t.Fatal(err)
				}
				run.AddFaults(1)
			}
			files := journey.moveHome(ctx, network, phones[network], moving.reason)
			closing.Screens().Showed("phone", userHome8FilePath, network.text)
			journey.requireFreed(ctx, network)

			// a fall's window keeps its end whatever moved (§20.7 has only a payment end it), so what api keeps of a network
			// that left, its stopped log, goes then, and nothing at home does
			journey.pass(ctx)
			journey.requireGrace(ctx, network, network.kind, end)
			journey.walk(ctx, end.AddDate(0, 0, 2))
			journey.requireEmptied(ctx, network)
			journey.requireAtHome(ctx, network, app)
			phoneId := app.Core().Identity().SidecarId
			expected = append(expected, &caseNetwork{
				network: network.T3Network, client: app.Core().ConfigFollower().Client(), community: true,
				draws:       map[string]int64{sidecar.QuotaMeterEvs: int64(len(network.text))},
				deviceNames: map[sidecar.Id]string{network.Owner().Sidecar().Identity().SidecarId: "laptop", phoneId: "phone"},
				files:       files,
				statements:  []string{"repo_create by laptop", "repo_grant by laptop", "sidecar_admit by laptop", "repo_create by phone"},
			})
		}
		privacy.Check(ctx, t)
		closing.expect(expected...)
		closing.finish(ctx, t)
		run.Complete()
	})
}

// The types of the statements in the network's log after version, as device holds it.
func userHome8Statements(t testing.TB, device *sidecart3.T3Device, version uint64) []string {
	t.Helper()
	client := device.Follower().Client()
	types := []string{}
	for _, read := range client.BridgeEntries(version+1, client.Pin().GetVersion()) {
		entry, signed := &bridge.AuthEntry{}, &bridge.Signed{}
		if err := errors.Join(proto.Unmarshal(read.EntryBytes, entry), proto.Unmarshal(entry.GetBody(), signed)); err != nil {
			t.Fatalf("entry %d of the log: %v", read.N, err)
		}
		name := bridge.SignedType(signed.GetType()).String()
		if bridge.SignedType(signed.GetType()) == bridge.SignedType_SIGNED_REPO_CREATE {
			create := &protocol.RepoCreate{}
			if err := proto.Unmarshal(signed.GetBody(), create); err != nil {
				t.Fatalf("entry %d's repo: %v", read.N, err)
			}
			name += " " + create.GetKind().String()
		}
		types = append(types, name)
	}
	return types
}

// Moves the network's hosted copy into the store its owner's phone holds, as he does in the wizard, and holds the phone
// to what was there: the repo's file under its own version, push and signer, and one log, which goes on at the phone
// from the position api's stopped at. Answers the network's files for the close.
func (self *userHome8Journey) moveHome(ctx context.Context, network *userHome8Network, phone *userSdkPhone, reason sidecar.SidecarMigrationReason) []*caseRepoFile {
	t := self.t
	t.Helper()
	app, core := phone.app, phone.app.Core()
	who := network.Name + "'s phone"
	stopped, err := model.ConfigTip(ctx, network.NetworkId)
	if err != nil {
		t.Fatal(err)
	}
	sequencer, err := model.CurrentConfigLogSequencer()
	if err != nil {
		t.Fatal(err)
	}
	hosted, err := sequencer.Read(ctx, network.NetworkId, 0)
	if err != nil || len(hosted.SignedGenesis) == 0 {
		t.Fatalf("read %s's log at api: %v", network.Name, err)
	}
	genesis := bridge.GenesisChain(hosted.SignedGenesis)
	var offered *sdk.SidecarMigration
	awaitPassiveVaultT3(t, ctx, who+" to offer the move home", func(ctx context.Context) (bool, error) {
		migrations := home4Migrations(ctx, t, app)
		if migrations.Len() == 0 {
			return false, nil
		}
		offered = migrations.Get(0)
		return true, nil
	})
	if offered.State != string(sidecar.SidecarMigrationPending) || offered.Reason != string(reason) || offered.Source != string(sidecar.StorageModeHosted) || !offered.Driver {
		t.Fatalf("%s offers %+v, not the hosted copy's move home for a %s", who, offered, reason)
	}
	repoId := network.repo.RepoId()
	if moved := moveFeatApp(ctx, t, app, who); !featMoved(moved, userHome8SdkId(t, repoId)) {
		t.Fatalf("%s's move ended as %+v", who, moved)
	}
	if _, inUse := core.StorageStoreRefs(); inUse.Mode != sidecar.StorageModeIsland || !bytes.Equal(inUse.GenesisSha256[:], genesis[:]) {
		t.Fatalf("%s uses %+v after the move, not its own store with the log that began as %x", who, inUse, genesis)
	}
	if state := self.jobs.repo(ctx, network).GetState(); slices.Contains([]protocol.EvsRepoState{
		protocol.EvsRepoState_EVS_REPO_KEYING, protocol.EvsRepoState_EVS_REPO_ACTIVE, protocol.EvsRepoState_EVS_REPO_MOVING,
	}, state) {
		t.Fatalf("after %s's move the hosted repo is still %s", who, state)
	}

	// what he had is there as it was, and he goes on in it
	repo := core.EvsClient().Repo(repoId)
	requireUserHomeDowngradeRead(ctx, t, repo, userHome8FilePath, network.text, network.ack, network.Owner().Sidecar().Identity().SidecarId)
	const again = "At home again.\n"
	requireUserHomeDowngradeWrite(ctx, t, repo, "at-home.txt", again)
	if at := core.ConfigFollower().VerifiedState().Pin().GetVersion(); at < stopped.GetVersion() {
		t.Fatalf("%s's log is at %d, and api's stopped at %d", who, at, stopped.GetVersion())
	}
	userVariantResult(ctx, t, "create a repo on "+who, func(callback sdk.SidecarResultCallback) {
		app.GetEvs().CreateRepo("general", "at home", false, callback)
	})
	if at := core.ConfigFollower().VerifiedState().Pin().GetVersion(); at <= stopped.GetVersion() {
		t.Fatalf("%s's log did not go on from %d: it is at %d", who, stopped.GetVersion(), at)
	}
	tip, err := model.ConfigTip(ctx, network.NetworkId)
	if err != nil || tip != nil && (tip.GetVersion() != stopped.GetVersion() || !bytes.Equal(tip.GetChain(), stopped.GetChain())) {
		t.Fatalf("api's log went on from %v to %v (%v) after %s took it over", stopped, tip, err, who)
	}

	return []*caseRepoFile{
		{repo: repo, path: userHome8FilePath, versions: []*caseFileWrite{{deviceName: "laptop", byteCount: len(network.text)}}},
		{repo: repo, path: "at-home.txt", versions: []*caseFileWrite{{deviceName: "phone", byteCount: len(again)}}},
	}
}

// Lets the worker's jobs run at their own times over a day, in which evs's reconciler walks the repos: the night's count
// then finds nothing of the network in the hosted store.
func (self *userHome8Journey) requireFreed(ctx context.Context, network *userHome8Network) {
	t := self.t
	t.Helper()
	for until := self.clock.Now().Add(25 * time.Hour); self.clock.Now().Before(until); {
		next := self.jobs.nextRun()
		if until.Before(next) {
			next = until
		}
		self.clock.advanceTo(next)
		self.jobs.run(ctx)
	}
	nightly, err := newWorldNightlyCount(self.world)
	if err != nil {
		t.Fatal(err)
	}
	defer nightly.close()
	left, err := nightly.storedByteCount(ctx, network.NetworkId)
	if err != nil || left != 0 {
		t.Fatalf("a day after %s moved home the hosted store still counts %d bytes: %v", network.Name, left, err)
	}
	if err := model.SetNetworkStoredByteCount(ctx, network.NetworkId, left); err != nil {
		t.Fatal(err)
	}
	network.freed = true
}

// Lets the worker's jobs run at their own times until nothing of the network's is left at api and the hosted store.
func (self *userHome8Journey) requireEmptied(ctx context.Context, network *userHome8Network) {
	t := self.t
	t.Helper()
	started := self.clock.Now()
	for {
		head, err := model.GetNetworkAclHead(ctx, network.NetworkId)
		if err != nil {
			t.Fatal(err)
		}
		ended, err := model.DowngradeGraceDeleteEnded(ctx, network.NetworkId, network.fell)
		if err != nil {
			t.Fatal(err)
		}
		if head == nil && ended {
			break
		}
		if 7*24*time.Hour < self.clock.Now().Sub(started) {
			t.Fatalf("a week after %s's window ended api still holds the log it moved home (%t) and the deletion ended %t", network.Name, head != nil, ended)
		}
		self.clock.advanceTo(self.jobs.nextRun())
		self.jobs.run(ctx)
	}
	self.requireNoGrace(ctx, network)
}

// The phone shows no window and no move that waits, and reads the file from the store it holds.
func (self *userHome8Journey) requireAtHome(ctx context.Context, network *userHome8Network, app *sdk.Sidecar) {
	t := self.t
	t.Helper()
	status := self.awaitPhone(ctx, app, network)
	if status.Mode != string(sidecar.StorageModeIsland) || !status.HolderThis || status.Full {
		t.Fatalf("%s's phone shows %+v after the move", network.Name, status)
	}
	migrations := home4Migrations(ctx, t, app)
	for i := range migrations.Len() {
		if migration := migrations.Get(i); migration.State != string(sidecar.SidecarMigrationDone) {
			t.Fatalf("%s's phone still offers %+v", network.Name, migration)
		}
	}
	read := userFindRead(ctx, t, app.GetEvs(), userHome8SdkId(t, network.repo.RepoId()), userHome8FilePath, 0)
	if string(read.Data) != network.text {
		t.Fatalf("%s's phone reads %d bytes of the file it moved home", network.Name, len(read.Data))
	}
}

// HOME-8 after a funded Team window: acme's 41 GB stay in the hosted store on the Team's credits once its Team ended
// and it is a Community network. No free window starts, no warning goes out, every hour is charged and 30 days of them
// stay set aside, and Ben, a Member, still reads the shared files. A renewal brings the Team's limits back.
func TestE2eUserHome8TeamOnCredits(t *testing.T) {
	requireUserSdkFixture(t)
	requireUserTierStorageCli(t)
	run := newUserVariantRun(t, "HOME-8", userHome8HostedToStore)
	closing := newCaseClose(t, "HOME-8", nil)
	closing.leaveOut("the case counts each hour's charge and the reserve in the step that makes them", sidecartest.CaseCheckOnce, sidecartest.CaseCheckMoney)
	closing.leaveOut("the case reads the kept files on Ben's device, and no signed log records the Team's plan", sidecartest.CaseCheckRecord)
	e2eTestEnv().Run(t, func(t testing.TB) {
		graces := model.DefaultNetworkDowngradeGraceSettings()
		graces.SnapshotTtl = 0
		defer model.Testing_SetNetworkDowngradeGraceSettings(graces)()
		settings := defaultUserTierStorageSettings()
		settings.FileByteCount = 2 * 1024 * 1024
		settings.Configure = func(worldSettings *WorldSettings) {
			closing.join(worldSettings)
			worldSettings.SidecarYamlLines = append(worldSettings.SidecarYamlLines, "  downgrade_grace: {mode: on}")
		}
		world := newUserTierStorageWorld(t, settings)
		defer world.close()
		ctx, cancel := world.StepContext(t.Context(), world.storage.CaseTimeout)
		defer cancel()
		teamSettings := DefaultWorldTeamSettings()
		teamSettings.Name, teamSettings.OwnerDeviceCount = "acme", 1
		teamSettings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, teamSettings)
		if err != nil {
			t.Fatal(err)
		}
		networkId := team.NetworkId
		ben := addUserPay6Member(ctx, t, team, "ben", bridge.MemberRole_MEMBER_ROLE_MEMBER, 1)
		if err := team.AwaitServerRole(ctx, ben, model.NetworkMemberRoleMember); err != nil {
			t.Fatal(err)
		}
		for _, member := range []*WorldTeamMember{team.Owner, ben} {
			world.awaitApiProjection(ctx, member.Devices()[0])
		}
		apps := []*tierStorageMember{openTierStorageMember(ctx, t, world, team.Owner, "Ana", true), openTierStorageMember(ctx, t, world, ben, "Ben", false)}
		ana := tierTeamOwner(t, world, team)
		repoId, err := team.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		if err != nil {
			t.Fatal(err)
		}
		grant, err := team.Grant(ctx, team.Owner.Devices()[0], repoId, ben.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_READER)
		if err != nil || grant == nil {
			t.Fatalf("grant Ben the shared repo: %v", err)
		}
		teamLimits := requireUserHomeDowngradeLimits(ctx, t, world.World, ben.Devices()[0], model.NetworkTierTeam)
		awaitWorldRepoKeys(t, ctx, world.World, team.WorldNetwork, repoId)
		if _, err := worldKeysAwaitGeneration(ctx, ben.Devices()[0], repoId, 1, defaultWorldKeysSettings()); err != nil {
			t.Fatalf("Ben's device receives the shared repo's key: %v", err)
		}
		library := world.write(ctx, ana.laptop, repoId, "library", 1, 8)
		noteText := closing.currentCapture().CanaryText("library note")
		requireUserHomeDowngradeWrite(ctx, t, userHomeDowngradeRepo(t, ana.laptop, repoId), "note.txt", noteText)
		world.scale(world.count(ctx, networkId), 41)
		const bought = 20 * computeLedgerCredit
		world.credit(ctx, networkId, computemodel.ComputeLotKindPurchase, bought)
		journey := newUserHome8Journey(ctx, t, world.World, closing)
		defer journey.jobs.close()
		network := &userHome8Network{WorldNetwork: team.WorldNetwork, repo: userHomeDowngradeRepo(t, ana.laptop, repoId)}

		// each hour's charge comes out of the reserve, which the shared balance fills again
		var charged, drawn, reserved int64
		paidHour := func(step string) {
			t.Helper()
			held := world.count(ctx, networkId)
			charge, target := world.hourPrice(held), world.reservePrice(held)
			world.hour(ctx, networkId)
			charged, drawn = charged+charge, drawn+min(charge, reserved)
			reserved = target
			ana.checkReserve(ctx, held, target, drawn)
			if left := world.appBalance(apps[0].laptop.app); left.BalanceNanoUsd != bought-charged-target {
				t.Fatalf("%s Ana's app shows %d nano-USD, want %d", step, left.BalanceNanoUsd, bought-charged-target)
			}
		}
		paidHour("on the Team")

		// the Team's window ends, and with it what it paid for
		fell := server.NowUtc().Add(-time.Hour).Truncate(time.Second)
		if err := worldEndQuotaProBalance(ctx, networkId, fell); err != nil {
			t.Fatal(err)
		}
		model.Testing_ExpireNetworkTierCache(ctx, networkId)
		model.UpdateProNetwork(ctx, networkId)
		if plan := model.GetNetworkStoragePlan(ctx, networkId); plan.Tier != model.NetworkTierFree || plan.Hosted || !plan.OnCredits {
			t.Fatalf("once its Team ended acme's storage plan is %+v", plan)
		}
		if run.Chaos {
			if err := world.Restart(WorldBlockEvs); err != nil {
				t.Fatal(err)
			}
			run.AddFaults(1)
		}
		reader := userHomeDowngradeRepo(t, ben.Devices()[0], repoId)
		for _, days := range []int{0, 31, 61, 84, 91} {
			step := fmt.Sprintf("day %d on Community", days)
			journey.clock.advanceTo(fell.AddDate(0, 0, days).Add(time.Hour))
			journey.pass(ctx)
			journey.jobs.run(ctx)
			journey.requireNoGrace(ctx, network)
			if sent := len(journey.mailbox.mails); sent != 0 {
				t.Fatalf("%s: %d people were warned of a deletion", step, sent)
			}
			if state := ana.laptop.Sidecar().StorageStatus(); state.GraceKind != "" || !state.GraceEnd.IsZero() {
				t.Fatalf("%s: Ana's laptop shows a %s window to %s", step, state.GraceKind, state.GraceEnd)
			}
			paidHour(step)
			body := &bytes.Buffer{}
			if _, err := reader.ReadHead(ctx, &sidecar.EvsReadArgs{Path: "note.txt", Fresh: true}, body); err != nil || body.String() != noteText {
				t.Fatalf("%s: Ben reads %d bytes of the note: %v", step, body.Len(), err)
			}
		}
		for _, path := range library {
			body := &bytes.Buffer{}
			if _, err := reader.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, body); err != nil || body.Len() != settings.FileByteCount {
				t.Fatalf("Ben reads %d bytes of %s: %v", body.Len(), path, err)
			}
		}
		closing.Screens().Showed("ben", "note.txt", noteText)
		closing.Screens().Says("ben", "note.txt", noteText)
		requireUserHomeDowngradeReadScope(ctx, t, ben.Devices()[0], world.T3().Api().ServiceOrigin("evs"), repoId)
		requireUserHomeDowngradeTeamRoles(ctx, t, team, ben, ben.Devices()[0], grant)

		// Ana renews the Team: its limits are back, everyone keeps the signed role, and the shared repo goes on
		if err := worldGrantTeamTier(ctx, networkId, teamSettings.GrantPeriod); err != nil {
			t.Fatal(err)
		}
		requireUserHomeDowngradeTier(ctx, t, networkId, model.NetworkTierTeam)
		if _, _, active := model.NetworkDowngradeTime(ctx, networkId); active {
			t.Fatal("the renewed Team still counts as fallen")
		}
		if renewed := requireUserHomeDowngradeLimits(ctx, t, world.World, ben.Devices()[0], model.NetworkTierTeam); !maps.Equal(renewed.Limits, teamLimits.Limits) {
			t.Fatalf("the renewed Team's limits are %v, want %v", renewed.Limits, teamLimits.Limits)
		}
		requireUserHomeDowngradeTeamRoles(ctx, t, team, ben, ben.Devices()[0], grant)
		const renewal = "acme writes on after its Team's renewal."
		grown := requireUserHomeDowngradeWrite(ctx, t, userHomeDowngradeRepo(t, ana.laptop, repoId), "renewal.txt", renewal)
		requireUserHomeDowngradeRead(ctx, t, reader, "renewal.txt", renewal, grown, ana.laptop.Sidecar().Identity().SidecarId)
		closing.finish(ctx, t)
		run.Complete()
	})
}

// HOME-8's suspended account: acme's credits are spent, and its hosted store has a clock of its own, whatever the
// downgrade's switch says. The store is read-only and the app offers the move to local storage at once. The warnings
// come 14, 7 and 1 days ahead. The worker then takes the content alone: the network's configuration and its keys, its
// signed log to the same position, and its plan stay, what is left is counted, and a new phone joins by them.
// TIER-19 and TIER-25 hold the money of the same 30 days, the top-up that stops them, and who is warned in a Team.
func TestE2eUserHome8Suspended(t *testing.T) {
	requireUserSdkFixture(t)
	binary := requireUserTierStorageCli(t)
	run := newUserVariantRun(t, "HOME-8", userHome8HostedToStore)
	closing := newCaseClose(t, "HOME-8", nil)
	closing.leaveOut("the case counts each hour's charge and the reserve in the step that makes them", sidecartest.CaseCheckOnce, sidecartest.CaseCheckMoney)
	closing.leaveOut("the case holds the signed log to the position it had before the deletion, and the files are gone", sidecartest.CaseCheckRecord)
	e2eTestEnv().Run(t, func(t testing.TB) {
		mailbox := &pay3BillingMailbox{}
		sender := controller.GetAWSMessageSender()
		controller.SetMessageSender(mailbox)
		defer controller.SetMessageSender(sender)
		settings := defaultUserTierStorageSettings()
		settings.GrantNanoUsd, settings.PurchaseNanoUsd = 5*computemodel.ComputeCreditNanoUsd, 10*computemodel.ComputeCreditNanoUsd
		settings.FileByteCount = 1024 * 1024
		settings.Configure = func(worldSettings *WorldSettings) {
			closing.join(worldSettings)
			worldSettings.SidecarYamlLines = append(worldSettings.SidecarYamlLines, "  downgrade_grace: {mode: observe}")
		}
		world := newUserTierStorageWorld(t, settings)
		defer world.close()
		ctx, cancel := world.StepContext(t.Context(), world.storage.CaseTimeout)
		defer cancel()
		acme := newUserTierStorageOwner(ctx, t, world, binary)
		defer acme.phone.close(t)
		networkId := acme.network.NetworkId
		world.setPlan(ctx, networkId, computemodel.ComputeTierLevelMini)
		// the worker starts on the hour, so its looks for a store to delete fall with the hourly charges
		world.clock.AdvanceTo(world.clock.Now().Truncate(time.Hour).Add(time.Hour))
		jobs := newUserTierStorageJobs(ctx, t, world)
		defer jobs.close()
		libraryId, campaignId := acme.createRepo(ctx, "Library"), acme.createLaptopRepo(ctx)
		library := world.write(ctx, acme.laptop, libraryId, "library", 1, 6)
		world.write(ctx, acme.laptop, campaignId, "campaign", 2, 2)
		noteText := closing.currentCapture().CanaryText("library note")
		requireUserHomeDowngradeWrite(ctx, t, userHomeDowngradeRepo(t, acme.laptop, libraryId), "note.txt", noteText)
		world.scale(world.count(ctx, networkId), 200)
		balance := acme.balance()
		balance.hour(ctx)
		deletedAt := jobs.deleteRepo(ctx, acme, campaignId)
		acme.call(ctx, balance.nanoUsd)
		world.book(ctx, sidecar.Id(networkId), 1)
		runPay3NativeWalletJob(ctx, t, work.ComputeJobSuspend)

		// 1. Read-only from now, with the move offered.
		// the app also reads the balance for itself as the suspension reaches it, and of two reads under way the older one
		// names no day (ComputeClient.Balance), so the screen has it from the newer
		var shown *sidecar.ComputeBalance
		var warning *userTierStorageWarning
		reads := 0
		if err := controlPlaneAwait(ctx, 10*time.Second, 200*time.Millisecond, func() (bool, error) {
			reads++
			shown, warning = world.appBalance(acme.phone.app), world.appStorageWarning(acme.phone.app)
			return shown.StorageDeleteTime != nil && warning != nil, nil
		}); err != nil {
			t.Fatalf("with nothing left to spend the app shows %+v, held %+v, and the warning %+v after %d reads: %v", shown, shown.StorageReserve,
				warning, reads, err)
		}
		t.Logf("the app named the day the files go on read %d", reads)
		if shown.State != sidecar.ComputeAccountStateSuspended {
			t.Fatalf("with nothing left to spend the app shows %+v", shown)
		}
		// no service sells this network credits, and the move is offered all the same
		if shown.SalesOpen || !warning.MoveToIslands || warning.DaysLeft != 30 {
			t.Fatalf("the app does not offer the move to local storage: %+v (credits on sale %t)", warning, shown.SalesOpen)
		}
		closing.Screens().Showed("phone", "storage", fmt.Sprintf("%d days left, move to local storage %t", warning.DaysLeft, warning.MoveToIslands))
		closing.Screens().Says("phone", "storage", "30 days left, move to local storage true")
		acme.checkReadOnly(ctx, libraryId, library[0])
		if read := userFindRead(ctx, t, acme.phone.app.GetEvs(), userHome8SdkId(t, libraryId), "note.txt", 0); string(read.Data) != noteText {
			t.Fatalf("the phone reads %d bytes of the suspended store's note", len(read.Data))
		}
		closing.Screens().Showed("phone", "note.txt", noteText)
		configId, err := gkmConcurrencyConfigRepoId(acme.laptop)
		if err != nil {
			t.Fatal(err)
		}
		// what the phone files by itself is in the log before the case holds the log to where it stands
		awaitWorldMemberVault(ctx, t, acme.laptop.Follower(), acme.network.MemberId())
		tip, err := model.ConfigTip(ctx, networkId)
		if err != nil || tip == nil {
			t.Fatalf("api's log of the suspended network: %v, %v", tip, err)
		}
		plan, stored := model.GetNetworkStoragePlan(ctx, networkId), world.stored(ctx, networkId)

		// 2. Hour by hour until the store is deleted.
		end := world.runDown(ctx, acme, jobs, mailbox, balance.reserveNanoUsd, deletedAt, 0)
		if !slices.Equal(end.warnedDays, []int{14, 7, 1}) {
			t.Fatalf("the warnings came %v days ahead", end.warnedDays)
		}
		if run.Chaos {
			if err := world.Restart(WorldBlockEvs); err != nil {
				t.Fatal(err)
			}
			run.AddFaults(1)
		}

		// 3. The content went, and nothing else did.
		for _, repoId := range []sidecar.Id{libraryId, campaignId} {
			if state := jobs.repo(ctx, networkId, repoId).GetState(); state != protocol.EvsRepoState_EVS_REPO_SHREDDED {
				t.Fatalf("the deletion left a repo as %s", state)
			}
		}
		if state := jobs.repo(ctx, networkId, configId).GetState(); state != protocol.EvsRepoState_EVS_REPO_ACTIVE {
			t.Fatalf("the deletion left the network's configuration as %s", state)
		}
		head, err := model.GetNetworkAclHead(ctx, networkId)
		if err != nil || head == nil {
			t.Fatalf("the deletion left the log's head as %+v, %v", head, err)
		}
		kept, err := model.ConfigTip(ctx, networkId)
		if err != nil {
			t.Fatal(err)
		}
		if err := acme.laptop.Follower().Client().CatchUp(ctx); err != nil {
			t.Fatalf("the laptop does not follow the log the deletion left: %v", err)
		}
		// the laptop makes its listeners repo by itself ten seconds in (DESIGN-COMPUTE 26.6), before or after the tip was read
		since := userHome8Statements(t, acme.laptop, tip.GetVersion())
		others := slices.DeleteFunc(slices.Clone(since), func(statement string) bool {
			return statement == bridge.SignedType_SIGNED_REPO_CREATE.String()+" "+protocol.RepoKind_REPO_KIND_LISTENERS.String()
		})
		if 0 < len(others) || 1 < len(since) || kept.GetVersion() != tip.GetVersion()+uint64(len(since)) || len(since) == 0 && !bytes.Equal(kept.GetChain(), tip.GetChain()) {
			t.Fatalf("the signed log stood at %v and stands at %v, with %v since", tip, kept, since)
		}
		if after := model.GetNetworkStoragePlan(ctx, networkId); *after != *plan {
			t.Fatalf("the deletion changed the plan from %+v to %+v", plan, after)
		}
		if left := world.stored(ctx, networkId); left <= 0 || stored <= left || left != world.count(ctx, networkId) {
			t.Fatalf("the hosted store counts %d bytes after the deletion, %d before", left, stored)
		}
		if warning := world.appStorageWarning(acme.phone.app); warning != nil && 0 < warning.DaysLeft {
			t.Fatalf("with its content gone the app still warns of %d days", warning.DaysLeft)
		}

		// 4. A new phone joins by the configuration and the keys that stayed, and the log goes on from where it was.
		joined := openUserSdkPhone(ctx, t, world.space, networkId, acme.network.OwnerUserId, sdk.SidecarComponentEvs)
		defer joined.close(t)
		userFindAdmitPhone(ctx, t, acme.laptop, joined.app)
		if went, err := model.ConfigTip(ctx, networkId); err != nil || went.GetVersion() <= tip.GetVersion() {
			t.Fatalf("the log stands at %v (%v) after a phone joined past %v", went, err, tip)
		}
		closing.finish(ctx, t)
		run.Complete()
	})
}
