//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/model"
)

// Acme's indexer on cpu-1 receives a burst of 100 messages and then a day of hourly ones over five mailboxes of five
// years each, makes every one searchable within ten minutes, answers "search more" from Cleo's phone, and stays inside
// the shape's memory. What the setup's sheet shows is TestE2eUserTier12Setup's.
func TestE2eUserTier12(t *testing.T) {
	run := readTierRun(t, "TIER-12")
	runTierIndexer(t, 5*365, 100, 24, func(t testing.TB, world *World, checkpoint int) {
		run.checkpoint(t, world, WorldBlockEvs, checkpoint, 2)
		run.completed = checkpoint == 1
	})
	run.reportWithout(t, "TestE2eUserTier12Setup")
}

// Ana opens the indexer's setup on her phone: it shows cpu-1 and the month's price. It asks the product's own sheet, so
// it reports not run while no build has a source of verified rooms and mailbox quotes to open it with.
func TestE2eUserTier12Setup(t *testing.T) {
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t)
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "ana", 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
			t.Fatal(err)
		}
		phone := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, network.Owner(), phone.app)

		shape, err := phone.app.Enclaves().IndexerShape()
		if errors.Is(err, sidecar.ErrEnclaveNoProvider) {
			t.Skipf("not run: the setup's sheet can't open (%v). No build implements sidecar.EnclaveProvisionSource, whose "+
				"QuoteIndexer gives the sheet its mailbox count, shape and month price; EnclaveClientSettings.Provision is unset", err)
		}
		if err != nil || shape != "cpu-1" {
			t.Fatalf("the setup's sheet chose %q, %v, want cpu-1", shape, err)
		}
		word, err := phone.app.Enclaves().Machines()
		machines := []*sidecar.EnclaveShape{}
		if err != nil || json.Unmarshal([]byte(word), &machines) != nil {
			t.Fatalf("the setup's machines: %s, %v", word, err)
		}
		hours := int64(model.DefaultComputeLedgerSettings().TierEnclaveMonthTime / time.Hour)
		for _, machine := range machines {
			if machine.ShapeId == shape {
				if machine.HourNanoUsd*hours != 4_380_000_000 {
					t.Fatalf("the sheet's month on %s is %d nano-USD, want $4.38", shape, machine.HourNanoUsd*hours)
				}
				return
			}
		}
		t.Fatalf("the sheet's machines have no %s: %s", shape, word)
	})
}
