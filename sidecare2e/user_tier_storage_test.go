//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The hosted store's bill as the TIER storage cases read it (INTEGRATION.md section 7.10, TIER-19 and TIER-23 to
// TIER-29): a world whose evs holds every byte the ledger charges for, whose ledger's clock moves by the hour, and
// whose people read their balance in the app and with ur.
//
// One hour of the store is what taskworker runs in production: evs's nightly count of the stored objects, the
// compute_storage job over the network's stored count, and the booking that charges the hour and moves the retention
// reserve. A case never holds 100 GB. It says how many "GB" the bytes it did store stand for, and the ledger's
// StorageGbByteCount setting prices them at that size, so the credits a person sees are the design's own (4.93 for
// 100 GB) and every byte behind them is a sealed object in the store.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/evsservice"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/work"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
)

// The design's price, written out here so the cases never check the ledger against its own arithmetic (§48.11): 0.05
// credits a GB-month, a month of 730 hours, and 30 days of it set aside.
const (
	userTierStorageGbMonthNanoUsd = 50_000_000
	userTierStorageMonthHours     = 730
	userTierStorageReserveHours   = 720

	// An example enclave's hour, whose month is 4.32 credits.
	userTierStorageEnclaveHourNanoUsd = 6_000_000
)

// What bytes cost for hours, rounded up to the nano-USD, where gb is how many bytes the case calls one GB.
func userTierStorageNanoUsd(bytes, gb, hours int64) int64 {
	amount := new(big.Int).Mul(big.NewInt(bytes), big.NewInt(userTierStorageGbMonthNanoUsd*hours))
	month := new(big.Int).Mul(big.NewInt(gb), big.NewInt(userTierStorageMonthHours))
	amount.Add(amount, new(big.Int).Sub(month, big.NewInt(1)))
	return amount.Div(amount, month).Int64()
}

// Credits as the app and ur show them, to the cent.
func userTierStorageCredits(nanoUsd int64) string {
	return strconv.FormatFloat(float64(nanoUsd)/float64(computemodel.ComputeCreditNanoUsd), 'f', 2, 64)
}

// What a storage case sizes itself by.
type userTierStorageSettings struct {
	// Every file is this long, so a share of the files is that share of the bytes. Large enough that the log, the
	// config repo and the sealing stay under a quarter of a percent of ten files, which is what keeps the design's
	// credits true to their second decimal.
	FileByteCount int
	// The month's grant and the credits bought beside it, both there before the case starts.
	GrantNanoUsd    int64
	PurchaseNanoUsd int64
	// The whole case's bound.
	CaseTimeout time.Duration
	// Changes the shared world before it starts.
	Configure func(*WorldSettings)
}

// The values the cases run with.
func defaultUserTierStorageSettings() *userTierStorageSettings {
	return &userTierStorageSettings{
		FileByteCount:   8 * 1024 * 1024,
		GrantNanoUsd:    10 * computemodel.ComputeCreditNanoUsd,
		PurchaseNanoUsd: 20 * computemodel.ComputeCreditNanoUsd,
		CaseTimeout:     5 * time.Minute,
	}
}

// The composed world of a storage case: the app's SDK over the hosted stack, and the ledger on its own clock.
type userTierStorageWorld struct {
	*computeLedgerWorld
	space   *sdk.NetworkSpace
	storage *userTierStorageSettings
	nightly *worldNightlyCount
	// What evs's block reported of each network's bytes.
	usage *sidecart3.EvsUsageRecorder
	// Has every plan include its storage again.
	restoreIncluded func()
	// What each network stored when it was last counted.
	lastStored map[server.Id]evsservice.NightlyBytes
}

// Opens the world and gives the compute jobs what taskworker gives them: the ledger's settings and the store's sample.
func newUserTierStorageWorld(t testing.TB, settings *userTierStorageSettings) *userTierStorageWorld {
	t.Helper()
	var usage *sidecart3.EvsUsageRecorder
	world, space := newUserSdkWorld(t, func(worldSettings *WorldSettings) {
		configureComputeLedgerWorld(worldSettings, "")
		worldSettings.EvsUsageWindow = userTierStorageUsageWindow
		// the hours after a restart of evs charge for the bytes its stop left
		worldSettings.EvsPurgeDrainTimeout = 0
		if settings.Configure != nil {
			settings.Configure(worldSettings)
		}
		if worldSettings.EvsUsage == nil {
			worldSettings.EvsUsage = sidecart3.NewEvsUsageRecorder(nil)
		}
		usage = worldSettings.EvsUsage
	})
	ledger := attachComputeLedgerWorld(t, world)
	installUserTierStorageJobs(t, ledger.settings)
	nightly, err := newWorldNightlyCount(world)
	if err != nil {
		t.Fatal(err)
	}
	return &userTierStorageWorld{
		computeLedgerWorld: ledger, space: space, storage: settings, nightly: nightly, usage: usage,
		// a plan's own storage comes before the credit, and these cases store far less than any plan includes: with
		// nothing included the credit pays for every byte, by the formula it pays with past a plan's own
		restoreIncluded: model.Testing_SetNetworkStorageIncluded(0, 0),
	}
}

