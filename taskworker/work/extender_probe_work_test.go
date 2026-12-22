package work

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/protocol"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// The extender uptime task (connect/EXTENDER.md C3).
//
// The dial itself is proved against a real in-process extender by the
// activation tests. What is proved here is the accounting the task does with
// the outcome, which is where the interesting behavior is: a consecutive
// budget, a deactivation that removes the address from the probe set, and a
// revocation signed and queued exactly when the last address is lost.

// The operator host of the task tests.
const testExtenderWorkNetworkHost = "ur.example"

// Installs an `extender.yml` with a fresh root key and returns the public key
// that verifies what the tasks sign. Extra yaml lines are appended as given,
// which is how the dns tests add the block of C5.
func installTestExtenderWorkConfig(t testing.TB, extraYamlLines ...string) ed25519.PublicKey {
	t.Helper()
	rootKeySeed, err := connect.NewExtenderKeySeed()
	if err != nil {
		t.Fatal(err)
	}
	rootPublicKey, err := connect.ExtenderPublicKeyFromSeed(rootKeySeed)
	if err != nil {
		t.Fatal(err)
	}
	yamlLines := []string{
		"root_private_key_hex: " + connect.ExtenderKeySeedHex(rootKeySeed),
		"root_public_keys_hex:",
		"  - " + hex.EncodeToString(rootPublicKey),
		"network_host: " + testExtenderWorkNetworkHost,
		"api_url: https://api." + testExtenderWorkNetworkHost,
	}
	installTestExtenderWorkConfigYaml(t, strings.Join(append(yamlLines, extraYamlLines...), "\n"))
	return rootPublicKey
}

func installTestExtenderWorkConfigYaml(t testing.TB, body string) {
	t.Helper()
	pop := server.Vault.PushSimpleResource("extender.yml", []byte(body))
	controller.Testing_ResetExtenderConfig()
	t.Cleanup(func() {
		pop()
		controller.Testing_ResetExtenderConfig()
	})
}

// Creates one active extender with an active address per family given.
func createTestExtender(
	ctx context.Context,
	index int,
	ipVersions ...int,
) server.Id {
	extenderId := server.NewId()
	createTime := server.NowUtc()
	addresses := []*model.NetworkExtenderAddress{}
	for _, ipVersion := range ipVersions {
		ip := netip.MustParseAddr(fmt.Sprintf("192.0.2.%d", 1+index))
		if ipVersion == 6 {
			ip = netip.MustParseAddr(fmt.Sprintf("2001:db8::%d", 1+index))
		}
		addresses = append(addresses, &model.NetworkExtenderAddress{
			IpVersion:    ipVersion,
			Ip:           ip,
			Carriers:     []string{connect.ExtenderCarrierTcp},
			ActivateTime: createTime,
			Active:       true,
		})
	}
	// the extender's client, which a pass withdraws an extender without
	networkId := server.NewId()
	clientId := server.NewId()
	model.Testing_CreateDevice(ctx, networkId, server.NewId(), clientId, "test", "test")
	model.Testing_CreateNetworkExtender(
		ctx,
		&model.NetworkExtender{
			ExtenderId:  extenderId,
			NetworkId:   networkId,
			ClientId:    clientId,
			PublicKey:   []byte(fmt.Sprintf("extender-public-key-work-%07d", index)),
			CreateTime:  createTime,
			TcpPort:     443,
			UdpPort:     443,
			DnsPort:     53,
			DnsTld:      connect.DefaultExtenderDnsTld,
			CountryCode: "US",
			Active:      true,
		},
		addresses,
	)
	return extenderId
}

// One probed address, as the stub saw it.
type testExtenderProbeCall struct {
	extenderId server.Id
	ipVersion  int
}

