// A proxy device config's Redis mirror stays removed after its config's
// removal, whatever mirror write was on its way.
package model

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// Creates a config, and returns it with the json a writer read for it (a move
// of its exit, an auth-client, a migration) before any removal, and when the
// writer began that read.
func testingProxyDeviceConfigRead(t testing.TB, ctx context.Context, clientId server.Id) (*ProxyDeviceConfig, []byte, time.Time) {
	t.Helper()
	readTime := server.NowUtc()
	proxyDeviceConfig := &ProxyDeviceConfig{}
	proxyDeviceConfig.ClientId = clientId
	proxyDeviceConfig.ProxyDeviceMode = ProxyDeviceModeDevice
	connect.AssertEqual(t, CreateProxyDeviceConfig(ctx, proxyDeviceConfig), nil)
	connect.AssertEqual(t, testingProxyDeviceConfigMirrored(ctx, proxyDeviceConfig.ProxyId), true)
	configJson, err := json.Marshal(proxyDeviceConfig)
	connect.AssertEqual(t, err, nil)
	return proxyDeviceConfig, configJson, readTime
}

// Reports whether the proxy's mirror holds a config.
func testingProxyDeviceConfigMirrored(ctx context.Context, proxyId server.Id) (mirrored bool) {
	server.Redis(ctx, func(r server.RedisClient) {
		count, err := r.Exists(ctx, proxyDeviceConfigKey(proxyId)).Result()
		server.Raise(err)
		mirrored = count == 1
	})
	return
}

// A writer writes the mirror after its transaction commits. Its config's
// removal (RemoveProxyDeviceConfig, as a ban's) deleted the row and the
// mirror in between, and the write landed after the delete: the removed
// config was back in the mirror for its ttl (72 h), and GetProxyDeviceConfig
// served it. Now the write lands as nothing.
func TestProxyDeviceConfigMirrorWriteAfterRemovalWritesNothing(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		proxyDeviceConfig, configJson, readTime := testingProxyDeviceConfigRead(t, ctx, server.NewId())
		proxyId := proxyDeviceConfig.ProxyId

		RemoveProxyDeviceConfig(ctx, proxyId)
		connect.AssertEqual(t, GetProxyDeviceConfig(ctx, proxyId) == nil, true)

		// the writer's mirror write, on its way since before the removal
		setProxyDeviceConfigMirror(ctx, proxyId, configJson, readTime)
		connect.AssertEqual(t, testingProxyDeviceConfigMirrored(ctx, proxyId), false)
		connect.AssertEqual(t, GetProxyDeviceConfig(ctx, proxyId) == nil, true)
	})
}

// The same for a removal by the client reap (removeProxyDeviceConfigsForClientIds).
func TestProxyDeviceConfigMirrorWriteAfterReapWritesNothing(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		clientId := server.NewId()
		proxyDeviceConfig, configJson, readTime := testingProxyDeviceConfigRead(t, ctx, clientId)
		proxyId := proxyDeviceConfig.ProxyId

		connect.AssertEqual(t, removeProxyDeviceConfigsForClientIds(ctx, []server.Id{clientId}), []server.Id{proxyId})
		connect.AssertEqual(t, GetProxyDeviceConfig(ctx, proxyId) == nil, true)

		// the writer's mirror write, on its way since before the reap
		setProxyDeviceConfigMirror(ctx, proxyId, configJson, readTime)
		connect.AssertEqual(t, testingProxyDeviceConfigMirrored(ctx, proxyId), false)
		connect.AssertEqual(t, GetProxyDeviceConfig(ctx, proxyId) == nil, true)
	})
}

// The removal mark lasts a while, not for good, so a mirror write lands only
// within its window of when its writer began its read: past the window it
// writes nothing, and the config is read from its row. Within the window it
// lands as before.
func TestProxyDeviceConfigMirrorWriteLandsOnlyWithinItsWindow(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		proxyDeviceConfig, configJson, readTime := testingProxyDeviceConfigRead(t, ctx, server.NewId())
		proxyId := proxyDeviceConfig.ProxyId
		server.Redis(ctx, func(r server.RedisClient) {
			server.Raise(r.Del(ctx, proxyDeviceConfigKey(proxyId)).Err())
		})

		setProxyDeviceConfigMirror(ctx, proxyId, configJson, readTime.Add(-proxyDeviceConfigMirrorWriteWindow-time.Minute))
		connect.AssertEqual(t, testingProxyDeviceConfigMirrored(ctx, proxyId), false)
		connect.AssertEqual(t, GetProxyDeviceConfig(ctx, proxyId).ClientId, proxyDeviceConfig.ClientId)

		setProxyDeviceConfigMirror(ctx, proxyId, configJson, readTime)
		connect.AssertEqual(t, testingProxyDeviceConfigMirrored(ctx, proxyId), true)
		connect.AssertEqual(t, GetProxyDeviceConfig(ctx, proxyId).ClientId, proxyDeviceConfig.ClientId)
	})
}
