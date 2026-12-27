package server

// A Redis of a service's own beside the process's: one that a vault file of its own names, in redis.yml's shape
// (authority, password, db, cluster), opened by the service that uses it and closed with it. The process's pools
// (redis.go) keep reading redis.yml or the service's own, and nothing here changes what they connect to.
//
// The compute service's search admissions are kept in one (redis-compute-admissions.yml; computehost): they must be on
// no disk, and the platform's Redis writes to disk.
//
// It is one server, never a cluster: a file with cluster true is refused.
// Nothing is dialed until the first call, so a server that is down fails calls and never the start, and calls succeed
// again when it is back.

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// The instance's tunables.
type RedisInstanceSettings struct {
	// The most connections: 16. A search takes a few short commands.
	MaxConnections int
	// The bounds of a dial, of one command's write and its read, and of the wait for a connection: 2 s each, so a
	// server that hangs refuses its caller soon.
	DialTimeout  time.Duration
	ReadTimeout  time.Duration
	WriteTimeout time.Duration
	PoolTimeout  time.Duration
	// How long a connection lives, and how long it may be idle: as the process's pools.
	ConnectionMaxLifetime time.Duration
	ConnectionMaxIdleTime time.Duration
	// How often Do runs its callback at most, where the connection failed, and the pause between: 3 times, 50 ms.
	AttemptMaxCount int
	AttemptPause    time.Duration
}

// The defaults.
func DefaultRedisInstanceSettings() *RedisInstanceSettings {
	return &RedisInstanceSettings{
		MaxConnections:        16,
		DialTimeout:           2 * time.Second,
		ReadTimeout:           2 * time.Second,
		WriteTimeout:          2 * time.Second,
		PoolTimeout:           2 * time.Second,
		ConnectionMaxLifetime: 8 * time.Hour,
		ConnectionMaxIdleTime: 60 * time.Minute,
		AttemptMaxCount:       3,
		AttemptPause:          50 * time.Millisecond,
	}
}

// The instance. Safe for concurrent use.
type RedisInstance struct {
	client   redis.UniversalClient
	settings *RedisInstanceSettings
}

// Opens the instance that the process's vault names in resourceName. An error says the file and what is wrong with it,
// never what it holds. settings nil: the defaults.
func OpenRedisInstance(resourceName string, settings *RedisInstanceSettings) (instance *RedisInstance, returnErr error) {
	if settings == nil {
		settings = DefaultRedisInstanceSettings()
	}
	resource, err := Vault.SimpleResource(resourceName)
	if err != nil {
		if errors.Is(err, ErrResourceNotFound) && !errors.Is(err, ErrResourceUnavailable) {
			return nil, fmt.Errorf("the vault holds no %s", resourceName)
		}
		return nil, fmt.Errorf("the vault's %s could not be read", resourceName)
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			// a raise may quote the file, which holds a password: it is not passed on
			instance, returnErr = nil, fmt.Errorf("%s must hold authority, password, db and cluster", resourceName)
		}
	}()
	authority := resource.RequireString("authority")
	password := resource.RequireString("password")
	db := resource.RequireInt("db")
	if host, port, err := net.SplitHostPort(authority); err != nil || host == "" || port == "" {
		return nil, fmt.Errorf("%s's authority is no host:port", resourceName)
	}
	if resource.RequireBool("cluster") {
		return nil, fmt.Errorf("%s says cluster: true, and this must be one Redis of its own, not a cluster", resourceName)
	}
	client := redis.NewClient(&redis.Options{
		Addr:     authority,
		Password: password,
		DB:       db,
		// a call that must not be applied twice is sent once; Do reruns the others
		MaxRetries:            -1,
		MaxIdleConns:          settings.MaxConnections,
		PoolSize:              settings.MaxConnections,
		ConnMaxLifetime:       settings.ConnectionMaxLifetime,
		ConnMaxIdleTime:       settings.ConnectionMaxIdleTime,
		ContextTimeoutEnabled: true,
		ReadTimeout:           settings.ReadTimeout,
		WriteTimeout:          settings.WriteTimeout,
		PoolTimeout:           settings.PoolTimeout,
		DialTimeout:           settings.DialTimeout,
		DialerRetries:         1,
		Dialer: redisSocketDialer(redisPoolDialer(
			currentTestEnvDialGuard(),
			authority,
			redisNodeRoutes(LanHosts(), Routes()),
			NewDialer(settings.DialTimeout).DialContext,
		)),
	})
	client.AddHook(redisTtlWarnHook{})
	return newRedisInstance(client, settings), nil
}

func newRedisInstance(client redis.UniversalClient, settings *RedisInstanceSettings) *RedisInstance {
	return &RedisInstance{client: client, settings: settings}
}

// Runs callback on the instance, and again where the connection failed: for calls that are safe to apply twice.
func (self *RedisInstance) Do(ctx context.Context, callback func(client RedisClient) error) error {
	for attempt := 1; ; attempt += 1 {
		err := callback(self.client)
		if err == nil || self.settings.AttemptMaxCount <= attempt || !isRedisConnectionError(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(self.settings.AttemptPause):
		}
	}
}

// Runs callback on the instance once, whatever comes of it.
func (self *RedisInstance) DoOnce(ctx context.Context, callback func(client RedisClient) error) error {
	return callback(self.client)
}

// Whether the instance writes to disk, as RedisPersistence reads it.
func (self *RedisInstance) Persistence(ctx context.Context) (snapshots bool, appendOnly bool, err error) {
	err = self.Do(ctx, func(client RedisClient) error {
		var readErr error
		snapshots, appendOnly, readErr = RedisPersistence(ctx, client)
		return readErr
	})
	return
}

// Ends the instance's connections.
func (self *RedisInstance) Close() {
	self.client.Close()
}

// Whether client's server writes to disk, by CONFIG GET: snapshots where it has a rule to save one, appendOnly where
// its append-only file is on. An answer without both settings is an error.
func RedisPersistence(ctx context.Context, client redis.Cmdable) (snapshots bool, appendOnly bool, returnErr error) {
	value := func(name string) (string, error) {
		values, err := client.ConfigGet(ctx, name).Result()
		if err != nil {
			return "", err
		}
		value, ok := values[name]
		if !ok {
			return "", fmt.Errorf("the Redis did not answer its setting %s", name)
		}
		return strings.TrimSpace(value), nil
	}
	save, err := value("save")
	if err != nil {
		return false, false, err
	}
	file, err := value("appendonly")
	if err != nil {
		return false, false, err
	}
	return save != "", !strings.EqualFold(file, "no"), nil
}
