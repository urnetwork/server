package computehost

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/sidecarhost"
)

// The block opens {cmpa}'s instance from its own vault file, with what it keeps, and none where the vault holds none.
func TestComputeAdmissionsRedisOpensFromTheVault(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RedisInstanceDbs = 1
	env.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		if openHostAdmissions() != nil {
			t.Fatal("a vault without the file opened an admissions instance")
		}
		contents, release := server.Testing_LeaseRedisDb(ctx, t.Name())
		defer release()
		defer server.Vault.PushSimpleResource(HostAdmissionsRedisFileName, contents)()
		instance := openHostAdmissions()
		if instance == nil {
			t.Fatal("the vault's file opened no admissions instance")
		}
		defer instance.Close()
		admissions, persistence := sidecarhost.NewInstanceRedis(nil, instance), hostAdmissionsPersistence(instance)
		if set, err := admissions.SetIfAbsent(ctx, "{example}ticket", []byte("held"), time.Minute); err != nil || !set {
			t.Fatalf("write to the admissions instance: %t, %v", set, err)
		}
		found := true
		server.Redis(ctx, func(client server.RedisClient) {
			count, err := client.Exists(ctx, "{example}ticket").Result()
			server.Raise(err)
			found = 0 < count
		})
		if found {
			t.Fatal("the platform's Redis holds an admission")
		}
		if _, err := persistence(ctx); err != nil {
			t.Fatalf("the admissions instance did not say what it keeps: %v", err)
		}
	})
}
