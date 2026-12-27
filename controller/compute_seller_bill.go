package controller

// The TEE sellers' monthly bills in this environment (DESIGN-COMPUTE §50.11, D-CACHE-25): config's
// compute_seller_bills.yml, which an operator writes from each seller's invoice or usage export, against the cached
// tokens the ledger's own charges served. compute_provider_prices reads it (NewComputeProviderPricesRun), so a model's
// cached price follows its bill from the first run after the month is entered. With no file every model keeps the price
// its seller's catalog lists.

import (
	"context"
	"errors"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar/computeservice"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
)

// The check over this environment's file and env's ledger, both read anew each time.
func computeSellerBillCheck(env operator.Env) *computeservice.ComputeCachedPriceCheckArgs {
	return &computeservice.ComputeCachedPriceCheckArgs{
		Bills: computeservice.NewComputeSellerBillFile(readComputeSellerBills, nil),
		Served: func(ctx context.Context, start time.Time, end time.Time) ([]*sidecarmodel.ComputeServedCachedTokens, error) {
			return sidecarmodel.ComputeServedCachedTokenSums(env, ctx, start, end)
		},
	}
}

// The file's bytes, nil where this environment has none. One that cannot be read is an error, so a mount that is away
// does not pass for a month nobody entered.
func readComputeSellerBills() ([]byte, error) {
	file, err := server.Config.SimpleResource(computeservice.ComputeSellerBillFileName)
	if err != nil {
		if errors.Is(err, server.ErrResourceNotFound) && !errors.Is(err, server.ErrResourceUnavailable) {
			return nil, nil
		}
		return nil, err
	}
	return file.BytesE()
}
