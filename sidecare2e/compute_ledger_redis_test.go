//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack

// A Redis for the compute ledger alone, so that a case can lose it while the authorization services and the test's
// environment keep theirs.

package sidecare2e

import (
	"context"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar/sidecartest/localstack"

	"github.com/urnetwork/server/core"
	"github.com/urnetwork/server/sidecarhost"
)

// Gives the API's ledger and the broker the dedicated Redis at authority through their existing Env, so a case can lose
// it. The authorization services and TestEnv keep their own Redis.
func installComputeLedgerRedis(ctx context.Context, world *computeLedgerWorld, authority string) {
	world.t.Helper()
	settings := localstack.DefaultRedisSettings()
	settings.SeedAddresses = []string{authority}
	// The fixture client opens a socket for each command, since the case is the ledger's recovery after the loss and
	// not a stale socket's.
	settings.IdleConnectionCount = 0
	cache, err := localstack.NewRedis(ctx, settings)
	if err != nil {
		world.t.Fatal(err)
	}
	world.closes = append(world.closes, cache.Close)
	host := sidecarhost.NewServiceHost(world.t3.Context(), &sidecarhost.ServiceHostOptions{
		Postgres: true, Blobs: world.clusters(), Clock: world.clock, ServiceTokens: world.t3.ServiceTokens(),
	})
	host.Redis = cache
	env, err := core.NewProcessEnv("api", host)
	if err != nil {
		world.t.Fatal(err)
	}
	sellerEnv, err := newComputeSellerEnv(host, world.clock)
	if err != nil {
		world.t.Fatal(err)
	}
	if err := world.Stop(worldBlockComputeLedger); err != nil {
		world.t.Fatal(err)
	}
	previous := operator.GlobalEnv()
	world.closes = append(world.closes, func() { operator.SetGlobalEnv(previous) })
	world.env = env
	operator.SetGlobalEnv(sellerEnv)
	if err := world.Start(worldBlockComputeLedger); err != nil {
		world.t.Fatal(err)
	}
}
