//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// The variant worlds themselves: each keeps a network's content where its variant says.

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

// The world each family takes by its variant's name: every device it opens uses the variant's one store, Dana's phone
// keeps a note there, and where the network has no hosted store the services hold none of it: no log at api, and no
// request at evs or gkm.
func TestUserVariantWorldKeepsContentWhereTheVariantSays(t *testing.T) {
	variant := userVariantOfEnv(t, userVariantHosted, userVariantStore, userVariantIsland)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newUserVariantWorld(t, DefaultUserVariantSettings(variant))
		ctx, cancel := world.World.StepContext(t.Context(), 2*time.Minute)
		defer cancel()
		if (world.Owner != nil) != (variant == userVariantHosted) || (world.Nas != nil) != (variant == userVariantStore) ||
			(world.Laptop != nil) != (variant != userVariantIsland) || world.Phone == nil {
			t.Fatalf("%s has the wrong devices", variant)
		}
		core := world.Phone.app.Core()
		identity := core.Identity()
		client := core.ConfigFollower().Client()
		if err := client.CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		state := client.State()
		first := identity.SidecarId
		want := 1
		switch variant {
		case userVariantHosted:
			first, want = world.Owner.Sidecar().Identity().SidecarId, 3
		case userVariantStore:
			first, want = world.Nas.Binding.SidecarId, 3
		}
		if !bytes.Equal(state.Genesis().GetOwnerSidecarId(), first.Bytes()) || len(state.SidecarIds()) != want {
			t.Fatalf("%s: the phone's verified log admits %d devices, not %d, or another device signed its genesis", variant, len(state.SidecarIds()), want)
		}
		if holder, standing := state.StoreIndexer(); standing != (variant == userVariantStore) || (standing && holder.SidecarId != *world.Holder()) {
			t.Fatalf("%s: the verified log names a store indexer: %t", variant, standing)
		}

		note := []byte("Dana's note in the " + variant + " world\n")
		repo := userVariantResult(ctx, t, "create a repo", func(callback sdk.SidecarResultCallback) {
			world.Phone.app.GetEvs().CreateRepo("general", "notes", false, callback)
		})
		repoId, err := sdk.ParseId(repo)
		if err != nil {
			t.Fatal(err)
		}
		userVariantResult(ctx, t, "write a note", func(callback sdk.SidecarResultCallback) {
			world.Phone.app.GetEvs().Write(repoId, "note.txt", note, "", callback)
		})
		if file := userFindRead(ctx, t, world.Phone.app.GetEvs(), repoId, "note.txt", 0); !bytes.Equal(file.Data, note) {
			t.Fatal("the phone read another note")
		}

		tip := world.HostedTip(ctx, t)
		content := append(world.Ingress.Calls("", "evs", ""), world.Ingress.Calls("", "gkm", "")...)
		if variant == userVariantHosted {
			if tip == 0 || len(content) == 0 {
				t.Fatalf("the hosted store has a log to %d and took %d requests", tip, len(content))
			}
			return
		}
		if tip != 0 || len(content) != 0 {
			t.Fatalf("%s: api holds a log to %d, and evs and gkm took %+v", variant, tip, content)
		}
	})
}

// A machine's clock that steps by what a test says, and by nothing else.
type userVariantStepClock struct {
	began time.Time
	step  atomic.Int64
}

// See sidecar.StorageOsClock.
func (self *userVariantStepClock) Read() sidecar.StorageOsClockReading {
	run := time.Since(self.began)
	return sidecar.StorageOsClockReading{WallKnown: true, Wall: self.began.Add(run + time.Duration(self.step.Load())), Monotonic: run}
}

