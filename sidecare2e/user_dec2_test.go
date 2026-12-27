//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DEC-2 (QD-1767): signing out of the account closes the app's Sidecar and keeps the device in its network. Only Sign
// out on the device's own row, confirmed after it says what would be lost, logs the Sidecar out. Dana's phone on a
// hosted plan has a second phone beside it that lists her devices. On Community her phone's island holds the only copy
// of her notes, which that row names before it lets her go on.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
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

// What the app shows on the device's own row before it asks for the confirmation.
type userDecSignOut struct {
	SidecarId  string               `json:"sidecar_id"`
	OnlyCopies []userDecSignOutRepo `json:"only_copies"`
	Queued     int                  `json:"queued"`
	OfferMove  bool                 `json:"offer_move"`
	Review     string               `json:"review"`
}

// A repo the row names, whose only copy the device holds.
type userDecSignOutRepo struct {
	RepoId string `json:"repo_id"`
	Kind   string `json:"kind"`
}

func (self *userDecSignOut) names(repoIds ...string) bool {
	named := []string{}
	for _, repo := range self.OnlyCopies {
		named = append(named, repo.RepoId)
	}
	slices.Sort(named)
	slices.Sort(repoIds)
	return slices.Equal(named, repoIds)
}

// The app's answer to a call that may refuse.
func userDecAnswer(ctx context.Context, t testing.TB, what string, call func(callback sdk.SidecarResultCallback)) *sdk.SidecarResult {
	t.Helper()
	answers := make(chan *sdk.SidecarResult, 1)
	call(s12SdkCallback(func(result *sdk.SidecarResult, err error) {
		if err != nil {
			result = &sdk.SidecarResult{Message: err.Error()}
		}
		answers <- result
	}))
	select {
	case result := <-answers:
		if result == nil {
			t.Fatalf("%s ended without an answer", what)
		}
		return result
	case <-ctx.Done():
		t.Fatalf("%s did not answer: %v", what, ctx.Err())
		return nil
	}
}

func reviewUserDecSignOut(ctx context.Context, t testing.TB, app *sdk.Sidecar) *userDecSignOut {
	t.Helper()
	result := userDecAnswer(ctx, t, "the sign-out's review", app.ReviewSignOut)
	review := &userDecSignOut{}
	if !result.Ok || json.Unmarshal([]byte(result.Value), review) != nil || review.Review == "" {
		t.Fatalf("the sign-out's review answered %+v", result)
	}
	if id := app.GetSidecarId(); id == nil || id.String() != review.SidecarId {
		t.Fatalf("the review is of another device than this one: %s", review.SidecarId)
	}
	return review
}

// Dana signs out of her account and in again: the app closes its Sidecar with the session's device, and the next
// session opens the same state under a new one. Nothing asks her to enroll, and the phone is the device it was.
func (self *userSdkPhone) signOutAndIn(ctx context.Context, t testing.TB, root string, meanwhile func()) {
	t.Helper()
	before := self.app.Core().Identity()
	if err := self.app.CloseAndWait(ctx); err != nil {
		t.Fatalf("sign out of the account: %v", err)
	}
	if err := self.device.CloseAndWait(ctx); err != nil {
		t.Fatalf("end the session's device: %v", err)
	}
	if meanwhile != nil {
		meanwhile()
	}
	self.device = signInUserSdkDevice(ctx, t, self.space, root)
	self.app = openUserSdkApp(t, self)
	s12SdkResult(ctx, t, "unlock after the sign-in", func(callback sdk.SidecarResultCallback) { self.app.Unlock("", callback) })
	awaitUserSdkState(ctx, t, self.app, sidecar.SidecarStateOnline, "")
	after := self.app.Core().Identity()
	if after == nil || after.SidecarId != before.SidecarId || after.ClientId != before.ClientId || after.Generation != before.Generation ||
		!bytes.Equal(after.IdentityPublicKey, before.IdentityPublicKey) {
		t.Fatalf("the phone signed in as another device: %+v, not %+v", after, before)
	}
	if _, err := self.app.Core().ConfigFollower().WaitStanding(ctx); err != nil {
		t.Fatalf("the phone signed in and its network does not stand: %v", err)
	}
}

