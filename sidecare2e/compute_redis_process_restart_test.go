//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_redis_restart_diagnostics

package sidecare2e

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest/localstack"

	"github.com/urnetwork/server/core"
	"github.com/urnetwork/server/sidecarhost"
)

const computeRedisRestartDirEnv = "SIDECAR_LEDGER_REDIS_RESTART_DIR"
const computeRedisRestartAuthority = "127.0.0.1:56401"
const computeRedisCoordinatorAuthority = "127.0.0.1:56379"

// The host supervisor stops and starts the ledger's own Redis only after the
// test has witnessed both outstanding states in PostgreSQL. The broker and
// the test harness's coordinator Redis stay live. The API purchases and reads
// use enrolled devices. Inference outcomes enter through the ledger controller.
func TestE2eComputeLedgerAfterRedisProcessRestart(t *testing.T) {
	dir, namespace := computeRedisRestartRendezvous(t)
	runComputeLedgerStripeTest(t, nil, func(ctx context.Context, world *computeLedgerStripeFixture) {
		t := world.t
		const credits, fee, reserve = 25 * computeLedgerCredit, 2 * computeLedgerCredit, 3 * computeLedgerCredit
		installComputeRestartRedis(ctx, world)
		block := world.Block(worldBlockComputeLedger)
		broker := block.currentRun()
		if broker == nil {
			t.Fatal("the broker has no active run")
		}
		var control computemodel.ComputeProjection
		var controlId sidecar.Id
		for _, restart := range []bool{false, true} {
			name := "redis-control"
			if restart {
				name = "redis-restarted"
			}
			network := world.buyer(ctx, name)
			networkId := sidecar.Id(network.NetworkId)
			computeledger.RegisterComputeSpendableService(name, computeLedgerStripeBuyer{networkId: networkId})
			client := world.client(network.Owner())
			_, purchase := world.purchase(ctx, client, &sidecar.ComputeCheckoutArgs{Credits: 25})
			settled := world.settleInference(ctx, network.Owner(), fee)
			open, err := world.prepareInference(ctx, network.Owner(), reserve)
			if err != nil {
				t.Fatalf("%s could not admit the second operation: %v", name, err)
			}
			world.clock.AdvanceTo(open.Outcome.EndTime)
			checkRows := func() {
				t.Helper()
				feeRow, err := computemodel.ComputeOpGet(world.env, ctx, networkId, settled.OpKey)
				if err != nil || feeRow == nil || feeRow.State != computemodel.ComputeOpStateSettled ||
					feeRow.Outcome == nil || feeRow.Outcome.AmountNanoUsd != fee {
					t.Fatalf("%s's committed fee row: %+v, %v", name, feeRow, err)
				}
				holdRow, err := computemodel.ComputeOpGet(world.env, ctx, networkId, open.OpKey)
				if err != nil || holdRow == nil || holdRow.State != computemodel.ComputeOpStateOpen ||
					holdRow.HoldNanoUsd != reserve || holdRow.Outcome != nil {
					t.Fatalf("%s's committed hold row: %+v, %v", name, holdRow, err)
				}
			}
			checkRows()
			requireComputeRedisRestartProjection(ctx, world, networkId, "before restart", credits, fee, reserve, "1")
			if restart {
				// PAY-7 must keep the very same incident when the ledger's
				// private Redis process and all its projections disappear.
				db, err := world.env.Db()
				if err != nil {
					t.Fatal(err)
				}
				stop := computeservice.NewComputeChainStop(db)
				before, err := stop.Status(ctx)
				if err != nil || before == nil || before.Revision%2 != 0 {
					t.Fatalf("expected an open payment gate: %+v, %v", before, err)
				}
				incident, err := stop.Set(ctx, "operator-one", "private projection loss")
				if err != nil || incident == nil || incident.Revision != before.Revision+1 {
					t.Fatalf("set payment stop before Redis restart: %+v, %v", incident, err)
				}
				config := userPayGammaConfig(t)
				requireUserPayStopped(ctx, t, stop, config, incident)
				restartComputeRedis(ctx, t, dir, namespace)
				checkRows()
				for _, id := range []sidecar.Id{networkId, controlId} {
					projection, err := computemodel.ComputeProjectionRead(world.env, ctx, id)
					if err != nil || projection == nil || projection.Present {
						t.Fatalf("the restarted Redis still has network %s's old projection: %+v, %v", id, projection, err)
					}
				}
				fresh := computeservice.NewComputeChainStop(db)
				requireUserPayStopped(ctx, t, fresh, config, incident)
				keys, proof := clearUserPayIncident(ctx, t, fresh, incident)
				if _, err := fresh.Clear(ctx, keys, proof); err == nil {
					t.Fatal("an old approval was accepted after the stop cleared")
				}
				if block.currentRun() != broker {
					t.Fatal("the broker's run changed during the Redis restart")
				}
				if err := world.awaitStartStatus(block); err != nil {
					t.Fatalf("the same broker did not return a ready status: %v", err)
				}
			}
			// One request fits if the open hold is released. The second also
			// exceeds what remains after the independently committed charge.
			requireComputeRedisRestartRefusal(ctx, world, network, credits-fee-reserve+1, computeledger.ComputeRefusalHeld, world.settings.HeldRetry)
			projection, err := computemodel.ComputeProjectionRead(world.env, ctx, networkId)
			if restart && (err != nil || projection == nil || !projection.Present || projection.Marked) {
				rebuilt, rebuildErr := computeledger.ComputeRebuild(world.env, ctx, world.settings, networkId, world.inferenceBudgets)
				t.Fatalf("first admission left an unusable projection %+v, read error %v. Diagnostic rebuild returned %t, %v",
					projection, err, rebuilt, rebuildErr)
			}
			requireComputeRedisRestartProjection(ctx, world, networkId, "after hold refusal", credits, fee, reserve, "1")
			requireComputeRedisRestartRefusal(ctx, world, network, credits-fee+1, computeledger.ComputeRefusalBalance, 0)
			requireComputeRedisRestartProjection(ctx, world, networkId, "after balance refusal", credits, fee, reserve, "1")

			replay, err := computeledger.ComputeSettle(world.env, ctx, world.settings, settled)
			if err != nil || replay == nil || replay.State != computeledger.ComputeSettleRepeat ||
				replay.Outcome == nil || replay.Outcome.AmountNanoUsd != fee {
				t.Fatalf("%s's already settled report changed: %+v, %v", name, replay, err)
			}
			if err := world.reportInference(ctx, open, true); err != nil {
				t.Fatalf("%s's open call did not settle and replay: %v", name, err)
			}
			requireComputeRedisRestartProjection(ctx, world, networkId, "before booking", credits, fee+reserve, 0, "1")
			world.book(ctx, networkId, 2)
			world.book(ctx, networkId, 0)
			amounts := map[sidecar.Id]int64{settled.OpKey: fee, open.OpKey: reserve}
			requireComputeRedisRestartDraws(ctx, world, purchase.LotId, amounts)
			world.checkRecoveredLedger(ctx, network, &computemodel.ComputeLot{
				LotId: purchase.LotId, AmountNanoUsd: credits, CreateTime: purchase.CreateTime,
			}, fee+reserve, amounts)
			final := requireComputeRedisRestartProjection(ctx, world, networkId, "after booking", credits-fee-reserve, 0, 0, "2")
			if restart {
				if *final != control {
					t.Fatalf("restarted projection %+v differs from control %+v", *final, control)
				}
			} else {
				control = *final
				controlId = networkId
			}
		}
		writeComputeRedisRestartSignal(t, dir, "verified",
			fmt.Sprintf("%s two charges %d balance version %s held-and-balance", namespace, credits-fee-reserve, control.Version))
	})
	verified, err := readComputeRedisRestartSignal(dir, "verified")
	if err != nil || !strings.HasPrefix(string(verified), namespace+" two charges ") {
		t.Fatalf("the selected child did not complete the restart and ledger checks: %v", err)
	}
}

