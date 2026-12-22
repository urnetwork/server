//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_redis_restart_diagnostics

package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest/localstack"

	"github.com/urnetwork/server/core"
	"github.com/urnetwork/server/sidecarhost"
)

// The ledger's own Redis, which this test starts, stops and starts again. The authorization services and the harness's
// coordinator keep theirs, at computeRedisCoordinatorAuthority.
const computeRedisRestartAuthority = "127.0.0.1:56401"
const computeRedisCoordinatorAuthority = "127.0.0.1:56379"

// The command that runs redis-server, its words split at spaces, where it is neither on the PATH nor the end-to-end
// image's.
const computeRedisServerEnv = "SIDECAR_LEDGER_REDIS_SERVER"

// The test stops and starts the ledger's own Redis process only after it has seen both outstanding states in
// PostgreSQL. The broker and the harness's coordinator Redis stay live. The API purchases and reads use enrolled
// devices. Inference outcomes enter through the ledger controller.
func TestE2eComputeLedgerAfterRedisProcessRestart(t *testing.T) {
	requireLoopbackOnly(t, "the Redis restart fixture")
	server := computeRedisServerCommand(t)
	runComputeLedgerStripeTest(t, nil, func(ctx context.Context, world *computeLedgerStripeFixture) {
		t := world.t
		const credits, fee, reserve = 25 * computeLedgerCredit, 2 * computeLedgerCredit, 3 * computeLedgerCredit
		cache := newComputeRestartRedis(ctx, world, server)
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
				cache.Restart(ctx)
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
	})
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

// redis-server's command: the environment's, the PATH's, or the end-to-end image's own beside its loader.
func computeRedisServerCommand(t testing.TB) []string {
	t.Helper()
	if words := strings.Fields(os.Getenv(computeRedisServerEnv)); 0 < len(words) {
		return words
	}
	if path, err := exec.LookPath("redis-server"); err == nil {
		return []string{path}
	}
	const imageDir = "/opt/redis"
	if _, err := os.Stat(filepath.Join(imageDir, "redis-server")); err == nil {
		return []string{filepath.Join(imageDir, "ld.so"), "--library-path", filepath.Join(imageDir, "lib"), filepath.Join(imageDir, "redis-server")}
	}
	t.Skipf("not run: no redis-server on the PATH, and %s names none", computeRedisServerEnv)
	return nil
}

// The ledger's Redis: a process of this test's on loopback, one node with every slot, which keeps nothing on disk but
// its slots.
type computeRestartRedis struct {
	t       testing.TB
	server  []string
	dir     string
	process *exec.Cmd
	// closed when process has ended
	ended chan struct{}
	// what the running process says of itself
	identity map[string]string
}

// Starts it and gives it every slot. It ends with world.
func newComputeRestartRedis(ctx context.Context, world *computeLedgerStripeFixture, server []string) *computeRestartRedis {
	world.t.Helper()
	self := &computeRestartRedis{t: world.t, server: server, dir: world.t.TempDir()}
	world.closes = append(world.closes, self.stop)
	self.start()
	client := computeRedisClient(computeRedisRestartAuthority)
	defer client.Close()
	self.await(ctx, "answer", func() error { return client.Ping(ctx).Err() })
	if err := client.ClusterAddSlotsRange(ctx, 0, 16383).Err(); err != nil {
		self.t.Fatalf("give the ledger's Redis its slots: %v", err)
	}
	self.identity = self.ready(ctx)
	return self
}

func (self *computeRestartRedis) start() {
	self.t.Helper()
	host, port, err := net.SplitHostPort(computeRedisRestartAuthority)
	if err != nil {
		self.t.Fatal(err)
	}
	log, err := os.OpenFile(filepath.Join(self.dir, "redis.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		self.t.Fatal(err)
	}
	defer log.Close()
	process := exec.Command(self.server[0], append(self.server[1:len(self.server):len(self.server)],
		"--port", port, "--bind", host, "--protected-mode", "yes", "--dir", self.dir, "--save", "", "--appendonly", "no",
		"--cluster-enabled", "yes", "--cluster-port", "56411", "--cluster-config-file", "nodes.conf", "--cluster-announce-ip", host)...)
	process.Stdout, process.Stderr = log, log
	if err := process.Start(); err != nil {
		self.t.Fatalf("start the ledger's Redis: %v", err)
	}
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		process.Wait()
	}()
	self.process, self.ended = process, ended
}

func (self *computeRestartRedis) stop() {
	if self.process == nil {
		return
	}
	self.process.Process.Signal(syscall.SIGTERM)
	select {
	case <-self.ended:
	case <-time.After(5 * time.Second):
		self.process.Process.Kill()
		<-self.ended
	}
	self.process = nil
}

// Waits until ask answers no error. The process ending, or ten seconds, fails the test with the process's own log.
func (self *computeRestartRedis) await(ctx context.Context, what string, ask func() error) {
	self.t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		err := ask()
		if err == nil {
			return
		}
		select {
		case <-tick.C:
			continue
		case <-self.ended:
		case <-ctx.Done():
		}
		log, _ := os.ReadFile(filepath.Join(self.dir, "redis.log"))
		self.t.Fatalf("the ledger's Redis did not %s: %v; its log:\n%s", what, err, log)
	}
}

