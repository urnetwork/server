package sidecarhost

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

// An adapter on an instance of its own reads that instance's keys and what it keeps, and serves no key events.
func TestRedisOnAnInstanceOfItsOwn(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RedisInstanceDbs = 1
	env.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		const fileName = "redis-instance-example.yml"
		contents, release := server.Testing_LeaseRedisDb(ctx, t.Name())
		defer release()
		defer server.Vault.PushSimpleResource(fileName, contents)()
		instance, err := server.OpenRedisInstance(fileName, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer instance.Close()
		redis := NewInstanceRedis(nil, instance)
		if set, err := redis.SetIfAbsent(ctx, "{example}key", []byte("value"), time.Minute); err != nil || !set {
			t.Fatalf("write to the instance: %t, %v", set, err)
		}
		if value, found, err := redis.Get(ctx, "{example}key"); err != nil || !found || string(value) != "value" {
			t.Fatalf("read the instance: %q, %t, %v", value, found, err)
		}
		if _, found, err := NewRedis(nil).Get(ctx, "{example}key"); err != nil || found {
			t.Fatalf("the platform's Redis holds the instance's key: %t, %v", found, err)
		}
		if _, err := redis.AddKeyEventCallback("*", nil); !errors.Is(err, errRedisNoKeyEvents) {
			t.Fatalf("the instance took a key event callback: %v", err)
		}
		persistence, err := redis.Persistence(ctx)
		if err != nil {
			t.Fatal(err)
		}
		err = instance.Do(ctx, func(client server.RedisClient) error {
			save, err := client.ConfigGet(ctx, "save").Result()
			server.Raise(err)
			appendOnly, err := client.ConfigGet(ctx, "appendonly").Result()
			server.Raise(err)
			if persistence.Snapshots != (save["save"] != "") || persistence.AppendOnly != (appendOnly["appendonly"] != "no") {
				t.Fatalf("read %+v from save %q and appendonly %q", persistence, save["save"], appendOnly["appendonly"])
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}
