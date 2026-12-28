//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/computehost"
	"github.com/urnetwork/server/core"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/sidecarhost"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/work"
	"google.golang.org/protobuf/proto"
)

const pay3BrokerProcessParent = "SIDECAR_E2E_PAY3_BROKER_PROCESS_PARENT"

// Fresh OS processes run the production compute host. The same enrolled
// device reads the stored catalog through the broker's normal signed route.
// The wallet worker, Stripe and ledger fixture exercise the account edges in
// the parent. Metered inference uses the existing synthetic ledger report.
func TestE2eUserPay3WalletAcrossBrokerProcesses(t *testing.T) {
	run := readUserPayRun(t, "PAY-3", 1)
	requireLoopbackOnly(t, "the broker process fixture")
	if parent := os.Getenv(pay3BrokerProcessParent); parent != "" {
		if parent != strconv.Itoa(os.Getppid()) {
			t.Fatal("the compute child's original supervisor has exited")
		}
		runPay3BrokerChild(t)
		return
	}

	closing := newPayStripeClose(t, "PAY-3")
	var process *pay3BrokerProcess
	newWorld := func(t testing.TB) *computeLedgerWorld {
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		configureComputeLedgerWorld(settings, "")
		var clusters []*server.FileClusterConfig
		settings.T3.Net = sidecart3.DefaultSettings()
		settings.T3.Net.ObserveFileClusters = func(configs []*server.FileClusterConfig) { clusters = configs }
		settings.CaseClose = closing
		world := attachComputeLedgerWorld(t, NewWorld(t, settings))
		process = newPay3BrokerProcess(t, world.World, clusters)
		world.Block(worldBlockComputeLedger).run = process.run
		if err := world.Start(worldBlockComputeLedger); err != nil {
			world.Close()
			t.Fatalf("start the owned compute process: %v", err)
		}
		return world
	}
	childOutput, ranChild := runComputeLedgerStripeTestWithWorld(t, nil, newWorld, func(ctx context.Context, world *computeLedgerStripeFixture) {
		t := world.t
		network := world.addNetwork(ctx, "pay3-broker-processes", 1, func(name string, settings *sidecar.SidecarSettings) {
			world.configureStripeBuyer(name, settings)
			world.configureDevice(name, settings)
		})
		device := network.Owner()
		client := world.client(device)
		networkId := device.Sidecar().Identity().NetworkId
		const initialCredits = 10
		const firstSpend = 7 * computeLedgerCredit
		const remaining = initialCredits*computeLedgerCredit - firstSpend
		const hourly = computeLedgerCredit / 4
		const recoveryCredits = 25
		const recovery = recoveryCredits * computeLedgerCredit
		computeledger.RegisterComputeEnclaveRates(pay3WalletGraceRates{networkId: networkId, hourly: hourly})
		computeledger.RegisterComputeSpendableService("pay3-broker-processes", computeLedgerStripeBuyer{networkId: networkId})

		db, err := world.env.Db()
		if err != nil {
			t.Fatal(err)
		}
		published := world.clock.Now()
		catalog := &protocol.InferCatalogAnswer{Version: 1, PublishedMs: published.UnixMilli()}
		if err := computeservice.NewComputeCatalogStore(db, nil).Publish(ctx, &computeservice.ComputeCatalogVersion{
			Version: catalog.Version, PublishedTime: published, ExposureTime: published, Answer: catalog,
		}); err != nil {
			t.Fatalf("publish the private broker catalog: %v", err)
		}
		awaitCatalog := func() {
			t.Helper()
			// A new process only loads the caller's projection after a request.
			wait, cancel := context.WithTimeout(ctx, world.HostsSettings().StatusTimeout)
			defer cancel()
			for {
				status, answer := world.catalog(wait, device, worldBlockComputeLedger)
				if status == http.StatusOK && answer != nil && answer.GetBrokerTimeMs() != 0 {
					answer.BrokerTimeMs = 0
					if !proto.Equal(answer, catalog) {
						t.Fatal("the signed catalog request returned different stored contents")
					}
					return
				}
				if status != http.StatusServiceUnavailable {
					t.Fatalf("the enrolled device's catalog request returned HTTP %d", status)
				}
				select {
				case <-wait.Done():
					t.Fatalf("wait for the new broker's signed catalog: %v", wait.Err())
				case <-time.After(world.HostsSettings().StatusPollInterval):
				}
			}
		}
		awaitCatalog()

		job := work.RegisteredJob(work.ComputeJobSuspend)
		if job == nil {
			t.Fatal("the registered wallet suspension job is missing")
		}
		review := func() {
			t.Helper()
			for args := []byte(nil); ; {
				next, err := job.Run(ctx, args)
				if err != nil {
					t.Fatalf("run the registered suspension job: %v", err)
				}
				if len(next) == 0 {
					return
				}
				args = next
			}
		}
		wallet := func(state computemodel.ComputeAccountState, balance, held int64) uint64 {
			t.Helper()
			view, err := client.Balance(ctx)
			if err != nil || view == nil || view.State != sidecar.ComputeAccountState(state.String()) ||
				view.BalanceNanoUsd != balance || view.HeldNanoUsd != held || view.AvailableNanoUsd != balance-held {
				t.Fatalf("wallet returned %+v, %v, want %s with %d balance and %d held", view, err, state, balance, held)
			}
			projection, err := computemodel.ComputeProjectionRead(world.env, ctx, networkId)
			if err != nil || projection == nil || !projection.Present || projection.Marked || projection.State != state ||
				projection.FloorNanoUsd != hourly || projection.SettledNanoUsd != balance || projection.UnsettledNanoUsd != 0 ||
				projection.HoldsNanoUsd != held || projection.Version != strconv.FormatUint(view.Version, 10) {
				t.Fatalf("the ledger projection did not match the %s wallet: %+v, %v", state, projection, err)
			}
			return view.Version
		}
		block := world.Block(worldBlockComputeLedger)
		restart := func(state computemodel.ComputeAccountState, balance, held int64) {
			t.Helper()
			before := wallet(state, balance, held)
			previousPid, runs := process.pid.Load(), block.RunCount()
			if previousPid <= 1 {
				t.Fatal("the world has no owned broker process")
			}
			if err := world.Stop(worldBlockComputeLedger); err != nil || process.pid.Load() != 0 {
				t.Fatalf("drain and reap the broker at %s: %v", state, err)
			}
			if status, _ := world.catalog(ctx, device, worldBlockComputeLedger); status != http.StatusServiceUnavailable {
				t.Fatalf("the signed request to the stopped broker returned HTTP %d", status)
			}
			if err := world.Start(worldBlockComputeLedger); err != nil {
				t.Fatalf("start the next broker process at %s: %v", state, err)
			}
			if pid := process.pid.Load(); pid <= 1 || pid == previousPid || block.RunCount() != runs+1 {
				t.Fatalf("the compute block did not replace its process at %s", state)
			}
			awaitCatalog()
			if got := wallet(state, balance, held); got != before {
				t.Fatalf("the %s wallet changed version from %d to %d across process replacement", state, before, got)
			}
		}

		initialIntent, _ := world.purchase(ctx, client, &sidecar.ComputeCheckoutArgs{Credits: initialCredits})
		run.at(0, func() { world.restartBlock(WorldBlockEvs) })
		world.settleInference(ctx, device, firstSpend)
		world.book(ctx, networkId, 1)
		review()
		low := wallet(computemodel.ComputeAccountStateLow, remaining, 0)
		pending, err := world.prepareInference(ctx, device, remaining)
		if err != nil {
			t.Fatalf("hold the remaining credits through the ledger: %v", err)
		}
		open, err := computemodel.ComputeOpGet(world.env, ctx, networkId, pending.OpKey)
		if err != nil || open == nil || open.State != computemodel.ComputeOpStateOpen || open.HoldNanoUsd != remaining || open.Outcome != nil {
			t.Fatalf("the fixture hold did not leave an open PostgreSQL row: %+v, %v", open, err)
		}
		restart(computemodel.ComputeAccountStateLow, remaining, remaining)
		if op, err := computemodel.ComputeOpGet(world.env, ctx, networkId, pending.OpKey); err != nil || !reflect.DeepEqual(op, open) {
			t.Fatalf("the open PostgreSQL row changed through broker exit: %+v, %v", op, err)
		}
		review()
		if got := wallet(computemodel.ComputeAccountStateLow, remaining, remaining); got != low {
			t.Fatalf("the wallet worker changed low version %d to %d with only an open hold", low, got)
		}
		world.clock.AdvanceTo(pending.Outcome.EndTime)
		if err := world.reportInference(ctx, pending, true); err != nil {
			t.Fatal(err)
		}
		world.book(ctx, networkId, 1)
		graceStarted := world.clock.Now()
		review()
		restart(computemodel.ComputeAccountStateGrace, 0, 0)
		world.clock.AdvanceTo(graceStarted.Add(time.Hour))
		review()
		restart(computemodel.ComputeAccountStateSuspended, 0, 0)

		// The processor's checkout uses wall time after the wallet clock moves.
		checkout, err := client.Checkout(ctx, &sidecar.ComputeCheckoutArgs{Credits: recoveryCredits})
		if err != nil || checkout == nil {
			t.Fatalf("open the private recovery checkout: %v", err)
		}
		sessionId, ok := strings.CutPrefix(checkout.Url, world.checkoutUrlBase)
		if !ok || sessionId == "" {
			t.Fatal("recovery checkout did not return a private Stripe session")
		}
		intentId, err := world.stripe.CompleteCheckout(sessionId, &computetest.FakeStripeCard{Label: "pay3-broker-processes"})
		if err != nil || intentId == "" || intentId == initialIntent {
			t.Fatalf("complete the distinct recovery checkout: %v", err)
		}
		const captureRoute = "POST /v1/payment_intents/{id}/capture"
		beforeCapture := world.stripe.RequestCount(captureRoute)
		for _, event := range []struct{ kind, id string }{
			{"payment_intent.amount_capturable_updated", intentId}, {"payment_intent.succeeded", intentId}, {"checkout.session.completed", sessionId},
		} {
			if err := world.deliverStripeObject(ctx, event.kind, event.id); err != nil {
				t.Fatalf("deliver signed recovery event %s: %v", event.kind, err)
			}
		}
		if count := world.stripe.RequestCount(captureRoute) - beforeCapture; count != 1 {
			t.Fatalf("recovery checkout made %d captures, want one", count)
		}
		world.checkCharge(intentId, recovery, 0)
		restart(computemodel.ComputeAccountStateActive, recovery, 0)
		world.book(ctx, networkId, 0)
		if err := world.Stop(worldBlockComputeLedger); err != nil || process.pid.Load() != 0 {
			t.Fatalf("drain and reap the final broker: %v", err)
		}
		closing.finishPayWallet(ctx, t, network, initialCredits*computeLedgerCredit+recovery, map[computemodel.ComputeChargeKind]int64{
			computemodel.ComputeChargeKindInference: initialCredits * computeLedgerCredit,
		})
	})
	run.qualify(t, childOutput, ranChild)
}

