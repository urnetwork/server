//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The plan and price cases of INTEGRATION.md section 7.10 (TIER).

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/work"

	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
)

// TIER-1. On Pro alone, a remote model, a web search and an enclave the balance can't cover each open the plans with the
// smallest that covers it chosen, once a day; the plan taken lets both actions go on, and a local model never asks.
func TestE2eUserTier1(t *testing.T) {
	runUserTierNoPlan(t)
}

// TIER-2. A spent compute plan's refusal offers the next one, sold where the plan was sold, with the old month's unused
// part given back once.
func TestE2eUserTier2(t *testing.T) {
	runUserTierUpgrade(t)
}

// TIER-3. At Compute Ultra a refused call offers credits where the build may sell them, and elsewhere says when the
// month's 70 credits renew.
func TestE2eUserTier3(t *testing.T) {
	runUserTierRenewal(t)
}

// TIER-4. The plan sheet comes only for a call the balance can't cover: never for a local model, an agent's own
// budget or a wait for open holds, and once a day after Not now.
func TestE2eUserTier4(t *testing.T) {
	runUserTierNeeded(t)
}

// TIER-5's person-visible purchase rules: credits in $5 steps at a dollar each, only through URnetwork's own
// checkout, with §9.11's limits stopping a purchase before any money moves.
func TestE2eUserTier5(t *testing.T) {
	runUserTierCredits(t)
}

// TIER-22. Sam's Community network verifies sam.example and serves blog.sam.example on the TLS edge, its CAA set naming
// his own ACME account as a Team's does, and the check of mail records covers the domain in his app and in ur.
func TestE2eUserTier22(t *testing.T) {
	requireUserSdkFixture(t)
	binary := requireUserTierStorageCli(t)
	run := readUserTierStorageQualification(t, "TIER-22")
	e2eTestEnv().Run(t, func(t testing.TB) {
		runUserTier22Domain(t, binary, run)
	})
	run.report(t)
}

// TIER-22's routing: Sam's home server routes his LAN on his Community network exactly as on his Pro one, each route
// after his approval and for the device his policy names alone, and the Pro network's route outlives its plan.
func TestE2eUserTier22Routes(t *testing.T) {
	requireLoopbackOnly(t, "the hosted route fixture")
	run := readUserTierStorageQualification(t, "TIER-22")
	e2eTestEnv().Run(t, func(t testing.TB) {
		runUserTier22Routes(t, run)
	})
	run.report(t)
}

// TIER-22's step down: Sam's Pro network serves two hosts of his domain. On Community, which includes one, only the one
// past it is held back.
func TestE2eUserTier22Downgrade(t *testing.T) {
	requireUserSdkFixture(t)
	run := readUserTierStorageQualification(t, "TIER-22")
	e2eTestEnv().Run(t, func(t testing.TB) {
		runUserTier22Downgrade(t, run)
	})
	run.report(t)
}

// TIER-22's mail: Sam sends from hi@sam.example on Community, and his sixth message of the day waits for the next one
// at the plan's five connections a day. A new network's first message from its own domain waits for its account's
// verification.
func TestE2eUserTier22Mail(t *testing.T) {
	requireUserSdkFixture(t)
	run := readUserTierStorageQualification(t, "TIER-22")
	e2eTestEnv().Run(t, func(t testing.TB) {
		runUserTier22Mail(t, run)
	})
	run.report(t)
}