// Replaces the probe dial with a stub that answers as told and records what it
// was asked to probe. The prober's own control target answers.
func stubExtenderProbe(t testing.TB, answer func() error) func() []testExtenderProbeCall {
	t.Helper()
	stubTestChurnControl(t, func(ipVersion int) string {
		return extenderProbeControlOk
	})
	// the task probes up to sixteen addresses at once, so the record of what
	// was probed is shared state
	stateLock := sync.Mutex{}
	calls := []testExtenderProbeCall{}
	previous := probeExtenderAddress
	probeExtenderAddress = func(
		ctx context.Context,
		target *model.NetworkExtenderProbeTarget,
		serverName string,
		destinationHost string,
	) error {
		// the task must front every probe with a name a client dial would
		// present and ask for the api as its destination, exactly as an
		// activation does; a stub that ignored them would hide a regression
		// there
		if !isTestExtenderProbeServerName(serverName) {
			t.Errorf("probe server name %q is neither a spoof name nor under the network host", serverName)
		}
		if destinationHost != "api."+testExtenderWorkNetworkHost {
			t.Errorf("probe destination %q is not the api host", destinationHost)
		}
		func() {
			stateLock.Lock()
			defer stateLock.Unlock()
			calls = append(calls, testExtenderProbeCall{
				extenderId: target.ExtenderId,
				ipVersion:  target.IpVersion,
			})
		}()
		return answer()
	}
	t.Cleanup(func() {
		probeExtenderAddress = previous
	})
	return func() []testExtenderProbeCall {
		stateLock.Lock()
		defer stateLock.Unlock()
		return slices.Clone(calls)
	}
}

// Reports whether one probe's outer name is what ProbeServerName produces
// (A10): a bundled spoof name, which is what a client dial presents, or a
// random label under the operator host while the bundled list is empty. Never
// the operator's own host, which would tell a watcher exactly what the outer
// name exists to hide.
func isTestExtenderProbeServerName(serverName string) bool {
	if serverName == testExtenderWorkNetworkHost {
		return false
	}
	if strings.HasSuffix(serverName, "."+testExtenderWorkNetworkHost) {
		return true
	}
	return slices.Contains(connect.SpoofDomains(), serverName)
}

func runTestExtenderProbe(t testing.TB, ctx context.Context) *ExtenderProbeResult {
	t.Helper()
	clientSession := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)
	defer clientSession.Cancel()
	result, err := ExtenderProbe(&ExtenderProbeArgs{}, clientSession)
	if err != nil {
		t.Fatalf("the probe task must not fail on probe failures: %v", err)
	}
	return result
}