// Gives the compute jobs what taskworker gives them: ledger and the hosted store's sample.
func installUserTierStorageJobs(t testing.TB, ledger *computemodel.ComputeLedgerSettings) {
	jobs := work.DefaultComputeJobSettings()
	jobs.Ledger = ledger
	t.Cleanup(work.InstallComputeJobDeps(&work.ComputeJobDeps{Settings: jobs, StorageSampler: userTierStorageSampler{}}))
}

// Ends the count before the world it reads.
func (self *userTierStorageWorld) close() {
	self.restoreIncluded()
	self.nightly.close()
	self.space.Close()
	self.Close()
}

// The hourly sample as taskworker reads it for compute_storage, over the same statement of server's quota model.
type userTierStorageSampler struct{}

// One page of what the networks store, those past after.
func (userTierStorageSampler) StorageSample(ctx context.Context, after *operator.Id, limit int) (samples []*computeledger.ComputeStorageSample, returnErr error) {
	server.HandleError(func() {
		var serverAfter *server.Id
		if after != nil {
			id := server.Id(*after)
			serverAfter = &id
		}
		page, err := model.NetworkStorageChargeSampleNetworks(ctx, serverAfter, limit)
		if err != nil {
			returnErr = err
			return
		}
		for _, row := range page {
			samples = append(samples, &computeledger.ComputeStorageSample{NetworkId: operator.Id(row.NetworkId), StoredByteCount: row.StoredByteCount})
		}
	}, func(err error) {
		returnErr = fmt.Errorf("the hosted store's sample: %w", err)
	})
	return
}

// Runs evs's nightly count for the network and stores it, as taskworker's closing job does each night.
//
// evs reports what a write stored in its next usage batch. One that lands after the count adds bytes the count already
// holds, which would stay until the next night's, so the count waits for the batches first.
func (self *userTierStorageWorld) count(ctx context.Context, networkId server.Id) int64 {
	self.t.Helper()
	stored, err := self.nightly.stored(ctx, networkId)
	if err != nil {
		self.t.Fatal(err)
	}
	bytes := stored.StoredByteCount()
	if last, counted := self.lastStored[networkId]; !counted || last != *stored {
		self.t.Logf("network %s stores %d bytes: %+v", networkId, bytes, *stored)
		if self.lastStored == nil {
			self.lastStored = map[server.Id]evsservice.NightlyBytes{}
		}
		self.lastStored[networkId] = *stored
	}
	self.awaitReports(ctx, networkId)
	if err := model.SetNetworkStoredByteCount(ctx, networkId, bytes); err != nil {
		self.t.Fatal(err)
	}
	return bytes
}

// The nightly count by family, stored nowhere.
func (self *userTierStorageWorld) storedByFamily(ctx context.Context, networkId server.Id) *evsservice.NightlyBytes {
	self.t.Helper()
	stored, err := self.nightly.stored(ctx, networkId)
	if err != nil {
		self.t.Fatal(err)
	}
	return stored
}

// How long evs gathers usage in a storage case, a second for production's minute, since a case reads the ledger after
// each of its writes; and how long a report may take to land, its retries included.
const (
	userTierStorageUsageWindow   = time.Second
	userTierStorageReportTimeout = 2 * time.Minute
)

// Waits until api has taken evs's reports of every request the network made so far. A request's transfer is added to
// the same window as what it stored, and after it, so the one's report has the other's in it or before it.
func (self *userTierStorageWorld) awaitReports(ctx context.Context, networkId server.Id) {
	self.t.Helper()
	id := connect.Id(networkId)
	crossed := self.usage.TransferByteCount(id)
	reportCtx, cancel := context.WithTimeout(ctx, userTierStorageReportTimeout)
	defer cancel()
	err := worldAwaitEvsUsage(reportCtx, self.usage, func() bool {
		reported, _ := self.usage.Reported(id)
		return crossed <= reported
	})
	if err := errors.Join(err, self.usage.Complete()); err != nil {
		reported, stored := self.usage.Reported(id)
		self.t.Fatalf("evs reported %d of the %d bytes the network moved, %d stored: %v", reported, crossed, stored, err)
	}
}

