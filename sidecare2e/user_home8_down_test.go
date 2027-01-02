//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// HOME-8's move home, which ends the days after a plan before anything goes, and its two stores on credits: a Team's once
// the Team ended, and one whose balance ran out.

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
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
)

// HOME-8's "Bring your storage home": Sam cancelled Pro and Dana's card failed, each with a repo and the network's log with
// our servers, and each brings them home from the app's page on a phone the day after the notice that reminds them. The
// phone takes the repo with its history and the log with it, goes on from the position api stopped at, and api's stays
// there. The day the files would have gone passes with everything at home. What our servers still keep of the old storage,
// its stopped log, has the days of the plan's end once more from the move on, with warnings of its own, and goes then.
func TestE2eUserHome8MoveDown(t *testing.T) {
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
		// a person's own app can bring the storage home, and the log with it
		defer model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{MoveHome: true})()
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
		journey.requirePlanEnd(ctx, sam, true, journey.looked)
		journey.requirePlanEnd(ctx, dana, false, journey.looked)
		journey.requireNoGrace(ctx, sam, dana)
		// the first mails arrive the day the plans end: a mail that nobody delivered yet holds the reminder after it back
		journey.requireMails(ctx)
		cli := newUserPay2CliOf(t, ctx, binary, dana.Owner().Sidecar(), nil)
		for _, method := range sidecar.DaemonStorageMethods(cli.daemon) {
			if err := cli.daemon.RegisterMethod(method); err != nil {
				t.Fatal(err)
			}
		}

		expected := []*caseNetwork{}
		for _, moving := range []struct {
			network *userHome8Network
			// the days of the notice that the move follows, and the window since it
			lead int
			kind string
			days int
		}{
			{network: sam, lead: 14, kind: model.NetworkDowngradeGraceKindChosen, days: 30},
			{network: dana, lead: 30, kind: model.NetworkDowngradeGraceKindLapse, days: 90},
		} {
			// the first reminder goes out, and the move is made the day after
			network, day := moving.network, moving.network.planEnd.day
			journey.walk(ctx, day.AddDate(0, 0, -moving.lead))
			if len(network.told) != 2 {
				t.Fatalf("%s moves after %d notices, not the first and one reminder", network.Name, len(network.told))
			}
			app := phones[network].app
			status := journey.awaitPhone(ctx, app, network)
			closing.Screens().Showed("phone", "storage", userHome8PlanEndWords(status))
			closing.Screens().Says("phone", "storage", "kept until "+day.Format("January 2, 2006"))
			if run.Chaos {
				// evs goes and comes back under the move that waits
				if err := world.Restart(WorldBlockEvs); err != nil {
					t.Fatal(err)
				}
				run.AddFaults(1)
			}
			files := journey.moveHome(ctx, network, phones[network])
			closing.Screens().Showed("phone", userHome8FilePath, network.text)

			// no day counts for his files any more, and every device shows the window of what is left with our servers
			journey.requireMovedWindow(ctx, network, moving.kind, moving.days)
			end := network.end
			journey.requireShown(ctx, network)
			if network == dana {
				words, err := runUserCliWithoutTty(cli.command(ctx, cli.executable, "storage", "status"))
				grace := "grace:      lapse, the payment didn't go through, the hosted copies deleted at " + end.UTC().Format(time.RFC3339)
				if err != nil || !strings.Contains(string(words), grace) {
					t.Fatalf("ur storage status does not tell Dana of her window to %s: %v\n%s", end, err, words)
				}
				closing.Screens().Showed("laptop", "storage status", string(words))
				closing.Screens().Says("laptop", "storage status", grace)
			}
			journey.requireFreed(ctx, network)

			// nothing moves its end (§20.7 has only a payment end it). The day the files would have gone passes on the way,
			// and what api keeps of a network that left, its stopped log, goes at the end, and nothing at home does
			journey.pass(ctx)
			journey.requireGrace(ctx, network, moving.kind, end)
			journey.walk(ctx, end.AddDate(0, 0, 2))
			if last := network.told[len(network.told)-1]; !day.Before(end) || last.warning == nil || last.warning.leadDays != 1 {
				t.Fatalf("%s's files would have gone on %s, the window ended %s, and the last mail was %+v", network.Name, day, end, last)
			}
			journey.requireNoPlanEnd(ctx, network)
			journey.requireEmptied(ctx, network)
			journey.requireAtHome(ctx, network, app)
			phoneId := app.Core().Identity().SidecarId
			expected = append(expected, &caseNetwork{
				network: network.T3Network, client: app.Core().ConfigFollower().Client(), community: true,
				draws:       map[string]int64{sidecar.QuotaMeterEvs: int64(len(network.text))},
				deviceNames: map[sidecar.Id]string{network.Owner().Sidecar().Identity().SidecarId: "laptop", phoneId: "phone"},
				files:       files,
				statements:  userHome8MovedStatements,
			})
		}
		privacy.Check(ctx, t)
		closing.expect(expected...)
		closing.finish(ctx, t)
		run.Complete()
	})
}

