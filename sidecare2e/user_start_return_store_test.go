//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computer"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// START-6 on Community: the network is Cleo's own and her NAS holds it. Nobody else can be in such a network, so the
// ones that join and leave it while the laptop is closed are devices of hers. The NAS gives the log its time, and a NAS
// whose clock ran a month ahead would itself be held, so what passes here is everything but the month.
func runUserStart6Store(t *testing.T, run *userVariantRun, kit *releaseKit, old *computetest.FakeRelease, next *computetest.FakeRelease, backups string, closing *caseClose) {
	t.Helper()
	e2eTestEnv().Run(t, func(outer testing.TB) {
		tb := &inst1Scope{TB: outer}
		defer tb.close()
		settings := DefaultUserVariantSettings(userVariantStore)
		settings.Pass, settings.Ingress.CertificateLifetime = userStart6OldPass, 3*24*time.Hour
		world := newUserOffWorld(t, tb, kit, old, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		world.SignUp(ctx, tb)
		world.OpenDevices(ctx, tb)
		phone := world.Phone.app
		core, config, networkId := phone.Core(), phone.Core().ConfigFollower().Client(), world.NetworkId()

		// the laptop before the trip: one note the NAS holds, and one edit made while the NAS was off
		on := &userStart6Laptop{userOffComputer: world.LayOut(tb, userVariantLaptop, computetest.FakeInstallByScript, &computer.Args{ClockMoves: true})}
		updInstall(ctx, tb, on.userOffComputer, computer.SudoFree)
		on.SignIn(ctx, tb)
		on.AwaitStorage(ctx, tb, sidecar.StorageModeIsland)
		on.joinNas(ctx, tb)
		made, err := sdk.ParseId(userVariantResult(ctx, tb, "create a repo", func(callback sdk.SidecarResultCallback) {
			phone.GetEvs().CreateRepo("general", "notes", false, callback)
		}))
		if err != nil {
			tb.Fatal(err)
		}
		granted := world.Grant(ctx, tb, made, world.Network.MemberId(), protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		repo := core.EvsClient().Repo(sidecar.Id(made.Bytes()))
		on.awaitPosition(ctx, tb, granted)
		on.startNotes(ctx, tb, repo.RepoId())
		const draftPath, draft = "draft.txt", "Cleo's draft from the train\n"
		draftRef := sidecar.EvsOwnedRefName(on.Binding.SidecarId, "draft")
		world.Nas.Stop()
		on.commit(ctx, tb, draftPath, draft, "Keep the draft")
		on.git(ctx, tb, 0, "push", "--quiet", "origin", "HEAD:refs/heads/"+string(draftRef))
		on.unit(ctx, tb, "stop")
		world.startNas(ctx, tb)
		requireRefs := func(when string, count int) {
			tb.Helper()
			var listing *sidecar.EvsRefsListing
			awaitPassiveVaultWithinT3(tb, ctx, userHome5RedialLimit, "the phone to reach the store "+when, func(ctx context.Context) (bool, error) {
				listed, err := repo.ListRefs(ctx, nil)
				listing = listed
				return err == nil, nil
			})
			if len(listing.Refs) != count {
				tb.Errorf("%s the store holds %d refs, not %d: %+v", when, len(listing.Refs), count, listing)
			}
		}
		requireRefs("before the laptop's draft reached it", 1)

		// 1. while it is closed a tablet joins and leaves, the notes' key turns twice, the policy changes, a new feature is on
		rotateAndWrite := func(path string, content string) uint64 {
			tb.Helper()
			output, err := world.Nas.run(ctx, "keys", "rotate", repo.RepoId().String())
			var generation uint64
			_, after, found := strings.Cut(output, "generation ")
			if _, scanErr := fmt.Sscanf(after, "%d", &generation); err != nil || !found || scanErr != nil {
				tb.Fatalf("ur keys rotate on the NAS: %v, %v\n%s", err, scanErr, output)
			}
			userRecoveryWait(ctx, tb, "the notes' new key on the phone", func() (bool, error) {
				return core.GkmHeldKey(repo.RepoId(), generation) != nil, nil
			})
			if _, err := repo.Write(ctx, &sidecar.EvsWriteArgs{
				RefName: []byte(userStart6AwayRef), Path: path, Content: strings.NewReader(content), Size: int64(len(content)),
			}); err != nil {
				tb.Fatalf("write %s on the phone: %v", path, err)
			}
			return generation
		}
		oldTablet := world.AddPhone(ctx, tb)
		oldTabletId := oldTablet.app.Core().Identity().SidecarId
		away := map[string]string{"meeting-1.txt": "Notes of the first meeting Cleo missed\n", "meeting-2.txt": "Notes of the second meeting Cleo missed\n"}
		first := rotateAndWrite("meeting-1.txt", away["meeting-1.txt"])
		revoking := world.Nas.Terminal(ctx, tb, "devices", "revoke", oldTabletId.String())
		revoking.Await("Revoke it?")
		revoking.Answer("yes")
		revoking.Finish()
		world.savePolicy(ctx, tb, []byte(userVariantCommunityPolicy(tb, userStart7Policy(tb))))
		if last := rotateAndWrite("meeting-2.txt", away["meeting-2.txt"]); last <= first {
			tb.Fatalf("the notes' key went from generation %d to %d", first, last)
		}
		if err := config.CatchUp(ctx); err != nil {
			tb.Fatal(err)
		}
		before := config.Pin().GetVersion()
		turnOnUserStart6Feature(ctx, tb, core, networkId)
		tablet := world.newApp(ctx, tb)
		enrollUserSdkPhone(ctx, tb, tablet)
		tabletId := tablet.app.Core().Identity().SidecarId
		kit.promote(t, next)

		admitted := func() bool {
			tb.Helper()
			if err := config.CatchUp(ctx); err != nil {
				tb.Fatal(err)
			}
			return config.VerifiedState().SidecarRow(tabletId) != nil
		}
		back := &userStart6Back{
			world: world, on: on, closing: closing, next: next, backups: backups, mode: sidecar.StorageModeNetwork,
			repo: repo, draftRef: draftRef, draftPath: draftPath, draft: draft, away: away, before: before, tabletId: tabletId, admitted: admitted,
			// what it signs goes to the NAS sealed; the close holds the log to its statements one by one
			quiet: func(when string) {
				requireRefs(when, 2)
				if admitted() {
					tb.Errorf("%s the laptop admitted Cleo's tablet", when)
				}
			},
			cut: func() {
				if !run.Chaos {
					return
				}
				world.Nas.Stop()
				// the NAS kept the pass it had
				pass := world.Settings.Pass
				world.Settings.Pass = userStart6OldPass
				world.startNas(ctx, tb)
				world.Settings.Pass = pass
				run.AddFaults(1)
			},
		}
		back.open(ctx, tb)
		releaseKitDiscard(t, on.FakeReleaseComputer)

		if state := config.VerifiedState(); state.SidecarRow(oldTabletId) == nil || state.SidecarRow(oldTabletId).GetRevokedAt() == 0 {
			tb.Error("the tablet that left still stands")
		}
		if tip := world.HostedTip(ctx, tb); tip != 0 {
			tb.Errorf("api holds a log of Cleo's network to %d", tip)
		}
		if calls := slices.Concat(world.Ingress.Calls("", "evs", ""), world.Ingress.Calls("", "gkm", "")); len(calls) != 0 {
			tb.Errorf("a Community network's content went to the hosted services: %+v", calls)
		}
		written := closeUserStart6Notes(closing, world.World, "Cleo's phone", repo,
			&userStart6Note{kind: "shared notes", path: userStart6SharedPath, content: userStart6Shared},
			&userStart6Note{kind: "draft", path: draftPath, content: draft, ref: string(draftRef)},
			&userStart6Note{kind: "first meeting", path: "meeting-1.txt", content: away["meeting-1.txt"], ref: userStart6AwayRef},
			&userStart6Note{kind: "second meeting", path: "meeting-2.txt", content: away["meeting-2.txt"], ref: userStart6AwayRef},
		)
		closing.expect(&caseNetwork{
			network: world.Network, client: config, community: true,
			deviceNames: map[sidecar.Id]string{
				world.Nas.Binding.SidecarId: "Cleo's NAS", core.Identity().SidecarId: "Cleo's phone", on.Binding.SidecarId: "Cleo's laptop",
				oldTabletId: "Cleo's old tablet", tabletId: "Cleo's tablet",
			},
			files: []*caseRepoFile{{repo: repo, path: userStart6SharedPath, versions: []*caseFileWrite{{deviceName: "Cleo's laptop", byteCount: written}}}},
			statements: []string{
				"indexer_set by Cleo's NAS", "sidecar_admit by Cleo's NAS", "sidecar_admit by Cleo's NAS",
				"repo_create by Cleo's phone", "repo_grant by Cleo's phone",
				"sidecar_admit by Cleo's NAS", "sidecar_revoke by Cleo's NAS", "sidecar_admit by Cleo's laptop",
			},
		})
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

// Switches the NAS on again, with the pass its keychain has.
func (self *userOffWorld) startNas(ctx context.Context, t testing.TB) {
	t.Helper()
	self.Nas.EndSpawned(ctx, t)
	self.Nas.Start(ctx, t)
	self.Nas.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
}