// Lets the ledger's clock reach the end of the hour, then runs compute_storage and books each network's hour. A
// second run in the same hour, as a restarted taskworker makes, must charge nothing more.
func (self *userTierStorageWorld) hour(ctx context.Context, networkIds ...server.Id) {
	self.t.Helper()
	self.clock.AdvanceTo(self.clock.Now().Truncate(time.Hour).Add(time.Hour))
	for range 2 {
		runPay3NativeWalletJob(ctx, self.t, work.ComputeJobStorage)
	}
	hours := map[server.Id]int64{}
	for _, networkId := range networkIds {
		_, hours[networkId], _ = self.charged(ctx, networkId)
	}
	ids := []sidecar.Id{}
	for _, networkId := range networkIds {
		ids = append(ids, sidecar.Id(networkId))
	}
	// the case's networks may share a shard, whose pass books every network of it
	self.bookNetworks(ctx, ids...)
	for _, networkId := range networkIds {
		if _, booked, _ := self.charged(ctx, networkId); booked != hours[networkId]+1 {
			self.t.Fatalf("the hour left the network with %d storage charges after %d", booked, hours[networkId])
		}
	}
	if again := self.bookNetworks(ctx, ids...); again != 0 {
		self.t.Fatalf("a second pass over the hour booked %d charges more", again)
	}
}

// Credits a lot through the ledger's purchase entry point: what a paid checkout or a tier's paid month leaves.
func (self *userTierStorageWorld) credit(ctx context.Context, networkId server.Id, kind computemodel.ComputeLotKind, amount int64) {
	self.t.Helper()
	credited, err := computeledger.ComputeCreditLot(self.env, ctx, self.settings, &computeledger.ComputeCreditRequest{
		NetworkId: sidecar.Id(networkId), Kind: kind, Market: computemodel.ComputeMarketStripe,
		MarketRef: fmt.Sprintf("tier-storage-%d-%s", kind, networkId), AmountNanoUsd: amount,
	})
	if err != nil || !credited.Credited || !credited.Projected {
		self.t.Fatalf("credit a %v lot: %+v, %v", kind, credited, err)
	}
}

// Waits until evs has read that the network's credit pays for what it stores (worldAwaitCredited).
func (self *userTierStorageWorld) awaitCredited(ctx context.Context, networkId server.Id) {
	self.t.Helper()
	worldAwaitCredited(ctx, self.t, self.usage, networkId)
}

// Waits until evs has read that the network's credit pays for what it stores. The network's settings were stored before
// its first credit, and no plan includes a byte in a world that asks this, so a list that evs read in between refuses its
// files until the next one, as it does for whoever stores past a plan and only then pays.
func worldAwaitCredited(ctx context.Context, t testing.TB, usage *sidecart3.EvsUsageRecorder, networkId server.Id) {
	t.Helper()
	readCtx, cancel := context.WithTimeout(ctx, userTierStorageReportTimeout)
	defer cancel()
	// evs reads one list after the other: one without the network, read since the credit, is followed by none with it
	_, readCount := usage.StorageRefusal(connect.Id(networkId))
	if err := worldAwaitEvsUsage(readCtx, usage, func() bool {
		refusal, count := usage.StorageRefusal(connect.Id(networkId))
		return refusal == nil && readCount < count
	}); err != nil {
		refusal, count := usage.StorageRefusal(connect.Id(networkId))
		t.Fatalf("evs read %d lists since the credit and still refuses the network's files as %+v: %v", count-readCount, refusal, err)
	}
}

// What the network's lots of kind have left.
func (self *userTierStorageWorld) lotLeft(ctx context.Context, networkId server.Id, kind computemodel.ComputeLotKind) int64 {
	self.t.Helper()
	return self.sum(ctx, `SELECT coalesce(sum(remaining_nano_usd), 0)::bigint FROM compute_lot WHERE network_id = $1 AND kind = $2`, networkId, int16(kind))
}

