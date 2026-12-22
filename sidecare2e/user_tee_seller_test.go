//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TEE-7 and TEE-8: a model that several verified sellers serve. No device reads a seller's own price yet, so no price
// moves a run: these cases hold the device to that, and to the person's switch, and name what waits.
package sidecare2e

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userTeeWeights    = "testmodel-fp8"
	userTeeBenchTasks = "harness-tasks-1"
	userTeeBenchScore = 90
)

// Another TEE seller of the model, which the policy pins beside the picked one.
type userTeeOtherSeller struct {
	service *computetest.FakeTeeService
	prices  *computetest.FakeSellerPrices
	model   *computetest.FakeInferenceModel
}

// A seller of the model named slug, its price percent of the picked seller's and published on a list of its own.
func (self *userTeeWorld) addSeller(slug string, percent int64, weights string, score int32) *userTeeOtherSeller {
	self.t.Helper()
	provider, err := computetest.NewFakeInferenceProvider(&computetest.FakeInferenceProviderArgs{
		Kind: computetest.FakeInferenceProviderChutes, Seed: userTeeSeed + " " + slug, Clock: self.seller.clock,
	})
	if err != nil {
		self.t.Fatal(err)
	}
	self.t.Cleanup(provider.Close)
	model := *self.seller.model
	model.ModelId = slug + "-" + userTeeModelPart
	model.InputMicroUsdPerMillion = model.InputMicroUsdPerMillion * percent / 100
	model.OutputMicroUsdPerMillion = model.OutputMicroUsdPerMillion * percent / 100
	model.CachedInputMicroUsdPerMillion = model.CachedInputMicroUsdPerMillion * percent / 100
	seller := &userTeeOtherSeller{model: &model}
	if seller.service, err = provider.ServeTee(&computetest.FakeTeeServeArgs{Tee: self.seller.evidence, Slug: slug, Models: []*computetest.FakeTeeModel{{
		Model: &model, Weights: weights, BenchTasks: userTeeBenchTasks, BenchScore: &score, Instances: userTeeMachines(2),
	}}}); err != nil {
		self.t.Fatal(err)
	}
	seller.prices = seller.service.ServePrices("")
	return seller
}

// Publishes a policy that pins others beside the picked seller, each with its weights, its bench and its price list.
func (self *userTeeWorld) pinSellers(others ...*userTeeOtherSeller) {
	self.t.Helper()
	self.publishPolicy(func(policy *sidecar.ComputePolicy) {
		score := int32(userTeeBenchScore)
		picked := policy.Provider(userTeeSlug).Models[0]
		picked.Weights, picked.BenchTasks, picked.BenchScore = userTeeWeights, userTeeBenchTasks, &score
		for _, other := range others {
			other.service.ApplyPolicy(policy)
			other.prices.PinList(policy.Provider(other.service.Slug()))
		}
	})
}

// Has the broker list others beside the picked seller, each at percent of its real price. The rows are the broker's own
// word: it buys from none of them.
func (self *userTeeWorld) listSellers(percent int64, others ...*userTeeOtherSeller) {
	self.ingress.setRelist(func(answer *protocol.InferCatalogAnswer) {
		index := slices.IndexFunc(answer.Models, func(model *protocol.InferCatalogModel) bool { return model.GetProvider() == userTeeSlug })
		if index < 0 {
			return
		}
		picked := answer.Models[index]
		picked.Weights = userTeeWeights
		for _, other := range others {
			model := proto.Clone(picked).(*protocol.InferCatalogModel)
			model.Provider, model.ProviderModelId = other.service.Slug(), other.model.ModelId
			model.InputNanoUsdPerMillion = other.model.InputMicroUsdPerMillion * 1000 * percent / 100
			model.OutputNanoUsdPerMillion = other.model.OutputMicroUsdPerMillion * 1000 * percent / 100
			model.CachedInputNanoUsdPerMillion = other.model.CachedInputMicroUsdPerMillion * 1000 * percent / 100
			answer.Models = append(answer.Models, model)
		}
	})
}

// The models the person opened to any verified seller, as her app shows them.
func (self *userTeePerson) requireAnySeller(want ...string) {
	self.world.t.Helper()
	encoded, err := self.app.Models().Settings()
	if err != nil {
		self.world.t.Fatal(err)
	}
	settings := &sidecar.InferModelsSettings{}
	if err := json.Unmarshal([]byte(encoded), settings); err != nil {
		self.world.t.Fatal(err)
	}
	if !slices.Equal(settings.AnySeller, want) || settings.Unreadable {
		self.world.t.Fatalf("her settings open %q to any verified seller, wanted %q", settings.AnySeller, want)
	}
}