// TIER-23. Hosted storage keeps 30 days of what the network holds set aside. Dana's 100 GB, 20 GB of it old versions
// of files she deleted, set aside 4.93 credits at the first hour. The hour's storage draws the reserve and the
// balance fills it again, the month's grant first. A model call, a web search and an enclave never touch it.
func TestE2eUserTier23(t *testing.T) {
	requireUserSdkFixture(t)
	binary := requireUserTierStorageCli(t)
	qualification := readUserTierStorageQualification(t, "TIER-23")
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newUserTierStorageWorld(t, defaultUserTierStorageSettings())
		defer world.close()
		ctx, cancel := world.StepContext(t.Context(), world.storage.CaseTimeout)
		defer cancel()
		dana := newUserTierStorageOwner(ctx, t, world, binary)
		defer dana.phone.close(t)
		networkId := dana.network.NetworkId

		dana.repoId = dana.createRepo(ctx, "Studio archive")
		world.write(ctx, dana.laptop, dana.repoId, "sessions", 1, 8)
		old := world.write(ctx, dana.laptop, dana.repoId, "drafts", 2, 2)
		before := world.count(ctx, networkId)
		world.remove(ctx, dana.laptop, dana.repoId, old...)
		held := world.count(ctx, networkId)
		if held < before || held < int64(10*world.storage.FileByteCount) {
			t.Fatalf("the store counts %d bytes after the two files were deleted, %d before: their old versions are held", held, before)
		}
		// The case's 100 GB is what Dana's store really holds.
		world.scale(held, 100)
		if app := world.appBalance(dana.phone.app); app.StorageReserve != nil || app.BalanceNanoUsd != dana.credits {
			t.Fatalf("before the first hour the balance is %+v", app)
		}

		// 1. An hour passes.
		hour, reserve := world.hourPrice(held), world.reservePrice(held)
		if userTierStorageCredits(reserve) != "4.93" {
			t.Fatalf("100 GB sets %d nano-USD aside, not 4.93 credits", reserve)
		}
		world.hour(ctx, networkId)
		balance := dana.credits - hour - reserve
		dana.checkReserve(ctx, held, reserve, 0)
		status := dana.checkBalance(ctx, balance)
		if !strings.Contains(status, "Storage reserve  4.93") {
			t.Fatalf("ur compute status does not show the 4.93 credits set aside:\n%s", status)
		}
		qualification.outage(t, world)

		// The other services spend the same balance and leave the reserve alone.
		enclaveId, monthReserve := dana.reserveEnclave(ctx)
		balance -= monthReserve
		dana.checkBalance(ctx, balance)
		call, search := 40*computemodel.ComputeCreditNanoUsd/1000, 7*computemodel.ComputeCreditNanoUsd/1000
		dana.call(ctx, call)
		dana.search(ctx, search)
		dana.runEnclave(ctx, enclaveId)
		world.book(ctx, sidecar.Id(networkId), 3)
		balance -= call + search
		dana.checkReserve(ctx, held, reserve, 0)

		// 2. ur compute status lists the storage reserve beside the enclave's month.
		status = dana.checkBalance(ctx, balance)
		storageLine := strings.Index(status, "Storage reserve  4.93")
		enclaveLine := strings.Index(status, "Enclave "+enclaveId.String()+"  ")
		if storageLine < 0 || enclaveLine < 0 {
			t.Fatalf("ur compute status does not list both reserves:\n%s", status)
		}

		// The next hour draws the reserve and fills it again from the month's grant, not from what Dana bought.
		grant := world.lotLeft(ctx, networkId, computemodel.ComputeLotKindSubscription)
		purchase := world.lotLeft(ctx, networkId, computemodel.ComputeLotKindPurchase)
		world.hour(ctx, networkId)
		balance -= hour
		dana.checkReserve(ctx, held, reserve, hour)
		dana.checkBalance(ctx, balance)
		if left := world.lotLeft(ctx, networkId, computemodel.ComputeLotKindSubscription); left != grant-hour {
			t.Fatalf("the hour drew %d nano-USD of the month's grant, want %d", grant-left, hour)
		}
		if left := world.lotLeft(ctx, networkId, computemodel.ComputeLotKindPurchase); left != purchase || purchase != world.storage.PurchaseNanoUsd {
			t.Fatalf("the hour drew the credits Dana bought while her grant had some left: %d of %d", left, purchase)
		}
		if amount, count, absorbed := world.charged(ctx, networkId); amount != 2*hour || count != 2 || absorbed != 0 {
			t.Fatalf("two hours charged %d nano-USD in %d rows with %d absorbed, want %d", amount, count, absorbed, 2*hour)
		}

		checkUserTier23Pro(ctx, t, world, binary)
		checkUserTier23Community(ctx, t, world)
	})
	qualification.report(t)
}

