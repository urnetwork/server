package api

import (
	"context"
	"sync"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/handler"
	"github.com/urnetwork/sidecar/model"
)

// The public feed and device read share one broker catalog and provider
// gates. As on the compute host, an absent verified policy allows no TEE
// model. The API never asks a provider for a price or reads its keys.
var installComputeTierPrices = sync.OnceFunc(func() {
	handler.RegisterComputeTierPrices(func(env operator.Env, ctx context.Context) (*model.ComputePriceList, error) {
		db, err := env.Db()
		if err != nil {
			return nil, err
		}
		providers := computeservice.DefaultComputeProviderSettings()
		if name, err := server.Env(); err == nil {
			providers.Environment = name
		}
		registry, err := computeservice.NewComputeProviderRegistry(&computeservice.ComputeProviderRegistryArgs{Settings: providers, Db: env.Db})
		if err != nil {
			return nil, err
		}
		source, err := computeservice.NewComputePriceListSource(&computeservice.ComputePriceListSourceArgs{Db: db, Registry: registry})
		if err != nil {
			return nil, err
		}
		return source.PriceList(ctx)
	})
})