func requireComputeRedisRestartRefusal(ctx context.Context, world *computeLedgerStripeFixture, network *WorldNetwork, amount int64, reason computeledger.ComputeRefusalReason, retry time.Duration) {
	world.t.Helper()
	answer, err := world.holdInference(ctx, network.Owner(), amount)
	var refusal *computeledger.ComputeRefusal
	if answer != nil {
		refusal = answer.Refusal
	}
	if err == nil && answer != nil && !answer.Admitted && !answer.Finished &&
		refusal != nil && refusal.Reason == reason && refusal.RetryAfter == retry {
		return
	}
	projection, projectionErr := computemodel.ComputeProjectionRead(world.env, ctx, sidecar.Id(network.NetworkId))
	if refusal == nil {
		world.t.Errorf("%s's admission for %d: %+v, error %v, want refusal %q with retry %s. Projection %+v, read error %v",
			network.Name, amount, answer, err, reason, retry, projection, projectionErr)
		return
	}
	world.t.Errorf("%s's admission for %d: reason=%q retry=%s line=%+v, error %v, want refusal %q with retry %s. Projection %+v, read error %v",
		network.Name, amount, refusal.Reason, refusal.RetryAfter, refusal.Line, err, reason, retry, projection, projectionErr)
}

// Give the API's ledger and the broker the same dedicated Redis through their
// existing Env. The authorization services and TestEnv keep their own Redis.
// The test's uninterrupted and restarted arms both use the new broker run.
func installComputeRestartRedis(ctx context.Context, world *computeLedgerStripeFixture) {
	world.t.Helper()
	settings := localstack.DefaultRedisSettings()
	settings.SeedAddresses = []string{computeRedisRestartAuthority}
	// The fixture client opens a socket for each command. This scenario tests
	// ledger recovery after cache loss, independent of stale sockets.
	settings.IdleConnectionCount = 0
	cache, err := localstack.NewRedis(ctx, settings)
	if err != nil {
		world.t.Fatal(err)
	}
	world.closes = append(world.closes, cache.Close)
	host := sidecarhost.NewServiceHost(world.t3.Context(), &sidecarhost.ServiceHostOptions{
		Postgres: true, Blobs: world.clusters(), Clock: world.clock, ServiceTokens: world.t3.ServiceTokens(),
	})
	host.Redis = cache
	env, err := core.NewProcessEnv("api", host)
	if err != nil {
		world.t.Fatal(err)
	}
	if err := world.Stop(worldBlockComputeLedger); err != nil {
		world.t.Fatal(err)
	}
	previous := operator.GlobalEnv()
	world.closes = append(world.closes, func() { operator.SetGlobalEnv(previous) })
	world.env = env
	operator.SetGlobalEnv(env)
	if err := world.Start(worldBlockComputeLedger); err != nil {
		world.t.Fatal(err)
	}
}

