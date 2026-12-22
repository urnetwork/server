package api

import (
	"context"
	"sync"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/sidecar/handler"
	"github.com/urnetwork/sidecar/model"
)

// The public feed and device read share one broker catalog and provider
// gates. As on the compute host, an absent verified policy
// (controller.InstallComputeTierPolicy) allows no TEE model. The API never
// asks a provider for a price or reads its keys.
var installComputeTierPrices = sync.OnceFunc(func() {
	handler.RegisterComputeTierPrices(func(env operator.Env, ctx context.Context) (*model.ComputePriceList, error) {
		source, err := controller.ComputeTierPriceListSource(env)
		if err != nil {
			return nil, err
		}
		return source.PriceList(ctx)
	})
})