type pay3BrokerProcessConfig struct {
	Postgres, Redis []byte
	Metadata        *server.FileClusterConfig
	ServiceKeys     oauth.PublicJwksDocument
	SidecarYaml     []byte
}

type pay3BrokerProcess struct {
	executable string
	selector   string
	input      []byte
	pid        atomic.Int64
}

// Only the World's disposable resources and its service-token public keys
// go to the child. The test sends them through stdin rather than CLI flags.
func newPay3BrokerProcess(t testing.TB, world *World, clusters []*server.FileClusterConfig) *pay3BrokerProcess {
	t.Helper()
	var first *server.FileClusterConfig
	for _, cluster := range clusters {
		if cluster != nil && cluster.First {
			first = cluster
			break
		}
	}
	if !pay3BrokerPrivateMetadata(first) {
		t.Fatal("the broker needs the World's private first metadata cluster")
	}
	issuer := world.T3().Api().Settings().AuthOrigin
	if issuer == "" {
		issuer = world.apiOrigin()
	}
	keys := oauth.PublicJwks(oauth.SignerKeySetService).Keys
	if len(keys) == 0 {
		t.Fatal("the World did not provision service-token public keys")
	}
	input, err := json.Marshal(pay3BrokerProcessConfig{
		Postgres: server.Vault.RequireSimpleResource(server.DefaultPgVaultResourceName).Bytes(),
		Redis:    server.Vault.RequireSimpleResource(server.DefaultRedisVaultResourceName).Bytes(),
		Metadata: first, ServiceKeys: oauth.PublicJwksDocument{Issuer: issuer, Keys: keys},
		SidecarYaml: []byte(worldSidecarYaml(world.urnetworkEdge, world.Settings().Push,
			world.Settings().AclContractGate, world.Settings().SidecarYamlLines)(nil)),
	})
	if err != nil {
		t.Fatal("could not encode the broker's private resources")
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return &pay3BrokerProcess{executable: executable, selector: "^" + t.Name() + "$", input: input}
}

func pay3BrokerPrivateMetadata(cluster *server.FileClusterConfig) bool {
	if cluster == nil || !cluster.First || cluster.Kind != server.FileClusterKindMetadata ||
		!strings.HasPrefix(cluster.Bucket, "sidecar-t3-") || len(cluster.Endpoints) != 1 {
		return false
	}
	endpoint, err := netip.ParseAddrPort(cluster.Endpoints[0])
	return err == nil && endpoint.Addr().IsLoopback()
}

// The World owns the origin. Each child takes the already-bound listener and
// serves until the block supervisor sends SIGTERM and joins the child exit.
func (self *pay3BrokerProcess) run(ctx context.Context, listeners *worldBlockListeners) error {
	defer listeners.close()
	listener, ok := listeners.status.(*net.TCPListener)
	if !ok {
		return errors.New("the owned compute process needs a TCP listener")
	}
	file, err := listener.File()
	if err != nil {
		return err
	}
	defer file.Close()
	ownerReader, ownerWriter, err := os.Pipe()
	if err != nil {
		return err
	}
	defer ownerReader.Close()
	defer ownerWriter.Close()
	reportReader, reportWriter, err := os.Pipe()
	if err != nil {
		return err
	}
	defer reportReader.Close()
	defer reportWriter.Close()

	command := exec.CommandContext(ctx, self.executable, "-test.run="+self.selector)
	command.Env = append(command.Environ(), pay3BrokerProcessParent+"="+strconv.Itoa(os.Getpid()), "WARP_SERVICE=compute", "WARP_BLOCK=compute-1")
	command.Stdin = bytes.NewReader(self.input)
	command.ExtraFiles = []*os.File{file, ownerReader, reportWriter}
	command.Cancel = func() error { return command.Process.Signal(syscall.SIGTERM) }
	command.WaitDelay = 35 * time.Second
	if err := command.Start(); err != nil {
		return err
	}
	file.Close()
	listener.Close()
	ownerReader.Close()
	reportWriter.Close()
	self.pid.Store(int64(command.Process.Pid))
	defer self.pid.Store(0)
	err = command.Wait()
	if ctx.Err() != nil && command.ProcessState != nil && command.ProcessState.Success() &&
		(err == nil || errors.Is(err, context.Canceled)) {
		return nil
	}
	if stage, _ := io.ReadAll(io.LimitReader(reportReader, 256)); len(stage) != 0 {
		return fmt.Errorf("the compute child failed at %s: %v", stage, err)
	}
	return fmt.Errorf("the compute child did not drain normally: %v", err)
}

func runPay3BrokerChild(t *testing.T) {
	t.Helper()
	signaled, stop := signal.NotifyContext(t.Context(), syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithCancel(signaled)
	defer cancel()
	owner := os.NewFile(4, "pay3-broker-owner")
	defer owner.Close()
	go func() {
		// EOF covers the supervisor dying before it can send SIGTERM.
		_, _ = io.Copy(io.Discard, owner)
		cancel()
	}()
	report := os.NewFile(5, "pay3-broker-report")
	defer report.Close()
	fail := func(stage string) {
		t.Helper()
		// Pass only fixed stage labels through this pipe.
		_, _ = io.WriteString(report, stage)
		t.Fatalf("the compute child failed at %s", stage)
	}

	var input pay3BrokerProcessConfig
	if err := json.NewDecoder(os.Stdin).Decode(&input); err != nil || !pay3BrokerPrivateMetadata(input.Metadata) {
		fail("decode private resources")
	}
	if err := server.ValidateTestEnvironmentChildResources(ctx, input.Postgres, input.Redis); err != nil {
		fail("verify PostgreSQL and Redis ownership")
	}
	defer server.Vault.PushSimpleResource(server.DefaultPgVaultResourceName, input.Postgres)()
	defer server.Vault.PushSimpleResource(server.MaintenancePgVaultResourceName, input.Postgres)()
	defer server.Vault.PushSimpleResource("pg-compute.yml", input.Postgres)()
	defer server.Vault.PushSimpleResource(server.DefaultRedisVaultResourceName, input.Redis)()
	defer server.Vault.PushSimpleResource("redis-compute.yml", input.Redis)()
	defer server.Config.PushSimpleResource("sidecar.yml", input.SidecarYaml)()
	server.PgReset()
	server.RedisReset()

	fd := os.NewFile(3, "pay3-broker-listener")
	listener, err := net.FileListener(fd)
	fd.Close()
	if err != nil {
		fail("open the inherited listener")
	}
	defer listener.Close()
	verifier, err := oauth.NewServiceTokenVerifier(&input.ServiceKeys)
	if err != nil {
		fail("load public service keys")
	}
	clusters, err := server.NewFileClusters(ctx, []*server.FileClusterConfig{input.Metadata}, nil)
	if err != nil {
		fail("open the private metadata cluster")
	}
	defer clusters.Close()
	if _, err := core.SetProcessEnv("compute", sidecarhost.NewServiceHost(ctx, &sidecarhost.ServiceHostOptions{Postgres: true})); err != nil {
		fail("open the compute process environment")
	}
	settings := worldComputeHostSettings()
	if err := computehost.RunHost(ctx, settings, &computehost.HostDeps{
		Clusters: clusters, ServiceTokens: verifier, StatusListener: listener,
		AdmissionsRedis: sidecarhost.NewRedis(nil), AdmissionsPersistence: worldAdmissionsPersistence,
	}, 0); err != nil {
		fail("run the compute host")
	}
}
