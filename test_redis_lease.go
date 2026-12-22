package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// Leases one more logical database of the test Redis for the calling test, empty: a stand-in for an instance a block
// keeps apart from the platform's, as the compute block's admissions and the search signer's ticket map are. Answers
// the contents its vault file would hold, for Vault.PushSimpleResource, and what gives the lease back. Panics where
// no database is free, as the environment's own lease does. The caller holds a TestEnv, whose guard every dial passes.
func Testing_LeaseRedisDb(ctx context.Context, testName string) (vaultResource []byte, release func()) {
	configuration, err := loadTestRedisLeaseConfiguration()
	Raise(err)
	tokenBytes := make([]byte, 16)
	_, err = rand.Read(tokenBytes)
	Raise(err)
	token := fmt.Sprintf("%d-%s", os.Getpid(), hex.EncodeToString(tokenBytes))
	leaseCtx, leaseCancel := context.WithTimeout(ctx, testRedisLeaseAcquireTimeout())
	defer leaseCancel()
	// the vault's redis.yml names the environment's own leased database by now, which is never a candidate again
	lease := acquireTestRedisDbLease(
		leaseCtx,
		configuration.redisAuthority,
		configuration.redisPassword,
		configuration.redisReservedDb,
		newTestRedisLeaseOwner(token, testName),
		int(tokenBytes[0]),
		testRedisLeaseTtl,
	)
	release = sync.OnceFunc(func() {
		lease.release(context.WithoutCancel(ctx))
	})
	flushed := false
	defer func() {
		if !flushed {
			release()
		}
	}()
	options := &redis.Options{
		Addr:         configuration.redisAuthority,
		Password:     configuration.redisPassword,
		DB:           lease.db,
		DialTimeout:  5 * time.Second,
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 5 * time.Second,
	}
	configureTestEnvRedisDial(currentTestEnvDialGuard(), options, NewDialer(options.DialTimeout).DialContext)
	client := redis.NewClient(options)
	defer client.Close()
	Raise(client.FlushDB(ctx).Err())
	flushed = true
	return fmt.Appendf(nil, "authority: %q\npassword: %q\ndb: %d\ncluster: false\n", configuration.redisAuthority, configuration.redisPassword, lease.db), release
}
