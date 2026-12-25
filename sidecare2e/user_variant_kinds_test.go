//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// The mail world and the recovery world, each taken by a variant's name.

package sidecare2e

import (
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

// The mail world a family takes by its variant's name: Dana turns mail on from her phone and has an address of her own.
func TestUserVariantMailWorldGivesAnAddress(t *testing.T) {
	variant := userVariantOfEnv(t, userVariantHosted, userVariantStore, userVariantIsland)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultUserVariantSettings(variant)
		settings.PhoneComponents = append(settings.PhoneComponents, sdk.SidecarComponentMail)
		world := newUserVariantMailWorld(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 2*time.Minute)
		defer cancel()
		for _, block := range userMailWorldBlocks() {
			if world.World.Block(block) == nil {
				t.Fatalf("the mail world runs no %s", block)
			}
		}
		// the call that opened the world has returned, and every device of hers still runs
		for _, native := range []*userVariantNative{world.Nas, world.Laptop} {
			if native == nil {
				continue
			}
			if _, err := readUserStartSelectionNetworks(ctx, native.s5NativeUr); err != nil {
				t.Fatalf("the %s ended with the call that opened it: %v", native.Name, err)
			}
		}
		if address := makeUserStart1Address(ctx, t, world.Phone.app, "dana"); address == "" {
			t.Fatal("Dana has no address")
		}
		// the world serves her zone under the root her phone's host table names, where api's label read files her
		// network too, so the phone keeps one row of it, from which a start with no network spells her address
		hosts, err := sidecar.SidecarHostListV1()
		if err != nil {
			t.Fatal(err)
		}
		core := world.Phone.app.Core()
		names, err := core.Dns()
		if err != nil {
			t.Fatal(err)
		}
		zone, err := names.Zone(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if private := core.PrivateNameZones(); !slices.Equal(private, []string{zone.Label + "." + hosts.UserRoot}) {
			t.Fatalf("the phone's names answer under %q, with her zone at %s.%s", private, zone.Label, zone.Root)
		}
	})
}

// The recovery world a family takes by its variant's name: its calendar moves the hosted log, and a store's or an
// island's log keeps the time of the device that holds it. A statement lands on each.
func TestUserVariantRecoveryWorldMovesTheHostedLogAlone(t *testing.T) {
	variant := userVariantOfEnv(t, userVariantHosted, userVariantStore, userVariantIsland)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, clock := newUserVariantRecoveryWorld(t, DefaultUserVariantSettings(variant))
		ctx, cancel := world.World.StepContext(t.Context(), 2*time.Minute)
		defer cancel()
		core := world.Phone.app.Core()
		repoId, err := sdk.ParseId(userVariantResult(ctx, t, "create a repo", func(callback sdk.SidecarResultCallback) {
			world.Phone.app.GetEvs().CreateRepo("general", "notes", false, callback)
		}))
		if err != nil {
			t.Fatal(err)
		}
		moved := time.Now().Add(48 * time.Hour)
		clock.advanceTo(moved)
		// a phone is no repo admin of hosted's bootstrap, but it made this repo
		world.Grant(ctx, t, repoId, world.Network.MemberId(), protocol.RepoGrantRole_REPO_GRANT_ROLE_READER)
		state := core.ConfigFollower().Client().VerifiedState()
		if (state.TimeMs() < moved.Add(-time.Hour).UnixMilli()) == (variant == userVariantHosted) {
			t.Fatalf("%s: the log is at %s after the calendar moved to %s", variant, time.UnixMilli(state.TimeMs()), moved)
		}
		if !slices.Contains(state.RepoReaders(sidecar.Id(repoId.Bytes())), core.Identity().SidecarId) {
			t.Fatal("the grant did not land")
		}
	})
}
