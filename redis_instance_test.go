package server

import (
	"context"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// An instance opened from its own vault file keeps its keys apart from the platform's, and opens again after a close.
func TestRedisInstanceIsApartFromThePlatform(t *testing.T) {
	env := DefaultTestEnv()
	env.RedisInstanceDbs = 1
	env.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		const fileName = "redis-instance-example.yml"
		contents, release := Testing_LeaseRedisDb(ctx, t.Name())
		defer release()
		defer Vault.PushSimpleResource(fileName, contents)()
		instance := NewRedisInstance(fileName)
		defer instance.Close()

		write := func(value string) func(RedisClient) {
			return func(client RedisClient) { Raise(client.Set(ctx, "{example}key", value, time.Minute).Err()) }
		}
		read := func(want string) func(RedisClient) {
			return func(client RedisClient) {
				value, err := client.Get(ctx, "{example}key").Result()
				if err != nil && err != redis.Nil {
					Raise(err)
				}
				if value != want {
					t.Fatalf("read %q, want %q", value, want)
				}
			}
		}
		instance.Redis(ctx, write("instance"))
		Redis(ctx, read(""))
		Redis(ctx, write("platform"))
		instance.RedisDoOnce(ctx, read("instance"))
		instance.Close()
		instance.Redis(ctx, read("instance"))
		Redis(ctx, read("platform"))
	})
}
