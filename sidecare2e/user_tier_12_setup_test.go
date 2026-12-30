//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// TIER-12's setup: the shape and the price that a count of mailboxes comes to.

package sidecare2e

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computemodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server/controller"
)

// What the plan sheet's price list says of one shape at the network's own seller.
type tier12Price struct {
	hour    int64
	month   int64
	reserve int64
}

// Ana sets up the mail enclave with Compute Mini. For five mailboxes her app and terminal show cpu-1 and its month's
// price, and for eight cpu-2s, whose dearer month her plan's credits pay for. The prices are the plan sheet's own. The
// count of mailboxes and the seller's room come from this test's host (user_tier_month_host_test.go), so the case is no
// evidence of them: a build's own source counts and quotes in TestComputeEnclaveShippedIndexer, which launches the
// network's indexer with it, and its count of members and groups is sidecar's
// TestEnclaveIndexerQuoteCountsTheMailboxes.
func TestE2eUserTier12Setup(t *testing.T) {
	runTierDeskAs(t, readTierDeskRun(t, "TIER-12", "default", 1), nil, func(ctx context.Context, world *tierDesk) {
		t := world.t
		defer controller.Testing_UseComputeTierProviders(t, computeservice.ComputeProviderIdCathedral)()
		world.priceTierShapes(ctx, map[string]int64{"cpu-1": tier11SellerHour, "cpu-2s": 2 * tier11SellerHour})
		home := openTierMonth(ctx, world, "acme")
		turnWorldMailOn(ctx, t, home.device.Sidecar().Identity().NetworkId)
		const name = "acme-mail"

		small, large := home.tier12Price("cpu-1"), home.tier12Price("cpu-2s")
		if want := (tier12Price{hour: tier11Hour, month: tier11EnclavePart, reserve: 720 * tier11Hour}); small != want {
			t.Fatalf("the sheet prices cpu-1 at %+v, want %+v", small, want)
		}
		if want := (tier12Price{hour: 2 * small.hour, month: 2 * small.month, reserve: 2 * small.reserve}); large != want {
			t.Fatalf("the sheet prices cpu-2s at %+v, want %+v", large, want)
		}

		// she takes Compute Mini, whose credits are all she has
		checkoutUrl, err := home.laptop.compute.Subscribe("mini")
		if err != nil {
			t.Fatalf("subscribe to Compute Mini: %v", err)
		}
		world.payPlan(ctx, checkoutUrl, "ana-card")
		const allowance = tier11EnclavePart + tier11ComputePart
		home.requireAvailable("with Compute Mini", allowance)

		// (1) five mailboxes: cpu-1, on both of her screens
		home.host.mailboxCount = 5
		home.requireTier12Sheet(ctx, name, "cpu-1", small)

		// (2) eight do not fit it, whatever the seller quotes
		home.host.mailboxCount = 8
		if shape, err := home.laptop.app.Enclaves().IndexerShape(); err == nil {
			t.Fatalf("the setup offers eight mailboxes %q", shape)
		}
		home.host.rooms = newPayEnclavesOfShape(world.computeLedgerWorld, home.device, "cpu-2s", large.hour)
		home.requireTier12Sheet(ctx, name, "cpu-2s", large)
		home.host.mailboxCount = 5
		if shape, err := home.laptop.app.Enclaves().IndexerShape(); err == nil {
			t.Fatalf("the setup offers five mailboxes %q, the dearer room", shape)
		}
		home.host.mailboxCount = 8

		// she sets it up from the terminal, which chooses the room itself, and approves it on her phone
		reserve := sidecar.EnclavePriceText(uint64(large.reserve))
		// with chaos evs's answer to the launch's first record in the network's settings is lost, and one room is made still
		run := &userVariantRun{Case: "TIER-12", Chaos: world.qualification.chaos}
		disturbed := run.Disturb(t, world.World, 0, 1, userLostPush(1))
		room := home.launch(ctx, "Reserve "+reserve+" for 30 days. Stopping returns the unused balance.",
			"create", name, "--role=indexer", "--provider="+sidecar.EnclaveProviderCathedral)
		disturbed()
		world.qualification.faults += run.faults
		if card := home.host.card(t, 1); !strings.Contains(card, "and reserves "+reserve+" for 30 days") {
			t.Fatalf("the approval card does not reserve %s:\n%s", reserve, card)
		}
		if room.ShapeId != "cpu-2s" || room.PricePerHourNanoUsd != large.hour {
			t.Fatalf("the broker runs %+v, want cpu-2s at %d an hour", room, large.hour)
		}
		month := home.month(room.Ref.EnclaveId)
		if month == nil || month.AmountNanoUsd != large.reserve {
			t.Fatalf("the mail enclave's month is %+v, want %d", month, large.reserve)
		}
		home.requireAvailable("with cpu-2s's month set aside", allowance-large.reserve)
		home.expect()
		t.Logf("cpu-2s's month takes %s more of the plan's %s than cpu-1's", sidecar.ComputeMoneyText(large.reserve-small.reserve), sidecar.ComputeMoneyText(allowance))
	})
}

