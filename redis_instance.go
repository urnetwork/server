package server

import (
	"context"
)

// A Redis instance of its own that one block reaches beside the platform's, on pools of its own with the platform
// pools' policy. The compute block's admissions are one: the tickets that tie a payment to a network live there, on an
// instance with persistence off and outside every backup (DESIGN-COMPUTE §14.4). A block opens it from the vault file
// its warp service mounts, never from redis.yml. Safe for concurrent use.
type RedisInstance struct {
	pool     *safeRedisClient
	oncePool *safeRedisClient
}

// The instance whose authority, password, db and cluster are in the vault file named vaultResourceName. It dials
// nothing until its first call, which panics as Redis does where the file does not read.
func NewRedisInstance(vaultResourceName string) *RedisInstance {
	vaultResource := func() *SimpleResource {
		return Vault.RequireSimpleResource(vaultResourceName)
	}
	return &RedisInstance{
		pool:     &safeRedisClient{vaultResource: vaultResource},
		oncePool: &safeRedisClient{vaultResource: vaultResource, disableCommandRetry: true},
	}
}

// Redis on this instance: the callback runs again after a connection error.
func (self *RedisInstance) Redis(ctx context.Context, callback func(RedisClient), options ...any) {
	redisWithClient(ctx, self.pool, callback, options...)
}

// RedisDoOnce on this instance: nothing is ever replayed.
func (self *RedisInstance) RedisDoOnce(ctx context.Context, callback func(RedisClient)) {
	redisWithClient(ctx, self.oncePool, callback, OptNoRetry())
}

// Ends the instance's connections. A later call opens them again.
func (self *RedisInstance) Close() {
	self.pool.close()
	self.oncePool.close()
}
