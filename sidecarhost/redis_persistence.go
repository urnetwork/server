package sidecarhost

import (
	"context"
	"errors"
	"strings"
	"sync"

	"github.com/redis/go-redis/v9"
)

// What a Redis keeps past its memory, as every node of it says.
type RedisPersistence struct {
	// Any node has an RDB save rule.
	Snapshots bool
	// Any node has the append-only file on.
	AppendOnly bool
}

// Reads what the adapter's Redis keeps, with CONFIG GET save and appendonly on every node, replicas too, for a block
// that may only use an instance keeping nothing (DESIGN-COMPUTE §14.4). An answer that lacks either setting is an error.
func (self *Redis) Persistence(ctx context.Context) (*RedisPersistence, error) {
	persistence := &RedisPersistence{}
	var stateLock sync.Mutex
	read := func(ctx context.Context, client redis.Cmdable) error {
		save, err := client.ConfigGet(ctx, "save").Result()
		if err != nil {
			return err
		}
		appendOnly, err := client.ConfigGet(ctx, "appendonly").Result()
		if err != nil {
			return err
		}
		saveRules, saveOk := save["save"]
		appendOnlyValue, appendOnlyOk := appendOnly["appendonly"]
		if !saveOk || !appendOnlyOk {
			return errors.New("the Redis answered without its persistence settings")
		}
		// a cluster's shards are read at once
		stateLock.Lock()
		defer stateLock.Unlock()
		if strings.TrimSpace(saveRules) != "" {
			persistence.Snapshots = true
		}
		if !strings.EqualFold(strings.TrimSpace(appendOnlyValue), "no") {
			persistence.AppendOnly = true
		}
		return nil
	}
	err := self.retrying(ctx, func(ctx context.Context, client redis.UniversalClient) error {
		if cluster, ok := client.(*redis.ClusterClient); ok {
			return cluster.ForEachShard(ctx, func(ctx context.Context, shard *redis.Client) error {
				return read(ctx, shard)
			})
		}
		return read(ctx, client)
	})
	if err != nil {
		return nil, err
	}
	return persistence, nil
}
