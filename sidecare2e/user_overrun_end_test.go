//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// How OVR-1 to OVR-5 end: in the shared close (INTEGRATION.md 10.3, case_close_test.go), told every charge of the case's
// network by hand from what its sellers were scripted to bill.
package sidecare2e

import (
	"context"
	"fmt"
	"slices"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server/sidecart3"
)

// The TEE model as a charge names it.
const userOvrTeeCharged = "chutes-" + teeWorldModelPart

// count charges of amount for one served model, as the charge names it, or of one kind that names none.
type userOvrCost struct {
	// zero is inference's
	kind   computemodel.ComputeChargeKind
	model  string
	amount int64
	count  int
}

// The kind that is booked, inference unless the case says otherwise.
func (self *userOvrCost) chargeKind() computemodel.ComputeChargeKind {
	if self.kind == 0 {
		return computemodel.ComputeChargeKindInference
	}
	return self.kind
}

// What the network of a case came to.
type userOvrCame struct {
	network *sidecart3.T3Network
	// of a device still admitted at the close
	client *sidecar.ConfigClient
	// the people's laptops, and the phones whose app the case opened
	desks  []*userOvrDesk
	phones []*userOvrPhone
	// its other devices, by what the close calls them
	others map[sidecar.Id]string
	// a Community network, whose store is on one of others
	community bool
	// each provider's state, as ur names it
	saygm, engy string
	// what its lots were credited beside the case's funding
	toppedUp int64
	// every charge of the network
	costs []userOvrCost
	// what the broker tells its operator of the network's calls, by the alarm's kind, how many times
	alarms map[string]int
	// every signed statement of its log, as caseNetwork takes them
	statements []string
}

// The charges of runs overruns of openWithLeft's agents at SayGM, each with its agent's earlier work of the day.
func userOvrOverrunCosts(runs int) []userOvrCost {
	return []userOvrCost{{model: userOvrDayWork, amount: userOvrDayWorkCharge, count: runs}, {model: "saygm-" + userOvrR2, amount: userOvrPastCharge, count: runs}}
}

// Charges of one kind, model and amount are told apart by their number alone, which counts gives out.
func userOvrCostKey(counts map[string]int, kind computemodel.ComputeChargeKind, model string, amount int64) string {
	charge := fmt.Sprintf("%s of %s at %d nanodollars", kind, model, amount)
	counts[charge] += 1
	return fmt.Sprintf("%s, number %d", charge, counts[charge])
}

// Every charge of a network, by its kind, the model it names and its amount.
func (self *userOvrWorld) costKeys(ctx context.Context, networkId sidecar.Id) ([]string, error) {
	db, err := self.env.Db()
	if err != nil {
		return nil, err
	}
	var keys []string
	err = db.Tx(ctx, func(tx operator.DbTx) error {
		keys = []string{}
		counts := map[string]int{}
		result, err := tx.Query(ctx, `SELECT kind, provider, coalesce(catalog_id, ''), amount_nano_usd FROM compute_charge WHERE network_id = $1`, networkId)
		if err != nil {
			return err
		}
		defer result.Close()
		for result.Next() {
			var kind, provider int16
			var model string
			var amount int64
			if err := result.Scan(&kind, &provider, &model, &amount); err != nil {
				return err
			}
			// openWithLeft and spend charge an agent's earlier work for no model
			if chargeKind := computemodel.ComputeChargeKind(kind); model == "" && chargeKind == computemodel.ComputeChargeKindInference {
				model = userOvrDayWork
			}
			keys = append(keys, userOvrCostKey(counts, computemodel.ComputeChargeKind(kind), model, amount))
		}
		return result.Err()
	}, operator.DbIsolationReadCommitted, operator.DbReadOnly)
	return keys, err
}