func requireComputeRedisRestartDraws(ctx context.Context, world *computeLedgerStripeFixture, lotId sidecar.Id, amounts map[sidecar.Id]int64) {
	world.t.Helper()
	db, err := world.env.Db()
	if err != nil {
		world.t.Fatal(err)
	}
	ids := make([]operator.Id, 0, len(amounts))
	for chargeId := range amounts {
		ids = append(ids, chargeId)
	}
	err = db.Tx(ctx, func(tx operator.DbTx) error {
		draws, err := computemodel.ComputeChargeDrawsInTx(world.env, ctx, tx, ids)
		if err != nil {
			return err
		}
		for _, chargeId := range ids {
			rows := draws[chargeId]
			if len(rows) != 1 || rows[0].LotId != lotId || rows[0].AmountNanoUsd != amounts[chargeId] {
				return fmt.Errorf("charge %s used %+v, want one draw of %d from the purchased lot", chargeId, rows, amounts[chargeId])
			}
		}
		return nil
	}, operator.DbIsolationReadCommitted, operator.DbReadOnly)
	if err != nil {
		world.t.Fatal(err)
	}
}

func requireComputeRedisRestartProjection(ctx context.Context, world *computeLedgerStripeFixture, id sidecar.Id, stage string, settled, unsettled, held int64, version string) *computemodel.ComputeProjection {
	world.t.Helper()
	projection, err := computemodel.ComputeProjectionRead(world.env, ctx, id)
	if err != nil || projection == nil || !projection.Present || projection.Marked ||
		projection.SettledNanoUsd != settled || projection.UnsettledNanoUsd != unsettled ||
		projection.HoldsNanoUsd != held || projection.Version != version {
		world.t.Fatalf("%s: projection %+v, %v, want settled=%d unsettled=%d held=%d version=%s",
			stage, projection, err, settled, unsettled, held, version)
	}
	return projection
}

