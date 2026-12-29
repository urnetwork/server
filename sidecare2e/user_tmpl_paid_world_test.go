//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// A model Dana pays for in the templates' world (DESIGN-COMPUTE §41.19): a TEE seller's, which each device's signed
// policy names and its catalog prices, beside the world's broker that takes her raise of a run's budget (§14.3). The
// answers are the world's scripted model's own, and each call is charged by the catalog's price.
package sidecare2e

import (
	"context"
	"crypto/x509"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	tmplPaidModelName = "paid"
	// As Dana picks it, from the seller at its one effort.
	tmplPaidModelPick = userTeeProvider + "-" + tmplPaidModelName + "-off"
	// $1 a million tokens, read or written.
	tmplPaidNanoUsdPerToken = 1000
	// More than the phone takes to sign what she decided.
	tmplPaidClockLead = time.Minute
)

// The paid model of a world, whose methods do nothing on a nil one.
type tmplPaidModel struct {
	ledger  *computeLedgerWorld
	seller  *parTeeModels
	catalog *protocol.InferCatalogAnswer
	// The seller's models, each with its price in nano-dollars a token, read or written.
	prices map[string]uint64
	// Sees each call before the seller answers it, and an error of it ends the call. Nil sees none.
	watch func(call *sidecar.InferCall) error
}

// Runs body as withTmplHostedClose does, where Dana's agents work with the paid model she picked.
func withTmplPaidWorld(t *testing.T, closing *caseClose, name string, repositories map[string]map[string]string, body func(context.Context, testing.TB, *tmplHostedWorld)) {
	t.Helper()
	withTmplSellerWorld(t, closing, name, repositories, map[string]uint64{tmplPaidModelName: tmplPaidNanoUsdPerToken}, body)
}

// The same where the seller has the models of prices. Dana's agents work with the one named tmplPaidModelName.
func withTmplSellerWorld(t *testing.T, closing *caseClose, name string, repositories map[string]map[string]string, prices map[string]uint64, body func(context.Context, testing.TB, *tmplHostedWorld), options ...func(t testing.TB, world *tmplChecksWorld)) {
	t.Helper()
	runTmplChecksClosed(t, closing, name, repositories, true, func(ctx context.Context, t testing.TB, world *tmplChecksWorld) {
		ledger := world.paid.ledger
		if rebuilt, err := computeledger.ComputeRebuild(ledger.env, ctx, ledger.settings, sidecar.Id(world.network.NetworkId), ledger.inferenceBudgets); err != nil || !rebuilt {
			t.Fatalf("create the network's budget projection: %t, %v", rebuilt, err)
		}
		pick := tmplPaidModelPick
		if _, err := world.laptop.core.InferSetModels(ctx, &sidecar.InferModelsChange{Default: &pick}); err != nil {
			t.Fatalf("pick the paid model: %v", err)
		}
		runTmplHosted(ctx, t, world, name, repositories, nil, body)
	}, append([]func(t testing.TB, world *tmplChecksWorld){func(t testing.TB, world *tmplChecksWorld) {
		world.link = newTmplDeliveryLink(t)
		world.paid = &tmplPaidModel{prices: prices, seller: &parTeeModels{clock: sidecar.RealClock{}, model: world.model}}
	}}, options...)...)
}

// Adds the broker's block to a world that is about to be made.
func (self *tmplPaidModel) prepare(settings *WorldSettings) {
	if self != nil {
		configureComputeLedgerWorld(settings, "")
		// what evs has yet to purge as it stops, over a minute's wait, is nothing a case here reads
		settings.EvsPurgeDrainTimeout = time.Second
	}
}

// Starts the broker of the world just made.
func (self *tmplPaidModel) attach(t testing.TB, world *tmplChecksWorld) {
	t.Helper()
	if self == nil {
		return
	}
	self.ledger = attachComputeLedgerWorld(t, world.World)
	if err := world.Start(worldBlockComputeLedger); err != nil {
		t.Fatal(err)
	}
}

