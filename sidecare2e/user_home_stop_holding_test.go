//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// Where a device's `ur storage status` says its storage is: the mode, and the holder's id and its words.
func readHome4Storage(ctx context.Context, native *userVariantNative) (*sidecar.DaemonStorageState, error) {
	client, err := native.dial(ctx)
	if err != nil {
		return nil, err
	}
	defer client.Close()
	reply := &sidecar.DaemonStorageReply{}
	if err := client.Call(ctx, sidecar.DaemonMethodStorageStatus, &sidecar.DaemonStorageStatusParams{}, false, reply); err != nil {
		return nil, err
	}
	return reply.Storage, nil
}

// How long a device takes to go on with storage of its own once the network's went back to another: the redial of a
// holder that was away, then two looks at what became of it, 30 and 60 seconds apart (HolderRetryInterval, doubling),
// and the new storage's start.
const home4Leaves = home3Redial + 120*time.Second

// Waits until native stands on an island of its own, which no other device holds.
func awaitHome4Own(ctx context.Context, t testing.TB, native *userVariantNative) {
	t.Helper()
	awaitPassiveVaultWithinT3(t, ctx, home4Leaves, "the "+native.Name+" to go on with storage of its own", func(ctx context.Context) (bool, error) {
		state, err := readHome4Storage(ctx, native)
		return err == nil && state != nil && state.Mode == string(sidecar.StorageModeIsland) && state.HolderId != nil &&
			*state.HolderId == native.Binding.SidecarId, err
	})
	native.AwaitStorage(ctx, t, sidecar.StorageModeIsland)
}

// Asks on native, as its person does, that it keep the network's storage for itself, and waits until its move is there
// to start.
func askHome4StopHolding(ctx context.Context, t testing.TB, native *userVariantNative) {
	t.Helper()
	asking := native.Terminal(ctx, t, "indexer", "rm", "--store")
	asking.Await("[y/N] ")
	asking.Answer("yes")
	if words := asking.Finish(); !strings.Contains(words, "ur storage migrate") {
		t.Errorf("ur indexer rm --store on the %s does not say how it goes on: %q", native.Name, words)
	}
	awaitFeatOffer(ctx, t, native, "to keep the network's storage", "the newest pending")
}