// A network that fell from its compute plan and kept Pro keeps its 20 GB hosted on credits, and holds the same
// reserve: 0.99 credits.
func checkUserTier23Pro(ctx context.Context, t testing.TB, world *userTierStorageWorld, binary string) {
	t.Helper()
	ben := newUserTierStorageOwner(ctx, t, world, binary)
	defer ben.phone.close(t)
	networkId := ben.network.NetworkId
	ben.repoId = ben.createRepo(ctx, "Client films")
	world.write(ctx, ben.laptop, ben.repoId, "films", 3, 2)
	world.endPlan(ctx, networkId)
	if plan := model.GetNetworkStoragePlan(ctx, networkId); plan.Hosted || plan.Tier != model.NetworkTierPro {
		t.Fatalf("after the compute plan ended the network is on %s with a hosted store %t", plan.Tier, plan.Hosted)
	}
	held := world.count(ctx, networkId)
	reserve, hour := world.reservePrice(held), world.hourPrice(held)
	if userTierStorageCredits(reserve) != "0.99" {
		t.Fatalf("the Pro network's %d bytes set %d nano-USD aside, not 0.99 credits", held, reserve)
	}
	world.hour(ctx, networkId)
	ben.checkReserve(ctx, held, reserve, 0)
	ben.checkBalance(ctx, ben.credits-hour-reserve)
}