// Six consecutive failures deactivate the address; because it was the last
// one, the extender is revoked with a revocation that verifies under the root
// key, and the address is never probed again.
func TestExtenderProbeDeactivatesAndRevokesAfterSixFailures(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		rootPublicKey := installTestExtenderWorkConfig(t)
		extenderId := createTestExtender(ctx, 1, 4)

		calls := stubExtenderProbe(t, func() error {
			return fmt.Errorf("the extender did not answer")
		})

		for i := range ExtenderMaxConsecutiveProbeFailures {
			result := runTestExtenderProbe(t, ctx)
			last := i == ExtenderMaxConsecutiveProbeFailures-1
			connect.AssertEqual(t, result.Probed, 1)
			connect.AssertEqual(t, result.Failed, 1)
			connect.AssertEqual(t, result.Succeeded, 0)
			if last {
				connect.AssertEqual(t, result.Deactivated, 1)
				connect.AssertEqual(t, result.Revoked, 1)
			} else {
				connect.AssertEqual(t, result.Deactivated, 0)
				connect.AssertEqual(t, result.Revoked, 0)
			}
		}

		stored := model.Testing_GetNetworkExtender(ctx, extenderId)
		connect.AssertEqual(t, stored.Addresses[0].Active, false)
		connect.AssertEqual(t, stored.Extender.Active, false)
		connect.AssertEqual(t, stored.Extender.RevokeTime != nil, true)

		publishes := model.Testing_GetNetworkExtenderPublishes(ctx)
		connect.AssertEqual(t, len(publishes), 1)
		connect.AssertEqual(t, publishes[0].Kind, model.NetworkExtenderPublishKindRevocation)

		message := &protocol.ExtenderGossipMessage{}
		if err := proto.Unmarshal(publishes[0].Message, message); err != nil {
			t.Fatalf("the publish row is not a gossip message: %v", err)
		}
		body, err := connect.NewExtenderRootKeySet(rootPublicKey).VerifyRevocation(
			message.GetRevocation(),
		)
		if err != nil {
			t.Fatalf("the revocation does not verify under the root key: %v", err)
		}
		connect.AssertEqual(t, string(body.PublicKey), string(stored.Extender.PublicKey))
		connect.AssertEqual(t, body.NetworkHost, testExtenderWorkNetworkHost)

		// a deactivated address leaves the active probe set. It is probed only
		// for its return, and while it does not answer nothing changes
		probedBefore := len(calls())
		result := runTestExtenderProbe(t, ctx)
		connect.AssertEqual(t, result.Probed, 0)
		connect.AssertEqual(t, result.RecoveryProbed, 1)
		connect.AssertEqual(t, result.Restored, 0)
		connect.AssertEqual(t, len(calls()), probedBefore+1)
		connect.AssertEqual(t, len(model.Testing_GetNetworkExtenderPublishes(ctx)), 1)
		stored = model.Testing_GetNetworkExtender(ctx, extenderId)
		connect.AssertEqual(t, stored.Addresses[0].Active, false)
		connect.AssertEqual(t, stored.Extender.Active, false)
	})
}

// An extender whose client was removed is revoked by the next pass, though its
// host answers every probe, with a revocation that verifies under the root key.
// It is not probed again, and an extender whose client is there keeps its
// place.
func TestExtenderProbeRevokesAnAnsweringExtenderOfARemovedClient(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		rootPublicKey := installTestExtenderWorkConfig(t)
		removedId := createTestExtender(ctx, 1, 4, 6)
		keptId := createTestExtender(ctx, 2, 4)
		calls := stubExtenderProbe(t, func() error {
			return nil
		})
		result := runTestExtenderProbe(t, ctx)
		connect.AssertEqual(t, result.RemovedClientRevoked, 0)
		connect.AssertEqual(t, result.Succeeded, 3)

		removed := model.Testing_GetNetworkExtender(ctx, removedId).Extender
		removeResult, err := model.RemoveNetworkClient(
			&model.RemoveNetworkClientArgs{ClientId: removed.ClientId},
			&session.ClientSession{Ctx: ctx, ByJwt: &session.ByJwt{NetworkId: removed.NetworkId}},
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, removeResult.Error == nil, true)

		probedBefore := len(calls())
		result = runTestExtenderProbe(t, ctx)
		connect.AssertEqual(t, result.RemovedClientRevoked, 1)
		connect.AssertEqual(t, result.Revoked, 0)
		connect.AssertEqual(t, result.Probed, 1)
		connect.AssertEqual(t, result.RecoveryProbed, 0)
		connect.AssertEqual(t, len(calls()), probedBefore+1)
		connect.AssertEqual(t, model.Testing_GetNetworkExtender(ctx, removedId).Extender.Active, false)
		connect.AssertEqual(t, model.Testing_GetNetworkExtender(ctx, keptId).Extender.Active, true)

		publishes := model.Testing_GetNetworkExtenderPublishes(ctx)
		connect.AssertEqual(t, len(publishes), 1)
		message := &protocol.ExtenderGossipMessage{}
		if err := proto.Unmarshal(publishes[0].Message, message); err != nil {
			t.Fatalf("the publish row is not a gossip message: %v", err)
		}
		body, err := connect.NewExtenderRootKeySet(rootPublicKey).VerifyRevocation(message.GetRevocation())
		if err != nil {
			t.Fatalf("the revocation does not verify under the root key: %v", err)
		}
		connect.AssertEqual(t, string(body.PublicKey), string(removed.PublicKey))

		result = runTestExtenderProbe(t, ctx)
		connect.AssertEqual(t, result.RemovedClientRevoked, 0)
		connect.AssertEqual(t, len(model.Testing_GetNetworkExtenderPublishes(ctx)), 1)
	})
}

