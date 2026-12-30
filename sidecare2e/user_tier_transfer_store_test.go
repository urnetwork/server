//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// TIER-21's store indexer (INTEGRATION.md section 7.10): what Sam's own devices send each other to keep his files in
// step is network transfer between them (§20.6's first row), and the hosted store counts none of it. And its move, whose
// copy out of the hosted store counts there once.

package sidecare2e

import (
	"context"
	"crypto/sha256"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
)

// Sam is on Pro and his NAS holds his store. His tablet saves eight files there and a new phone fetches them, all over
// evs/store. He turned direct links off, so his transfer balance pays for the bytes the two moved through the relays,
// and nothing on the hosted store's meter.
func TestE2eUserTier21StoreIndexer(t *testing.T) {
	requireUserSdkFixture(t)
	requireUserTierStorageCli(t)
	closing := newTierClose(t, "TIER-21", false)
	run := readUserTierStorageQualification(t, "TIER-21")
	e2eTestEnv().Run(t, func(t testing.TB) {
		const fileCount, fileByteCount = 8, 1024 * 1024
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(userVariantStore)
		settings.Laptop = false
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		world.SignUp(ctx, t)
		buyUserTierPlanPro(ctx, t, world)
		world.OpenDevices(ctx, t)

		tablet := world.Phone
		// Sam turns direct links off, so what his devices move goes through the relays, whose bytes his balance pays for
		if err := tablet.app.Core().SetDirectLinks(ctx, false, sidecar.SidecarActConfirmed); err != nil {
			t.Fatal(err)
		}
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
			// seeded, so a run repeats byte for byte, and no compression shrinks it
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

// TIER-21's move: a hosted store goes home once its plan has ended and its person says so (§11.13.1), so Dana's Compute
// Mini ends and she runs `ur storage home` on her laptop. Every segment of her repo crosses evs once on its way there.
// Her transfer balance pays for those bytes on the hosted store's meter and on no other, and the next hour's storage
// charge falls by the bytes that left.
func TestE2eUserTier21Migration(t *testing.T) {
	requireUserSdkFixture(t)
	requireUserTierStorageCli(t)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	closing := newTierClose(t, "TIER-21", false)
	run := newUserVariantRun(t, "TIER-21", "default")
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		// a network without a plan may bring its log home
		userVariantCleanup(t, model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{MoveHome: true}))
		meter := newUserTierTransferMeter()
		base := newUserVariantBase(t, featTierSettings(meter.EvsUsageRecorder))
		ctx, cancel := base.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		front := newUserTierTransferFront(t, base.World)
		defer installSite1DeviceGrant(t)()
		world := newFeatTierWorld(ctx, t, base, meter.EvsUsageRecorder, run, git, privacy, 20*computemodel.ComputeCreditNanoUsd)
		tier, networkId := world.tier, world.Network.NetworkId
		tier.setPlan(ctx, networkId, computemodel.ComputeTierLevelMini)
		segments := front.segmentByteCount()
		if segments == 0 {
			t.Fatal("Dana's push kept no segment in the hosted store")
		}

		// The plan ends. Its copies stay on her credits, and her transfers on the free data every network has.
		now := server.NowUtc()
		if err := model.AddBasicTransferBalance(ctx, networkId, world.Settings.FreeDataByteCount, now, now.Add(world.Settings.PlanDuration)); err != nil {
			t.Fatal(err)
		}
		world.endPlan(ctx, t)
		stored, amount := world.hour(ctx, t)
		if want := tier.hourPrice(stored); stored < segments || amount != want || amount == 0 {
			t.Fatalf("an hour of %d stored bytes, %d of them segments, cost %d nano-USD, not %d", stored, segments, amount, want)
		}
		if run.Chaos {
			if err := base.World.Restart(WorldBlockEvs); err != nil {
				t.Fatalf("restart the hosted store: %v", err)
			}
			run.AddFaults(1)
		}

		// Dana moves the store home. The bytes that crossed on the way are its segments, each once, as they were stored.
		front.settled(ctx, meter, networkId)
		before := tier.settledTransfer(ctx, meter, networkId)
		world.moveHome(ctx, t, stored)
		front.settled(ctx, meter, networkId)
		after := tier.settledTransfer(ctx, meter, networkId)
		moved := after.count.minus(before.count)
		if moved.responseBody < segments || segments*11/10 < moved.responseBody || segments/10 < moved.requestBody {
			t.Errorf("the move of %d bytes of segments crossed as %+v, not once out of the hosted store", segments, moved)
		}
		if debited, fell := after.debited-before.debited, after.fell-before.fell; debited != moved.total() || fell != moved.total() {
			t.Errorf("the move crossed as %d bytes, every meter debited %d and the transfer balance fell by %d", moved.total(), debited, fell)
		}

		// The hour after it charged what is left (moveHome), and what left the count is all that moved.
		if left := tier.count(ctx, networkId); stored-left < segments {
			t.Errorf("the hosted store counts %d bytes of %d after %d of segments moved home", left, stored, segments)
		}
		// Her credits paid for the hours of storage and nothing for the move.
		charged, _, _ := tier.charged(ctx, networkId)
		tier.checkSignedInStorageSpend(ctx, world.userVariantWorld, charged)
		// PAY-2's clause, on Community
		checkUserPay2OwnersTerms(ctx, t, world.userVariantWorld)

		notes, err := os.ReadFile(filepath.Join(world.journey.clone(ctx, t, world.Laptop).dir, "notes.txt"))
		if err != nil || string(notes) != world.text {
			t.Fatalf("Dana's notes at home read %d bytes of %d: %v", len(notes), len(world.text), err)
		}
		closing.Screens().Showed("laptop", "the notes after the move", string(notes))
		t.Logf("the move of %d bytes of segments crossed as %+v, and the store fell from %d bytes", segments, moved, stored)
		privacy.Check(ctx, t)
		closing.finish(ctx, t)
		run.Complete()
	})
}

// The name of the file at index.
func userTierTransferStorePath(index int) string {
	return fmt.Sprintf("notes-%d.bin", index)
}

// The network's devices moved at least byteCount on contracts between two of its own clients. Its transfer balance fell by
// what a relay carried of them, all on the relay meter and none on the hosted store's, and by nothing for a direct path.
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
		contracts, err := itBridgeDeviceContracts(ctx, networkId)
		if err != nil {
			t.Fatal(err)
		}
		total, streamed, open := int64(0), int64(0), 0
		for _, contract := range contracts {
			switch {
			case contract.Open:
				open++
			case contract.StreamBound:
				// the relay's meter has what didn't go directly, which the contract's ends don't say
				streamed += contract.CarriedByteCount()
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
		if byteCount <= relayed && total <= relayed && relayed <= total+streamed && len(waiting) == 0 && ledger.DebitedByteCount() == relayed {
			t.Logf("Sam's devices relayed %d bytes over %d contracts, %d of them still open, and moved %d bytes on streams", relayed, len(contracts), open, streamed)
			return
		}
		last = fmt.Sprintf("%d contracts, %d open, settle %d bytes relayed and %d on streams; the balance fell by %d, for %v applied and %v waiting",
			len(contracts), open, total, streamed, ledger.DebitedByteCount(), applied, waiting)
		for _, contract := range contracts {
			if contract.Open || contract.SettledByteCount() != contract.RelayDebitByteCount || contract.StreamBound {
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