// The plan sheet's prices of shape: the average month, and the seller's hour with the exact amount a start sets aside.
func (self *tierMonth) tier12Price(shape string) tier12Price {
	t := self.world.t
	t.Helper()
	word, err := self.laptop.compute.Tiers()
	sheet := tierDeskDecode[sidecar.ComputeTiers](t, "the plan sheet", word, err)
	list := struct {
		Enclaves []*computemodel.ComputePriceListEnclave `json:"enclaves"`
		Offers   []struct {
			ShapeId        string `json:"shape_id"`
			Provider       string `json:"provider"`
			HourNanoUsd    int64  `json:"hour_nano_usd"`
			ReserveNanoUsd int64  `json:"reserve_nano_usd"`
		} `json:"enclave_offers"`
	}{}
	if err := json.Unmarshal(sheet.PriceList, &list); err != nil {
		t.Fatalf("the plan sheet's prices: %v", err)
	}
	price := tier12Price{}
	for _, row := range list.Enclaves {
		if row.ShapeId == shape {
			price.month = row.MonthNanoUsd
		}
	}
	for _, offer := range list.Offers {
		if offer.ShapeId == shape && offer.Provider == sidecar.EnclaveProviderCathedral {
			price.hour, price.reserve = offer.HourNanoUsd, offer.ReserveNanoUsd
		}
	}
	return price
}

// The setup shows shape at price: the app's choice, machine and review, and the terminal's list for a create that names
// no shape and no seller. Nothing is started.
func (self *tierMonth) requireTier12Sheet(ctx context.Context, name string, shape string, price tier12Price) {
	t := self.world.t
	t.Helper()
	enclaves := self.laptop.app.Enclaves()
	if chosen, err := enclaves.IndexerShape(); err != nil || chosen != shape {
		t.Fatalf("the setup's sheet chose %q, %v, want %s", chosen, err, shape)
	}
	word, err := enclaves.Machines()
	machines := *tierDeskDecode[[]*sidecar.EnclaveShape](t, "the setup's machines", word, err)
	if len(machines) != 1 || machines[0].ShapeId != shape || machines[0].HourNanoUsd != price.hour {
		t.Fatalf("the setup's machines are %s, want %s at %d an hour", word, shape, price.hour)
	}
	spec, err := json.Marshal(&sidecar.EnclaveLaunchSpec{Name: name, Shape: shape, Provider: sidecar.EnclaveProviderCathedral, Role: "indexer"})
	if err != nil {
		t.Fatal(err)
	}
	word, err = enclaves.LaunchPlan(string(spec))
	plan := tierDeskDecode[struct {
		Review *sidecar.EnclaveLaunchReview `json:"review"`
	}](t, "the setup's review", word, err)
	if review := plan.Review; review == nil || review.Role != "indexer" || review.Shape != shape || review.HourNanoUsd != price.hour ||
		!review.ReserveMonth || review.ReserveNanoUsd != uint64(price.reserve) {
		t.Fatalf("the setup's review is %+v, want %s at %+v", plan.Review, shape, price)
	}
	listed, err := self.laptop.ur(ctx, "enclave", "create", name, "--role=indexer")
	if err == nil || !strings.Contains(err.Error(), "choose a provider with --provider") || strings.Count(listed, "\n") != 1 ||
		!strings.HasPrefix(listed, sidecar.EnclaveProviderCathedral+"  "+shape+"  ") || !strings.Contains(listed, "  "+sidecar.EnclavePriceText(uint64(price.hour))+" an hour  ") {
		t.Fatalf("ur enclave create --role=indexer lists %q, %v, want %s at %d an hour", listed, err, shape, price.hour)
	}
}