// The log of a network whose laptop made a repo with us and let in the phone, which brought everything home, is named in the
// log as the device that holds the storage since, and made a repo there.
var userHome8MovedStatements = []string{
	"repo_create by laptop", "repo_grant by laptop", "sidecar_admit by laptop", "indexer_set by phone", "repo_create by phone",
}

// The types of the statements in the network's log after version, as client follows it, and the kind of any other entry.
func userHome8Statements(t testing.TB, client *sidecar.ConfigClient, version uint64) []string {
	t.Helper()
	types := []string{}
	for _, read := range client.BridgeEntries(version+1, client.Pin().GetVersion()) {
		entry, signed := &bridge.AuthEntry{}, &bridge.Signed{}
		if err := proto.Unmarshal(read.EntryBytes, entry); err != nil {
			t.Fatalf("entry %d of the log: %v", read.N, err)
		}
		if entry.GetKind() != bridge.AuthEntryKindStatement {
			types = append(types, fmt.Sprintf("an entry of kind %d", entry.GetKind()))
			continue
		}
		if err := proto.Unmarshal(entry.GetBody(), signed); err != nil {
			t.Fatalf("entry %d's statement: %v", read.N, err)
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

// Brings the network's storage home to its owner's phone, as they do on the app's page, and holds the phone to what was
// with our servers: the repo's file under its own version, push and signer, and one log. api's goes on up to its stop, as
// their yes names the phone the storage's holder in it; the phone's has every entry of that and goes on from there, while
// api takes no entry any more. Answers the network's files for the close.
func (self *userHome8Journey) moveHome(ctx context.Context, network *userHome8Network, phone *userSdkPhone) []*caseRepoFile {
	t := self.t
	t.Helper()
	app, core := phone.app, phone.app.Core()
	who := network.Name + "'s phone"
	before, err := model.ConfigTip(ctx, network.NetworkId)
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
	repoId := network.repo.RepoId()
	if moved := bringUserStorageHome(ctx, t, phone, userSdkOwnerRoot(network.NetworkId, network.OwnerUserId), who); !featMoved(moved, userHome8SdkId(t, repoId)) {
		t.Fatalf("%s's move ended as %+v", who, moved)
	}
	phoneId := core.Identity().SidecarId
	if err := controlPlaneAwait(ctx, userHome8ShownLimit, 100*time.Millisecond, func() (bool, error) {
		_, inUse := core.StorageStoreRefs()
		return inUse.Mode == sidecar.StorageModeNetwork && inUse.HolderId != nil && *inUse.HolderId == phoneId && bytes.Equal(inUse.GenesisSha256, genesis[:]), nil
	}); err != nil {
		current, inUse := core.StorageStoreRefs()
		t.Fatalf("%s uses %+v after the move, and names %+v, not the network's store on itself with the log that began as %x: %v", who, inUse, current, genesis, err)
	}
	// the phone took the log over where api has it now, and api takes no entry after that one
	stopped := self.requireOnlyTheMoveSince(ctx, network, phoneId, before)
	if state := self.jobs.repo(ctx, network).GetState(); slices.Contains([]protocol.EvsRepoState{
		protocol.EvsRepoState_EVS_REPO_KEYING, protocol.EvsRepoState_EVS_REPO_ACTIVE, protocol.EvsRepoState_EVS_REPO_MOVING,
	}, state) {
		t.Fatalf("after %s's move the hosted repo is still %s", who, state)
	}

	// what they had is there as it was, and they go on in it
	repo := core.EvsClient().Repo(repoId)
	requireUserHomeDowngradeRead(ctx, t, repo, userHome8FilePath, network.text, network.ack, network.Owner().Sidecar().Identity().SidecarId)
	const again = "At home again.\n"
	requireUserHomeDowngradeWrite(ctx, t, repo, "at-home.txt", again)
	if at := core.ConfigFollower().VerifiedState().Pin().GetVersion(); at < stopped.GetVersion() {
		t.Fatalf("%s's log is at %d, and api's stopped at %d", who, at, stopped.GetVersion())
	}
	// what api's log took up to its stop is in the phone's as it was, their yes among it
	left, err := sequencer.Read(ctx, network.NetworkId, before.GetVersion())
	if err != nil {
		t.Fatalf("read what %s's log at api took until its stop: %v", network.Name, err)
	}
	client := core.ConfigFollower().Client()
	taken := client.BridgeEntries(before.GetVersion()+1, stopped.GetVersion())
	if uint64(len(left.Entries)) != stopped.GetVersion()-before.GetVersion() || !slices.EqualFunc(left.Entries, taken, func(entry []byte, read *sidecar.BridgeConfigEntry) bool {
		return bytes.Equal(entry, read.EntryBytes)
	}) {
		t.Fatalf("api's log took %d entries from %d to its stop at %d, and %s holds %d that are not those", len(left.Entries), before.GetVersion(), stopped.GetVersion(), who, len(taken))
	}
	if since := userHome8Statements(t, client, before.GetVersion()); !slices.Contains(since[:min(len(since), len(taken))], bridge.SignedType_SIGNED_INDEXER_SET.String()) {
		t.Fatalf("api's log stopped at %d without the yes that names %s: %v", stopped.GetVersion(), who, since)
	}
	userVariantResult(ctx, t, "create a repo on "+who, func(callback sdk.SidecarResultCallback) {
		app.GetEvs().CreateRepo("general", "at home", false, callback)
	})
	if at := core.ConfigFollower().VerifiedState().Pin().GetVersion(); at <= stopped.GetVersion() {
		t.Fatalf("%s's log did not go on from %d: it is at %d", who, stopped.GetVersion(), at)
	}
	// an entry written there now would be in no log that anybody follows, so api refuses it
	refused := &model.ConfigLogError{}
	if _, err := sequencer.AppendTick(ctx, network.NetworkId, &bridge.ApiTick{}); !errors.As(err, &refused) || refused.Code != model.ConfigLogCodeLocalStore {
		t.Fatalf("an entry for api's log after %s took it over: %v", who, err)
	}
	tip, err := model.ConfigTip(ctx, network.NetworkId)
	if err != nil || tip.GetVersion() != stopped.GetVersion() || !bytes.Equal(tip.GetChain(), stopped.GetChain()) {
		t.Fatalf("api's log went on from %v to %v (%v) after %s took it over", stopped, tip, err, who)
	}

	return []*caseRepoFile{
		{repo: repo, path: userHome8FilePath, versions: []*caseFileWrite{{deviceName: "laptop", byteCount: len(network.text)}}},
		{repo: repo, path: "at-home.txt", versions: []*caseFileWrite{{deviceName: "phone", byteCount: len(again)}}},
	}
}

// Where the network's log at api ends. It went on from before by the phone's word that it holds the network's store, which
// has to stand there before the phone takes the log over (DESIGN 7.9, storage_home_mover.go), and by nothing else but the
// phone's Delegation to its own VPN component and one repo that the phone made itself: its forwarding is set up whenever
// the component is ready (DESIGN 18.6), and it makes a repo when it first needs one, either of which may be while the
// storage moves. Such a repo moves with the others (storage_migrate_designate.go).
func (self *userHome8Journey) requireOnlyTheMoveSince(ctx context.Context, network *userHome8Network, phoneId sidecar.Id, before *bridge.AuthPin) *bridge.AuthPin {
	t := self.t
	t.Helper()
	sequencer, err := model.CurrentConfigLogSequencer()
	if err != nil {
		t.Fatal(err)
	}
	read, err := sequencer.Read(ctx, network.NetworkId, before.GetVersion())
	if err != nil {
		t.Fatalf("read %s's log at api after entry %d: %v", network.Name, before.GetVersion(), err)
	}
	taken := map[bridge.SignedType]int{}
	for index, entryBytes := range read.Entries {
		entry, signed := &bridge.AuthEntry{}, &bridge.Signed{}
		if err := errors.Join(proto.Unmarshal(entryBytes, entry), proto.Unmarshal(entry.GetBody(), signed)); err != nil {
			t.Fatalf("entry %d after %d of %s's log: %v", index+1, before.GetVersion(), network.Name, err)
		}
		kind, own := bridge.SignedType(signed.GetType()), false
		switch kind {
		case bridge.SignedType_SIGNED_INDEXER_SET:
			named := &protocol.IndexerSet{}
			if err := proto.Unmarshal(signed.GetBody(), named); err != nil {
				t.Fatal(err)
			}
			own = bytes.Equal(named.GetSidecarId(), phoneId.Bytes()) && named.GetScope() == protocol.IndexerScope_INDEXER_SCOPE_NETWORK && named.GetStore() && !named.GetRetire()
		case bridge.SignedType_SIGNED_DELEGATION:
			delegation := &protocol.Delegation{}
			if err := proto.Unmarshal(signed.GetBody(), delegation); err != nil {
				t.Fatal(err)
			}
			own = bytes.Equal(delegation.GetForward().GetForwardSidecarId(), phoneId.Bytes())
		case bridge.SignedType_SIGNED_REPO_CREATE:
			// whose it is, its signer says
			own = true
		}
		taken[kind] += 1
		if !own || !bytes.Equal(signed.GetSignerId(), phoneId.Bytes()) || 1 < taken[kind] {
			t.Fatalf("while %s's storage moved home api took a %s of %x, not only the phone's word that it holds the store, one Delegation to its VPN component and one repo of its own", network.Name, kind, signed.GetSignerId())
		}
	}
	if taken[bridge.SignedType_SIGNED_INDEXER_SET] != 1 {
		t.Fatalf("%s's log at api does not name the phone as the store's holder before the phone took it over", network.Name)
	}
	return read.Tip
}

// Brings a network's storage home on the app's page, as a person does: the page offers the phone they hold, they start it,
// and go on where it shows what it found. root is their sign-in to the account, which the page is shown to. Answers the move
// once it is done.
func bringUserStorageHome(ctx context.Context, t testing.TB, phone *userSdkPhone, root string, who string) (done *sdk.SidecarMigration) {
	t.Helper()
	if offered := home4Migrations(ctx, t, phone.app); offered.Len() != 0 {
		t.Fatalf("%s moves a storage that our servers may keep before anybody asked: %+v", who, offered.Get(0))
	}
	account, signOut := openUserSdkAccountApi(ctx, t, phone.space, root)
	defer signOut()
	// the phone is on Wi-Fi, as its app says at its start (SidecarAppHost.SetMetered): on mobile data, or where nothing was said,
	// the page has its person wait or press for it
	phone.app.Core().SetMetered(false)
	page := phone.app.OpenStorageMoveViewController(account)
	defer page.Close()
	page.LookForHome()
	page.Start()
	var snapshot *sdk.SidecarStorageMoveSnapshot
	defer func() {
		if t.Failed() && snapshot != nil {
			t.Logf("%s's page shows %+v, read as %+v, with the notice %q %q", who, snapshot.Move, snapshot.Read, snapshot.NoticeId, snapshot.NoticeText)
		}
	}()
	offered := false
	awaitPassiveVaultWithinT3(t, ctx, 3*time.Minute, who+" to bring the storage home", func(ctx context.Context) (bool, error) {
		snapshot = page.GetSnapshot()
		move := snapshot.Move
		if move == nil || snapshot.ActId != sdk.SidecarStorageMoveActNone {
			return false, nil
		}
		switch move.StepId {
		case sdk.SidecarStorageMoveStepOffer:
			if !move.CanStart {
				return false, nil
			}
			if move.DirectionId != sdk.SidecarStorageMoveDirectionHome || move.From == nil || move.From.StoreId != sdk.SidecarStorageStoreHosted || move.To == nil || !move.To.ThisDevice {
				t.Fatalf("%s offers %+v from %+v to %+v, not the move home", who, move, move.From, move.To)
			}
			offered = true
			page.Press(move.PlanVersion, move.Key, sdk.SidecarStorageActionStart)
		case sdk.SidecarStorageMoveStepReview:
			// the page shows what the move found it will carry, and the person goes on
			if move.CanStart {
				page.Press(move.PlanVersion, move.Key, sdk.SidecarStorageActionStart)
			}
		case sdk.SidecarStorageMoveStepClash, sdk.SidecarStorageMoveStepLost, sdk.SidecarStorageMoveStepFailed:
			t.Fatalf("%s's move home is at %s: %s %q", who, move.StepId, move.ErrorId, move.ErrorText)
		case sdk.SidecarStorageMoveStepDone:
			migrations := home4Migrations(ctx, t, phone.app)
			if !offered || migrations.Len() != 1 {
				t.Fatalf("%s's page says that the storage is home, offered %t, of %d moves", who, offered, migrations.Len())
			}
			done = migrations.Get(0)
			return done.State == string(sidecar.SidecarMigrationDone), nil
		}
		return false, nil
	})
	if done.Reason != string(sidecar.SidecarMigrationDowngrade) || done.Source != string(sidecar.StorageModeHosted) || !done.Driver {
		t.Fatalf("%s made the move %+v, not the hosted copy's move home", who, done)
	}
	return done
}

// The network's storage came home today by the world's clock too, which the devices do not share. No day counts for what
// was with our servers any more, and once every repo has left them, what they still keep has the days of the plan's end
// again, all of them from the move on. Where Pro goes on, they count from the worker's look that finds everything home.
func (self *userHome8Journey) requireMovedWindow(ctx context.Context, network *userHome8Network, kind string, days int) {
	t := self.t
	t.Helper()
	moved := self.clock.Now().UTC().Truncate(time.Millisecond)
	server.Tx(ctx, func(tx server.PgTx) {
		model.Testing_SetNetworkLogMovedInTx(ctx, tx, network.NetworkId, moved)
	})
	self.requireNoPlanEnd(ctx, network)
	for {
		self.pass(ctx)
		grace, err := model.GetNetworkDowngradeGrace(ctx, network.NetworkId)
		if err != nil {
			t.Fatal(err)
		}
		if grace != nil {
			break
		}
		next := self.jobs.nextRun()
		// the worker asks the store why the plan ended within a day of the move alone
		if !next.Before(moved.Add(24 * time.Hour)) {
			t.Fatalf("a day after %s moved home no window stands for what is left of the old storage", network.Name)
		}
		self.clock.advanceTo(next)
		self.jobs.run(ctx)
	}
	if kind == model.NetworkDowngradeGraceKindChange {
		moved = self.looked
	}
	self.requireGrace(ctx, network, kind, moved.AddDate(0, 0, days))
	self.requireNoPlanEnd(ctx, network)
	self.requireMails(ctx)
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
	if status.Mode != string(sidecar.StorageModeNetwork) || !status.HolderThis || status.Full {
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
// and it is a Community network. No day counts for them, no notice goes out, every hour is charged and 30 days of them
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
		// the Team's own plan stores nothing either, so the credit pays for every byte (newUserTierStorageWorld), from the
		// first one on
		teamSettings.SidecarLimits["storage"] = 0
		team, err := world.AddTeamNetwork(ctx, teamSettings)
		if err != nil {
			t.Fatal(err)
		}
		networkId := team.NetworkId
		const bought = 20 * computeLedgerCredit
		world.credit(ctx, networkId, computemodel.ComputeLotKindPurchase, bought)
		world.awaitCredited(ctx, networkId)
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
		awaitWorldRepoKeys(t, ctx, world.World, team.WorldNetwork, repoId)
		if _, err := worldKeysAwaitGeneration(ctx, ben.Devices()[0], repoId, 1, defaultWorldKeysSettings()); err != nil {
			t.Fatalf("Ben's device receives the shared repo's key: %v", err)
		}
		teamLimits := requireUserHomeDowngradeLimits(ctx, t, world.World, ben.Devices()[0], model.NetworkTierTeam)
		library := world.write(ctx, ana.laptop, repoId, "library", 1, 8)
		noteText := closing.currentCapture().CanaryText("library note")
		requireUserHomeDowngradeWrite(ctx, t, userHomeDowngradeRepo(t, ana.laptop, repoId), "note.txt", noteText)
		world.scale(world.count(ctx, networkId), 41)
		journey := newUserHome8Journey(ctx, t, world.World, closing)
		defer journey.jobs.close()
		defer model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{MoveHome: true})()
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
			journey.requireNoPlanEnd(ctx, network)
			if sent := len(journey.mailbox.mails); sent != 0 {
				t.Fatalf("%s: %d people were told of a deletion", step, sent)
			}
			if state := ana.laptop.Sidecar().StorageStatus(); state.GraceKind != "" || !state.GraceEnd.IsZero() || state.PlanEnd != nil {
				t.Fatalf("%s: Ana's laptop shows a %q window to %s, and after the plan %+v", step, state.GraceKind, state.GraceEnd, state.PlanEnd)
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

// HOME-8's suspended account: acme's credits are spent while its plan still runs. The hosted store is read-only, and
// nothing of it goes however long that lasts: no day is set, and nobody is told one. Then the plan ends too. The files have
// 90 days from there, told at once and again 30, 14, 7 and 1 days ahead. The worker then takes the content alone: the
// network's configuration and its keys, its signed log to the same position, and its plan's record stay, what is left is
// counted, and a new phone joins by them.
// TIER-19 and TIER-25 hold the money of a suspended store, the top-up that ends it, and who is told in a Team.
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
		// an hour of the worker's for each of more than 37 days, and the days after them
		settings.CaseTimeout = 8 * time.Minute
		settings.Configure = func(worldSettings *WorldSettings) {
			closing.join(worldSettings)
			worldSettings.SidecarYamlLines = append(worldSettings.SidecarYamlLines, "  downgrade_grace: {mode: on}")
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

		// 1. Read-only from now, and no day named: the plan still runs. The app also reads the balance for itself as the
		// suspension reaches it, so the screen has it from the newer read.
		var shown *sidecar.ComputeBalance
		if err := controlPlaneAwait(ctx, 10*time.Second, 200*time.Millisecond, func() (bool, error) {
			shown = world.appBalance(acme.phone.app)
			return shown.State == sidecar.ComputeAccountStateSuspended, nil
		}); err != nil {
			t.Fatalf("with nothing left to spend the app shows %+v, held %+v: %v", shown, shown.StorageReserve, err)
		}
		if warning := world.appStorageWarning(acme.phone.app); warning != nil || shown.StorageDeleteTime != nil || shown.BalanceNanoUsd != 0 {
			t.Fatalf("the app names a day for the files of a plan that runs: %+v, %+v", shown, warning)
		}
		closing.Screens().Showed("phone", "balance", fmt.Sprintf("%s, %s credits", shown.State, userTierStorageCredits(shown.BalanceNanoUsd)))
		closing.Screens().Says("phone", "balance", "suspended, 0.00 credits")
		acme.checkReadOnly(ctx, libraryId, library[0])
		if read := userFindRead(ctx, t, acme.phone.app.GetEvs(), userHome8SdkId(t, libraryId), "note.txt", 0); string(read.Data) != noteText {
			t.Fatalf("the phone reads %d bytes of the suspended store's note", len(read.Data))
		}
		closing.Screens().Showed("phone", "note.txt", noteText)
		configId, err := gkmConcurrencyConfigRepoId(acme.laptop)
		if err != nil {
			t.Fatal(err)
		}

		// 2. More than the 30 days that its reserve pays, and nothing goes and nobody is told anything, since the plan runs.
		planEnd := newUserTierPlanEnd(world, acme, mailbox)
		planEnd.files = map[sidecar.Id][]string{libraryId: library}
		if end := world.runDown(ctx, acme, jobs, planEnd, balance.reserveNanoUsd, deletedAt, 0); end.leftNanoUsd != 0 || planEnd.rounds != 0 {
			t.Fatalf("the reserve's 30 days left %d nano-USD of it, and started %d times of days for the files", end.leftNanoUsd, planEnd.rounds)
		}
		if state := jobs.repo(ctx, networkId, libraryId).GetState(); state != protocol.EvsRepoState_EVS_REPO_ACTIVE {
			t.Fatalf("while the plan runs the suspended store holds the repo as %s", state)
		}
		acme.checkReadOnly(ctx, libraryId, library[0])

		// 3. The plan ends, and the files have their 90 days from now. What the devices file by themselves is in the log
		// before the case holds the log to where it stands.
		planEnd.endPlans(ctx)
		planEnd.pass(ctx)
		awaitWorldMemberVault(ctx, t, acme.laptop.Follower(), acme.network.MemberId())
		tip, err := model.ConfigTip(ctx, networkId)
		if err != nil || tip == nil {
			t.Fatalf("api's log of the suspended network: %v, %v", tip, err)
		}
		plan, stored := model.GetNetworkStoragePlan(ctx, networkId), world.stored(ctx, networkId)
		planEnd.runOut(ctx, jobs)
		if !slices.Equal(planEnd.toldDays, []int{90, 30, 14, 7, 1}) || planEnd.rounds != 1 {
			t.Fatalf("the notices came %v days ahead, in %d times of days", planEnd.toldDays, planEnd.rounds)
		}
		if run.Chaos {
			if err := world.Restart(WorldBlockEvs); err != nil {
				t.Fatal(err)
			}
			run.AddFaults(1)
		}

		// 4. The content went, and nothing else did.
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
		since := userHome8Statements(t, acme.laptop.Follower().Client(), tip.GetVersion())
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
		if warning := world.appStorageWarning(acme.phone.app); warning != nil {
			t.Fatalf("with its content gone the app warns of %d days", warning.DaysLeft)
		}

		// 5. A new phone joins by the configuration and the keys that stayed, and the log goes on from where it was.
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