// A store whose removed clients have more extenders than a pass withdraws, or
// that fails.
type testRemovedClientStore struct {
	extenderProbeStore
	remaining int
	calls     int
	err       error
}

func (self *testRemovedClientStore) revokeRemovedClients(
	ctx context.Context,
	revokeTime time.Time,
	limit int,
	signRevocation model.NetworkExtenderRevocationSigner,
) int {
	self.calls += 1
	if self.err != nil {
		panic(self.err)
	}
	count := min(limit, self.remaining)
	self.remaining -= count
	return count
}

func testRemovedClientPass(store *testRemovedClientStore) *ExtenderProbeResult {
	pass := &extenderProbePass{
		ctx:    context.Background(),
		store:  store,
		result: &ExtenderProbeResult{},
	}
	pass.revokeRemovedClients()
	return pass.result
}

// One pass withdraws at most its batches and leaves the rest for the next
// ones, and stops at the batch that finds no more.
func TestExtenderProbeWithdrawsRemovedClientsInBoundedBatches(t *testing.T) {
	passCount := ExtenderRemovedClientBatchCount * ExtenderRemovedClientMaxBatchCount
	store := &testRemovedClientStore{remaining: passCount + 1}
	connect.AssertEqual(t, testRemovedClientPass(store).RemovedClientRevoked, passCount)
	connect.AssertEqual(t, store.calls, ExtenderRemovedClientMaxBatchCount)
	connect.AssertEqual(t, testRemovedClientPass(store).RemovedClientRevoked, 1)
	connect.AssertEqual(t, store.calls, ExtenderRemovedClientMaxBatchCount+1)
}

// A withdrawal that fails ends itself and not the pass, whose probes go on.
func TestExtenderProbeOutlivesAFailedWithdrawal(t *testing.T) {
	store := &testRemovedClientStore{err: fmt.Errorf("the database is away")}
	connect.AssertEqual(t, testRemovedClientPass(store).RemovedClientRevoked, 0)
	connect.AssertEqual(t, store.calls, 1)
}

