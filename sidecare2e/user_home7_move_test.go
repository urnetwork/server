//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// HOME-7's move of a NAS's store to the hosted one, stopped, refunded and cut off on its way.

package sidecare2e

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
)

// HOME-7's move. Sam's NAS holds the network's store, and Pro from the App Store offers no move of it. On his compute plan
// the store stays at the NAS too, and `ur storage migrate` can move it. He says no at its question, and everything stays at
// the NAS. He starts it again, the App Store refunds his Pro under it, and the NAS goes off once the hosted service has its
// log. Back on, the NAS goes on with the move by itself, and `ur storage migrate` shows it to its end. The hosted store then goes on with the NAS's log: the
// laptop admitted at home works on in it, a new desktop is refused the repo, and opens it once the NAS admits it.
func TestE2eUserHome7Move(t *testing.T) {
	run := newUserVariantRun(t, "HOME-7", userHome7StoreToHosted)
	closing := newCaseClose(t, "HOME-7", nil)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(userVariantStore)
		settings.Phone = false
		settings.TerminalTimeout = featMoveWholeTimeout
		settings.Configure = append(settings.Configure, closing.join, opensFeatMoveUp)
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		world.SignUp(ctx, t)
		world.OpenDevices(ctx, t)
		nas, laptop := world.Nas, world.Laptop
		if err := closing.Surprises().Expect("the NAS or the laptop that has just started refuses the end of a handshake its last run began", sidecartest.CaseSurpriseError,
			`\[tls\](`+nas.Binding.ClientId.String()+`|`+laptop.Binding.ClientId.String()+`) (server|client) c=(true|false) `+caseRedisId+` completeHandshake failed: local error: tls: bad record MAC$`, 0, 4); err != nil {
			t.Fatal(err)
		}
		networkId := server.Id(world.NetworkId())
		journey := &userStore1Journey{world: world, run: run, git: git, tools: userStore1Tools(t, world.binary), author: "Sam", holder: nas}
		journey.repoId = journey.makeRepo(ctx, t, nas, privacy.Capture.CanaryText("the NAS's repo name"))
		clone := journey.clone(ctx, t, nas)
		text, notes := privacy.Capture.CanaryText("the NAS's file")+"\n", &caseRepoFile{path: "notes.txt"}
		write := func(line string) {
			t.Helper()
			text += line + "\n"
			notes.versions = append(notes.versions, &caseFileWrite{deviceName: "nas", byteCount: len(text)})
			clone.commit(ctx, t, "notes.txt", text, line)
			clone.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
		}
		write("Start the notes")
		// a device hears of a new plan as it starts, and the NAS goes on serving the store until the move
		restart := func(mode sidecar.StorageMode) {
			t.Helper()
			for _, native := range []*userVariantNative{nas, laptop} {
				native.Stop()
				native.Start(ctx, t)
				native.AwaitStorage(ctx, t, mode)
			}
		}
		status := func(ctx context.Context) string {
			words, err := nas.run(ctx, "storage", "status")
			if err != nil {
				t.Fatalf("ur storage status on the NAS: %v\n%s", err, words)
			}
			return words
		}
		// everything is at the NAS, for the laptop too, and api holds nothing of it
		atHome := func(when string) {
			t.Helper()
			write("Go on " + when)
			// a laptop that has just started reaches the NAS before a person turns to it
			journey.awaitRepo(ctx, t, laptop)
			if have, want := journey.clone(ctx, t, laptop).head(ctx, t), clone.head(ctx, t); have != want {
				t.Fatalf("%s the laptop's clone from the NAS is at %s, not %s", when, have, want)
			}
			if tip := world.HostedTip(ctx, t); tip != 0 {
				t.Fatalf("%s api holds a log to %d that nobody moved", when, tip)
			}
			if held := userHome7HostedByteCount(ctx, t, world); held != 0 {
				t.Fatalf("%s the hosted store holds %d bytes that nobody moved", when, held)
			}
		}

		// 1. Pro alone offers nothing.
		store := openUserHome8Store(t, world.World)
		buyer := &userHome8Network{WorldNetwork: &WorldNetwork{T3Network: world.Network}}
		store.subscribe(ctx, buyer)
		restart(sidecar.StorageModeNetwork)
		if words := status(ctx); strings.Contains(words, "the newest") {
			t.Fatalf("on Pro the NAS offers a move:\n%s", words)
		}
		atHome("on Pro")

		// 2. The compute plan moves nothing by itself, and the question answered no moves nothing either.
		if err := sidecart3.GrantComputePlan(ctx, networkId, settings.PlanDuration); err != nil {
			t.Fatal(err)
		}
		restart(sidecar.StorageModeNetwork)
		awaitOffer := func() {
			t.Helper()
			awaitFeatWords(ctx, t, nas, "Your storage can move to URnetwork.", "storage", "migrate")
			if words := status(ctx); strings.Contains(words, "the newest") {
				t.Fatalf("the NAS has a move that Sam did not start:\n%s", words)
			}
		}
		awaitOffer()
		declined := nas.Terminal(ctx, t, "storage", "migrate")
		if question := declined.Await("[y/N] "); !strings.Contains(question, "Nothing goes to URnetwork until you say yes") {
			t.Fatalf("ur storage migrate does not say where the store goes: %q", question)
		}
		declined.Answer("no")
		if words, err := declined.End(); strings.Contains(words, "done: ") {
			t.Fatalf("the move went on without Sam: %v\n%s", err, words)
		}
		awaitOffer()
		atHome("after the question")

		// 3. The move under a refund of his Pro, which leaves the compute plan's hosting as it is, and an outage.
		moving := nas.Terminal(ctx, t, "storage", "migrate")
		moving.Await("[y/N] ")
		if err := store.apple.Refund(buyer.purchase.TransactionId); err != nil {
			t.Fatal(err)
		}
		store.notify(ctx, "REFUND")
		if plan := model.GetNetworkStoragePlan(ctx, networkId); !plan.Hosted {
			t.Fatalf("the refund of Pro ended the compute plan: %+v", plan)
		}
		moving.Answer("yes")
		awaitPassiveVaultT3(t, ctx, "the hosted service to take the NAS's log", func(ctx context.Context) (bool, error) {
			// the wizard may ask once more about what it found
			if shown := moving.screen()[moving.seen:]; strings.HasSuffix(shown, "[y/N] ") {
				moving.seen += len(shown)
				moving.Answer("yes")
			}
			return 0 < world.HostedTip(ctx, t), nil
		})
		nas.Stop()
		cutOff, _ := moving.End()
		nas.Start(ctx, t)
		if run.Chaos {
			// and once more as it comes back
			nas.Stop()
			nas.Start(ctx, t)
			run.AddFaults(1)
		}
		// the NAS goes on where it stopped, and Sam follows it to its end
		nas.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
		if state, words := userHome5NasStatus(ctx, t, nas); sidecar.SidecarMigrationState(state.Migration) != sidecar.SidecarMigrationRunning &&
			sidecar.SidecarMigrationState(state.Migration) != sidecar.SidecarMigrationDone {
			t.Fatalf("the NAS that went off in its move shows %+v\n%s\nthe wizard ended with %s", state, words, cutOff)
		}
		if resumed := moveFeatNativeWhole(ctx, t, nas); !strings.Contains(resumed, "done: ") &&
			!strings.Contains(status(ctx), "the newest done") {
			t.Fatalf("the move the NAS was cut off in went on with %q\n%s", resumed, nas.recentLogs())
		}
		if state, words := userHome5NasStatus(ctx, t, nas); sidecar.SidecarMigrationState(state.Migration) != sidecar.SidecarMigrationDone {
			t.Fatalf("after its move the NAS shows %+v\n%s", state, words)
		}

		// 4. The hosted store goes on with the NAS's own log.
		nas.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
		laptop.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
		if held := userHome7HostedByteCount(ctx, t, world); held == 0 {
			t.Fatal("the hosted store holds nothing of the moved store")
		}
		write("Go on in the hosted store")
		opens := func(native *userVariantNative) {
			t.Helper()
			fresh := journey.clone(ctx, t, native)
			if have, want := fresh.head(ctx, t), clone.head(ctx, t); have != want {
				t.Fatalf("the %s's clone from the hosted store is at %s, not %s", native.Name, have, want)
			}
			if have, want := fresh.run(ctx, t, "rev-list", "--count", "HEAD"), clone.run(ctx, t, "rev-list", "--count", "HEAD"); have != want {
				t.Fatalf("the %s's clone from the hosted store holds %s commits, not %s", native.Name, have, want)
			}
		}
		// the laptop hears from the NAS where the store went, and then reads with the NAS off, so from the hosted store and
		// no other
		awaitFeatFollowed(ctx, t, journey, laptop, clone.head(ctx, t))
		nas.Stop()
		opens(laptop)
		nas.Start(ctx, t)
		nas.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
		desktop := world.openNative(ctx, t, "desktop")
		stranger := &userStore1Clone{journey: journey, native: desktop, userStartReturnGit: journey.gitIn(desktop, t.TempDir())}
		if printed, err := stranger.try(ctx, "clone", "--quiet", "ur://"+world.NetworkId().String()+"/id:"+journey.repoId.String(), "notes"); err == nil {
			t.Fatalf("a device nobody admitted cloned the repo: %s", printed)
		}
		admitting, _ := world.previewAdmission(ctx, t, desktop.Binding.SidecarId.String())
		admitting.Answer("yes")
		admitting.Finish()
		desktop.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
		opens(desktop)
		// her phone joins the hosted store last, and its app opens what the NAS wrote at home and since
		phone := world.NewPhone(ctx, t)
		enrollUserSdkPhone(ctx, t, phone)
		approving, _ := world.previewAdmission(ctx, t, phone.app.Core().Identity().SidecarId.String())
		approving.Answer("yes")
		approving.Finish()
		awaitHome7Hosted(ctx, t, phone.app)
		(&home3Store{world: world, run: run, laptop: laptop, repoId: journey.repoId}).shows(ctx, t, closing, "phone", phone.app, notes.path, text)
		privacy.Check(ctx, t)
		core := phone.app.Core()
		notes.repo = core.EvsClient().Repo(sidecar.Id(journey.repoId.Bytes()))
		closing.expect(&caseNetwork{
			network: world.Network, client: core.ConfigFollower().Client(), reached: true, files: []*caseRepoFile{notes},
			statements: []string{"indexer_set by nas", "sidecar_admit by nas", "repo_create by nas",
				// the log says that the storage comes from the NAS, and once all of it has arrived that nothing does any more
				"indexer_set by nas", "indexer_set by nas", "sidecar_admit by nas", "sidecar_admit by nas"},
			deviceNames: map[sidecar.Id]string{
				nas.Binding.SidecarId: "nas", laptop.Binding.SidecarId: "laptop", desktop.Binding.SidecarId: "desktop", core.Identity().SidecarId: "phone",
			},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}
