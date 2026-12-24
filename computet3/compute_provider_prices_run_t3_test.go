//go:build sidecar_pending

// The hourly price job as a taskworker runs it (computeservice's provider_prices_run.go) on the private PostgreSQL:
// what stands without a policy, two workers at once, and the room price a person is then shown.
package computet3

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
)

func TestComputeProviderPricesRunOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		providers := computeservice.DefaultComputeProviderSettings()
		providers.Environment = "main"
		providers.ProviderEnvironments = map[computeservice.ComputeProviderId][]string{computeservice.ComputeProviderIdCathedral: {"main"}}
		var policy *sidecar.ComputePolicy
		worker := func() func(context.Context) error {
			run, err := computeservice.NewComputeProviderPricesRun(&computeservice.ComputeProviderPricesRunArgs{
				Env: t3.env, Policy: func() *sidecar.ComputePolicy { return policy }, Providers: providers,
				SecretFile: func(string) ([]byte, error) {
					t3.t.Error("the price of a room as offered needs no credential")
					return nil, errors.New("no file")
				},
			})
			if err != nil {
				t3.t.Fatal(err)
			}
			return run
		}
		counts := func() (int64, int64) {
			return t3.queryInt(`SELECT count(*) FROM compute_provider_price`), t3.queryInt(`SELECT count(*) FROM compute_catalog_version`)
		}
		store := computeservice.NewComputeProviderStore(t3.db, providers)
		gate, ok := computeservice.ComputeProviderGateOf(computeservice.ComputeProviderIdCathedral)
		if !ok {
			t3.t.Fatal("cathedral has no gate")
		}

		// a policy that isn't held yet: nothing is written
		if err := worker()(t3.ctx); !errors.Is(err, computeservice.ErrComputePricesNoPolicy) {
			t3.t.Fatalf("a run without a policy: %v", err)
		}
		if prices, versions := counts(); prices != 0 || versions != 0 {
			t3.t.Fatalf("a run without a policy wrote %d prices and %d versions", prices, versions)
		}

		// a provider whose gate nobody recorded has no price, whatever this release enables
		policy = &sidecar.ComputePolicy{}
		registry, err := computeservice.NewComputeProviderRegistry(&computeservice.ComputeProviderRegistryArgs{Settings: providers, Db: t3.env.Db})
		if err != nil {
			t3.t.Fatal(err)
		}
		if err := worker()(t3.ctx); err != nil {
			t3.t.Fatal(err)
		}
		if prices, _ := counts(); prices != 0 {
			t3.t.Fatalf("%d prices of a provider without its gate", prices)
		}
		t3.mustExec(`DELETE FROM compute_catalog_version`)
		if _, err := store.RecordGate(t3.ctx, computeservice.ComputeProviderIdCathedral,
			&computeservice.ComputeProviderGateResult{Gate: gate, Passed: true, By: "a test"}, time.Now()); err != nil {
			t3.t.Fatal(err)
		}

		// two workers whose schedules meet, each a process of its own
		runs := []func(context.Context) error{worker(), worker()}
		outcomes := make([]error, len(runs))
		var meet sync.WaitGroup
		for i, run := range runs {
			meet.Go(func() { outcomes[i] = run(t3.ctx) })
		}
		meet.Wait()
		for i, err := range outcomes {
			if err != nil && !errors.Is(err, computeservice.ErrComputeCatalogRace) {
				t3.t.Fatalf("worker %d: %v", i, err)
			}
		}
		for _, run := range runs {
			if err := run(t3.ctx); err != nil {
				t3.t.Fatal(err)
			}
		}
		if _, versions := counts(); versions != 1 {
			t3.t.Fatalf("%d versions were published", versions)
		}

		prices, err := computeservice.NewComputePriceListSource(&computeservice.ComputePriceListSourceArgs{
			Db: t3.db, Registry: registry, Policy: func() *sidecar.ComputePolicy { return policy },
		})
		if err != nil {
			t3.t.Fatal(err)
		}
		list, err := prices.PriceList(t3.ctx)
		if err != nil || len(list.Enclaves) == 0 {
			t3.t.Fatalf("the price list: %+v, %v", list, err)
		}
		reads, err := store.LatestPriceReads(t3.ctx, computeservice.ComputeProviderIdCathedral)
		if err != nil {
			t3.t.Fatal(err)
		}
		costs := map[string]int64{}
		for _, read := range reads {
			costs[read.ItemId] = read.HourNanoGamma
		}
		for _, room := range list.Enclaves {
			if room.Provider != string(computeservice.ComputeProviderIdCathedral) || costs[room.ShapeId] <= 0 || room.HourNanoUsd <= costs[room.ShapeId] {
				t3.t.Fatalf("a room at %+v, which costs %d", room, costs[room.ShapeId])
			}
		}
	})
}
