//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TEE-7 and TEE-8: a model that several verified sellers serve. No device reads a seller's own price yet, so no price
// moves a run: these cases hold the device to that, and to the person's switch, and name what waits.
package sidecare2e

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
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
	machines := userTeeMachines(2)
	if self.args.GpuModel != "" {
		// as the picked seller's have
		machines = userTeeOnGpus(slug, machines)
	}
	if seller.service, err = provider.ServeTee(&computetest.FakeTeeServeArgs{Tee: self.seller.evidence, Slug: slug, ApiHost: "api." + slug + ".example", GpuModel: self.args.GpuModel, Models: []*computetest.FakeTeeModel{{
		Model: &model, Weights: weights, BenchTasks: userTeeBenchTasks, BenchScore: &score, Instances: machines,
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

// Every model her app's picker shows for a chat.
func (self *userTeePerson) picker() *sidecar.InferPicker {
	self.world.t.Helper()
	encoded, err := self.app.Models().Picker("chat", true)
	if err != nil {
		self.world.t.Fatal(err)
	}
	picker := &sidecar.InferPicker{}
	if err := json.Unmarshal([]byte(encoded), picker); err != nil {
		self.world.t.Fatal(err)
	}
	return picker
}

// Whether the picker offers the switch on the seller's model.
func (self *userTeePerson) requireSellerSwitch(offered bool) {
	self.world.t.Helper()
	row := self.picker().Entry(userTeeModel)
	if row == nil || row.Worker == nil || row.Disabled != "" {
		self.world.t.Fatalf("the picker does not offer %s: %+v", userTeeModel, row)
	}
	if row.Worker.SellerEligible != offered {
		self.world.t.Fatalf("the picker offers any verified seller on %s %t, wanted %t", userTeeModel, row.Worker.SellerEligible, offered)
	}
}

// Every prepare named the seller the person picked, and nobody reached for another's evidence, machines or price list:
// the broker's tunnel looks a host up before it learns that nothing answers there.
func (self *userTeeWorld) requireUntaken(others ...*userTeeOtherSeller) {
	self.t.Helper()
	prepared := self.ingress.preparedModels()
	if len(prepared) == 0 || slices.ContainsFunc(prepared, func(model string) bool { return model != userTeeModel }) {
		self.t.Fatalf("the prepares name %q, wanted %s alone", prepared, userTeeModel)
	}
	reached := map[string]bool{}
	for _, call := range self.seller.net.Calls() {
		reached[call.Host] = true
	}
	if !reached[strings.ToLower(self.seller.service.ApiHost())] {
		self.t.Fatalf("the net saw no read of the picked seller's evidence, only %v", reached)
	}
	for _, other := range others {
		if reached[strings.ToLower(other.service.ApiHost())] || reached[other.prices.Host()] || len(other.prices.Reads()) != 0 {
			self.t.Fatalf("%s, which she did not pick, was reached: %v", other.service.Slug(), reached)
		}
	}
}

// See INTEGRATION.md, TEE-7: the switch, whose it is, and the sellers a run is never moved to.
func TestE2eUserTee7(t *testing.T) {
	runUserTeeCase(t, 7, &userTeeWorldArgs{Instances: userTeeMachines(3), FirstTokenP95: 2 * time.Second, Close: func(closing *caseClose) {
		leaveUserTeeChecks(closing, userTeeRecorded)
		closing.Screens().Says(userTeeLaptop, userTeeView, "Maple canary: nine.", "Still nine.", "Closed.")
	}}, func(ctx context.Context, world *userTeeWorld) {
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
		world.requireUntaken(others...)

		// Step 4: where the only other seller has the model in FP4 there is nothing to open, whatever it asks.
		world.pinSellers(rtest)
		world.listSellers(100, rtest)
		dana.fetchPolicy(ctx)
		dana.requireSellerSwitch(false)
		on.requireServed(ctx, "Close the count.", "Closed.", userTeeRegion)
		world.requireUntaken(others...)

		world.requireScriptSpent(0)
		calls := dana.modelCalls(ctx)
		if len(calls) != 6 {
			world.t.Fatalf("the record holds %d model calls, wanted 6: %s", len(calls), dana.recordState())
		}
		for _, call := range calls {
			if call.body.GetProvider() != userTeeSlug || call.body.GetAttestation().GetProvider() != userTeeSlug || call.body.GetSellerChoice() != "picked" {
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
	t.Skip("not run: no run starts at another verified seller. The device's choice is built (infer_tee_seller_run.go), but it takes a price only from " +
		"the seller's own list, and inferTeeSellerPriceReaders holds a reader of no seller's list until one is approved (DESIGN-COMPUTE QD-2130; CO-145 and QD-1697 hold it), and the " +
		"broker's TEE adapter admits provider chutes alone (computeservice/broker_tee_install.go; a second seller's is deferred, QD-1836). So the start at qtest, the attended run's 100 ms bound, stest's return " +
		"within the margin, the 10% bound, seller_choice any_verified and the picker's lowest price at 2 sellers have nothing to show them")
}

// See INTEGRATION.md, TEE-8: a price the broker made up moves no run.
func TestE2eUserTee8(t *testing.T) {
	runUserTeeCase(t, 8, &userTeeWorldArgs{Instances: userTeeMachines(3), FirstTokenP95: 2 * time.Second, Close: func(closing *caseClose) {
		leaveUserTeeChecks(closing, userTeeRecorded)
		closing.Screens().Says(userTeeLaptop, userTeeView, "Maple canary: forty.", "Forty still.")
	}}, func(ctx context.Context, world *userTeeWorld) {
		// Its own list asks 5% less than the picked seller, and the broker lists it at half of that.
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
		// what the broker says of it reached her: half of that
		if row := dana.picker().Entry("qtest-" + userTeeModelPart + "-off"); row == nil || !strings.HasSuffix(row.Price, " · $0.00475 in / $0.019 out per M") {
			world.t.Fatalf("her picker shows the other seller's model as %+v", row)
		}
		world.cutAt(ctx, 0, 2, dana)

		// Step 1: the run starts at the seller she picked, whatever the broker says the other asks. No device reads the
		// other's list yet, so none is asked for here either (TestE2eUserTee8SellerPrice).
		agent := dana.newAgent("stock", userTeeModel, sidecar.HarnessHedgeOff)
		agent.requireServed(ctx, "Juniper canary: price the crates.", "Maple canary: forty.", userTeeRegion)
		world.requireUntaken(qtest)

		// nor does the next new run
		world.cutAt(ctx, 1, 2, dana)
		dana.newAgent("stock-again", userTeeModel, sidecar.HarnessHedgeOff).requireServed(ctx, "Price them again.", "Forty still.", userTeeRegion)
		world.requireUntaken(qtest)

		world.requireScriptSpent(0)
		calls := dana.modelCalls(ctx)
		if len(calls) != 2 {
			world.t.Fatalf("the record holds %d model calls, wanted 2: %s", len(calls), dana.recordState())
		}
		for _, call := range calls {
			if call.body.GetProvider() != userTeeSlug || call.body.GetSellerChoice() != "picked" {
				world.t.Fatalf("a recorded call names seller %q and choice %q", call.body.GetProvider(), call.body.GetSellerChoice())
			}
		}
		world.requireLedger(ctx, directFixtureFunding, dana)
		world.requirePrivate(map[string]string{"TEE-8 prompt": "Juniper canary", "TEE-8 answer": "Maple canary"})
	})
}

// TEE-8's check of a price against its seller's own.
func TestE2eUserTee8SellerPrice(t *testing.T) {
	t.Skip("not run: no device reads a seller's own price. The fetch over the evidence tunnel is built (infer_tee_seller_price.go), but each seller " +
		"writes its list its own way, inferTeeSellerPriceReaders holds a reader of none until one is approved, and no form for a signed price, a " +
		"policy's price_key, is settled (DESIGN-COMPUTE QD-2130, whose live reads CO-145 and QD-1697 hold). So no mismatch is refused or reported, no signed price starts a run at qtest, no list travels the tunnel for the broker " +
		"to see only its host, sizes and times, and there is no fetch of one to fail")
}