// What the network's storage hours came to, how many there are, and what of any charge no lot paid.
func (self *userTierStorageWorld) charged(ctx context.Context, networkId server.Id) (amount, count, absorbed int64) {
	self.t.Helper()
	amount = self.sum(ctx, `SELECT coalesce(sum(amount_nano_usd), 0)::bigint FROM compute_charge WHERE network_id = $1 AND kind = $2`, networkId, int16(computemodel.ComputeChargeKindStorage))
	count = self.sum(ctx, `SELECT count(*) FROM compute_charge WHERE network_id = $1 AND kind = $2`, networkId, int16(computemodel.ComputeChargeKindStorage))
	absorbed = self.sum(ctx, `SELECT coalesce(sum(absorbed_nano_usd), 0)::bigint FROM compute_charge WHERE network_id = $1`, networkId)
	return
}

// One total of the ledger's tables: the auditor's read, never what a person is shown.
func (self *userTierStorageWorld) sum(ctx context.Context, sql string, args ...any) (value int64) {
	self.t.Helper()
	server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, sql, args...).Scan(&value))
		})
	}, func(err error) {
		self.t.Fatalf("read the ledger: %v", err)
	})
	return
}

// The network's storage reserve as compute_reserve holds it; nil where it has none.
func (self *userTierStorageWorld) reserve(ctx context.Context, networkId server.Id) *computemodel.ComputeReserve {
	self.t.Helper()
	db, err := self.env.Db()
	if err != nil {
		self.t.Fatal(err)
	}
	var reserve *computemodel.ComputeReserve
	if err := db.Tx(ctx, func(tx operator.DbTx) error {
		var err error
		reserve, err = computemodel.ComputeStorageReserveInTx(self.env, ctx, tx, sidecar.Id(networkId))
		return err
	}); err != nil {
		self.t.Fatalf("read the storage reserve: %v", err)
	}
	return reserve
}

// Writes count files of the case's size under dir on device, each its own content, and returns their paths.
func (self *userTierStorageWorld) write(ctx context.Context, device *sidecart3.T3Device, repoId sidecar.Id, dir string, seed byte, count int) []string {
	self.t.Helper()
	paths := make([]string, 0, count)
	for index := range count {
		path := fmt.Sprintf("%s/%02d.bin", dir, index)
		self.writeFile(ctx, device, repoId, path, seed, byte(index))
		paths = append(paths, path)
	}
	return paths
}

// Writes one file of the case's size at path, its content drawn from seed and index.
func (self *userTierStorageWorld) writeFile(ctx context.Context, device *sidecart3.T3Device, repoId sidecar.Id, path string, seed, index byte) {
	self.t.Helper()
	client, err := device.EvsClient()
	if err != nil {
		self.t.Fatal(err)
	}
	body := make([]byte, self.storage.FileByteCount)
	// seeded, so a run repeats byte for byte, and no compression shrinks it
	if _, err := rand.NewChaCha8([32]byte{seed, index}).Read(body); err != nil {
		self.t.Fatal(err)
	}
	written, err := client.Repo(repoId).Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: bytes.NewReader(body), Size: int64(len(body))})
	if err != nil || written == nil {
		self.t.Fatalf("write %s: %+v, %v", path, written, err)
	}
}

// Removes paths on device as a person deletes files: their versions stay in the history until its own rules end them.
func (self *userTierStorageWorld) remove(ctx context.Context, device *sidecart3.T3Device, repoId sidecar.Id, paths ...string) {
	self.t.Helper()
	client, err := device.EvsClient()
	if err != nil {
		self.t.Fatal(err)
	}
	writes := make([]*sidecar.EvsPathWrite, 0, len(paths))
	for _, path := range paths {
		writes = append(writes, &sidecar.EvsPathWrite{Path: path, Remove: true})
	}
	if removed, err := client.Repo(repoId).WritePaths(ctx, &sidecar.EvsWritePathsArgs{Writes: writes}); err != nil || removed == nil {
		self.t.Fatalf("delete %v: %+v, %v", paths, removed, err)
	}
}

// The network's balance as the app shows it.
func (self *userTierStorageWorld) appBalance(app *sdk.Sidecar) *sidecar.ComputeBalance {
	self.t.Helper()
	raw, err := app.Compute().Balance()
	balance := &sidecar.ComputeBalance{}
	if err != nil || json.Unmarshal([]byte(raw), balance) != nil {
		self.t.Fatalf("read the balance in the app: %v, %s", err, raw)
	}
	return balance
}

