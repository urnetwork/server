//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// The variant worlds themselves: each keeps a network's content where its variant says.

package sidecare2e

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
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