// Whether the picker offers the switch on the seller's model.
func (self *userTeePerson) requireSellerSwitch(offered bool) {
	self.world.t.Helper()
	encoded, err := self.app.Models().Picker("chat", true)
	if err != nil {
		self.world.t.Fatal(err)
	}
	picker := &sidecar.InferPicker{}
	if err := json.Unmarshal([]byte(encoded), picker); err != nil {
		self.world.t.Fatal(err)
	}
	row := picker.Entry(userTeeModel)
	if row == nil || row.Worker == nil || row.Disabled != "" {
		self.world.t.Fatalf("the picker does not offer %s: %+v", userTeeModel, row)
	}
	if row.Worker.SellerEligible != offered {
		self.world.t.Fatalf("the picker offers any verified seller on %s %t, wanted %t", userTeeModel, row.Worker.SellerEligible, offered)
	}
}

// No call and no evidence read reached a seller the person did not pick.
func requireUserTeeUntaken(t testing.TB, others ...*userTeeOtherSeller) {
	t.Helper()
	for _, other := range others {
		if calls, reads := len(other.service.Calls()), len(other.service.EvidenceReads()); calls != 0 || reads != 0 {
			t.Fatalf("%s was sent %d calls and asked for evidence %d times", other.service.Slug(), calls, reads)
		}
	}
}

// See INTEGRATION.md, TEE-7: the switch, whose it is, and the sellers a run is never moved to.
func TestE2eUserTee7(t *testing.T) {
	runUserTeeCase(t, 7, &userTeeWorldArgs{Instances: userTeeMachines(3), FirstTokenP95: 2 * time.Second}, func(ctx context.Context, world *userTeeWorld) {
		// the same weights within the margin and 30% cheaper; the model in FP4; the same weights 5 points under
		qtest := world.addSeller("qtest", 70, userTeeWeights, userTeeBenchScore-1)
		rtest := world.addSeller("rtest", 10, "testmodel-fp4", userTeeBenchScore)
		stest := world.addSeller("stest", 10, userTeeWeights, userTeeBenchScore-5)
		others := []*userTeeOtherSeller{qtest, rtest, stest}
		world.pinSellers(others...)
		world.listSellers(100, others...)
		dana := world.addPerson(ctx, "user-tee-7-dana")

		// Step 1: off, and every run is at the seller the model's name names.
		dana.requireSellerSwitch(true)
		dana.requireAnySeller()
		off := dana.newAgent("before", userTeeModel, sidecar.HarnessHedgeOff)
		off.requireServed(ctx, "Juniper canary: count the crates.", "Maple canary: nine.", userTeeRegion)
		world.cutAt(ctx, 0, 2, dana)

		// Only she turns it on: her agent's program and its MCP session are refused, and her settings stand.
		checkUserTeeAgentWrites(ctx, world, dana, "--any-seller="+userTeeModel)
		dana.requireAnySeller()

		// Step 2: she turns it on at her terminal, off in the app and on again there.
		dana.cli.confirm(world.t, ctx, "set the models key?", "models", "set", "--any-seller="+userTeeModel)
		dana.requireAnySeller(userTeeModel)
		if err := dana.app.Models().SetSettings(`{"any_seller":[]}`); err != nil {
			world.t.Fatal(err)
		}
		dana.requireAnySeller()
		if err := dana.app.Models().SetSettings(`{"any_seller":["` + userTeeModel + `"]}`); err != nil {
			world.t.Fatal(err)
		}
		dana.requireAnySeller(userTeeModel)
		world.cutAt(ctx, 1, 2, dana)

		// Three cheaper sellers are listed and none has shown its device a price of its own, so a new run and the one
		// under way both stay where she picked.
		on := dana.newAgent("after", userTeeModel, sidecar.HarnessHedgeOff)
		for range 3 {
			on.requireServed(ctx, "Count them again.", "Still nine.", userTeeRegion)
		}
		off.requireServed(ctx, "And the barrels?", "Two.", userTeeRegion)
		requireUserTeeUntaken(world.t, others...)

		// Step 4: where the only other seller has the model in FP4 there is nothing to open, whatever it asks.
		world.pinSellers(rtest)
		world.listSellers(100, rtest)
		dana.fetchPolicy(ctx)
		dana.requireSellerSwitch(false)
		on.requireServed(ctx, "Close the count.", "Closed.", userTeeRegion)
		requireUserTeeUntaken(world.t, others...)

		world.requireScriptSpent(0)
		calls := dana.modelCalls(ctx)
		if len(calls) != 6 {
			world.t.Fatalf("the record holds %d model calls, wanted 6: %s", len(calls), dana.recordState())
		}
		for _, call := range calls {
			if call.body.GetProvider() != userTeeSlug || call.body.GetAttestation().GetProvider() != userTeeSlug || call.body.GetSellerChoice() == "" {
				world.t.Fatalf("a recorded call names seller %q, evidence of %q and choice %q", call.body.GetProvider(),
					call.body.GetAttestation().GetProvider(), call.body.GetSellerChoice())
			}
		}
		world.requireLedger(ctx, directFixtureFunding, dana)
		world.requirePrivate(map[string]string{"TEE-7 prompt": "Juniper canary", "TEE-7 answer": "Maple canary"})
	})
}