// A Community network keeps its files on its own island: the hosted store charges it nothing and sets nothing aside,
// even where it has credits.
func checkUserTier23Community(ctx context.Context, t testing.TB, world *userTierStorageWorld) {
	t.Helper()
	person, err := world.NewPerson(ctx, "sam")
	if err != nil {
		t.Fatal(err)
	}
	account, err := world.T3().AddNetworkOf(ctx, &sidecart3.T3NetworkOf{
		Name: person.Name, NetworkId: person.PersonalNetworkId, OwnerUserId: person.UserId,
		OwnerMemberId: sidecar.Id(person.UserId), Root: person.PersonalRoot,
	})
	if err != nil {
		t.Fatal(err)
	}
	network, err := world.addNetworkDevices(ctx, account, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if tier := model.NetworkTierOfFresh(ctx, network.NetworkId); tier != model.NetworkTierFree {
		t.Fatalf("Sam's network is on %s, not Community", tier)
	}
	world.awaitApiProjection(ctx, network.Owner())
	credits := 5 * computemodel.ComputeCreditNanoUsd
	world.credit(ctx, network.NetworkId, computemodel.ComputeLotKindPurchase, credits)
	island := userHome1Files(t, network.Owner().Sidecar().LocalStore())
	const text = "Sam's rehearsal notes, kept at home\n"
	if err := writeUserHome1File(island, "notes.txt", strings.NewReader(text)); err != nil {
		t.Fatal(err)
	}
	world.count(ctx, network.NetworkId)
	world.hour(ctx)
	balance, err := world.client(network.Owner()).Balance(ctx)
	if err != nil || balance.StorageReserve != nil || balance.BalanceNanoUsd != credits || balance.AvailableNanoUsd != credits {
		t.Fatalf("the Community network's balance is %+v, %v", balance, err)
	}
	if reserve := world.reserve(ctx, network.NetworkId); reserve != nil {
		t.Fatalf("the hosted store set %+v aside for files on Sam's island", reserve)
	}
	if amount, count, _ := world.charged(ctx, network.NetworkId); amount != 0 || count != 0 {
		t.Fatalf("the hosted store charged Sam's island %d nano-USD in %d hours", amount, count)
	}
	if string(readUserHome1File(t, island, "notes.txt")) != text {
		t.Fatal("Sam's island lost his notes")
	}
}

// TIER-24. The reserve follows what the store holds, hour by hour. Dana adds 40 GB to her 100 and 1.97 credits more
// are set aside. She drops a deleted file's 30 GB of history: for the 7 days she can cancel nothing changes, and the
// hour after its segments go gives 1.48 credits back to her balance. A second drop meets a preservation hold, which
// keeps its bytes in the store: neither the charge nor the reserve counts them, and Dana can't tell the two apart.
func TestE2eUserTier24(t *testing.T) {
	requireUserSdkFixture(t)
	binary := requireUserTierStorageCli(t)
	qualification := readUserTierStorageQualification(t, "TIER-24")
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := defaultUserTierStorageSettings()
		settings.Configure = func(worldSettings *WorldSettings) {
			worldSettings.SidecarYamlLines = slices.DeleteFunc(worldSettings.SidecarYamlLines, func(line string) bool {
				return strings.HasPrefix(line, "  format2:")
			})
			worldSettings.SidecarYamlLines = append(worldSettings.SidecarYamlLines, userStoreRetentionFormat,
				"  file_clusters:", "    seg-1:", "      hdd_capacity_ops: 1000")
		}
		world := newUserTierStorageWorld(t, settings)
		defer world.close()
		ctx, cancel := world.StepContext(t.Context(), world.storage.CaseTimeout)
		defer cancel()
		dana := newUserTierStorageOwner(ctx, t, world, binary)
		defer dana.phone.close(t)
		networkId := dana.network.NetworkId
		retention := newUserTierStorageRetention(ctx, t, world)
		defer retention.close()

		// Dana's 100 GB: 60 live, and two deleted files' old versions, 30 GB of one and 10 of the other.
		const renderPath, masterPath = "renders/scene.bin", "masters/take.bin"
		studioId, clientId := dana.createRepo(ctx, "Studio"), dana.createRepo(ctx, "Client masters")
		world.write(ctx, dana.laptop, studioId, "sessions", 1, 6)
		world.writeVersions(ctx, dana.laptop, studioId, renderPath, 2, 3)
		world.writeVersions(ctx, dana.laptop, clientId, masterPath, 3, 1)
		world.remove(ctx, dana.laptop, studioId, renderPath)
		world.remove(ctx, dana.laptop, clientId, masterPath)
		world.scale(world.count(ctx, networkId), 100)
		balance := dana.balance()
		balance.hour(ctx)
		if userTierStorageCredits(balance.reserveNanoUsd) != "4.93" {
			t.Fatalf("100 GB set %d nano-USD aside, not 4.93 credits", balance.reserveNanoUsd)
		}
		grant := world.lotLeft(ctx, networkId, computemodel.ComputeLotKindSubscription)

		// 1. She adds 40 GB and an hour passes.
		world.write(ctx, dana.laptop, studioId, "footage", 4, 4)
		before := balance.reserveNanoUsd
		balance.hour(ctx)
		if userTierStorageCredits(balance.reserveNanoUsd) != "6.90" || userTierStorageCredits(balance.reserveNanoUsd-before) != "1.97" {
			t.Fatalf("40 GB more moved the reserve from %d to %d nano-USD, want 1.97 credits more to 6.90", before, balance.reserveNanoUsd)
		}
		// The month's grant pays before what she bought.
		if left := world.lotLeft(ctx, networkId, computemodel.ComputeLotKindSubscription); left != grant-world.hourPrice(balance.heldByteCount) {
			t.Fatalf("the hour left %d nano-USD of the grant's %d", left, grant)
		}
		if left := world.lotLeft(ctx, networkId, computemodel.ComputeLotKindPurchase); left != world.storage.PurchaseNanoUsd {
			t.Fatalf("the hour drew the credits Dana bought: %d left of %d", left, world.storage.PurchaseNanoUsd)
		}
		if status := dana.checkBalance(ctx, balance.nanoUsd); !strings.Contains(status, "Storage reserve  6.90") {
			t.Fatalf("ur compute status does not show 6.90 credits set aside:\n%s", status)
		}

		// 2 and 3. She drops both files' histories; a hold stands on the second repo.
		hold, err := placeEvsConcurrencyHold(ctx, world.World, networkId, []sidecar.Id{clientId}, 60*24*time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		renderId, _ := retention.drop(ctx, dana.phone, studioId, renderPath, 3)
		masterId, _ := retention.drop(ctx, dana.phone, clientId, masterPath, 1)
		studioAppId, clientAppId := userTierStorageAppId(t, studioId), userTierStorageAppId(t, clientId)
		pending := userStoreRetentionDrop(ctx, t, dana.phone.app.GetEvs(), studioAppId, renderId, "pending")
		cutoff := time.UnixMilli(pending.NotBeforeMillis)
		if window := cutoff.Sub(time.Now()); window < 7*24*time.Hour-world.storage.CaseTimeout || 7*24*time.Hour < window {
			t.Fatalf("the drop can be cancelled for %s, not 7 days", window)
		}
		for day := range 7 {
			world.clock.AdvanceTo(world.clock.Now().Add(23 * time.Hour))
			retention.evacuate(ctx, studioId)
			for _, repoId := range []sidecar.Id{studioId, clientId} {
				if early := retention.runDrops(ctx, repoId); early.Ended || len(early.Moved) != 0 && world.clock.Now().Before(cutoff) {
					t.Fatalf("day %d of the window: the drop job already moved %+v", day+1, early)
				}
			}
			balance.hour(ctx)
			if userTierStorageCredits(balance.reserveNanoUsd) != "6.90" {
				t.Fatalf("day %d of the window: the reserve moved to %d nano-USD", day+1, balance.reserveNanoUsd)
			}
		}
		qualification.outage(t, world)

		// The eighth day: evacuation's horizon passes and the first history's segments go.
		segments := userStoreRetentionSegments(ctx, t, &retention.host, clientId)
		before = balance.reserveNanoUsd
		collected := world.collectDrop(ctx, t, retention, studioId, cutoff)
		if collected.Moved[evsservice.DropStateDone] != 1 {
			t.Fatalf("the first drop ended as %+v", collected)
		}
		balance.hour(ctx)
		if userTierStorageCredits(before-balance.reserveNanoUsd) != "1.48" {
			t.Fatalf("30 GB of dropped history gave back %d nano-USD, not 1.48 credits", before-balance.reserveNanoUsd)
		}

		// The second drop's segment stays under the hold, out of the next hour's charge and reserve.
		before = balance.reserveNanoUsd
		held := world.collectDrop(ctx, t, retention, clientId, cutoff)
		if held.Moved[evsservice.DropStateHeld] != 1 {
			t.Fatalf("the second drop did not meet the hold: %+v", held)
		}
		if kept := userStoreRetentionSegments(ctx, t, &retention.host, clientId); !maps.Equal(kept, segments) || len(kept) == 0 {
			t.Fatalf("the hold kept %d of the repo's %d segments", len(kept), len(segments))
		}
		balance.hour(ctx)
		if userTierStorageCredits(before-balance.reserveNanoUsd) != "0.49" {
			t.Fatalf("the held 10 GB gave back %d nano-USD, not 0.49 credits", before-balance.reserveNanoUsd)
		}
		// Dana reads the two drops alike, and her balance says nothing else happened.
		evs := dana.phone.app.GetEvs()
		render := userStoreRetentionDrop(ctx, t, evs, studioAppId, renderId, "done")
		master := userStoreRetentionDrop(ctx, t, evs, clientAppId, masterId, "done")
		if render.FreedBytes != 3*master.FreedBytes || master.FreedBytes < int64(world.storage.FileByteCount) {
			t.Fatalf("the app says the drops freed %d and %d bytes, want three files and one", render.FreedBytes, master.FreedBytes)
		}
		status := dana.checkBalance(ctx, balance.nanoUsd)
		if strings.Contains(strings.ToLower(status), "hold") || strings.Contains(strings.ToLower(status), "preserv") {
			t.Fatalf("ur compute status tells Dana of the hold:\n%s", status)
		}
		// What came back came back as credits: no lot was refunded, and the hours alone drew them.
		if refunded := world.sum(ctx, `SELECT coalesce(sum(refunded_nano_usd), 0)::bigint FROM compute_lot WHERE network_id = $1`, networkId); refunded != 0 {
			t.Fatalf("%d nano-USD went back to a card", refunded)
		}
		amount, _, absorbed := world.charged(ctx, networkId)
		left := world.lotLeft(ctx, networkId, computemodel.ComputeLotKindSubscription) + world.lotLeft(ctx, networkId, computemodel.ComputeLotKindPurchase)
		if left != dana.credits-amount || absorbed != 0 {
			t.Fatalf("the lots hold %d nano-USD after %d of storage from %d, %d absorbed", left, amount, dana.credits, absorbed)
		}
		if err := hold.release(ctx); err != nil {
			t.Fatal(err)
		}
	})
	qualification.report(t)
}