// What `ur compute status` prints, checked against its own --json answer and the app's.
func (self *userTierStorageWorld) cliStatus(ctx context.Context, cli *userGatewayCli, app *sidecar.ComputeBalance) string {
	self.t.Helper()
	raw, err := cli.command(ctx, cli.executable, "compute", "status", "--json").CombinedOutput()
	balance := &sidecar.ComputeBalance{}
	if err != nil || json.Unmarshal(raw, balance) != nil {
		self.t.Fatalf("ur compute status --json: %v, %s", err, raw)
	}
	if balance.Version != app.Version || balance.BalanceNanoUsd != app.BalanceNanoUsd || balance.AvailableNanoUsd != app.AvailableNanoUsd ||
		(balance.StorageReserve == nil) != (app.StorageReserve == nil) ||
		balance.StorageReserve != nil && *balance.StorageReserve != *app.StorageReserve || len(balance.Reserves) != len(app.Reserves) {
		self.t.Fatalf("ur and the app read different balances: %s, %+v", raw, app)
	}
	text, err := cli.command(ctx, cli.executable, "compute", "status").CombinedOutput()
	if err != nil {
		self.t.Fatalf("ur compute status: %v, %s", err, text)
	}
	return string(text)
}

// The qualification line of one storage case's scheduled run.
type userTierStorageQualification struct {
	name    string
	variant string
	seed    string
	chaos   bool
	faults  int
}

// The run's qualification as the scheduler set it; nil outside a scheduled run.
func readUserTierStorageQualification(t *testing.T, name string) *userTierStorageQualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "default" || (chaos != "0" && chaos != "1") || err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatalf("%s runs on the default stack variant with an explicit chaos mode and a canonical decimal seed", name)
	}
	return &userTierStorageQualification{name: name, variant: variant, seed: seedText, chaos: chaos == "1"}
}

// In a chaos run, restarts the store over its own objects at this point of the case. The checks that follow are the
// same: an outage between two hours changes no byte and no credit.
func (self *userTierStorageQualification) outage(t testing.TB, world *userTierStorageWorld) {
	t.Helper()
	if self == nil || !self.chaos {
		return
	}
	if err := world.Restart(WorldBlockEvs); err != nil {
		t.Fatalf("restart the hosted store: %v", err)
	}
	self.faults++
}

// Prints the line once the case held.
func (self *userTierStorageQualification) report(t *testing.T) {
	t.Helper()
	if self == nil || t.Failed() || t.Skipped() {
		return
	}
	if self.chaos != (0 < self.faults) {
		t.Fatalf("%s ran with chaos %t and %d faults", self.name, self.chaos, self.faults)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":%q,"leg":"stack","variant":%q,"seed":%q,"chaos":%t,"faults":%d}`,
		self.name, self.variant, self.seed, self.chaos, self.faults)
}

// The fixture's ur binary, which the case's people run at their terminal.
func requireUserTierStorageCli(t *testing.T) string {
	t.Helper()
	binary := os.Getenv(nativePublicTlsBinaryEnv)
	if binary == "" {
		t.Skip("set " + nativePublicTlsBinaryEnv + " to the private fixture's ur binary")
	}
	if !filepath.IsAbs(binary) {
		t.Fatal(nativePublicTlsBinaryEnv + " must be an absolute path")
	}
	return binary
}

// Prices the case so that bytes stand for gbCount GB: every charge and reserve then reads as the design's own figure.
func (self *userTierStorageWorld) scale(bytes, gbCount int64) {
	self.settings.StorageGbByteCount = bytes / gbCount
}

// One hour of bytes, and the 30 days of it set aside, by the design's formula at the case's scale.
func (self *userTierStorageWorld) hourPrice(bytes int64) int64 {
	return userTierStorageNanoUsd(bytes, self.settings.StorageGbByteCount, 1)
}

// What keeping that many bytes costs for the hours that are set aside.
func (self *userTierStorageWorld) reservePrice(bytes int64) int64 {
	return userTierStorageNanoUsd(bytes, self.settings.StorageGbByteCount, userTierStorageReserveHours)
}