// The case's last step: what was said stands on the devices alone, the network was charged once for each call and for
// nothing else, its balance is its credit less those charges, its log holds what its devices signed, and every device
// says where the network's providers stand.
func (self *userOvrWorld) came(ctx context.Context, said []string, came *userOvrCame) {
	t, closing := self.t, self.closing
	t.Helper()
	for _, text := range said {
		closing.Plant(closing.currentCapture(), userOvrSaid, text)
	}
	screens, effects, networkId, name := closing.Screens(), closing.Effects(), sidecar.Id(came.network.NetworkId), came.network.Name
	self.bookNetworks(ctx, networkId)
	chargeKind, kindSpent, counts := "charge of "+name, map[computemodel.ComputeChargeKind]int64{}, map[string]int{}
	for _, cost := range came.costs {
		kindSpent[cost.chargeKind()] += int64(cost.count) * cost.amount
		for range cost.count {
			effects.Did(chargeKind, userOvrCostKey(counts, cost.chargeKind(), cost.model, cost.amount))
		}
	}
	effects.Read(chargeKind, func(ctx context.Context) ([]string, error) { return self.costKeys(ctx, networkId) })
	ledger := closing.computeLedger(came.network)
	ledger.Moves("credits "+name, name, self.settings.FundingNanoUsd+came.toppedUp)
	for kind, spent := range kindSpent {
		ledger.Moves(kind.String()+" "+name, name, -spent)
	}
	deviceNames := map[sidecar.Id]string{}
	for id, device := range came.others {
		deviceNames[id] = device
	}
	for _, desk := range came.desks {
		laptop := desk.name + "'s laptop"
		deviceNames[desk.core().Identity().SidecarId] = laptop
		screens.Showed(laptop, userOvrShownAgents, desk.shownAgents())
		screens.Reads(laptop, userOvrShownProviders, func(ctx context.Context) (string, error) { return desk.ur(ctx, "compute", "providers") })
		screens.Says(laptop, userOvrShownProviders, "SayGM (saygm)  "+came.saygm, "Engy (engy)  "+came.engy)
	}
	for _, phone := range came.phones {
		deviceNames[phone.caller.core.Identity().SidecarId] = phone.name
		screens.Reads(phone.name, userOvrShownProviders, func(context.Context) (string, error) { return phone.shownProviders() })
		screens.Says(phone.name, userOvrShownProviders, "saygm: "+came.saygm, "engy: "+came.engy)
	}
	network := &caseNetwork{network: came.network, client: came.client, deviceNames: deviceNames, community: came.community, statements: came.statements}
	if !came.community {
		// the network's own log and vaults
		network.draws = map[string]int64{sidecar.QuotaMeterEvs: 1}
	}
	self.expectAlarms(came.alarms)
	closing.expect(network)
	closing.finish(ctx, t)
}

// How a case on Dana's own network ends. Her phone only signs, and its app is not opened.
func (self *userOvrDana) came(ctx context.Context, said []string, came *userOvrCame) {
	self.t.Helper()
	checkUserPayPrivacy(self.t, self.World, self.serviceLog, said...)
	came.network, came.client, came.desks = self.laptop.device.Network, self.laptop.device.Follower().Client(), []*userOvrDesk{self.desk}
	came.others = map[sidecar.Id]string{self.phone.device.Sidecar().Identity().SidecarId: "Dana's phone"}
	self.desk.world.came(ctx, said, came)
}

// How a case on the team ends.
func (self *userOvrTeam) came(ctx context.Context, said []string, came *userOvrCame) {
	self.world.t.Helper()
	checkUserPayPrivacy(self.world.t, self.world.World, self.world.serviceLog, said...)
	first := self.ana.caller.device
	came.network, came.client, came.others = first.Network, first.Follower().Client(), map[sidecar.Id]string{}
	for _, person := range []*userOvrPerson{self.ana, self.ben, self.dee, self.cleo} {
		if person == nil {
			continue
		}
		came.desks = append(came.desks, person.userOvrDesk)
		if person.phone != nil {
			came.phones = append(came.phones, person.phone)
		}
	}
	for name, device := range map[string]*sidecart3.T3Device{"Finn's laptop": self.finn, "the runner": self.runner} {
		if device != nil {
			came.others[device.Sidecar().Identity().SidecarId] = name
		}
	}
	self.world.came(ctx, said, came)
}

// Puts right the TEE provider's record of its last call, which the broker would not believe, and has the broker charge
// it. Gives the charge.
func (self *userOvrWorld) correctRecord(ctx context.Context, inputTokens, outputTokens uint64) int64 {
	t := self.t
	t.Helper()
	records, prices := self.tee.chutes.Records(), self.tee.teeSettings
	all := records.All()
	last := all[len(all)-1]
	if !records.Drop(last.ProviderRequestId) {
		t.Fatalf("the provider has no record %s", last.ProviderRequestId)
	}
	charge := (int64(inputTokens)*prices.InputMicroUsdPerMillion + int64(outputTokens)*prices.OutputMicroUsdPerMillion) / 1_000
	last.Usage, last.ChargeMicroUsd = &computetest.FakeInferenceUsage{InputTokens: inputTokens, OutputTokens: outputTokens}, charge/1_000
	records.Add(last)
	bound := self.tee.authority.Bound()
	index := slices.IndexFunc(bound, func(lookup computeservice.ComputeTeeLookup) bool {
		return slices.Equal(lookup.NonceDigest[:], last.NonceDigest)
	})
	if index < 0 {
		t.Fatal("the broker bound no operation for the provider's last call")
	}
	if err := self.engine.RecoverTeeCharge(ctx, bound[index].OpKey); err != nil {
		t.Fatalf("charge the call by its corrected record: %v", err)
	}
	return charge
}