// Points a device at the world's broker.
func (self *tmplPaidModel) configure(settings *sidecar.SidecarSettings) {
	if self != nil {
		self.ledger.configureDevice("", settings)
		// a run waits by its schedule's clock, which is weeks past the one her requests are dated by
		settings.Mcp.ApprovalRequestTimeout = tmplChecksRunnerLife
	}
}

// Lists the models in a policy before it is signed.
func (self *tmplPaidModel) define(t testing.TB, policy *sidecar.ComputePolicy) {
	t.Helper()
	if self == nil {
		return
	}
	provider := policy.Provider(userTeeProvider)
	if provider == nil {
		t.Fatal("the fixture policy lost its TEE seller")
	}
	if self.catalog == nil {
		self.catalog = &protocol.InferCatalogAnswer{Version: 1, PublishedMs: time.Now().UnixMilli()}
		for _, name := range slices.Sorted(maps.Keys(self.prices)) {
			perMillion := int64(self.prices[name]) * 1_000_000
			self.catalog.Models = append(self.catalog.Models, &protocol.InferCatalogModel{
				Provider: provider.Id, Model: name, ProviderModelId: sidecar.NewId().String(), Kind: protocol.InferCatalogModelKind_INFER_CATALOG_MODEL_KIND_TEE,
				Label: string(provider.Label), ServingCodeUnmeasured: provider.Label == sidecar.ComputeLabelAp, Efforts: []string{"off"}, DefaultEffort: "off",
				ContextWindow: 65536, MaxOutput: 4096, Tools: true, Modalities: []string{"text"}, InputNanoUsdPerMillion: perMillion, OutputNanoUsdPerMillion: perMillion,
			})
		}
	}
	provider.Models = nil
	for _, model := range self.catalog.Models {
		provider.Models = append(provider.Models, &sidecar.ComputePolicyModel{Model: model.Model, Family: "synthetic-" + model.Model, ProviderModelId: model.ProviderModelId})
	}
}

// Readies the broker for a raise that a person is about to approve and runner to present: it knows runner, and its clock,
// which stands still, is past the time her phone signs at, for it takes no decision from its future.
func (self *tmplPaidModel) follow(ctx context.Context, runner *sidecart3.T3Device) {
	self.ledger.awaitApiProjection(ctx, runner)
	if ahead := time.Now().UTC().Add(tmplPaidClockLead).Truncate(time.Millisecond); self.ledger.clock.Now().Before(ahead) {
		self.ledger.clock.AdvanceTo(ahead)
	}
}

// Gives a device the router that reaches the model, and the world's broker for what its people approve.
func (self *tmplPaidModel) install(t testing.TB, core *sidecar.Sidecar, policy *computetest.FakePolicyDevice) {
	t.Helper()
	if self == nil {
		return
	}
	infer, err := sidecar.NewEnrolledDirectInferForTest(&sidecar.EnrolledDirectInferTestArgs{
		Device: core, Policy: policy.Gate, PolicyStore: policy.Store, BrokerHttp: self.ledger.apiClient(), ProviderRoots: x509.NewCertPool(), TeePath: self,
		Catalog: func(context.Context) (*protocol.InferCatalogAnswer, error) { return self.catalog, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := infer.InstallOnDevice(); err != nil {
		t.Fatal(err)
	}
	if err := infer.InstallBroker(); err != nil {
		t.Fatal(err)
	}
}

// See sidecar.InferRemotePath. The seller answers as parTeeModels does, and each call costs its tokens' price.
func (self *tmplPaidModel) Infer(ctx context.Context, call *sidecar.InferCall, emit sidecar.InferEmit) error {
	if self.watch != nil {
		if err := self.watch(call); err != nil {
			return err
		}
	}
	price := self.prices[call.Entry.Model]
	return self.seller.Infer(ctx, call, func(event *sidecar.InferEvent) {
		if event.Usage != nil {
			charged, usage := *event, *event.Usage
			usage.ChargeNanoUsd = uint64(usage.InputTokens+usage.OutputTokens) * price
			charged.Usage = &usage
			event = &charged
		}
		emit(event)
	})
}
