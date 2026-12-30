//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

// The second Redis of a world's compute block, which every deployment's block has beside the platform's: it holds the
// admissions of web searches and keeps nothing on disk (DESIGN-COMPUTE 14.4's {cmpa}). A block without one serves
// everything but searches and logs that at each start as an error, which the close of a case reports.

import (
	"context"
	"strings"
	"sync"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/sidecar/computeservice"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/computehost"
	"github.com/urnetwork/server/sidecarhost"
)

// Answers deps with the case's own Redis as that instance: it asks the Redis what it keeps, as the block asks the one of
// its vault file. A case about searches leases a database of its own instead (compute_world_search_test.go).
func worldComputeAdmissions(deps *computehost.HostDeps) *computehost.HostDeps {
	deps.AdmissionsRedis = sidecarhost.NewRedis(nil)
	deps.AdmissionsPersistence = userToolSearchPersistence
	return deps
}

// What the run's Redis keeps, as it says itself.
func userToolSearchPersistence(ctx context.Context) (*computeservice.ComputeRedisPersistence, error) {
	persistence := &computeservice.ComputeRedisPersistence{}
	var returnErr error
	read := func(ctx context.Context, client redis.Cmdable) error {
		save, err := client.ConfigGet(ctx, "save").Result()
		if err != nil {
			return err
		}
		appendOnly, err := client.ConfigGet(ctx, "appendonly").Result()
		if err != nil {
			return err
		}
		persistence.Snapshots = persistence.Snapshots || strings.TrimSpace(save["save"]) != ""
		persistence.AppendOnly = persistence.AppendOnly || appendOnly["appendonly"] != "no"
		return nil
	}
	server.Redis(ctx, func(client server.RedisClient) {
		if cluster, ok := client.(*redis.ClusterClient); ok {
			var stateLock sync.Mutex
			returnErr = cluster.ForEachMaster(ctx, func(ctx context.Context, node *redis.Client) error {
				stateLock.Lock()
				defer stateLock.Unlock()
				return read(ctx, node)
			})
			return
		}
		returnErr = read(ctx, client)
	})
	return persistence, returnErr
}