// The way back (extender_probe_recovery.go): an extender the probes revoked is
// probed for its return, and the first probe it answers restores it, with a
// record queued that verifies under the root key and is issued after its
// revocation, so a directory holding the revocation takes it back (B5).
func TestExtenderProbeRestoresARevokedExtenderThatAnswersAgain(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		rootPublicKey := installTestExtenderWorkConfig(t)
		extenderId := createTestExtender(ctx, 11, 4)

		answering := false
		stubExtenderProbe(t, func() error {
			if answering {
				return nil
			}
			return fmt.Errorf("the extender did not answer")
		})
		for range ExtenderMaxConsecutiveProbeFailures {
			runTestExtenderProbe(t, ctx)
		}
		stored := model.Testing_GetNetworkExtender(ctx, extenderId)
		connect.AssertEqual(t, stored.Extender.Active, false)
		revocationTime := *stored.Extender.RevokeTime

		answering = true
		result := runTestExtenderProbe(t, ctx)
		connect.AssertEqual(t, result.RecoveryProbed, 1)
		connect.AssertEqual(t, result.Restored, 1)
		connect.AssertEqual(t, result.Unrevoked, 1)

		stored = model.Testing_GetNetworkExtender(ctx, extenderId)
		connect.AssertEqual(t, stored.Extender.Active, true)
		connect.AssertEqual(t, stored.Extender.RevokeTime == nil, true)
		connect.AssertEqual(t, stored.Addresses[0].Active, true)
		connect.AssertEqual(t, stored.Addresses[0].ConsecutiveProbeFailures, 0)
		connect.AssertEqual(t, stored.Addresses[0].LastProbeSuccessTime != nil, true)

		publishes := model.Testing_GetNetworkExtenderPublishes(ctx)
		connect.AssertEqual(t, len(publishes), 2)
		connect.AssertEqual(t, publishes[0].Kind, model.NetworkExtenderPublishKindRevocation)
		connect.AssertEqual(t, publishes[1].Kind, model.NetworkExtenderPublishKindRecord)
		message := &protocol.ExtenderGossipMessage{}
		if err := proto.Unmarshal(publishes[1].Message, message); err != nil {
			t.Fatalf("the publish row is not a gossip message: %v", err)
		}
		body, err := connect.NewExtenderRootKeySet(rootPublicKey).VerifyRecord(message.GetRecord())
		if err != nil {
			t.Fatalf("the restored record does not verify under the root key: %v", err)
		}
		if body.IssueTimeMs <= uint64(revocationTime.UnixMilli()) {
			t.Fatalf("the restored record (%d) is not issued after the revocation (%d)", body.IssueTimeMs, revocationTime.UnixMilli())
		}
		connect.AssertEqual(t, len(body.Addresses), 1)

		// it is an active address like any other from then on
		result = runTestExtenderProbe(t, ctx)
		connect.AssertEqual(t, result.Probed, 1)
		connect.AssertEqual(t, result.Succeeded, 1)
		connect.AssertEqual(t, result.RecoveryProbed, 0)
	})
}

// A success anywhere in the run clears the budget, so an extender that flaps
// is never removed for the sum of its bad minutes.
func TestExtenderProbeSuccessResetsTheBudget(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestExtenderWorkConfig(t)
		extenderId := createTestExtender(ctx, 2, 4)

		succeed := false
		stubExtenderProbe(t, func() error {
			if succeed {
				return nil
			}
			return fmt.Errorf("the extender did not answer")
		})

		for range ExtenderMaxConsecutiveProbeFailures - 1 {
			runTestExtenderProbe(t, ctx)
		}
		stored := model.Testing_GetNetworkExtender(ctx, extenderId)
		connect.AssertEqual(t, stored.Addresses[0].ConsecutiveProbeFailures, 5)

		succeed = true
		result := runTestExtenderProbe(t, ctx)
		connect.AssertEqual(t, result.Succeeded, 1)
		connect.AssertEqual(t, result.Failed, 0)
		stored = model.Testing_GetNetworkExtender(ctx, extenderId)
		connect.AssertEqual(t, stored.Addresses[0].ConsecutiveProbeFailures, 0)
		connect.AssertEqual(t, stored.Addresses[0].LastProbeSuccessTime != nil, true)

		succeed = false
		for range ExtenderMaxConsecutiveProbeFailures - 1 {
			runTestExtenderProbe(t, ctx)
		}
		stored = model.Testing_GetNetworkExtender(ctx, extenderId)
		connect.AssertEqual(t, stored.Addresses[0].Active, true)
		connect.AssertEqual(t, stored.Extender.Active, true)
		connect.AssertEqual(t, len(model.Testing_GetNetworkExtenderPublishes(ctx)), 0)
	})
}