// What the running process says of itself once its slots are served, held to be the process this test started, and to
// keep nothing.
func (self *computeRestartRedis) ready(ctx context.Context) map[string]string {
	self.t.Helper()
	client := computeRedisClient(computeRedisRestartAuthority)
	defer client.Close()
	self.await(ctx, "serve its slots", func() error {
		info, err := client.ClusterInfo(ctx).Result()
		if err == nil && !strings.HasPrefix(info, "cluster_state:ok") {
			err = errors.New(strings.SplitN(info, "\r\n", 2)[0])
		}
		return err
	})
	for name, want := range map[string]string{"save": "", "appendonly": "no"} {
		if kept, err := client.ConfigGet(ctx, name).Result(); err != nil || kept[name] != want {
			self.t.Fatalf("the ledger's Redis has %s %q, %v, want %q", name, kept[name], err, want)
		}
	}
	identity := computeRedisIdentity(ctx, self.t, computeRedisRestartAuthority)
	if identity["process_id"] != fmt.Sprint(self.process.Process.Pid) {
		self.t.Fatalf("process %s answers at the ledger's Redis, not %d", identity["process_id"], self.process.Process.Pid)
	}
	return identity
}

// Restart ends the process, sees that nothing answers where it was while the coordinator still does, and starts another
// that holds nothing.
func (self *computeRestartRedis) Restart(ctx context.Context) {
	self.t.Helper()
	coordinator := computeRedisIdentity(ctx, self.t, computeRedisCoordinatorAuthority)
	self.stop()
	dial := net.Dialer{Timeout: time.Second}
	conn, err := dial.DialContext(ctx, "tcp", computeRedisRestartAuthority)
	if conn != nil {
		conn.Close()
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		self.t.Fatalf("Redis did not refuse a fresh TCP connection while stopped: %v", err)
	}
	self.start()
	before := self.identity
	self.identity = self.ready(ctx)
	if self.identity["process_id"] == before["process_id"] || self.identity["run_id"] == before["run_id"] {
		self.t.Fatalf("Redis was %v and is %v: the process and its run id must both change", before, self.identity)
	}
	client := computeRedisClient(computeRedisRestartAuthority)
	defer client.Close()
	if count, err := client.DBSize(ctx).Result(); err != nil || count != 0 {
		self.t.Fatalf("the restarted Redis holds %d keys, %v, want none", count, err)
	}
	if now := computeRedisIdentity(ctx, self.t, computeRedisCoordinatorAuthority); !maps.Equal(coordinator, now) {
		self.t.Fatalf("the harness's separate Redis was %v and is %v", coordinator, now)
	}
}

func computeRedisClient(authority string) *redis.Client {
	return redis.NewClient(&redis.Options{Addr: authority, MaxRetries: -1, DialTimeout: time.Second, DialerRetries: 1})
}

// The process and run ids of the Redis at authority.
func computeRedisIdentity(ctx context.Context, t testing.TB, authority string) map[string]string {
	t.Helper()
	client := computeRedisClient(authority)
	defer client.Close()
	info, err := client.Info(ctx, "server").Result()
	if err != nil {
		t.Fatalf("read the identity of the Redis at %s: %v", authority, err)
	}
	identity := map[string]string{}
	for line := range strings.Lines(info) {
		if name, value, ok := strings.Cut(strings.TrimSpace(line), ":"); ok && (name == "process_id" || name == "run_id") {
			identity[name] = value
		}
	}
	if len(identity) != 2 {
		t.Fatalf("the Redis at %s gave no identity: %q", authority, info)
	}
	return identity
}
