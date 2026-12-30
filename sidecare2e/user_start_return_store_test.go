//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// START-6 on Community: a device comes back to a network whose store is on a NAS.

package sidecare2e

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computer"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"google.golang.org/protobuf/proto"
)

// Cleo's own network, which a store on her NAS holds, with her phone and her laptop in it and a repo of notes.
type userStart6Store struct {
	world  *userOffWorld
	phone  *sidecar.Sidecar
	config *sidecar.ConfigClient
	repo   *sidecar.EvsRepo
	on     *userStart6Laptop
	// what the store held at the last mark
	markedPosition uint64
	markedRefs     userStart6Refs
}

// Opens the world of a Community account on release: a NAS that holds the network, a phone, and a laptop with a clone.
func openUserStart6Store(ctx context.Context, t testing.TB, world *userOffWorld, args *computer.Args) *userStart6Store {
	t.Helper()
	world.SignUp(ctx, t)
	world.OpenDevices(ctx, t)
	phone := world.Phone.app
	self := &userStart6Store{world: world, phone: phone.Core(), config: phone.Core().ConfigFollower().Client()}
	self.on = &userStart6Laptop{userOffComputer: world.LayOut(t, userVariantLaptop, computetest.FakeInstallByScript, args)}
	updInstall(ctx, t, self.on.userOffComputer, computer.SudoFree)
	self.on.SignIn(ctx, t)
	self.on.RequireWordsOffered(t, self.on.SignedIn)
	self.on.AwaitStorage(ctx, t, sidecar.StorageModeIsland)
	self.on.joinNas(ctx, t)
	made, err := sdk.ParseId(userVariantResult(ctx, t, "create a repo", func(callback sdk.SidecarResultCallback) {
		phone.GetEvs().CreateRepo("general", "notes", false, callback)
	}))
	if err != nil {
		t.Fatal(err)
	}
	granted := world.Grant(ctx, t, made, world.Network.MemberId(), protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
	self.repo = self.phone.EvsClient().Repo(sidecar.Id(made.Bytes()))
	self.on.awaitPosition(ctx, t, granted)
	self.on.startNotes(ctx, t, self.repo.RepoId())
	return self
}

// The settings of a Community world whose computers keep one pass.
func userStart6StoreSettings() *userVariantSettings {
	settings := DefaultUserVariantSettings(userVariantStore)
	settings.Pass, settings.Ingress.CertificateLifetime = userStart6OldPass, 3*24*time.Hour
	return settings
}

// What the store holds as the phone sees it: where the log stands, and how far each ref of the notes has come.
func (self *userStart6Store) holds(ctx context.Context, t testing.TB) (uint64, userStart6Refs) {
	t.Helper()
	var refs userStart6Refs
	awaitPassiveVaultWithinT3(t, ctx, userHome5RedialLimit, "the phone to reach the store", func(ctx context.Context) (bool, error) {
		listed, err := userStart6RefsOf(ctx, self.repo)
		refs = listed
		return err == nil, nil
	})
	if err := self.config.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	return self.config.Pin().GetVersion(), refs
}

// Remembers what the store holds, for quiet. What the laptop sends it is sealed on the way, so its sends show only here.
func (self *userStart6Store) mark(ctx context.Context, t testing.TB) {
	t.Helper()
	self.markedPosition, self.markedRefs = self.holds(ctx, t)
}

// Holds that the laptop has pushed nothing and signed nothing in the log since the mark. Another device may write
// meanwhile, as the phone does when its app makes Cleo's vault, and as whichever indexes the notes does.
func (self *userStart6Store) quiet(ctx context.Context, t testing.TB, when string) {
	t.Helper()
	position, refs := self.holds(ctx, t)
	draftRef := string(sidecar.EvsOwnedRefName(self.on.Binding.SidecarId, "draft"))
	if pushes, err := userStart6PushesBy(ctx, self.repo, self.on.Binding.SidecarId, refs, self.markedRefs, draftRef); err != nil || len(pushes) != 0 {
		t.Errorf("%s the store holds what the laptop pushed since: %q, %v\nthe laptop's log:\n%s", when, pushes, err, updService(self.on.userOffComputer, "", "log"))
	}
	entries := self.config.BridgeEntries(self.markedPosition+1, position)
	if uint64(len(entries)) != position-self.markedPosition {
		t.Fatalf("%s the phone keeps %d entries of the log from %d to %d", when, len(entries), self.markedPosition+1, position)
	}
	for _, each := range entries {
		entry, signed := &bridge.AuthEntry{}, &bridge.Signed{}
		if err := proto.Unmarshal(each.EntryBytes, entry); err != nil {
			t.Fatal(err)
		}
		if entry.GetKind() != bridge.AuthEntryKindStatement {
			continue
		}
		if err := proto.Unmarshal(entry.GetBody(), signed); err != nil {
			t.Fatal(err)
		}
		if bytes.Equal(signed.GetSignerId(), self.on.Binding.SidecarId.Bytes()) {
			t.Errorf("%s the laptop signed the log's entry %d", when, each.N)
		}
	}
}

// Rotates the notes' key on the NAS and has the phone write a file sealed with the new one. Answers the key's generation.
func (self *userStart6Store) rotateAndWrite(ctx context.Context, t testing.TB, path string, content string) uint64 {
	t.Helper()
	output, err := self.world.Nas.run(ctx, "keys", "rotate", self.repo.RepoId().String())
	var generation uint64
	_, after, found := strings.Cut(output, "generation ")
	if _, scanErr := fmt.Sscanf(after, "%d", &generation); err != nil || !found || scanErr != nil {
		t.Fatalf("ur keys rotate on the NAS: %v, %v\n%s", err, scanErr, output)
	}
	userRecoveryWait(ctx, t, "the notes' new key on the phone", func() (bool, error) {
		return self.phone.GkmHeldKey(self.repo.RepoId(), generation) != nil, nil
	})
	if _, err := self.repo.Write(ctx, &sidecar.EvsWriteArgs{
		RefName: []byte(userStart6AwayRef), Path: path, Content: strings.NewReader(content), Size: int64(len(content)),
	}); err != nil {
		t.Fatalf("write %s on the phone: %v", path, err)
	}
	return generation
}

// Takes a device out of the network, in a terminal on the NAS. That came by an auth key, so api takes no removal from it: it
// says that the device is still signed in, and Cleo ends that with her own sign-in (DESIGN 7.10, owner decision 1592).
func (self *userStart6Store) revoke(ctx context.Context, t testing.TB, sidecarId sidecar.Id, clientId sidecar.Id) {
	t.Helper()
	revoking := self.world.Nas.Revoke(ctx, t, sidecarId.String(), time.Time{})
	revoking.Await("Revoke it?")
	revoking.Answer("yes")
	if words := revoking.Finish(); !strings.Contains(words, userRevokedStaysSignedIn) {
		t.Errorf("the NAS says of the removed device's sign-in: %q", words)
	}
	removeUserSignIn(ctx, t, self.world.userVariantWorld, server.Id(clientId))
}

// Switches the NAS off and on, on a chaos run.
func (self *userStart6Store) cut(ctx context.Context, t testing.TB, run *userVariantRun) {
	t.Helper()
	if !run.Chaos {
		return
	}
	self.world.Nas.Stop()
	self.world.startNas(ctx, t)
	run.AddFaults(1)
}

// The network of the case at its close, with the devices named beside the three it opened with. Its log holds what set it
// up and then the statements named.
func (self *userStart6Store) atClose(ctx context.Context, t testing.TB, written int, others map[sidecar.Id]string, statements ...string) *caseNetwork {
	t.Helper()
	if tip := self.world.HostedTip(ctx, t); tip != 0 {
		t.Errorf("api holds a log of Cleo's network to %d", tip)
	}
	if calls := slices.Concat(self.world.Ingress.Calls("", "evs", ""), self.world.Ingress.Calls("", "gkm", "")); len(calls) != 0 {
		t.Errorf("a Community network's content went to the hosted services: %+v", calls)
	}
	names := map[sidecar.Id]string{
		self.world.Nas.Binding.SidecarId: "Cleo's NAS", self.phone.Identity().SidecarId: "Cleo's phone", self.on.Binding.SidecarId: "Cleo's laptop",
	}
	maps.Copy(names, others)
	return &caseNetwork{
		network: self.world.Network, client: self.config, community: true, deviceNames: names,
		files: []*caseRepoFile{{repo: self.repo, path: userStart6SharedPath, versions: []*caseFileWrite{{deviceName: "Cleo's laptop", byteCount: written}}}},
		statements: append([]string{
			"indexer_set by Cleo's NAS", "sidecar_admit by Cleo's NAS", "sidecar_admit by Cleo's NAS", "repo_create by Cleo's phone", "repo_grant by Cleo's phone",
		}, statements...),
	}
}

// START-6 on Community: the network is Cleo's own and her NAS holds it. Nobody else can be in such a network, so the
// ones that join and leave it while the laptop is closed are devices of hers. The NAS gives the log its time, and a NAS
// whose clock ran a month ahead would itself be held, so what passes here is everything but the month.
func runUserStart6Store(t *testing.T, run *userVariantRun, kit *releaseKit, old *computetest.FakeRelease, next *computetest.FakeRelease, backups string, closing *caseClose) {
	t.Helper()
	e2eTestEnv().Run(t, func(outer testing.TB) {
		tb := &inst1Scope{TB: outer}
		defer tb.close()
		world := newUserOffWorld(t, tb, kit, old, userStart6StoreSettings())
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		defer func() {
			if tb.Failed() {
				tb.Logf("the NAS's daemon:\n%s", world.Nas.recentLog())
			}
		}()
		home := openUserStart6Store(ctx, tb, world, &computer.Args{ClockMoves: true})
		on := home.on

		// the laptop before the trip: one note the NAS holds, and one edit made while the NAS was off
		const draftPath, draft = "draft.txt", "Cleo's draft from the train\n"
		draftRef := sidecar.EvsOwnedRefName(on.Binding.SidecarId, "draft")
		home.mark(ctx, tb)
		world.Nas.Stop()
		on.commit(ctx, tb, draftPath, draft, "Keep the draft")
		on.git(ctx, tb, 0, "push", "--quiet", "origin", "HEAD:refs/heads/"+string(draftRef))
		on.unit(ctx, tb, "stop")
		world.startNas(ctx, tb)
		home.quiet(ctx, tb, "after the laptop closed")

		// 1. while it is closed a tablet joins and leaves, the notes' key turns twice, the policy changes, a new feature is on
		oldTablet := world.AddPhone(ctx, tb).app.Core().Identity()
		oldTabletId := oldTablet.SidecarId
		// once it is out no contract is signed for it, which the NAS and the phone may find with something left to send it,
		// each on the three sequences it holds to a peer, for what it asks, what it answers and its session's own controls,
		// and a second time on the one that asks, whose handshake needs it (expectUserStart4Unsent)
		const sequenceEnds = 4
		for who, sender := range map[string]sidecar.Id{"the NAS": world.Nas.Binding.ClientId, "the phone": home.phone.Identity().ClientId} {
			if err := closing.Surprises().Expect(who+" still had something to send the tablet that left", sidecartest.CaseSurpriseError,
				`\[s\]`+sender.String()+`->\[\]\.\.\.`+oldTablet.ClientId.String()+` s\([0-9a-f-]+\) exit could not create contract\.$`, 0, sequenceEnds); err != nil {
				tb.Fatal(err)
			}
		}
		// the laptop's daemon is stopped and started and its clock set while it speaks with the NAS, which stays on and gives
		// up after a minute on what it has only the later part of
		if err := closing.Surprises().Expect("the laptop stopped in the middle of what it was sending the NAS", sidecartest.CaseSurpriseError,
			`\[r\]`+world.Nas.Binding.ClientId.String()+`<-`+on.Binding.ClientId.String()+` s\([0-9a-f-]+\) exit gap timeout expected=0 `, 0, 2); err != nil {
			tb.Fatal(err)
		}
		away := map[string]string{"meeting-1.txt": "Notes of the first meeting Cleo missed\n", "meeting-2.txt": "Notes of the second meeting Cleo missed\n"}
		first := home.rotateAndWrite(ctx, tb, "meeting-1.txt", away["meeting-1.txt"])
		home.revoke(ctx, tb, oldTabletId, oldTablet.ClientId)
		world.savePolicy(ctx, tb, []byte(userVariantCommunityPolicy(tb, userStart7Policy(tb))))
		if last := home.rotateAndWrite(ctx, tb, "meeting-2.txt", away["meeting-2.txt"]); last <= first {
			tb.Fatalf("the notes' key went from generation %d to %d", first, last)
		}
		before, _ := home.holds(ctx, tb)
		turnOnUserStart6Feature(ctx, tb, home.phone, world.NetworkId())
		tablet := world.newApp(ctx, tb)
		enrollUserSdkPhone(ctx, tb, tablet)
		tabletId := tablet.app.Core().Identity().SidecarId
		kit.promote(t, next)

		home.mark(ctx, tb)
		back := &userStart6Back{
			world: world, on: on, closing: closing, next: next, backups: backups, mode: sidecar.StorageModeNetwork,
			repo: home.repo, draftRef: draftRef, draftPath: draftPath, draft: draft, away: away, before: before, tabletId: tabletId,
			admitted: func() bool {
				home.holds(ctx, tb)
				return home.config.VerifiedState().SidecarRow(tabletId) != nil
			},
			quiet: func(when string) { home.quiet(ctx, tb, when) },
			cut:   func() { home.cut(ctx, tb, run) },
		}
		back.open(ctx, tb)
		releaseKitDiscard(t, on.FakeReleaseComputer)

		if row := home.config.VerifiedState().SidecarRow(oldTabletId); row == nil || row.GetRevokedAt() == 0 {
			tb.Errorf("the tablet that left still stands: %+v", row)
		}
		written := closeUserStart6Notes(closing, world.World, "Cleo's phone", home.repo,
			&userStart6Note{kind: "shared notes", path: userStart6SharedPath, content: userStart6Shared},
			&userStart6Note{kind: "draft", path: draftPath, content: draft, ref: string(draftRef)},
			&userStart6Note{kind: "first meeting", path: "meeting-1.txt", content: away["meeting-1.txt"], ref: userStart6AwayRef},
			&userStart6Note{kind: "second meeting", path: "meeting-2.txt", content: away["meeting-2.txt"], ref: userStart6AwayRef},
		)
		closing.expect(home.atClose(ctx, tb, written, map[sidecar.Id]string{oldTabletId: "Cleo's old tablet", tabletId: "Cleo's tablet"},
			"sidecar_admit by Cleo's NAS", "sidecar_revoke by Cleo's NAS", "sidecar_admit by Cleo's laptop"))
		closing.finish(ctx, tb)
	})
	run.Complete()
}

// Joins the computer to the store on the NAS, a terminal open on each: both show one number, and each gets its yes.
func (self *userOffComputer) joinNas(ctx context.Context, t testing.TB) {
	t.Helper()
	joining := self.Open(ctx, t, "ur", "storage", "join")
	self.Expect(ctx, t, joining, "[y/N] ")
	screen := joining.Screen()
	named := userVariantApproveLine.FindStringSubmatch(screen)
	if named == nil || named[1] != self.Binding.SidecarId.String() {
		t.Fatalf("the %s's join does not name the command for the NAS: %q", self.Name, screen)
	}
	approving, number := self.World.previewAdmission(ctx, t, named[1])
	if shown := userVariantNumber(t, screen); shown != number {
		t.Fatalf("the %s shows %s and the NAS %s", self.Name, shown, number)
	}
	approving.Answer("yes")
	approving.Finish()
	self.Type(t, joining, "yes")
	self.Finish(ctx, t, joining, 0)
	self.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
}

// Switches the NAS on again, whose key file opens its keychain whatever the laptop's pass became.
func (self *userOffWorld) startNas(ctx context.Context, t testing.TB) {
	t.Helper()
	self.Nas.EndSpawned(ctx, t)
	self.Nas.Start(ctx, t)
	self.Nas.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
}