// Losing one family of a dual-stack extender deactivates that address only,
// and the other family keeps being probed. Revoking here would take a working
// extender out of every directory.
func TestExtenderProbeKeepsTheExtenderWhileAFamilyAnswers(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestExtenderWorkConfig(t)
		extenderId := createTestExtender(ctx, 3, 4, 6)

		calls := stubExtenderProbe(t, func() error {
			return nil
		})
		// only the v4 address fails
		previous := probeExtenderAddress
		probeExtenderAddress = func(
			ctx context.Context,
			target *model.NetworkExtenderProbeTarget,
			serverName string,
			destinationHost string,
		) error {
			if err := previous(ctx, target, serverName, destinationHost); err != nil {
				return err
			}
			if target.IpVersion == 4 {
				return fmt.Errorf("the v4 address did not answer")
			}
			return nil
		}

		for range ExtenderMaxConsecutiveProbeFailures {
			result := runTestExtenderProbe(t, ctx)
			connect.AssertEqual(t, result.Probed, 2)
			connect.AssertEqual(t, result.Revoked, 0)
		}

		stored := model.Testing_GetNetworkExtender(ctx, extenderId)
		connect.AssertEqual(t, stored.Addresses[0].IpVersion, 4)
		connect.AssertEqual(t, stored.Addresses[0].Active, false)
		connect.AssertEqual(t, stored.Addresses[1].IpVersion, 6)
		connect.AssertEqual(t, stored.Addresses[1].Active, true)
		connect.AssertEqual(t, stored.Extender.Active, true)
		connect.AssertEqual(t, len(model.Testing_GetNetworkExtenderPublishes(ctx)), 0)

		// the next run probes the surviving family as an active address, and
		// the lost one only for its return, which it does not answer
		before := len(calls())
		result := runTestExtenderProbe(t, ctx)
		connect.AssertEqual(t, result.Probed, 1)
		connect.AssertEqual(t, result.Succeeded, 1)
		connect.AssertEqual(t, result.RecoveryProbed, 1)
		connect.AssertEqual(t, result.Restored, 0)
		probed := calls()[before:]
		connect.AssertEqual(t, len(probed), 2)
		stored = model.Testing_GetNetworkExtender(ctx, extenderId)
		connect.AssertEqual(t, stored.Addresses[0].Active, false)
		connect.AssertEqual(t, stored.Addresses[1].Active, true)
	})
}

// An operator with no root key cannot revoke, so the task probes nothing
// rather than deactivating addresses it could never withdraw a record for.
func TestExtenderProbePausesWithoutARootKey(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestExtenderWorkConfigYaml(t, strings.Join([]string{
			"network_host: " + testExtenderWorkNetworkHost,
			"api_url: https://api." + testExtenderWorkNetworkHost,
		}, "\n"))
		extenderId := createTestExtender(ctx, 4, 4)

		calls := stubExtenderProbe(t, func() error {
			return fmt.Errorf("the extender did not answer")
		})

		result := runTestExtenderProbe(t, ctx)
		connect.AssertEqual(t, result.Probed, 0)
		connect.AssertEqual(t, len(calls()), 0)

		stored := model.Testing_GetNetworkExtender(ctx, extenderId)
		connect.AssertEqual(t, stored.Addresses[0].Active, true)
		connect.AssertEqual(t, stored.Addresses[0].ConsecutiveProbeFailures, 0)
	})
}

// The chain re-arms every five minutes, which is the whole liveness cadence:
// a Post that did not reschedule would leave the directory unchecked forever.
func TestExtenderProbePostRearmsTheChain(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		clientSession := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)
		defer clientSession.Cancel()

		before := server.NowUtc()
		server.Tx(ctx, func(tx server.PgTx) {
			if err := ExtenderProbePost(
				&ExtenderProbeArgs{},
				&ExtenderProbeResult{},
				clientSession,
				tx,
			); err != nil {
				t.Fatalf("ExtenderProbePost: %v", err)
			}
		})

		runAt := testExtenderTaskRunAt(t, ctx, "extender_probe")
		want := before.Add(ExtenderProbeTimeout)
		if runAt.Before(want.Add(-time.Second)) || want.Add(5*time.Second).Before(runAt) {
			t.Fatalf("probe run_at = %s, want about %s", runAt, want)
		}

		// and a pass may outlast the task default, or an outage across the
		// directory would be cut off every time
		var runMaxTimeSeconds int
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`SELECT run_max_time_seconds FROM pending_task WHERE run_once_key = $1`,
				fmt.Sprintf("[%q]", "extender_probe"),
			)
			server.WithPgResult(result, err, func() {
				if !result.Next() {
					t.Fatal("no extender_probe task was scheduled")
				}
				server.Raise(result.Scan(&runMaxTimeSeconds))
			})
		})
		connect.AssertEqual(t, runMaxTimeSeconds, int(ExtenderProbeMaxTime/time.Second))
	})
}