// DEC-2 on a hosted plan, with the peer that lists the phone: the account's sign-out, then the device's own.
func TestE2eUserDec2(t *testing.T) {
	qualification := qualifyUserReview(t, "DEC-2", 2)
	closing := newCaseClose(t, "DEC-2", nil)
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, closing.join)
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()

		const note = "the boiler man comes on Tuesday"
		network, err := world.AddNetwork(ctx, "dana", 1, nil)
		if err != nil {
			t.Fatalf("open Dana's network: %v", err)
		}
		repoId, err := network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		if err != nil {
			t.Fatalf("open Dana's notes: %v", err)
		}
		phone := openUserDecPhone(ctx, t, space, network, "phone", &s12SdkKeyStore{values: map[string]string{}}, repoId, note)
		defer func() { phone.close(t) }()
		tablet := openUserDecPhone(ctx, t, space, network, "tablet", &s12SdkKeyStore{values: map[string]string{}}, repoId, note)
		defer func() { tablet.close(t) }()
		phone.write(ctx, t)
		dana := newCasePerson(closing, "dana", nil)
		phoneLine := func(state string) string { return casePersonDeviceLine(phone.sidecarId.String(), state, false) }
		tabletLine := casePersonDeviceLine(tablet.sidecarId.String(), sdk.SidecarDeviceLive, true)

		// 1. The account's sign-out leaves the phone a device of the network, while she is out and once she is back.
		root := session.NewByJwt(network.NetworkId, network.OwnerUserId, "dana", false, false).Testing_Sign()
		opened := func() {}
		phone.signOutAndIn(ctx, t, root, func() {
			if err := tablet.app.Core().ConfigFollower().Client().CatchUp(ctx); err != nil {
				t.Fatalf("the tablet reads its network while the phone is signed out: %v", err)
			}
			dana.sees(ctx, t, "tablet", "devices while the phone is signed out", casePersonDevices(tablet.app), phoneLine(sdk.SidecarDeviceLive), tabletLine)
			// api refuses the first thing the phone asks as the device it still is: it asks again, and is not enrolled anew
			opened = qualification.disturb(t, world, sidecart3.T3ApiFault{Status: http.StatusServiceUnavailable, Count: 1, Match: userAskedBy(phone.app.Core().Identity().ClientId)})
		})
		opened()
		phone.awaitKey(ctx, t)
		phone.read(ctx, t)
		dana.sees(ctx, t, "tablet", "devices after the sign-in", casePersonDevices(tablet.app), phoneLine(sdk.SidecarDeviceLive), tabletLine)

		// 2 and 3. The phone's own row. Its notes are on the hosted store, so nothing goes with it, and only her yes to
		// what it shows signs it out.
		review := reviewUserDecSignOut(ctx, t, phone.app)
		if review.OfferMove || !review.names() {
			t.Errorf("the phone's row says %+v would go with it, whose notes the hosted store keeps", review.OnlyCopies)
		}
		if result := userDecAnswer(ctx, t, "a sign-out nobody was shown", func(callback sdk.SidecarResultCallback) {
			phone.app.SignOutDevice("", false, callback)
		}); result.Ok || result.Code != sdk.SidecarSignOutChanged {
			t.Errorf("a sign-out with no review answered %+v", result)
		}
		phone.read(ctx, t)
		if qualification.falls() {
			// the sign-out is in the network's log and the phone hears nothing of it: it says that the sign-out is signed and
			// waits, and to do it again, which ends it. The log says so once
			over := qualification.put(t, world, userLostConfigDelta())
			result := userDecAnswer(ctx, t, "the sign-out whose answer was lost", func(callback sdk.SidecarResultCallback) {
				phone.app.SignOutDevice(review.Review, false, callback)
			})
			over()
			if result.Ok || result.Code != sdk.SidecarSignOutOffline {
				t.Fatalf("a sign-out that had no answer: %+v", result)
			}
		}
		if result := userDecAnswer(ctx, t, "the phone's sign-out", func(callback sdk.SidecarResultCallback) {
			phone.app.SignOutDevice(review.Review, false, callback)
		}); !result.Ok {
			t.Fatalf("the confirmed sign-out answered %+v", result)
		}
		awaitUserSdkState(ctx, t, phone.app, sidecar.SidecarStateUnenrolled, "")
		if phone.app.GetSidecarId() != nil {
			t.Error("the signed out phone still names its device")
		}
		if left := userDecFiles(t, phone.networkDirectory()); len(left) != 0 {
			t.Errorf("the signed out phone keeps %d files of the network", len(left))
		}
		dana.sees(ctx, t, "tablet", "devices", casePersonDevices(tablet.app), phoneLine(sdk.SidecarDeviceRevoked), tabletLine)
		tablet.read(ctx, t)
		// signed out is not suspended: opening the app again finds no device of hers to bring back
		phone.stop(ctx, t)
		phone.open(ctx, t, sidecar.SidecarStateUnenrolled, "")

		closing.Plant(world.T3().Net().Capture(), "note", note)
		closing.Screens().Reads("tablet", "note", func(ctx context.Context) (string, error) {
			var content strings.Builder
			_, err := tablet.app.Core().EvsClient().Repo(repoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: userDecNotePath, Fresh: true}, &content)
			return content.String(), err
		})
		closing.Screens().Says("tablet", "note", note)
		desktop, err := network.Owner().EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		closing.expect(&caseNetwork{
			network: network.T3Network, client: network.Owner().Follower().Client(),
			deviceNames: map[sidecar.Id]string{
				network.Owner().Sidecar().Identity().SidecarId: "desktop", phone.sidecarId: "phone", tablet.sidecarId: "tablet",
			},
			files: []*caseRepoFile{{repo: desktop.Repo(repoId), path: userDecNotePath, versions: []*caseFileWrite{{"phone", len(note)}}}},
			statements: []string{
				"repo_create by desktop", "repo_grant by desktop", "sidecar_admit by desktop", "sidecar_admit by desktop", "sidecar_revoke by phone",
			},
		})
		closing.finish(ctx, t)
		qualification.finish(t)
	})
}