// What a case does where the machine's clock steps under the NAS that holds the store: a dry run that the store refused
// for it is asked once more of a NAS that started again, any other failure stands, and with no step nothing starts.
func TestUserVariantStoreOpensAgainAfterAClockStep(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultUserVariantSettings(userVariantStore)
		settings.ClockGuarded = []string{userVariantNas}
		world := newUserVariantWorld(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 3*time.Minute)
		defer cancel()
		evs := world.Phone.app.GetEvs()
		repoId, err := sdk.ParseId(userVariantResult(ctx, t, "create a repo", func(callback sdk.SidecarResultCallback) {
			evs.CreateRepo("general", "notes", false, callback)
		}))
		if err != nil {
			t.Fatal(err)
		}
		for _, note := range []string{"a note\n", "another note\n"} {
			userVariantResult(ctx, t, "write a note", func(callback sdk.SidecarResultCallback) {
				evs.Write(repoId, "note.txt", []byte(note), "", callback)
			})
		}
		refused, another := errors.New("the dry run: EVS_DROP_PREVIEW_FAILED"), errors.New("another failure")
		for _, test := range []struct {
			name string
			// the clock's step before the first ask, and in the midst of it
			before, during time.Duration
			// what the first ask answers, and what is left of it
			first, want error
			askCount    int
			opens       bool
		}{
			{name: "no step", askCount: 1},
			{name: "a refusal with no step", first: refused, want: refused, askCount: 1},
			{name: "a refusal with a step the store takes", during: 20 * time.Millisecond, first: refused, want: refused, askCount: 1},
			{name: "another failure with a step", during: 71 * time.Millisecond, first: another, want: another, askCount: 1},
			{name: "a step before", before: 71 * time.Millisecond, askCount: 1, opens: true},
			{name: "a refusal with a step", during: 71 * time.Millisecond, first: refused, askCount: 2, opens: true},
		} {
			clock := &userVariantStepClock{began: time.Now()}
			watch := watchUserVariantOsClock(t, clock)
			world.Nas.clockWatch = watch
			userRecoveryWait(ctx, t, "the watch's second reading", func() (bool, error) { return watch.check.DeletionCheck().Sure(), nil })
			if test.before != 0 {
				clock.step.Store(int64(test.before))
				userRecoveryWait(ctx, t, "the watch to see the step", func() (bool, error) {
					_, stepped := watch.stepped()
					return stepped, nil
				})
			}
			daemon, askCount, backCount := world.Nas.process, 0, 0
			err := world.Nas.AskPastClockStep(ctx, t, func() {
				backCount += 1
				world.awaitStoreAgain(ctx, t, repoId, world.Laptop)
			}, func() error {
				if askCount += 1; askCount == 1 {
					clock.step.Add(int64(test.during))
					return test.first
				}
				return nil
			})
			if opened := world.Nas.process != daemon; !errors.Is(err, test.want) || askCount != test.askCount || opened != test.opens || (backCount == 1) != test.opens {
				t.Fatalf("%s: %v after %d asks, the NAS started again: %t, and was waited for %d times", test.name, err, askCount, opened, backCount)
			}
		}
		// the NAS answers a dry run as soon as it is back, also before its store has read the clock twice
		if err := world.Nas.AskPastClockStep(ctx, t, func() { world.awaitStoreAgain(ctx, t, repoId, world.Laptop) }, func() error {
			callback, reply := connect.NewBlockingApiCallback[*sdk.SidecarDropPreview](ctx)
			evs.DropHistoryPreview(repoId, "note.txt", false, callback)
			if preview := userStoreAwait(ctx, t, "preview a drop", reply); preview == nil || !preview.Ok || preview.VersionCount != 2 {
				return fmt.Errorf("it shows %+v", preview)
			}
			return nil
		}); err != nil {
			t.Fatalf("a dry run on the NAS that started again: %v\n%s", err, world.Nas.recentLog())
		}
	})
}

// One sdk call's value.
func userVariantResult(ctx context.Context, t testing.TB, what string, call func(sdk.SidecarResultCallback)) string {
	t.Helper()
	type answer struct {
		result *sdk.SidecarResult
		err    error
	}
	answers := make(chan answer, 1)
	call(s12SdkCallback(func(result *sdk.SidecarResult, err error) { answers <- answer{result: result, err: err} }))
	select {
	case got := <-answers:
		if got.err != nil || got.result == nil || !got.result.Ok {
			t.Fatalf("%s: %v %+v", what, got.err, got.result)
		}
		return got.result.Value
	case <-ctx.Done():
		t.Fatalf("%s: %v", what, ctx.Err())
		return ""
	}
}