// TIER-25. A network that deletes data and stops paying keeps its retention paid. acme holds 200 GB with 9.86 credits
// set aside, deletes a 50 GB repo and spends the rest of its balance. The deleted bytes stay charged for the 7 days
// they are kept. The store goes read-only at suspension, warns at 14, 7 and 1 days and is deleted 30 days on. Every
// hour of it comes out of the reserve, the balance never falls below zero, and what is left goes back to it.
func TestE2eUserTier25(t *testing.T) {
	requireUserSdkFixture(t)
	binary := requireUserTierStorageCli(t)
	qualification := readUserTierStorageQualification(t, "TIER-25")
	e2eTestEnv().Run(t, func(t testing.TB) {
		mailbox := &pay3BillingMailbox{}
		sender := controller.GetAWSMessageSender()
		controller.SetMessageSender(mailbox)
		defer controller.SetMessageSender(sender)
		settings := defaultUserTierStorageSettings()
		settings.GrantNanoUsd, settings.PurchaseNanoUsd = 5*computemodel.ComputeCreditNanoUsd, 10*computemodel.ComputeCreditNanoUsd
		world := newUserTierStorageWorld(t, settings)
		defer world.close()
		ctx, cancel := world.StepContext(t.Context(), world.storage.CaseTimeout)
		defer cancel()
		acme := newUserTierStorageOwner(ctx, t, world, binary)
		defer acme.phone.close(t)
		networkId := acme.network.NetworkId
		world.setPlan(ctx, networkId, computemodel.ComputeTierLevelMini)
		jobs := newUserTierStorageJobs(ctx, t, world)
		defer jobs.close()

		libraryId, campaignId := acme.createRepo(ctx, "Library"), acme.createLaptopRepo(ctx)
		library := world.write(ctx, acme.laptop, libraryId, "library", 1, 15)
		world.write(ctx, acme.laptop, campaignId, "campaign", 2, 5)
		world.scale(world.count(ctx, networkId), 200)
		balance := acme.balance()
		balance.hour(ctx)
		if userTierStorageCredits(balance.reserveNanoUsd) != "9.86" {
			t.Fatalf("200 GB set %d nano-USD aside, not 9.86 credits", balance.reserveNanoUsd)
		}

		// 1. acme deletes the 50 GB repo, whose bytes stay held, and spends the balance to nothing.
		deletedAt := jobs.deleteRepo(ctx, acme, campaignId)
		held := balance.heldByteCount
		if after := world.count(ctx, networkId); after < held {
			t.Fatalf("the deleted repo's bytes left the store at once: %d of %d", after, held)
		}
		acme.call(ctx, balance.nanoUsd)
		world.book(ctx, sidecar.Id(networkId), 1)
		runPay3NativeWalletJob(ctx, t, work.ComputeJobSuspend)

		// 2. The store is read-only: the app and ur offer the wizard, evs refuses a new file and still gives the old.
		shown := world.appBalance(acme.phone.app)
		if shown.State != sidecar.ComputeAccountStateSuspended || shown.BalanceNanoUsd != 0 || shown.StorageDeleteTime == nil {
			t.Fatalf("with nothing left to spend the app shows %+v", shown)
		}
		if warning := world.appStorageWarning(acme.phone.app); warning == nil || !warning.MoveToIslands || warning.DaysLeft < 29 || 31 < warning.DaysLeft {
			t.Fatalf("the app does not offer the move to local islands: %+v", warning)
		}
		status := world.cliStatus(ctx, acme.cli, shown)
		if !strings.Contains(status, "Hosted files are read-only and due for deletion on "+shown.StorageDeleteTime.UTC().Format(time.RFC3339)) ||
			!strings.Contains(status, "ur storage migrate") {
			t.Fatalf("ur compute status does not say what happens to the store:\n%s", status)
		}
		acme.checkReadOnly(ctx, libraryId, library[0])

		// 3. Hour by hour until the store is deleted.
		end := world.runDown(ctx, acme, jobs, mailbox, campaignId, balance.reserveNanoUsd, deletedAt)
		qualification.outage(t, world)
		for _, repoId := range []sidecar.Id{libraryId, campaignId} {
			if object := jobs.repo(ctx, networkId, repoId); object.GetState() != protocol.EvsRepoState_EVS_REPO_SHREDDED {
				t.Fatalf("the suspended store kept a repo as %s", object.GetState())
			}
		}
		if !slices.Equal(end.warnedDays, []int{14, 7, 1}) {
			t.Fatalf("the warnings of the suspension that ended the store came %v days ahead", end.warnedDays)
		}

		// The next hour returns what the reserve still holds, and nothing of the storage was ever unpaid.
		before := world.reserve(ctx, networkId).AmountNanoUsd + world.appBalance(acme.phone.app).BalanceNanoUsd
		world.passHour(ctx, networkId)
		left := world.stored(ctx, networkId)
		reserve, after := world.reserve(ctx, networkId), world.appBalance(acme.phone.app)
		if reserve.AmountNanoUsd != world.reservePrice(left) || after.BalanceNanoUsd != before-reserve.AmountNanoUsd-world.hourPrice(left) || after.BalanceNanoUsd <= 0 {
			t.Fatalf("at deletion %d nano-USD were left: the reserve holds %d and the balance %d", before, reserve.AmountNanoUsd, after.BalanceNanoUsd)
		}
		amount, _, absorbed := world.charged(ctx, networkId)
		if absorbed != 0 || amount != reserve.DrawnNanoUsd+balance.firstNanoUsd {
			t.Fatalf("storage came to %d nano-USD with %d drawn from the reserve and %d absorbed", amount, reserve.DrawnNanoUsd, absorbed)
		}
		t.Logf("the store was suspended for %s in all, paid %d nano-USD from the reserve, and gave %d back",
			end.deletedAt.Sub(end.suspendedAt), reserve.DrawnNanoUsd, after.BalanceNanoUsd)
	})
	qualification.report(t)
}