// The run_at of one scheduled recurring task.
func testExtenderTaskRunAt(t testing.TB, ctx context.Context, runOnceKey string) time.Time {
	t.Helper()
	var runAt time.Time
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT run_at FROM pending_task WHERE run_once_key = $1`,
			fmt.Sprintf("[%q]", runOnceKey),
		)
		server.WithPgResult(result, err, func() {
			if !result.Next() {
				t.Fatalf("no %s task was scheduled", runOnceKey)
			}
			server.Raise(result.Scan(&runAt))
		})
	})
	return runAt
}

// Without an api host there is no destination to ask an extender to forward to,
// so the probe would be a dial with nothing to prove. The task probes nothing
// rather than failing addresses for a fault of the operator's own configuration.
func TestExtenderProbePausesWithoutAnApiHost(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		rootKeySeed, err := connect.NewExtenderKeySeed()
		if err != nil {
			t.Fatal(err)
		}
		installTestExtenderWorkConfigYaml(t, strings.Join([]string{
			"root_private_key_hex: " + connect.ExtenderKeySeedHex(rootKeySeed),
			"network_host: " + testExtenderWorkNetworkHost,
		}, "\n"))
		extenderId := createTestExtender(ctx, 5, 4)

		calls := stubExtenderProbe(t, func() error {
			return fmt.Errorf("the extender did not answer")
		})

		result := runTestExtenderProbe(t, ctx)
		connect.AssertEqual(t, result.Probed, 0)
		connect.AssertEqual(t, len(calls()), 0)

		stored := model.Testing_GetNetworkExtender(ctx, extenderId)
		connect.AssertEqual(t, stored.Addresses[0].Active, true)
		connect.AssertEqual(t, stored.Addresses[0].ConsecutiveProbeFailures, 0)
	})
}

// A deployment with no extender network at all runs both tasks as no-ops. The
// chain still re-arms, so configuring one later needs no restart, and neither
// task is an error the task worker would back off on.
func TestExtenderTasksAreInertWithoutAnExtenderNetwork(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		// no extender.yml is pushed, so the configuration read fails
		controller.Testing_ResetExtenderConfig()
		t.Cleanup(controller.Testing_ResetExtenderConfig)
		if _, err := controller.EnvExtenderConfig(); err == nil {
			t.Fatal("this test requires an environment with no extender.yml")
		}

		extenderId := createTestExtender(ctx, 6, 4)
		calls := stubExtenderProbe(t, func() error {
			return fmt.Errorf("the extender did not answer")
		})

		probeResult := runTestExtenderProbe(t, ctx)
		connect.AssertEqual(t, probeResult.Probed, 0)
		connect.AssertEqual(t, len(calls()), 0)

		publishResult := runTestExtenderPublish(t, ctx)
		connect.AssertEqual(t, publishResult.Active, 0)
		connect.AssertEqual(t, publishResult.Published, 0)

		connect.AssertEqual(t, len(model.Testing_GetNetworkExtenderPublishes(ctx)), 0)
		stored := model.Testing_GetNetworkExtender(ctx, extenderId)
		connect.AssertEqual(t, stored.Addresses[0].Active, true)
		connect.AssertEqual(t, stored.Addresses[0].LastPublishTime == nil, true)
	})
}

// How long the concurrency barrier waits before it reports a stall. Generous,
// because nothing waits this long when the bound holds.
const testExtenderProbeConcurrencyTimeout = 60 * time.Second

// The pass is bounded at ExtenderProbeSettings.Concurrency tcp addresses at
// once, so a large directory does not open thousands of sockets from one
// process.
//
// The bound is made exact rather than sampled: every probe blocks until exactly
// that many are in flight, so a lower bound never reaches the barrier and a
// higher one is seen in the high-water mark. Nothing here depends on timing
// except the watchdog, which only turns a stall into a readable failure.
func TestExtenderProbeBoundsTheConcurrency(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestExtenderWorkConfig(t)

		concurrency := DefaultExtenderProbeSettings().Concurrency
		targetCount := 2 * concurrency
		for i := range targetCount {
			createTestExtender(ctx, 200+i, 4)
		}

		stateLock := sync.Mutex{}
		inFlight := 0
		maxInFlight := 0
		atConcurrency := make(chan struct{})
		release := make(chan struct{})
		reached := sync.Once{}
		stubExtenderProbe(t, func() error {
			func() {
				stateLock.Lock()
				defer stateLock.Unlock()
				inFlight += 1
				maxInFlight = max(maxInFlight, inFlight)
				if inFlight == concurrency {
					reached.Do(func() { close(atConcurrency) })
				}
			}()
			<-release
			stateLock.Lock()
			defer stateLock.Unlock()
			inFlight -= 1
			return nil
		})

		// the watchdog exists so a bound that is too low fails with a message
		// rather than hanging until the suite timeout
		stalled := false
		watchdogDone := make(chan struct{})
		go func() {
			defer close(watchdogDone)
			select {
			case <-atConcurrency:
			case <-time.After(testExtenderProbeConcurrencyTimeout):
				stalled = true
			}
			close(release)
		}()

		result := runTestExtenderProbe(t, ctx)
		<-watchdogDone

		if stalled {
			t.Fatalf(
				"the task never had %d probes in flight; the high-water mark was %d",
				concurrency,
				maxInFlight,
			)
		}
		connect.AssertEqual(t, result.Probed, targetCount)
		connect.AssertEqual(t, result.Succeeded, targetCount)
		if concurrency < maxInFlight {
			t.Fatalf(
				"the task had %d probes in flight, above the bound of %d",
				maxInFlight,
				concurrency,
			)
		}
	})
}

// A pass's context ends with its task: the task's max time, or a drain. The
// probes in flight then find the writes of their results raising on the done
// context, and a raise that reaches the top of a goroutine takes the process
// and every task it is running with it, so it ends that address instead and the
// pass returns. A failure that only says the task ended charges nothing.
func TestExtenderProbeReturnsWhenItsContextEndsDuringAProbe(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestExtenderWorkConfig(t)
		extenderIds := []server.Id{
			createTestExtender(ctx, 7, 4),
			createTestExtender(ctx, 8, 4, 6),
		}

		clientSession := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)
		defer clientSession.Cancel()
		stubTestChurnControl(t, func(ipVersion int) string {
			return extenderProbeControlOk
		})
		previous := probeExtenderAddress
		probeExtenderAddress = func(
			ctx context.Context,
			target *model.NetworkExtenderProbeTarget,
			serverName string,
			destinationHost string,
		) error {
			clientSession.Cancel()
			return fmt.Errorf("the probe ended with its task")
		}
		t.Cleanup(func() {
			probeExtenderAddress = previous
		})

		result, err := ExtenderProbe(&ExtenderProbeArgs{}, clientSession)
		if err != nil {
			t.Fatalf("the probe task must not fail when its context ends: %v", err)
		}
		connect.AssertEqual(t, result.Probed, 3)
		connect.AssertEqual(t, result.Failed, 0)

		for _, extenderId := range extenderIds {
			for _, address := range model.Testing_GetNetworkExtender(ctx, extenderId).Addresses {
				connect.AssertEqual(t, address.Active, true)
				connect.AssertEqual(t, address.ConsecutiveProbeFailures, 0)
			}
		}
	})
}