// DEC-2 on Community: Dana's phone is an island, so its row names each repo that would go with it and offers to move
// them first. She cancels, and the phone and its notes are as they were.
func TestE2eUserDec2OnlyCopy(t *testing.T) {
	run := newUserVariantRun(t, "DEC-2", "default")
	closing := newCaseClose(t, "DEC-2", nil)
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultUserVariantSettings(userVariantIsland)
		settings.Configure = append(settings.Configure, closing.join)
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), settings.OpenTimeout)
		defer cancel()
		world.SignUp(ctx, t)
		world.OpenPhone(ctx, t)
		phone := world.Phone

		notes := map[string]string{"Household": "the spare fuse is behind the clock", "Garden": "the beans go in after the frost"}
		repoIds := map[string]*sdk.Id{}
		write := func(name string) {
			t.Helper()
			repoId, err := sdk.ParseId(userVariantResult(ctx, t, "make "+name, func(callback sdk.SidecarResultCallback) {
				phone.app.GetEvs().CreateRepo("general", name, false, callback)
			}))
			if err != nil {
				t.Fatal(err)
			}
			repoIds[name] = repoId
			s12SdkResult(ctx, t, "write a note", func(callback sdk.SidecarResultCallback) {
				phone.app.GetEvs().Write(repoId, userDecNotePath, []byte(notes[name]), "", callback)
			})
		}
		read := func() {
			t.Helper()
			for name, repoId := range repoIds {
				if file := userFindRead(ctx, t, phone.app.GetEvs(), repoId, userDecNotePath, 0); string(file.Data) != notes[name] {
					t.Fatalf("the phone reads %d bytes of %s that are not its note", len(file.Data), name)
				}
			}
		}
		write("Household")

		// 1. The account's sign-out takes nothing of the only copy.
		phone.signOutAndIn(ctx, t, world.Credential, nil)
		read()

		// 2. The row names the repo that is nowhere else, and offers the move before it asks.
		first := reviewUserDecSignOut(ctx, t, phone.app)
		if !first.OfferMove || !first.names(repoIds["Household"].String()) {
			t.Fatalf("the phone's row says %+v would go with it, not Household alone", first)
		}
		// a repo she makes while the warning is up is one it did not name, so her yes to it is no yes to that
		write("Garden")
		if result := userDecAnswer(ctx, t, "the outdated confirmation", func(callback sdk.SidecarResultCallback) {
			// her yes to losing the storage too, which is no yes to more than she was shown
			phone.app.SignOutDevice(first.Review, true, callback)
		}); result.Ok || result.Code != sdk.SidecarSignOutChanged {
			t.Fatalf("a confirmation of less than would be lost answered %+v", result)
		}
		read()
		second := reviewUserDecSignOut(ctx, t, phone.app)
		if !second.OfferMove || second.Review == first.Review || !second.names(repoIds["Household"].String(), repoIds["Garden"].String()) {
			t.Fatalf("the phone's row says %+v would go with it, not both repos", second)
		}
		shown := []string{}
		for _, repo := range second.OnlyCopies {
			shown = append(shown, repo.RepoId)
		}
		closing.Screens().Showed("phone", "what Sign out loses", strings.Join(shown, "\n"))
		closing.Screens().Says("phone", "what Sign out loses", repoIds["Household"].String(), repoIds["Garden"].String())

		// she cancels: nothing was asked of the phone, and it opens again with both repos
		identity := phone.app.Core().Identity()
		if err := phone.app.CloseAndWait(ctx); err != nil {
			t.Fatalf("close the app: %v", err)
		}
		// under chaos api refuses the phone, or loses its answers to it, as it opens again
		disturbed := run.Disturb(t, world.World, 0, 1, sidecart3.T3ApiFault{Status: run.faultStatus(1), Count: 2, Match: userAskedBy(identity.ClientId)})
		phone.app = openUserSdkApp(t, phone)
		s12SdkResult(ctx, t, "unlock", func(callback sdk.SidecarResultCallback) { phone.app.Unlock("", callback) })
		awaitUserSdkState(ctx, t, phone.app, sidecar.SidecarStateOnline, "")
		world.StandPhone(ctx, t)
		disturbed()
		if reopened := phone.app.Core().Identity(); reopened == nil || reopened.SidecarId != identity.SidecarId || reopened.Generation != identity.Generation {
			t.Fatal("the reopened phone is another device")
		}
		read()

		core := phone.app.Core()
		files := []*caseRepoFile{}
		capture := closing.currentCapture()
		for name, repoId := range repoIds {
			closing.Plant(capture, name+"'s note", notes[name])
			closing.Screens().Reads("phone", name+"'s note", func(ctx context.Context) (string, error) {
				return string(userFindRead(ctx, t, phone.app.GetEvs(), repoId, userDecNotePath, 0).Data), nil
			})
			closing.Screens().Says("phone", name+"'s note", notes[name])
			files = append(files, &caseRepoFile{
				repo: core.EvsClient().Repo(sidecar.Id(repoId.Bytes())), path: userDecNotePath, versions: []*caseFileWrite{{"phone", len(notes[name])}},
			})
		}
		closing.expect(&caseNetwork{
			network: world.Network, client: core.ConfigFollower().Client(), community: true,
			deviceNames: map[sidecar.Id]string{identity.SidecarId: "phone"}, files: files,
			statements: []string{"repo_create by phone", "repo_create by phone"},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// DEC-2's step 3: Dana takes the offer. She picks her NAS as the store indexer, the phone joins it, and her only copy
// moves there in the app. The phone's row then has nothing to name, she signs it out for good, and the note and its
// history open on her laptop, whose log no longer admits the phone.
func TestE2eUserDec2MovedCopy(t *testing.T) {
	run := newUserVariantRun(t, "DEC-2", "default")
	closing := newCaseClose(t, "DEC-2", nil)
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := home3Settings()
		settings.Configure = append(settings.Configure, closing.join)
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		world.SignUp(ctx, t)
		openHome3Islands(ctx, t, world)
		laptop, phone := world.Laptop, world.Phone
		defer func() {
			if t.Failed() {
				t.Logf("%s", laptop.recentLogs())
			}
		}()
		repoId, err := sdk.ParseId(userVariantResult(ctx, t, "create a repo", func(callback sdk.SidecarResultCallback) {
			phone.app.GetEvs().CreateRepo("general", privacy.Canary("the phone's repo name"), false, callback)
		}))
		if err != nil {
			t.Fatal(err)
		}
		world.Grant(ctx, t, repoId, world.Network.MemberId(), protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		store := &home3Store{world: world, laptop: laptop, repoId: repoId}
		first := privacy.Canary("the phone's first note") + "\n"
		store.save(ctx, t, userDecNotePath, first)
		second := privacy.Canary("the phone's second note") + "\n"
		store.save(ctx, t, userDecNotePath, second)

		// the row names the only copy and offers the move, which she takes. Her app makes its vault in its own time, and
		// the row names that too only until the store can say that it holds nothing
		var before *userDecSignOut
		awaitPassiveVaultT3(t, ctx, "the phone's row to name its repo alone", func(ctx context.Context) (bool, error) {
			before = reviewUserDecSignOut(ctx, t, phone.app)
			if !before.OfferMove || !slices.ContainsFunc(before.OnlyCopies, func(repo userDecSignOutRepo) bool { return repo.RepoId == repoId.String() }) {
				t.Fatalf("the phone's row says %+v would go with it, not its repo", before)
			}
			return before.names(repoId.String()), nil
		})
		const loses = "what Sign out loses"
		closing.Screens().Showed("phone", loses, before.OnlyCopies[0].RepoId)
		closing.Screens().Says("phone", loses, repoId.String())
		closing.Screens().Showed("phone", "the first note", first)
		closing.settings.Privacy.UnshownKindReasons["the phone's repo name"] = "the row that asks her names a repo by its id"
		designateHome3Nas(ctx, t, world)
		world.JoinNative(ctx, t, laptop)
		joinHome3Phone(ctx, t, world)
		laptop.AwaitConfig(ctx, t, world.NameDevice(ctx, t, world.Nas.Binding.SidecarId, "nas"))
		awaitHome3Waiting(ctx, t, phone.app, "phone")
		// joined, with the copy not moved yet, the row still names it, so her yes to the old one is no yes
		if waiting := reviewUserDecSignOut(ctx, t, phone.app); !waiting.names(repoId.String()) {
			t.Fatalf("the row names %+v while the only copy waits to move", waiting)
		}
		if migration := moveFeatApp(ctx, t, phone.app, "phone"); !featMoved(migration, repoId) {
			t.Fatalf("the phone's move ended as %+v", migration)
		}
		store.awaitOpen(ctx, t, phone.app, userDecNotePath, second)
		store.awaitRead(ctx, t, laptop, userDecNotePath, second)

		// nothing is only here any more, and she signs the phone out
		after := reviewUserDecSignOut(ctx, t, phone.app)
		if after.OfferMove || len(after.OnlyCopies) != 0 || after.Review == before.Review {
			t.Fatalf("after the move the phone's row says %+v would go with it", after)
		}
		phoneId := phone.app.Core().Identity().SidecarId
		// under chaos api refuses what the phone tells it of this once, or loses its answer, and the phone is out all the same
		disturbed := run.Disturb(t, world.World, 0, 1, sidecart3.T3ApiFault{
			Method: http.MethodPost, Status: run.faultStatus(1), Count: 1, Match: userAskedBy(phone.app.Core().Identity().ClientId),
		})
		if result := userDecAnswer(ctx, t, "the sign-out", func(callback sdk.SidecarResultCallback) {
			phone.app.SignOutDevice(after.Review, false, callback)
		}); !result.Ok {
			t.Fatalf("the phone's sign-out answered %+v", result)
		}
		disturbed()
		if phone.app.Core().Identity() != nil {
			t.Fatal("the signed-out phone still holds its device")
		}

		// the moved copy opens, with both versions, and the network's log names the phone no more
		if file := store.awaitRead(ctx, t, laptop, userDecNotePath, second); file.Version != 2 {
			t.Errorf("the moved note is at version %d", file.Version)
		}
		awaitPassiveVaultWithinT3(t, ctx, home3Redial, "the laptop to list the phone as signed out", func(ctx context.Context) (bool, error) {
			words, err := laptop.run(ctx, "devices")
			closing.Screens().Showed(laptop.Name, "ur devices", words)
			return err == nil && slices.ContainsFunc(strings.Split(words, "\n"), func(line string) bool {
				return strings.Contains(line, phoneId.String()) && strings.Contains(line, sdk.SidecarDeviceRevoked)
			}), nil
		})
		third := "from the laptop\n"
		if answer := store.write(ctx, t, laptop, userDecNotePath, third, 2); answer != "written" {
			t.Errorf("a change on the laptop answered %q", answer)
		}
		// an agent wrote it, so an agent reads it as data
		if file := store.awaitRead(ctx, t, laptop, userDecNotePath, third); !file.fenced {
			t.Errorf("the agent's own change reads as a person's: %+v", file)
		}
		closing.Screens().Says(laptop.Name, "ur devices", phoneId.String(), sdk.SidecarDeviceRevoked)
		for text, version := range map[string]uint64{second: 2, third: 3} {
			closing.Screens().Showed(laptop.Name, fmt.Sprintf("the note at version %d", version), text)
			closing.Screens().Says(laptop.Name, fmt.Sprintf("the note at version %d", version), text)
		}
		store.serversHoldNothing(ctx, t)
		privacy.Check(ctx, t)
		// the only app of the case is signed out, and the store's files and its log are on the NAS's own disk
		closing.keepsItsOwnStore(world.Network, []sidecar.Id{world.Nas.Binding.SidecarId}, sidecar.Id(repoId.Bytes()))
		closing.leaveOut("the phone, the only device whose record the case could open, is signed out, and the laptop's `ur` reads the file's versions and the phone's end from the NAS",
			sidecartest.CaseCheckOnce, sidecartest.CaseCheckRecord)
		ledger := closing.transferLedger(world.Network)
		ledger.MovesNothing(sidecar.QuotaMeterEvs+" "+world.Network.Name, world.Network.Name)
		ledger.DrawsAtMost(sidecar.QuotaMeterRelay+" "+world.Network.Name, world.Network.Name, closing.settings.RelayMostByteCount)
		closing.finish(ctx, t)
		run.Complete()
	})
}