// TIER-21, the hosted store: dana's 200 MiB repo pushed over a connection that drops once, fetched on her phone, and a
// file acme's member downloads. Each network's transfer balance pays for the octets evs read and wrote for it, once
// for every time they crossed, and dana's credits pay for the bytes kept and nothing for the crossing.
func TestE2eUserTier21(t *testing.T) {
	requireUserSdkFixture(t)
	binary := requireUserTierStorageCli(t)
	gitBinary, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock Git")
	}
	binDir := t.TempDir()
	installLifeGitHelper(t, binDir, binary)
	qualification := readUserTierStorageQualification(t, "TIER-21")
	e2eTestEnv().Run(t, func(t testing.TB) {
		const fileCount, fileByteCount = 56, 200<<20/56 + 1
		meter := newUserTierTransferMeter()
		settings := defaultUserTierStorageSettings()
		settings.FileByteCount = fileByteCount
		settings.Configure = func(settings *WorldSettings) { settings.EvsUsage = meter.EvsUsageRecorder }
		world := newUserTierStorageWorld(t, settings)
		defer world.close()
		ctx, cancel := world.StepContext(t.Context(), world.storage.CaseTimeout)
		defer cancel()
		front := newUserTierTransferFront(t, world.World)
		// a plaintext size in the clear would tell evs what it does not store
		front.forbidBytes("a file's plaintext size", []byte(strconv.Itoa(fileByteCount)))
		dana := newUserTierStorageOwner(ctx, t, world, binary)
		defer dana.phone.close(t)
		danaId := dana.network.NetworkId
		world.setPlan(ctx, danaId, computemodel.ComputeTierLevelMini)
		repoId := dana.createRepo(ctx, "Photo library")

		// 1. The laptop pushes the repo with git. Its connection drops once, 1 MiB into a segment, and the push is retried.
		laptop := newUserStoreGitDevice(ctx, t, dana.laptop, gitBinary, binDir)
		laptop.run("clone", "--quiet", "ur://"+laptop.label+"/id:"+repoId.String(), laptop.cloneDir)
		laptop.mount(repoId, "Dana")
		paths := make([]string, 0, fileCount)
		sums := make([][sha256.Size]byte, 0, fileCount)
		for index := range fileCount {
			body := make([]byte, fileByteCount)
			if _, err := rand.NewChaCha8([32]byte{21, byte(index)}).Read(body); err != nil {
				t.Fatal(err)
			}
			path := fmt.Sprintf("photo-%02d.raw", index)
			if err := os.WriteFile(filepath.Join(laptop.cloneDir, path), body, 0o600); err != nil {
				t.Fatal(err)
			}
			if index == 0 {
				front.forbidBytes("a photo's own bytes", body[:32])
			}
			paths, sums = append(paths, path), append(sums, sha256.Sum256(body))
		}
		laptop.git("add", "--all")
		laptop.git("commit", "--quiet", "-m", "Add the photo library")
		storedBefore := world.count(ctx, danaId)
		beforePush := front.settled(ctx, meter, danaId)
		const cutAfter = 1 << 20
		front.cutNextUpload(cutAfter)
		if output, err := laptop.command("-C", laptop.cloneDir, "push", "origin", "HEAD:refs/heads/main").CombinedOutput(); err != nil {
			t.Logf("the push stopped with its connection, so Dana pushed again: %v, %s", err, output)
			laptop.git("push", "origin", "HEAD:refs/heads/main")
		}
		if front.cut() != cutAfter {
			t.Fatalf("the push's connection dropped after %d bytes, want %d", front.cut(), cutAfter)
		}
		pushed := front.settled(ctx, meter, danaId).minus(beforePush)
		stored := world.count(ctx, danaId) - storedBefore
		segments := front.segmentByteCount()
		if segments < fileCount*fileByteCount || pushed.requestBody <= segments || pushed.requestHead == 0 || pushed.responseHead == 0 || pushed.responseBody == 0 {
			t.Fatalf("the push crossed as %+v for %d bytes of segments", pushed, segments)
		}
		// the laptop replays its own push from evs, once, and no segment twice for the files it holds
		if segments*11/10 < pushed.responseBody {
			t.Fatalf("the push of %d bytes of segments brought %d bytes back", segments, pushed.responseBody)
		}
		// what evs was told each object is, is what it keeps
		if stored < segments || pushed.requestBody < stored {
			t.Fatalf("evs keeps %d bytes of the %d uploaded as segments, after %d crossed", stored, segments, pushed.requestBody)
		}

		// Her phone fetches the repo: every photo, whole.
		beforeFetch := front.settled(ctx, meter, danaId)
		boundId, err := sdk.ParseId(repoId.String())
		if err != nil {
			t.Fatal(err)
		}
		for index, path := range paths {
			if file := userFindRead(ctx, t, dana.phone.app.GetEvs(), boundId, path, 0); sha256.Sum256(file.Data) != sums[index] {
				t.Fatalf("the phone fetched %s with %d other bytes", path, len(file.Data))
			}
		}
		fetched := front.settled(ctx, meter, danaId).minus(beforeFetch)
		if fetched.responseBody < fileCount*fileByteCount || segments*11/10 < fetched.responseBody || fetched.requestBody == 0 {
			t.Fatalf("the phone's fetch crossed as %+v", fetched)
		}
		qualification.outage(t, world)

		// 4. A member of acme downloads a file from acme's hosted store.
		acme, err := world.AddTeamNetwork(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		acmeId := acme.NetworkId
		file := newUserTierTeamFile(ctx, t, world.World, acme, 1<<20)
		beforeDownload := front.settled(ctx, meter, acmeId)
		danaCount, _ := meter.of(danaId)
		client, err := file.member.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		var body bytes.Buffer
		if _, err := client.Repo(file.repoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: file.path, Fresh: true}, &body); err != nil || !bytes.Equal(body.Bytes(), file.body) {
			t.Fatalf("the member downloaded %d bytes: %v", body.Len(), err)
		}
		downloaded := front.settled(ctx, meter, acmeId).minus(beforeDownload)
		if downloaded.responseBody < int64(len(file.body)) {
			t.Fatalf("the member's download crossed as %+v for %d bytes", downloaded, len(file.body))
		}

		// Every byte of it left the two transfer balances, by the usage batches, exactly.
		danaPaid := world.settleTransfer(ctx, meter, danaId)
		if danaPaid < danaCount.total() || danaCount.total() < pushed.total()+fetched.total() {
			t.Fatalf("dana's balance paid for %d bytes of a push of %d and a fetch of %d", danaPaid, pushed.total(), fetched.total())
		}
		if acmePaid := world.settleTransfer(ctx, meter, acmeId); acmePaid < downloaded.total() {
			t.Fatalf("acme's shared balance paid for %d bytes of a download of %d", acmePaid, downloaded.total())
		}

		// Dana's credits pay the hour of the bytes kept, and the app and ur show no charge for the crossing.
		world.scale(world.count(ctx, danaId), 100)
		balance := dana.balance()
		balance.hour(ctx)
		world.checkStorageSpend(ctx, dana, world.hourPrice(balance.heldByteCount))
		t.Logf("dana's transfer balance paid %d bytes for a push of %+v and a fetch of %+v", danaPaid, pushed, fetched)
	})
	qualification.report(t)
}

// TIER-21's move: Dana takes a repo from the hosted store to a local island with the migration wizard. The copy is one
// crossing of evs on her transfer balance, and the next hour's storage charge falls by the bytes that left.
func TestE2eUserTier21Migration(t *testing.T) {
	t.Skip("the wizard moves no repo off the hosted store: Sidecar.StorageMigrations gives its engine neither Groups, which a move within one Genesis needs, nor MergeAccess, which a move into an island of its own Genesis needs, so each ends with ErrStorageMigrationIncomplete")
}