func computeRedisRestartRendezvous(t testing.TB) (string, string) {
	t.Helper()
	dir := os.Getenv(computeRedisRestartDirEnv)
	resolved, pathErr := filepath.EvalSymlinks(dir)
	privateDirectory := func(path string) bool {
		info, err := os.Lstat(path)
		return err == nil && info.IsDir() && info.Mode().Perm() == 0700 && info.Sys().(*syscall.Stat_t).Uid == uint32(os.Getuid())
	}
	if pathErr != nil || !filepath.IsAbs(dir) || dir != resolved || filepath.Base(dir) != "redis-restart" ||
		!privateDirectory(dir) || !privateDirectory(filepath.Dir(dir)) {
		t.Fatal("run this selector with the host supervisor's private Redis rendezvous directory")
	}
	if os.Getenv("WARP_TEST_ENV_PORTABLE_REDIS_AUTHORITY") != computeRedisCoordinatorAuthority ||
		os.Getenv("WARP_TEST_ENV_FAIL_FAST") != "1" {
		t.Fatal("run this selector on the guarded private store fixture with fail-fast enabled")
	}
	interfaces, err := net.Interfaces()
	if err != nil || len(interfaces) != 1 || interfaces[0].Flags&net.FlagLoopback == 0 {
		t.Fatalf("the test needs a loopback-only network namespace: %v", err)
	}
	namespace, err := os.Readlink("/proc/self/ns/net")
	if err != nil {
		t.Fatal(err)
	}
	ready, err := readComputeRedisRestartSignal(dir, "supervisor-ready")
	if err != nil || strings.TrimSpace(string(ready)) != namespace {
		t.Fatalf("the host supervisor did not qualify this namespace: %v", err)
	}
	return dir, namespace
}

func readComputeRedisRestartSignal(dir string, name string) ([]byte, error) {
	const maxSignalBytes = 256
	file, err := os.OpenFile(filepath.Join(dir, name), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) ||
		info.Size() < 1 || info.Size() > maxSignalBytes {
		return nil, fmt.Errorf("invalid private Redis supervisor signal %s", name)
	}
	return io.ReadAll(io.LimitReader(file, maxSignalBytes+1))
}

func writeComputeRedisRestartSignal(t testing.TB, dir string, name string, value string) {
	t.Helper()
	file, err := os.CreateTemp(dir, ".signal-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(file.Name())
	_, writeErr := fmt.Fprintln(file, value)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		t.Fatal(err)
	}
	// Link publishes a complete signal without replacing any earlier one.
	if err := os.Link(file.Name(), filepath.Join(dir, name)); err != nil {
		t.Fatal(err)
	}
}

func waitComputeRedisRestartSignal(ctx context.Context, t testing.TB, dir string, name string) string {
	t.Helper()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		value, err := readComputeRedisRestartSignal(dir, name)
		if err == nil {
			return strings.TrimSpace(string(value))
		}
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("waiting for Redis supervisor signal %s: %v", name, ctx.Err())
		case <-tick.C:
		}
	}
}

func restartComputeRedis(ctx context.Context, t testing.TB, dir string, namespace string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	writeComputeRedisRestartSignal(t, dir, "armed", namespace)
	stopped := waitComputeRedisRestartSignal(ctx, t, dir, "stopped")
	dial := net.Dialer{Timeout: time.Second}
	conn, err := dial.DialContext(ctx, "tcp", computeRedisRestartAuthority)
	if conn != nil {
		conn.Close()
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("Redis did not refuse a fresh TCP connection while stopped: %v", err)
	}
	coordinator, err := dial.DialContext(ctx, "tcp", computeRedisCoordinatorAuthority)
	if err != nil {
		t.Fatalf("the harness's separate Redis did not stay available: %v", err)
	}
	coordinator.Close()
	writeComputeRedisRestartSignal(t, dir, "observed-down", namespace)
	ready := waitComputeRedisRestartSignal(ctx, t, dir, "ready")
	check := func(value string) (string, string) {
		t.Helper()
		fields := strings.Fields(value)
		if len(fields) != 3 || fields[0] != namespace {
			t.Fatalf("invalid Redis identity signal %q", value)
		}
		pid, pidErr := strconv.Atoi(fields[1])
		id, idErr := hex.DecodeString(fields[2])
		if pidErr != nil || pid < 1 || idErr != nil || len(id) != 20 {
			t.Fatalf("invalid Redis process identity %q", value)
		}
		return fields[1], fields[2]
	}
	oldPid, oldRun := check(stopped)
	newPid, newRun := check(ready)
	if oldPid == newPid || oldRun == newRun {
		t.Fatal("the Redis process and its server run id must both change")
	}
}