// HOME-4's "then stops holding storage there". Sam's store went to another computer, and now the network's storage goes
// back into one device's own: on store she takes it on the NAS from the laptop that holds it, on hosted on the NAS that
// got it home as her plan ended. `ur indexer rm --store` signs and moves nothing. Naming the laptop again gives it up.
// `ur storage migrate` says what moves, what each other device keeps and loses and what stays readable, and does it,
// the NAS killed on the way. Everything stored so far then opens on the NAS alone, and each other device, one that was
// away included, stands on storage of its own that it writes, with the files of its folders where they were and the
// change it could not send, until the ordinary pairing brings two of them together again.
func TestE2eUserHome4StopsHoldingStorage(t *testing.T) {
	run := newUserVariantRun(t, "HOME-4", userVariantStore, userVariantHosted)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	hosted := run.Variant == userVariantHosted
	closing := newCaseClose(t, run.Case, nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(userVariantStore)
		settings.Phone = !hosted
		settings.Configure = append(settings.Configure, closing.join)
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 12*time.Minute)
		defer cancel()
		world.SignUp(ctx, t)
		world.OpenDevices(ctx, t)
		nas, laptop := world.Nas, world.Laptop
		defer func() {
			if t.Failed() {
				t.Logf("the nas:\n%s\nthe laptop:\n%s", nas.recentLog(), laptop.recentLog())
			}
		}()
		// she named her devices on her phone, or never did
		keeperName, laptopName := "this device", "A device with no name"
		if !hosted {
			keeperName, laptopName = "nas", "laptop"
			world.NameDevice(ctx, t, laptop.Binding.SidecarId, laptopName)
			laptop.AwaitConfig(ctx, t, world.NameDevice(ctx, t, nas.Binding.SidecarId, keeperName))
		}
		journey := &userStore1Journey{world: world, run: run, git: git, tools: userStore1Tools(t, world.binary), author: "Sam", holder: nas}
		journey.repoId = journey.makeRepo(ctx, t, laptop, privacy.Capture.CanaryText("the laptop's repo name"))
		clone, text := journey.clone(ctx, t, laptop), ""
		write := func(line string) {
			t.Helper()
			text += privacy.Capture.CanaryText(line) + "\n"
			clone.commit(ctx, t, "notes.txt", text, line)
			clone.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
		}
		write("Start the notes")
		const fromTheTrain = "from the train.txt"
		waiting, photosName := privacy.Capture.CanaryText("saved on the train"), privacy.Capture.CanaryText("the photos' name")
		var photos *home3Store
		var photosFiles map[string]string
		if !hosted {
			photos, photosFiles = makeHome4Repo(ctx, t, world, run, privacy, photosName, "photos on the phone", 2, home4FileByteCount)
		}
		uses := func(native *userVariantNative, holder *userVariantNative) {
			t.Helper()
			awaitPassiveVaultWithinT3(t, ctx, home3Redial, "the "+native.Name+" to use the "+holder.Name+"'s store", func(ctx context.Context) (bool, error) {
				state, err := readHome4Storage(ctx, native)
				return err == nil && state != nil && state.Mode == string(sidecar.StorageModeNetwork) && state.HolderId != nil &&
					*state.HolderId == holder.Binding.SidecarId, err
			})
			native.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
		}
		finishes := func(native *userVariantNative, what string) {
			t.Helper()
			// a store takes back what it gave away once it has deleted its own copy: until then the move pauses and says
			// so, and she starts it again
			freesCtx, cancel := context.WithTimeout(ctx, featMoveFreesTimeout)
			defer cancel()
			if err := s5WaitEvery(freesCtx, 5*time.Second, func() error {
				words := moveFeatNativeWhole(ctx, t, native)
				if strings.Contains(words[max(0, strings.LastIndex(words, "paused: ")):], featMoveStillFreeing) {
					return errors.New(featMoveStillFreeing)
				}
				if !strings.Contains(words, "done: ") {
					t.Fatalf("%s ended with %q\n%s", what, words, native.recentLog())
				}
				return nil
			}); err != nil {
				t.Fatalf("%s: %v\n%s", what, err, native.recentLog())
			}
		}
		moves := func(native *userVariantNative, what string) {
			t.Helper()
			awaitFeatOffer(ctx, t, native, what, "the newest pending")
			finishes(native, what)
		}

		// the store is at another computer: the laptop took it, or a plan did and the NAS got it home again
		holder, stopped := laptop, uint64(0)
		if hosted {
			holder = nas
			restart := func(mode sidecar.StorageMode) {
				t.Helper()
				for _, native := range []*userVariantNative{nas, laptop} {
					native.Stop()
					native.Start(ctx, t)
					awaitFeatStanding(ctx, t, native, mode)
				}
			}
			if err := sidecart3.GrantComputePlan(ctx, world.Network.NetworkId, settings.PlanDuration); err != nil {
				t.Fatal(err)
			}
			restart(sidecar.StorageModeHosted)
			moves(nas, "its store's move up")
			awaitFeatFollowed(ctx, t, journey, laptop, clone.head(ctx, t))
			write("Go on in the hosted store")
			endFeatPlan(ctx, t, world.Network.NetworkId)
			stopped = world.HostedTip(ctx, t)
			restart(sidecar.StorageModeNetwork)
			moves(nas, "the hosted store's move home")
		} else {
			naming := laptop.Terminal(ctx, t, "indexer", "add", "--store")
			naming.Await("[y/N] ")
			naming.Answer("yes")
			naming.Finish()
			moves(laptop, "the store's move to the laptop")
		}
		for _, native := range []*userVariantNative{nas, laptop} {
			uses(native, holder)
		}
		write("Go on at the " + holder.Name)
		// the objects of the laptop's repo that the laptop's own disk holds
		laptopHolds := func() int {
			t.Helper()
			held := 0
			for _, family := range []string{"slot", "head", "log", "seg"} {
				repos, err := filepath.Glob(filepath.Join(laptop.dir, "ur", "s5", "store", "*", family, sidecar.EvsKeyId(sidecar.Id(journey.repoId.Bytes()))))
				if err != nil {
					t.Fatal(err)
				}
				for _, repo := range repos {
					// one deleted while it is listed is gone
					if err := filepath.WalkDir(repo, func(_ string, entry fs.DirEntry, err error) error {
						if err == nil && entry.Type().IsRegular() {
							held += 1
						}
						if errors.Is(err, fs.ErrNotExist) {
							return nil
						}
						return err
					}); err != nil {
						t.Fatal(err)
					}
				}
			}
			return held
		}
		if held := laptopHolds(); (0 < held) == hosted {
			t.Fatalf("the laptop holds %d objects of the repo while the %s holds the storage", held, holder.Name)
		}
		for _, native := range []*userVariantNative{nas, laptop} {
			awaitFeatFollowed(ctx, t, journey, native, clone.head(ctx, t))
		}

		// asked for, and nothing is signed or moved: every device goes on at the store
		askHome4StopHolding(ctx, t, nas)
		write("Go on before the storage goes back")
		if !hosted {
			// the laptop is named again, which gives it up, and she asks again
			naming := laptop.Terminal(ctx, t, "indexer", "add", "--store")
			naming.Await("[y/N] ")
			naming.Answer("yes")
			naming.Finish()
			awaitPassiveVaultWithinT3(t, ctx, home3Redial, "the NAS to give up keeping the storage", func(ctx context.Context) (bool, error) {
				words, err := nas.run(ctx, "storage", "status")
				return err == nil && !strings.Contains(words, "the newest pending"), err
			})
			uses(nas, laptop)
			askHome4StopHolding(ctx, t, nas)
			// the phone is out of reach as the storage goes back, with a change it could not send
			world.Ingress.SetOffline(userVariantPhone, true)
			awaitPassiveVaultWithinT3(t, ctx, home3Redial, "the phone to learn that the laptop is out of reach", func(ctx context.Context) (bool, error) {
				_, err := photos.repo(photos.core()).ReadHead(ctx, &sidecar.EvsReadArgs{Path: fromTheTrain, Fresh: true, NoWait: true}, io.Discard)
				return errors.Is(err, sidecar.ErrEvsHolderOffline), nil
			})
			if status := photos.save(ctx, t, fromTheTrain, waiting); status != "queued" {
				t.Fatalf("a change the phone could not send is %q", status)
			}
		} else {
			// the laptop is away as the storage goes back, and learns of it later
			laptop.Stop()
		}

		if run.Chaos {
			// what she asked for outlives a restart
			nas.Stop()
			nas.Start(ctx, t)
			awaitFeatOffer(ctx, t, nas, "the storage to stay on the NAS alone", "the newest pending")
			run.AddFaults(1)
		}

		// the review, in the words `ur storage migrate` starts with
		review := nas.Terminal(ctx, t, "storage", "migrate")
		shown := review.Await("[y/N] ")
		closing.Screens().Showed("nas", "ur storage migrate", shown)
		said := []string{laptopName + " keeps its own storage again", "starts from the changes it holds waiting", "until both sides compare the numbers and pair again",
			"Everything stored so far stays readable on " + keeperName}
		if hosted {
			said = append(said, "stays on "+keeperName+" and becomes that device's own: nothing moves")
		} else {
			said = append(said, "moves from laptop to nas and becomes that device's own", "The old store stays until nas has checked every object")
		}
		for _, words := range said {
			if !strings.Contains(shown, words) {
				t.Errorf("the review does not say %q: %q", words, shown)
			}
		}
		closing.Screens().Says("nas", "ur storage migrate", said...)
		review.Answer("yes")
		if !hosted {
			// the NAS is killed once some of it is there, and goes on where it stopped
			awaitPassiveVaultWithinT3(t, ctx, home3Redial, "the NAS to have begun", func(ctx context.Context) (bool, error) {
				state, err := readHome4Storage(ctx, nas)
				return err == nil && state != nil && state.Migration != string(sidecar.SidecarMigrationPending), err
			})
			nas.Stop()
			review.End()
			nas.Start(ctx, t)
			if run.Chaos {
				run.AddFaults(1)
			}
			finishes(nas, "the storage's move back to the NAS")
		} else if words := review.Finish(); !strings.Contains(words, "done: ") {
			t.Fatalf("the NAS keeping its storage ended with %q\n%s", words, nas.recentLog())
		}
		awaitHome4Own(ctx, t, nas)
		if hosted {
			laptop.Start(ctx, t)
		}
		awaitHome4Own(ctx, t, laptop)

		// everything opens on the NAS, with its history, and nothing of it from the laptop, whose folder is as it was
		head := clone.head(ctx, t)
		fresh := journey.clone(ctx, t, nas)
		if have := fresh.head(ctx, t); have != head {
			t.Errorf("a new clone on the NAS is at %s, not %s", have, head)
		}
		if have, want := fresh.run(ctx, t, "rev-list", "--count", "HEAD"), clone.run(ctx, t, "rev-list", "--count", "HEAD"); have != want {
			t.Errorf("a new clone on the NAS holds %s commits, not %s", have, want)
		}
		if kept := clone.run(ctx, t, "show", "HEAD:notes.txt"); strings.TrimSpace(kept) != strings.TrimSpace(text) {
			t.Error("the laptop's folder lost its notes")
		}
		if words, err := clone.try(ctx, "fetch", "origin"); err == nil {
			t.Errorf("the laptop still reads the NAS's storage: %q", words)
		}
		fresh.commit(ctx, t, "notes.txt", text+privacy.Capture.CanaryText("the NAS's own line")+"\n", "Go on at the NAS alone")
		fresh.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")

		// the laptop writes storage of its own, which stands across a restart
		own := &userStore1Journey{world: world, run: run, git: git, tools: journey.tools, author: "Sam", holder: laptop}
		own.repoId = own.makeRepo(ctx, t, laptop, privacy.Capture.CanaryText("the name of the laptop's own repo"))
		list := own.clone(ctx, t, laptop)
		list.commit(ctx, t, "list.txt", privacy.Capture.CanaryText("the laptop's own list")+"\n", "Start a list")
		list.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
		for _, native := range []*userVariantNative{laptop, nas} {
			native.Stop()
			native.Start(ctx, t)
			awaitHome4Own(ctx, t, native)
		}
		if have, want := own.clone(ctx, t, laptop).head(ctx, t), list.head(ctx, t); have != want {
			t.Errorf("the laptop's own repo is at %s after its restart, not %s", have, want)
		}
		if have, want := journey.clone(ctx, t, nas).head(ctx, t), fresh.head(ctx, t); have != want {
			t.Errorf("the NAS's repo is at %s after its restart, not %s", have, want)
		}

		if !hosted {
			// the copy the NAS took goes from the laptop's disk, which took longer than the move
			freesCtx, cancel := context.WithTimeout(ctx, featMoveFreesTimeout)
			defer cancel()
			if err := s5WaitEvery(freesCtx, time.Second, func() error {
				if held := laptopHolds(); held != 0 {
					return fmt.Errorf("the laptop still holds %d objects of the repo the NAS took", held)
				}
				return nil
			}); err != nil {
				t.Errorf("%v\n%s", err, laptop.recentLog())
			}
			photos.awaitExport(ctx, t, nas, photosFiles)
			phone := world.Phone.app
			world.Ingress.SetOffline(userVariantPhone, false)
			awaitPassiveVaultWithinT3(t, ctx, home3Redial, "the phone to go on with storage of its own", func(ctx context.Context) (bool, error) {
				status := homeStorageStatus(ctx, t, phone)
				// the going over has ended too, as a join's test waits for its join: until then the app's calls go to the
				// client of the store that left it
				return status.Mode == string(sidecar.StorageModeIsland) && status.HolderId != nil &&
					status.HolderId.String() == phone.Core().Identity().SidecarId.String() && !phone.Core().StorageJoinRebinding(), nil
			})
			world.standAppOn(ctx, t, world.Phone, sidecar.StorageModeIsland)
			repoId, err := sdk.ParseId(userVariantResult(ctx, t, "create a repo on the phone's own storage", func(callback sdk.SidecarResultCallback) {
				phone.GetEvs().CreateRepo("general", privacy.Capture.CanaryText("the name of the phone's own repo"), false, callback)
			}))
			if err != nil {
				t.Fatal(err)
			}
			shots := &home3Store{world: world, run: run, laptop: laptop, repoId: repoId}
			shot := privacy.Capture.CanaryText("the phone's own shot")
			shots.save(ctx, t, "shot.txt", shot)
			shots.awaitOpen(ctx, t, phone, "shot.txt", shot)
			// what it held waiting is there too, in a repo of that name
			awaitPassiveVaultWithinT3(t, ctx, home3Redial, "the phone's own repo of what it held waiting", func(ctx context.Context) (bool, error) {
				names, _ := phone.Core().RepoNames()
				for id, name := range names {
					if name != photosName || id.String() == photos.repoId.String() {
						continue
					}
					repoId, err := sdk.ParseId(id.String())
					if err != nil {
						return false, err
					}
					kept := &home3Store{world: world, run: run, laptop: laptop, repoId: repoId}
					file := kept.open(ctx, t, phone, fromTheTrain)
					return file.Ok && string(file.Data) == waiting, nil
				}
				return false, nil
			})
			// unpaired until both sides say so, as any two of her devices
			pairUserHome(ctx, t, nas, world.Phone)
		}
		if !hosted {
			photos.serversHoldNothing(ctx, t)
		} else if tip := world.HostedTip(ctx, t); tip != stopped {
			t.Errorf("api's log went on from %d to %d after the store went home", stopped, tip)
		}
		privacy.Check(ctx, t)
		// each device ends on storage of its own, whose log is on its own disk alone, and the network's old one, which
		// the NAS took with every version, has nobody left who follows it
		for native, notes := range map[*userVariantNative]*userStore1Clone{nas: fresh, laptop: list} {
			closing.Screens().Reads(native.Name, "git log", func(ctx context.Context) (string, error) { return notes.try(ctx, "log", "--format=%s") })
		}
		closing.Screens().Says("nas", "git log", "Go on at the NAS alone", "Go on before the storage goes back", "Start the notes")
		closing.Screens().Says("laptop", "git log", "Start a list")
		stores := []sidecar.Id{nas.Binding.SidecarId, laptop.Binding.SidecarId}
		if !hosted {
			stores = append(stores, world.Phone.app.Core().Identity().SidecarId)
		}
		closing.keepsItsOwnStore(world.Network, stores)
		closing.leaveOut("each device's log is on its own disk alone, and the case reads it through that device's `ur`",
			sidecartest.CaseCheckOnce, sidecartest.CaseCheckRecord)
		closing.leaveOut("the storage left api with the plan, and a store at home files nothing with a service that counts", sidecartest.CaseCheckMoney)
		closing.finish(ctx, t)
		run.Complete()
	})
}