// Ends the network's compute plan at its period as a store's refund does. The Pro it included stays until its own end.
func (self *userTierStorageWorld) endPlan(ctx context.Context, networkId server.Id) {
	self.t.Helper()
	db, err := self.env.Db()
	if err != nil {
		self.t.Fatal(err)
	}
	var plan *computemodel.ComputeTier
	if err := db.Tx(ctx, func(tx operator.DbTx) error {
		var err error
		plan, err = computemodel.ComputeTierGetInTx(self.env, ctx, tx, sidecar.Id(networkId), false)
		return err
	}); err != nil || plan == nil {
		self.t.Fatalf("read the network's compute plan: %+v, %v", plan, err)
	}
	if err := computeledger.ComputeTierChanged(self.env, ctx, self.settings, &computeledger.ComputeTierChange{
		NetworkId: sidecar.Id(networkId), Market: plan.Market, MarketRef: plan.MarketRef, Tier: sidecar.ComputeTierPro,
		PeriodStart: plan.PeriodStart, PeriodEnd: plan.PeriodEnd, State: computemodel.ComputeTierStateEnded,
	}); err != nil {
		self.t.Fatalf("end the network's compute plan: %v", err)
	}
	model.Testing_ExpireNetworkTierCache(ctx, networkId)
}

// One person of a storage case: their laptop, the app on their phone, and ur on the laptop.
type userTierStorageOwner struct {
	t       testing.TB
	world   *userTierStorageWorld
	network *WorldNetwork
	laptop  *sidecart3.T3Device
	phone   *userSdkPhone
	cli     *userGatewayCli
	// What the network was credited before the case started.
	credits int64
	repoId  sidecar.Id
}