// TEE-7's runs at the cheapest seller.
func TestE2eUserTee7CheapestSeller(t *testing.T) {
	t.Skip("not run: nothing starts a run at another verified seller. inferTeeSellerChoice has no constructor outside its tests, it takes a price " +
		"only from an authenticated read of the seller's own, which no build has (DESIGN-COMPUTE QD-2130), and the broker's TEE adapter admits " +
		"provider chutes alone (computeservice/broker_tee_install.go). So the start at qtest, the attended run's 100 ms bound, stest's return " +
		"within the margin, the 10% bound, seller_choice any_verified and the picker's lowest price at 2 sellers have nothing to show them")
}

// See INTEGRATION.md, TEE-8: a price the broker made up moves no run.
func TestE2eUserTee8(t *testing.T) {
	runUserTeeCase(t, 8, &userTeeWorldArgs{Instances: userTeeMachines(3), FirstTokenP95: 2 * time.Second}, func(ctx context.Context, world *userTeeWorld) {
		// a real saving of 5%, which the broker lists as half
		qtest := world.addSeller("qtest", 95, userTeeWeights, userTeeBenchScore)
		world.pinSellers(qtest)
		world.listSellers(50, qtest)
		dana := world.addPerson(ctx, "user-tee-8-dana")
		dana.requireSellerSwitch(true)
		dana.cli.confirm(world.t, ctx, "set the models key?", "models", "set", "--any-seller="+userTeeModel)
		dana.requireAnySeller(userTeeModel)
		if answer, err := qtest.prices.Document().Tier(qtest.model.ModelId, "interactive"); err != nil || answer.InputNanoUsdPerMillion != userTeeInputPrice*1000*95/100 {
			world.t.Fatalf("qtest's own list asks %d: %v", answer.InputNanoUsdPerMillion, err)
		}
		world.cutAt(ctx, 0, 2, dana)

		// Step 1: the run is at the seller she picked, by the broker's price for the other or not.
		agent := dana.newAgent("stock", userTeeModel, sidecar.HarnessHedgeOff)
		agent.requireServed(ctx, "Juniper canary: price the crates.", "Maple canary: forty.", userTeeRegion)
		requireUserTeeUntaken(world.t, qtest)

		// Also: a list that cannot be fetched changes nothing.
		qtest.prices.SetFailing(true)
		world.cutAt(ctx, 1, 2, dana)
		failing := dana.newAgent("stock-again", userTeeModel, sidecar.HarnessHedgeOff)
		failing.requireServed(ctx, "Price them again.", "Forty still.", userTeeRegion)
		requireUserTeeUntaken(world.t, qtest)

		world.requireScriptSpent(0)
		for _, call := range dana.modelCalls(ctx) {
			if call.body.GetProvider() != userTeeSlug {
				world.t.Fatalf("a recorded call names seller %q", call.body.GetProvider())
			}
		}
		world.requireLedger(ctx, directFixtureFunding, dana)
		world.requirePrivate(map[string]string{"TEE-8 prompt": "Juniper canary", "TEE-8 answer": "Maple canary"})
	})
}

// TEE-8's check of a price against its seller's own.
func TestE2eUserTee8SellerPrice(t *testing.T) {
	t.Skip("not run: no device reads a seller's own price. A policy may pin price_list or price_key, and no build has a reader or a format for " +
		"either: inferTeeSellerChoice takes the read as a function no product code supplies (DESIGN-COMPUTE QD-2130). So no mismatch is refused " +
		"or reported, no signed price starts a run at qtest, and no list travels the tunnel for the broker to see only its host, sizes and times")
}
