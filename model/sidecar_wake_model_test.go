package model

// {wake_<sidecarId>}, the hourly limit of POST /sidecar/wake (§6.16): the first to ask takes a sidecar's wake, everyone
// after it within the interval is told how long is left, and the next to ask once it ended takes it again.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

func TestSidecarWakeTellsTheTimeLeft(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		sidecarId, otherSidecarId := server.NewId(), server.NewId()
		take := func(sidecarId server.Id) time.Duration {
			t.Helper()
			wait, err := TakeSidecarWake(ctx, sidecarId, time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			return wait
		}
		if wait := take(sidecarId); wait != 0 {
			t.Fatalf("a wake no one took waits %s", wait)
		}
		if wait := take(otherSidecarId); wait != 0 {
			t.Fatalf("another sidecar's wake waits %s", wait)
		}
		first := take(sidecarId)
		if first <= 0 || time.Hour < first {
			t.Fatalf("a wake taken a moment ago waits %s", first)
		}
		// asking again does not begin the hour anew
		set := func(change func(client server.RedisClient) error) {
			t.Helper()
			var err error
			server.Redis(ctx, func(client server.RedisClient) {
				err = change(client)
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		set(func(client server.RedisClient) error {
			return client.PExpire(ctx, sidecarWakeKey(sidecarId), 20*time.Minute).Err()
		})
		if wait := take(sidecarId); wait <= 0 || 20*time.Minute < wait {
			t.Fatalf("a wake 40 minutes into its hour waits %s", wait)
		}
		set(func(client server.RedisClient) error {
			return client.Del(ctx, sidecarWakeKey(sidecarId)).Err()
		})
		if wait := take(sidecarId); wait != 0 {
			t.Fatalf("a wake whose hour ended waits %s", wait)
		}
		set(func(client server.RedisClient) error {
			return client.Persist(ctx, sidecarWakeKey(sidecarId)).Err()
		})
		if wait := take(sidecarId); wait != time.Hour {
			t.Fatalf("a wake with no end waits %s", wait)
		}
	})
}