// Puts the person on a compute plan with the month's grant and bought credits, and enrolls both devices.
func newUserTierStorageOwner(ctx context.Context, t testing.TB, world *userTierStorageWorld, binary string) *userTierStorageOwner {
	t.Helper()
	network := userStoreNetwork(ctx, t, world.World, 1)
	laptop := network.Owner()
	phone := openUserSdkPhone(ctx, t, world.space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
	// the phone counts the days to a deletion by the ledger's days
	sdk.SetSidecarComputeClockForTest(t, phone.app.Compute(), world.clock)
	userFindAdmitPhone(ctx, t, laptop, phone.app)
	world.awaitApiProjection(ctx, laptop)
	world.credit(ctx, network.NetworkId, computemodel.ComputeLotKindSubscription, world.storage.GrantNanoUsd)
	world.credit(ctx, network.NetworkId, computemodel.ComputeLotKindPurchase, world.storage.PurchaseNanoUsd)
	world.awaitCredited(ctx, network.NetworkId)
	return &userTierStorageOwner{
		t: t, world: world, network: network, laptop: laptop, phone: phone,
		cli: newUserPay2CliOf(t, ctx, binary, laptop.Sidecar(), &sidecar.DaemonComputeBackends{
			Personal: func(context.Context, *sidecar.DaemonCall) bool { return true },
		}),
		credits: world.storage.GrantNanoUsd + world.storage.PurchaseNanoUsd,
	}
}

// Creates a repo in the app and waits until the laptop holds its keys.
func (self *userTierStorageOwner) createRepo(ctx context.Context, name string) sidecar.Id {
	self.t.Helper()
	repoId := userDayRepoId(self.t, userStoreCreateRepo(ctx, self.t, self.network, self.phone.app.GetEvs(), name))
	userStoreCatchUp(ctx, self.t, self.phone)
	awaitWorldRepoKeys(self.t, ctx, self.world.World, self.network, repoId)
	return repoId
}

// Creates a repo at the laptop, which alone may delete it: a repo's admin is the device that made it.
func (self *userTierStorageOwner) createLaptopRepo(ctx context.Context) sidecar.Id {
	self.t.Helper()
	repo, err := self.network.CreateRepo(ctx, self.laptop, protocol.RepoKind_REPO_KIND_GENERAL)
	if err != nil {
		self.t.Fatalf("create a repo at the laptop: %v", err)
	}
	return repo.RepoId()
}

// The network holds one storage reserve: amount set aside for held bytes, of which the hours have drawn so far.
func (self *userTierStorageOwner) checkReserve(ctx context.Context, held, amount, drawn int64) {
	self.t.Helper()
	reserve := self.world.reserve(ctx, self.network.NetworkId)
	if reserve == nil || reserve.Kind != computemodel.ComputeReserveKindStorageRetention || reserve.AmountNanoUsd != amount ||
		reserve.TargetNanoUsd == nil || *reserve.TargetNanoUsd != amount || reserve.HeldBytes == nil || *reserve.HeldBytes != held ||
		reserve.DrawnNanoUsd != drawn || reserve.EnclaveId != nil || reserve.EndTime != nil {
		self.t.Fatalf("the storage reserve is %+v, want %d nano-USD for %d bytes with %d drawn", reserve, amount, held, drawn)
	}
}

// The app and ur show the balance left once every reserve is taken out, nothing held, and the storage reserve apart.
// Returns what ur printed.
func (self *userTierStorageOwner) checkBalance(ctx context.Context, want int64) string {
	self.t.Helper()
	balance := self.world.appBalance(self.phone.app)
	reserve := self.world.reserve(ctx, self.network.NetworkId)
	if balance.BalanceNanoUsd != want || balance.AvailableNanoUsd != want || balance.HeldNanoUsd != 0 || balance.State != sidecar.ComputeAccountStateActive {
		self.t.Fatalf("the app shows %d nano-USD, %d available, %d held, %s; want %d", balance.BalanceNanoUsd, balance.AvailableNanoUsd,
			balance.HeldNanoUsd, balance.State, want)
	}
	shown := balance.StorageReserve
	if reserve == nil || shown == nil || shown.AmountNanoUsd != reserve.AmountNanoUsd || shown.TargetNanoUsd != *reserve.TargetNanoUsd ||
		shown.HeldBytes != *reserve.HeldBytes || !shown.Funded {
		self.t.Fatalf("the app shows the storage reserve as %+v, the ledger holds %+v", shown, reserve)
	}
	return self.world.cliStatus(ctx, self.cli, balance)
}

// A model call the ledger held and settled for amount. Redis stamps the hold by the wall clock, which the ledger's
// clock has left hours behind, so the call ends and settles by the ledger's.
func (self *userTierStorageOwner) call(ctx context.Context, amount int64) {
	self.t.Helper()
	world := self.world
	settlement, err := world.prepareInference(ctx, self.laptop, amount)
	if err != nil {
		self.t.Fatalf("hold the model call: %v", err)
	}
	world.clock.AdvanceTo(settlement.Outcome.EndTime)
	settlement.Outcome.EndTime = world.clock.Now().UTC()
	settlement.Outcome.SettleTime = settlement.Outcome.EndTime
	if err := world.reportInference(ctx, settlement, true); err != nil {
		self.t.Fatal(err)
	}
}

// A web search the ledger held and settled for amount.
func (self *userTierStorageOwner) search(ctx context.Context, amount int64) {
	self.t.Helper()
	world, identity := self.world, self.laptop.Sidecar().Identity()
	hold, err := computeledger.ComputeSearchHold(world.env, ctx, world.settings, &computeledger.ComputeSearchHoldRequest{
		NetworkId: identity.NetworkId, RequestId: sidecar.NewId(), Attempt: 1, AuthorizedAt: time.Now().UTC(),
		SidecarId: identity.SidecarId, MemberId: &self.laptop.MemberId, CatalogVersion: 1, Provider: 8, HoldNanoUsd: amount,
		Budgets: world.inferenceBudgets,
	})
	if err != nil || !hold.Admitted {
		self.t.Fatalf("hold the web search: %+v, %v", hold, err)
	}
	settled, err := computeledger.ComputeSettle(world.env, ctx, world.settings, &computeledger.ComputeSettleRequest{
		NetworkId: identity.NetworkId, OpKey: hold.OpKey, Path: computemodel.ComputeHoldPathSearch, Budgets: world.inferenceBudgets,
		Outcome: &computeledger.ComputeOutcome{
			Units: computemodel.ComputeUnits{Searches: 1}, AmountNanoUsd: amount, CostNanoUsd: amount / 2,
			EndTime: hold.StartTime, SettleTime: hold.StartTime,
		},
	})
	if err != nil || settled.State != computeledger.ComputeSettleSettled {
		self.t.Fatalf("settle the web search: %+v, %v", settled, err)
	}
}

// Reserves a month of an enclave, the other reserve the ledger keeps, from the slot its first interval runs in.
// Returns the enclave and what the month set aside.
func (self *userTierStorageOwner) reserveEnclave(ctx context.Context) (sidecar.Id, int64) {
	self.t.Helper()
	world, enclaveId := self.world, sidecar.NewId()
	answer, err := computeledger.ComputeEnclaveReserveMonth(world.env, ctx, world.settings, &computeledger.ComputeEnclaveReserveRequest{
		NetworkId: sidecar.Id(self.network.NetworkId), EnclaveId: enclaveId, PricePerHourNanoUsd: userTierStorageEnclaveHourNanoUsd,
		Source: computemodel.ComputeReserveSourcePerson, Renew: true, At: self.enclaveSlot(),
	})
	if err != nil || !answer.Made || answer.Unfunded || answer.Reserve == nil ||
		answer.Reserve.AmountNanoUsd != userTierStorageEnclaveHourNanoUsd*userTierStorageReserveHours {
		self.t.Fatalf("reserve the enclave's month: %+v, %v", answer, err)
	}
	return enclaveId, answer.Reserve.AmountNanoUsd
}

// A whole interval that has ended by the wall clock Redis stamps holds with.
func (self *userTierStorageOwner) enclaveSlot() time.Time {
	interval := self.world.settings.EnclaveInterval
	return time.Now().UTC().Truncate(interval).Add(-2 * interval)
}

// The enclave's first interval, held, run in full and settled. Its month pays for it.
func (self *userTierStorageOwner) runEnclave(ctx context.Context, enclaveId sidecar.Id) {
	self.t.Helper()
	world, identity, slot := self.world, self.laptop.Sidecar().Identity(), self.enclaveSlot()
	version, priceRead := int64(1), int64(1)
	source := computeledger.ComputeEnclaveChargeSource{
		NetworkId: identity.NetworkId, EnclaveId: enclaveId, Incarnation: 1, SidecarId: identity.SidecarId, MemberId: &self.laptop.MemberId,
		CatalogId: "enclave-cpu-example", CatalogVersion: &version, PriceRead: &priceRead, Provider: 6,
	}
	hold, err := computeledger.ComputeHoldInterval(world.env, ctx, world.settings, &computeledger.ComputeIntervalHoldRequest{
		Source: source, At: slot, PricePerHourNanoUsd: userTierStorageEnclaveHourNanoUsd, Mode: computemodel.ComputeIntervalHoldRequested,
		Budgets: world.inferenceBudgets,
	})
	if err != nil || hold.ComputeHoldAnswer == nil || !hold.Admitted {
		self.t.Fatalf("hold the enclave's interval: %+v, %v", hold, err)
	}
	settled, err := computeledger.ComputeSettleInterval(world.env, ctx, world.settings, &computeledger.ComputeIntervalSettleRequest{
		Source: source, At: slot, RunningFrom: slot, RunningUntil: slot.Add(world.settings.EnclaveInterval),
		PinnedRates: func(context.Context, *computemodel.ComputeOp) (int64, int64, error) {
			return userTierStorageEnclaveHourNanoUsd, userTierStorageEnclaveHourNanoUsd / 2, nil
		},
	})
	if err != nil || settled.State != computeledger.ComputeSettleSettled {
		self.t.Fatalf("settle the enclave's interval: %+v, %v", settled, err)
	}
}

// The balance the person should have left, and one hour of the store that moves it.
type userTierStorageBalance struct {
	owner *userTierStorageOwner
	// What the balance shows once every hour so far is booked.
	nanoUsd int64
	// What the reserve holds and what the hours drew from it so far.
	reserveNanoUsd int64
	drawnNanoUsd   int64
	// The bytes the last hour charged for, and what the first hour cost, which had no reserve to draw.
	heldByteCount int64
	firstNanoUsd  int64
	// What the hours so far cost together.
	chargedNanoUsd int64
}

// Follows owner's balance from what it holds now, before the store's first hour.
func (self *userTierStorageOwner) balance() *userTierStorageBalance {
	return &userTierStorageBalance{owner: self, nanoUsd: self.credits}
}

// Lets one hour pass and accounts for every nano-USD of it: the charge of the bytes evs counts now, drawn from the
// reserve, and the reserve brought to 30 days of those bytes, up from the balance or back to it.
func (self *userTierStorageBalance) hour(ctx context.Context) {
	owner := self.owner
	owner.t.Helper()
	networkId := owner.network.NetworkId
	self.heldByteCount = owner.world.count(ctx, networkId)
	charge, target := owner.world.hourPrice(self.heldByteCount), owner.world.reservePrice(self.heldByteCount)
	owner.world.hour(ctx, networkId)
	if self.reserveNanoUsd == 0 {
		self.firstNanoUsd = charge
	}
	self.nanoUsd -= charge + target - self.reserveNanoUsd
	self.drawnNanoUsd += min(charge, self.reserveNanoUsd)
	self.chargedNanoUsd += charge
	self.reserveNanoUsd = target
	owner.checkReserve(ctx, self.heldByteCount, target, self.drawnNanoUsd)
	if balance := owner.world.appBalance(owner.phone.app); balance.BalanceNanoUsd != self.nanoUsd || balance.AvailableNanoUsd != self.nanoUsd {
		owner.t.Fatalf("after the hour the app shows %d nano-USD, %d available, want %d", balance.BalanceNanoUsd, balance.AvailableNanoUsd, self.nanoUsd)
	}
}
