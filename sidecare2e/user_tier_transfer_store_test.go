//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// TIER-21's store indexer (INTEGRATION.md section 7.10): what Sam's own devices send each other to keep his files in
// step is network transfer between them (§20.6's first row), and the hosted store counts none of it.

package sidecare2e

import (
	"context"
	"crypto/sha256"
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

// Sam is on Pro and his NAS holds his store. His tablet saves eight files there and a new phone fetches them, all over
// evs/store. His transfer balance pays for the bytes the two moved through the relays, as traffic between his devices,
// and nothing on the hosted store's meter.
func TestE2eUserTier21StoreIndexer(t *testing.T) {
	requireUserSdkFixture(t)
	requireUserTierStorageCli(t)
	closing := newTierClose(t, "TIER-21", false)
	run := readUserTierStorageQualification(t, "TIER-21")
	e2eTestEnv().Run(t, func(t testing.TB) {
		const fileCount, fileByteCount = 8, 1 << 20
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(userVariantStore)
		settings.Laptop = false
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		world.SignUp(ctx, t)
		world.OpenDevices(ctx, t)
		buyUserTierPlanPro(ctx, t, world)

		tablet := world.Phone
		repoId, err := sdk.ParseId(userVariantResult(ctx, t, "create a repo", func(callback sdk.SidecarResultCallback) {
			tablet.app.GetEvs().CreateRepo("general", privacy.Capture.CanaryText("repo name"), false, callback)
		}))
		if err != nil {
			t.Fatal(err)
		}
		world.Grant(ctx, t, repoId, world.Network.MemberId(), protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		canaries := make([]string, 0, fileCount)
		sums := make([][sha256.Size]byte, 0, fileCount)
		for index := range fileCount {
			body := make([]byte, fileByteCount)
			if _, err := rand.NewChaCha8([32]byte{21, 3, byte(index)}).Read(body); err != nil {
				t.Fatal(err)
			}
			canaries = append(canaries, privacy.Canary(fmt.Sprintf("Sam's file %d", index)))
			copy(body, canaries[index])
			userVariantResult(ctx, t, "save a file", func(callback sdk.SidecarResultCallback) {
				tablet.app.GetEvs().Write(repoId, userTierTransferStorePath(index), body, "", callback)
			})
			sums = append(sums, sha256.Sum256(body))
		}
		if run != nil && run.chaos {
			// the NAS restarts between the save and the sync
			world.Nas.Stop()
			world.Nas.Start(ctx, t)
			world.Nas.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
			run.faults++
		}

		phone := world.AddPhone(ctx, t)
		coreId, err := sidecar.ParseId(repoId.String())
		if err != nil {
			t.Fatal(err)
		}
		awaitPassiveVaultT3(t, ctx, "the repo's key on Sam's phone", func(context.Context) (bool, error) {
			return phone.app.Core().GkmHeldKey(coreId, 1) != nil, nil
		})
		for index, sum := range sums {
			file := userFindRead(ctx, t, phone.app.GetEvs(), repoId, userTierTransferStorePath(index), 0)
			if sha256.Sum256(file.Data) != sum {
				t.Fatalf("the phone synced %s with %d other bytes", userTierTransferStorePath(index), len(file.Data))
			}
			closing.Screens().Showed("phone", userTierTransferStorePath(index), string(file.Data[:len(canaries[index])]))
		}

		// The hosted store saw none of it.
		if tip := world.HostedTip(ctx, t); tip != 0 {
			t.Fatalf("api holds a log to %d of a network Sam's NAS keeps", tip)
		}
		if calls := world.Ingress.Calls("", "evs", ""); len(calls) != 0 {
			t.Fatalf("the hosted store took %d requests for the files on Sam's NAS", len(calls))
		}

		closing.keepsItsOwnStore(world.Network, []sidecar.Id{
			world.Nas.Binding.SidecarId, tablet.app.Core().Identity().SidecarId, phone.app.Core().Identity().SidecarId,
		}, coreId)

		// Each device's end closes its contracts, and the balance pays what they carried.
		phone.close(t)
		tablet.close(t)
		world.Nas.Stop()
		// saved once and fetched once
		checkUserTierTransferRelayed(ctx, t, world, 2*fileCount*fileByteCount)
		privacy.Check(ctx, t)
		closing.finish(ctx, t)
	})
	run.report(t)
}

func userTierTransferStorePath(index int) string {
	return fmt.Sprintf("notes-%d.bin", index)
}

// The network's devices moved at least byteCount through the relays, on contracts between two of its own clients. Its
// transfer balance fell by those contracts' bytes, all on the relay meter and none on the hosted store's.
func checkUserTierTransferRelayed(ctx context.Context, t testing.TB, world *userVariantWorld, byteCount int64) {
	t.Helper()
	networkId := world.Network.NetworkId
	settled := map[connect.Id]int64{}
	last := ""
	settleCtx, cancel := context.WithTimeout(ctx, userTierTransferSettleTimeout)
	defer cancel()
	tick := time.NewTicker(userTierTransferSettleInterval)
	defer tick.Stop()
	for {
		contracts, err := itBridgeRelayedContracts(ctx, networkId)
		if err != nil {
			t.Fatal(err)
		}
		total, direct, open := int64(0), int64(0), 0
		for _, contract := range contracts {
			switch {
			case contract.Open:
				open++
			case contract.StreamBound:
				direct += max(contract.CloseReports[model.ContractPartySource], contract.CloseReports[model.ContractPartyDestination])
			default:
				settled[connect.Id(contract.ContractId)] = contract.SettledByteCount()
			}
		}
		for _, count := range settled {
			total += count
		}
		if err := worldFlushServiceDebits(ctx); err != nil {
			t.Fatal(err)
		}
		applied, err := worldAppliedServiceUsage(ctx, networkId)
		if err != nil {
			t.Fatal(err)
		}
		waiting, err := worldJournaledServiceDebits(ctx, networkId)
		if err != nil {
			t.Fatal(err)
		}
		ledger, err := worldNetworkLedger(ctx, networkId)
		if err != nil {
			t.Fatal(err)
		}
		if evs := applied[sidecar.QuotaMeterEvs] + waiting[sidecar.QuotaMeterEvs]; evs != 0 || ledger.StoredByteCount != 0 {
			t.Fatalf("the hosted store counted %d bytes moved and %d kept for files on Sam's NAS", evs, ledger.StoredByteCount)
		}
		relayed := applied[sidecar.QuotaMeterRelay]
		if byteCount <= relayed && relayed == total && len(waiting) == 0 && ledger.DebitedByteCount() == relayed {
			t.Logf("Sam's devices relayed %d bytes over %d contracts, %d of them still open, and sent %d bytes directly", relayed, len(contracts), open, direct)
			return
		}
		last = fmt.Sprintf("%d contracts, %d open, settle %d bytes relayed and %d direct; the balance fell by %d, for %v applied and %v waiting",
			len(contracts), open, total, direct, ledger.DebitedByteCount(), applied, waiting)
		for _, contract := range contracts {
			if contract.Open || contract.SettledByteCount() != contract.RelayDebitByteCount {
				last += fmt.Sprintf("\n%s from %s: %d granted, open %t, %q, closed at %v with checkpoints %v, %d debited",
					contract.ContractId, contract.SourceId, contract.TransferByteCount, contract.Open, contract.Outcome,
					contract.CloseReports, contract.CheckpointReports, contract.RelayDebitByteCount)
			}
		}
		select {
		case <-tick.C:
		case <-settleCtx.Done():
			t.Fatalf("Sam's transfer balance did not pay for the %d bytes his devices moved: %s", byteCount, last)
		}
	}
}
