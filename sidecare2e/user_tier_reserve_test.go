//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
)

// TIER-26. Sam's reserve falls as each retention clock runs out: an upload no push adopted, a versioning-off path he
// overwrote and a repo he deleted each leave the count on their own clock, and the hour after returns their credits.
func TestE2eUserTier26(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := readTierQualification(t, "TIER-26", "default", 1)
	// after the close, whose findings withhold it
	t.Cleanup(func() { qualification.finish(t) })
	closing := newTierWholeClose(t, "TIER-26", false)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute)
		defer cancel()
		world := newTierReserveWorld(t, &tierReserveArgs{
			closing: closing, qualification: qualification, hours: 48,
			format2: "  format2: {enabled: true, percent: 100, purge: on, drop: on}", gbByteCount: tierReserveGb, purges: true,
		})
		defer world.close()
		network := world.addNetwork(ctx, "sam", 1, tierReserveDevice)
		laptop := network.Owner()
		phone := openUserSdkPhone(ctx, t, world.space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, laptop, phone.app)
		world.awaitApiProjection(ctx, laptop)
		credits := 15 * computeLedgerCredit
		world.paidLot(ctx, sidecar.Id(network.NetworkId), credits)

		repo, err := network.CreateRepo(ctx, laptop, protocol.RepoKind_REPO_KIND_GENERAL)
		if err != nil {
			t.Fatalf("create Sam's project: %v", err)
		}
		archive, err := network.CreateRepo(ctx, laptop, protocol.RepoKind_REPO_KIND_GENERAL)
		if err != nil {
			t.Fatalf("create Sam's archive: %v", err)
		}
		client, err := laptop.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		awaitPassiveVaultT3(t, ctx, "the laptop's versionless storage", func(context.Context) (bool, error) {
			return client.Format2Admitted(), nil
		})
		segments := func(repoId sidecar.Id) map[string]int64 {
			return userStoreRetentionSegments(ctx, t, &world.jobs.host, repoId)
		}
		added := func(repoId sidecar.Id, act func()) map[string]int64 {
			return world.added(ctx, repoId, act)
		}
		upload := func(repo *sidecar.EvsRepo, kind, path string, gb int64, versioning string) []byte {
			body, written, err := world.upload(ctx, repo, kind, path, gb*tierReserveGb, versioning)
			if err != nil || written == nil || written.Queued != nil {
				t.Fatalf("upload %d GB: %+v, %v", gb, written, err)
			}
			return body
		}
		keptPath, modelPath := world.path(tierReserveStored, "library"), world.path(tierReserveStored, "cache")
		var kept, replacedModel, model []byte
		added(repo.RepoId(), func() { kept = upload(repo, tierReserveStored, keptPath, 40, "") })
		type retainedBytes struct {
			what     string
			repoId   sidecar.Id
			segments map[string]int64
			// the ledger's time at Sam's act, which starts the clock
			acted time.Time
			// how long after the act the bytes may stay to and must be gone by
			staysTo, goneBy time.Duration
			// when the store last held them, and when the count let them go
			gone, uncounted time.Duration
		}
		replaced := &retainedBytes{what: "the overwritten version", repoId: repo.RepoId(), goneBy: 2 * time.Hour,
			segments: added(repo.RepoId(), func() {
				replacedModel = upload(repo, tierReserveDeleted, modelPath, 20, sidecar.EvsVersioningOff)
			})}
		deleted := &retainedBytes{what: "the deleted repo", repoId: archive.RepoId(), staysTo: 7 * 24 * time.Hour, goneBy: 8*24*time.Hour + time.Hour,
			segments: added(archive.RepoId(), func() { upload(archive, tierReserveDeleted, world.path(tierReserveDeleted, "archive"), 30, "") })}
		lost := &retainedBytes{what: "the unadopted upload", repoId: repo.RepoId(), staysTo: 49 * time.Hour, goneBy: 75 * time.Hour, acted: world.clock.Now()}
		lostPath := world.path(tierReserveDeleted, "uploads")
		lost.segments = added(repo.RepoId(), func() { world.uploadWithoutPush(ctx, repo, tierReserveDeleted, lostPath, 10*tierReserveGb) })
		// a night writes over what was reported before it and never sees what comes after (§20.7), so all of it is in first
		stored := world.awaitStored(ctx, network.NetworkId)

		// the first night's count holds all of it, and the first hour sets it all aside
		world.startNight(ctx)
		hour := world.nextHour(ctx, network.NetworkId)
		if hour.heldBytes != stored || hour.amount != world.storageTarget(hour.heldBytes) || hour.returned != 0 {
			t.Fatalf("the first hour set aside %+v for %d stored bytes, the unadopted upload's among them", hour, stored)
		}

		// Sam deletes the archive and overwrites the model. EVS deletes the version he replaced a minute later, its
		// readers' allowance, on its own clock
		deleted.acted = world.clock.Now()
		if err := archive.Delete(ctx, false); err != nil {
			t.Fatalf("delete Sam's archive: %v", err)
		}
		replaced.acted = world.clock.Now()
		// what the overwrite adds to the hour that first counts it
		arrived := tierReserveByteCount(added(repo.RepoId(), func() { model = upload(repo, tierReserveStored, modelPath, 5, "") }))
		retained := []*retainedBytes{replaced, lost, deleted}
		for _, bytes := range retained {
			t.Logf("%s holds %d bytes in %d segments", bytes.what, tierReserveByteCount(bytes.segments), len(bytes.segments))
		}
		if err := controlPlaneAwait(ctx, 2*time.Minute, 200*time.Millisecond, func() (bool, error) {
			standing := segments(repo.RepoId())
			for key := range replaced.segments {
				if _, stands := standing[key]; stands {
					return false, nil
				}
			}
			return true, nil
		}); err != nil {
			t.Fatalf("EVS never deleted the version Sam overwrote: %v", err)
		}
		world.awaitStored(ctx, network.NetworkId)

		hours := []tierReserveHour{hour}
		storageCharges := world.storageCharge(hour.heldBytes)
		drawn, returned := int64(0), int64(0)
		for hour.at.Sub(deleted.acted) < deleted.goneBy {
			before := hour
			hour = world.nextHour(ctx, network.NetworkId)
			hours = append(hours, hour)
			for _, bytes := range retained {
				if bytes.gone != 0 {
					continue
				}
				elapsed := hour.at.Sub(bytes.acted)
				standing := segments(bytes.repoId)
				left := 0
				for key := range bytes.segments {
					if _, stands := standing[key]; stands {
						left += 1
					}
				}
				switch {
				case left == 0:
					bytes.gone = elapsed
					t.Logf("%s left the store %s after Sam's act", bytes.what, elapsed.Truncate(time.Minute))
				case left != len(bytes.segments):
					t.Fatalf("%s is partly deleted at %s: %d of %d segments", bytes.what, elapsed, left, len(bytes.segments))
				}
				if bytes.gone != 0 && elapsed < bytes.staysTo {
					t.Fatalf("%s was deleted %s after the act, inside its %s", bytes.what, elapsed, bytes.staysTo)
				}
			}
			for _, bytes := range retained {
				elapsed := hour.at.Sub(bytes.acted)
				if bytes.gone != 0 && bytes.uncounted == 0 && tierReserveByteCount(bytes.segments)-tierReserveRecordByteCount <= before.heldBytes+arrived-hour.heldBytes {
					bytes.uncounted = elapsed
					t.Logf("%s left the count at %s: %d bytes to %d, %d nano-USD of the reserve to %d",
						bytes.what, elapsed.Truncate(time.Minute), before.heldBytes, hour.heldBytes, before.amount, hour.amount)
				}
				if bytes.goneBy < elapsed && bytes.uncounted == 0 {
					t.Fatalf("%s still counts %s after Sam's act: %+v", bytes.what, elapsed, hour)
				}
			}
			arrived = 0
			// the hour's charge draws the reserve, which is then reset to the count's target; the rest goes back
			charge := world.storageCharge(hour.heldBytes)
			target := world.storageTarget(hour.heldBytes)
			storageCharges += charge
			drawn += min(charge, before.amount)
			returned += max(0, before.amount-min(charge, before.amount)-target)
			if hour.amount != target || hour.target != target || hour.drawn != drawn || hour.returned != returned || hour.settled != credits-storageCharges {
				t.Fatalf("at %s the reserve is %+v, want %d held, %d drawn, %d returned and %d settled",
					hour.at, hour, target, drawn, returned, credits-storageCharges)
			}
			if hour.heldBytes < before.heldBytes && hour.settled-hour.amount <= before.settled-before.amount {
				t.Fatalf("the lower reserve returned nothing to the balance: %+v then %+v", before, hour)
			}
		}
		for _, bytes := range retained {
			if bytes.gone == 0 || bytes.uncounted == 0 {
				t.Fatalf("%s never left the store and the count: gone %s, uncounted %s", bytes.what, bytes.gone, bytes.uncounted)
			}
		}
		if returned == 0 {
			t.Fatal("the reserve returned no credit")
		}

		// Sam's phone shows the balance the ledger holds, and one charge row an hour
		balance := tierReserveAppBalance(t, phone.app)
		if balance.StorageReserve == nil || balance.StorageReserve.AmountNanoUsd != hour.amount || balance.StorageReserve.HeldBytes != hour.heldBytes ||
			!balance.StorageReserve.Funded || balance.AvailableNanoUsd != hour.settled-hour.amount || balance.BalanceNanoUsd != hour.settled-hour.amount {
			t.Fatalf("Sam's phone shows %+v with the reserve %+v, want %+v", balance, balance.StorageReserve, hour)
		}
		rows := tierReserveAppStorageCharges(t, phone.app)
		sum := int64(0)
		for index, row := range rows {
			want := hours[len(hours)-1-index]
			if row.Units.StoredBytes != want.heldBytes || row.AmountNanoUsd != world.storageCharge(want.heldBytes) {
				t.Fatalf("the charge row %d from the newest is %+v, want %d bytes", index, row, want.heldBytes)
			}
			sum += row.AmountNanoUsd
		}
		if len(rows) != len(hours) || sum != storageCharges {
			t.Fatalf("Sam's phone lists %d storage hours of %d nano-USD, want %d of %d", len(rows), sum, len(hours), storageCharges)
		}

		// what he kept still opens
		world.open(ctx, "Sam's laptop", repo, keptPath, kept)
		world.open(ctx, "Sam's laptop", repo, modelPath, model)
		world.reserveShown("Sam's phone", phone.app, hour)
		closing.expect(&caseNetwork{
			network: network.T3Network, client: laptop.Follower().Client(),
			deviceNames: tierReserveDevices(map[string]*sidecar.Sidecar{"Sam's laptop": laptop.Sidecar(), "Sam's phone": phone.app.Core()}),
			files: []*caseRepoFile{
				tierReserveFile(repo, keptPath, "Sam's laptop", len(kept)),
				// the version he replaced stands in the path's history, its content gone (DESIGN owner decision 161)
				tierReserveFile(repo, modelPath, "Sam's laptop", len(replacedModel), len(model)),
			},
			// what he uploaded that no file of his holds: the archive and the upload no push adopted
			draws: map[string]int64{sidecar.QuotaMeterEvs: (30 + 10) * tierReserveGb},
			statements: []string{
				"sidecar_admit by Sam's laptop", "repo_create by Sam's laptop", "repo_create by Sam's laptop", "repo_delete by Sam's laptop",
			},
		})
		closing.finish(ctx, t)
	})
}

// TIER-27. Dana's 30 GB go through on 2 credits, but her agents spend them before the hour sets the retention aside:
// the reserve keeps what it had, and only what adds storage stops, on her laptop and at EVS. Pay as you go's block
// funds it at the next hour. The case's migration wizard is TestE2eUserTier27Wizard.
func TestE2eUserTier27(t *testing.T) {
	requireUserSdkFixture(t)
	closing := newTierWholeClose(t, "TIER-27", true)
	git := requireTierReserveGit(t)
	qualification := readTierQualification(t, "TIER-27", "default", 1)
	var world *tierReserveWorld
	child, parent := runComputeLedgerStripeTestWithWorld(t, nil, func(t testing.TB) *computeLedgerWorld {
		world = newTierReserveWorld(t, &tierReserveArgs{
			closing: closing, qualification: qualification, hours: 3,
			format2: "  format2: {enabled: true, percent: 100, purge: on, drop: on}", gbByteCount: tierReserveGb,
		})
		return world.computeLedgerWorld
	}, func(ctx context.Context, market *computeLedgerStripeFixture) {
		defer world.release()
		t := world.t
		network := world.addNetwork(ctx, "dana", 1, func(name string, settings *sidecar.SidecarSettings) {
			tierReserveDevice(name, settings)
			market.configureStripeBuyer(name, settings)
		})
		device, networkId := network.Owner(), sidecar.Id(network.NetworkId)
		phone := openUserSdkPhone(ctx, t, world.space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, device, phone.app)
		world.awaitApiProjection(ctx, device)
		client := world.client(device)
		computeledger.RegisterComputeSpendableService("tier-27", computeLedgerStripeBuyer{networkId: networkId})
		world.paidLot(ctx, networkId, 4*computeLedgerCredit)
		world.publishCatalog(ctx)
		projectId, err := network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		if err != nil {
			t.Fatalf("create Dana's project: %v", err)
		}
		folderId, err := network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		if err != nil {
			t.Fatalf("create Dana's folder: %v", err)
		}
		appFolderId, err := sdk.IdFromBytes(folderId.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		laptop := newTierReserveLaptop(ctx, t, device, git, projectId)

		// 10 GB are stored with their retention set aside, and 2 credits are left beside it
		folder := tierReserveRepo(t, device, folderId)
		notesPath, photosPath, draftPath := world.path(tierReserveStored, "notes"), world.path(tierReserveStored, "photos"), world.path(tierReserveDeleted, "drafts")
		notes, _, err := world.upload(ctx, folder, tierReserveStored, notesPath, 900_000, "")
		if err != nil {
			t.Fatalf("upload the notes: %v", err)
		}
		photos, _, err := world.upload(ctx, folder, tierReserveStored, photosPath, 8_000_000, "")
		if err != nil {
			t.Fatalf("upload the photos: %v", err)
		}
		draft := world.added(ctx, folderId, func() {
			if _, _, err := world.upload(ctx, folder, tierReserveDeleted, draftPath, 1_000_000, sidecar.EvsVersioningOff); err != nil {
				t.Fatalf("upload the draft: %v", err)
			}
		})
		stored := world.awaitStored(ctx, network.NetworkId)
		first := world.nextHour(ctx, network.NetworkId)
		if first.heldBytes != stored || first.amount != world.storageTarget(stored) {
			t.Fatalf("the first hour is %+v, want the reserve of %d bytes", first, stored)
		}
		const available, left = 2 * computeLedgerCredit, 4 * computeLedgerCredit / 10
		world.spend(ctx, device, first.settled-first.amount-available)
		if balance := tierReserveAppBalance(t, phone.app); balance.AvailableNanoUsd != available || balance.StorageReserve == nil || !balance.StorageReserve.Funded {
			t.Fatalf("Dana starts from %+v, want 2 credits available beside a funded reserve", balance)
		}

		// step 1: 30 GB go through on the 2 credits, and the agents spend them to 0.40 before the hour
		film, filmPath := world.content(tierReserveStored, tierReserve30Gb), world.path(tierReserveStored, "films")
		var printed string
		sent := world.added(ctx, projectId, func() { printed, err = laptop.push(filmPath, film) })
		if err != nil || strings.Count(printed, world.estimate(30, sent)) != 1 || strings.Count(printed, "This adds about") != 1 {
			t.Fatalf("the 30 GB upload did not go through with its estimate %q once (%v):\n%s", world.estimate(30, sent), err, printed)
		}
		firstHead := laptop.git("rev-parse", "HEAD")
		world.spend(ctx, device, available-left)
		stored = world.awaitStored(ctx, network.NetworkId)
		second := world.nextHour(ctx, network.NetworkId)
		charge := world.storageCharge(stored)
		if second.heldBytes != stored || second.target != world.storageTarget(stored) || second.drawn != charge || second.amount != first.amount || second.settled != first.amount+left-charge {
			t.Fatalf("the hour left the reserve %+v, want the %d it had, short of %d, with the hour's %d paid by the balance", second, first.amount, world.storageTarget(stored), charge)
		}
		// the balance pays the hour, so the reserve keeps what it had
		unspent := left - charge
		balance := tierReserveAppBalance(t, phone.app)
		if balance.AvailableNanoUsd != unspent || balance.StorageReserve == nil || balance.StorageReserve.Funded || balance.StorageReserve.AmountNanoUsd != second.amount {
			t.Fatalf("the app reads %+v with the reserve %+v, want 0.40 credits less the hour beside an unfunded reserve", balance, balance.StorageReserve)
		}
		requireListed := func(want bool) {
			t.Helper()
			refusal, err := worldStorageOverLimit(ctx, network.NetworkId)
			if err != nil || (refusal != nil) != want || (want && refusal.LimitKey != "compute_balance") {
				t.Fatalf("EVS's over-limit list holds %+v for Dana, want a storage row %t (%v)", refusal, want, err)
			}
			// EVS serves on from the list as it stands now
			if err := world.Stop(WorldBlockEvs); err != nil {
				t.Fatal(err)
			}
			if err := world.Start(WorldBlockEvs); err != nil {
				t.Fatal(err)
			}
		}
		requireListed(true)
		status, line := laptop.terminal("compute", "status"), tierReserveStatusLine(second)
		if strings.Count(status, line) != 1 {
			t.Fatalf("ur compute status does not say %q once:\n%s", line, status)
		}
		world.showed("Dana's laptop", "ur compute status", status, line)
		if storage := laptop.terminal("storage", "status"); !strings.Contains(storage, "New uploads are paused until you add compute. Everything stored stays readable.\n") {
			t.Fatalf("ur storage status does not say that uploads are paused:\n%s", storage)
		}

		// step 2: another 30 GB stop on the laptop with nothing sent
		standing := map[sidecar.Id]map[string]int64{}
		for _, repoId := range []sidecar.Id{projectId, folderId} {
			standing[repoId] = userStoreRetentionSegments(ctx, t, &world.jobs.host, repoId)
		}
		sequel, sequelPath := world.content(tierReserveStored, tierReserve30Gb), world.path(tierReserveStored, "films")
		writes := world.countWrites(projectId, nil)
		if printed, err := laptop.push(sequelPath, sequel); err == nil || !strings.Contains(printed, "(QUOTA_PAYMENT)") {
			t.Fatalf("the second upload was not refused by the balance (%v):\n%s", err, printed)
		}
		if writes.Load() != 0 {
			t.Fatalf("the refused upload still sent %d writes", writes.Load())
		}
		// a small file passes the phone's own check, so EVS is what refuses it, and the phone offers more compute
		asked := watchTierReserveEvents(t, phone.app.Core(), sidecar.SidecarEventComputeNeeded)
		writes = world.countWrites(folderId, nil)
		evs := phone.app.GetEvs()
		callback, answer := connect.NewBlockingApiCallback[*sdk.SidecarResult](ctx)
		evs.Write(appFolderId, world.path(tierReserveRefused, "notes"), world.content(tierReserveRefused, 200_000), "", callback)
		if result := userStoreAwait(ctx, t, "the phone's upload", answer); result.Ok || result.Code != "EVS_QUOTA_PAYMENT" || !strings.Contains(result.Message, "insufficient_quota") {
			t.Fatalf("EVS answered the phone's upload %+v, want insufficient_quota", result)
		}
		if writes.Load() == 0 {
			t.Fatal("the phone's upload never reached EVS")
		}
		sheet, err := phone.app.Compute().Upsell(awaitTierReserveEvent(ctx, t, "the phone asks for compute", asked))
		upsell := &sidecar.ComputeUpsell{}
		if err != nil || json.Unmarshal([]byte(sheet), upsell) != nil || upsell.Sheet != "upgrade" || upsell.Plan != "ultra" {
			t.Fatalf("the phone offers %s, want the next plan (%v)", sheet, err)
		}
		world.showed("Dana's phone", "the upsell sheet", sheet, `"sheet":"upgrade"`, `"plan":"ultra"`)

		// all she stored stays: she reads a file, downloads the repo and deletes a path
		world.opened("Dana's phone", notesPath, userFindRead(ctx, t, evs, appFolderId, notesPath, 0).Data, notes)
		world.open(ctx, "Dana's laptop", folder, photosPath, photos)
		if head := world.download("Dana's laptop", laptop, "download", map[string][]byte{filmPath: film}); head != firstHead {
			t.Fatalf("the downloaded repo is at %s, not at %s where Dana pushed it", head, firstHead)
		}
		if _, err := folder.WritePaths(ctx, &sidecar.EvsWritePathsArgs{Writes: []*sidecar.EvsPathWrite{{
			Path: draftPath, Remove: true, Options: &sidecar.EvsWriteOptions{Versioning: sidecar.EvsVersioningOff},
		}}}); err != nil {
			t.Fatalf("delete the draft: %v", err)
		}
		if _, err := folder.ReadHead(ctx, &sidecar.EvsReadArgs{Path: draftPath}, io.Discard); !errors.Is(err, sidecar.ErrEvsPathAbsent) {
			t.Fatalf("the deleted draft still reads: %v", err)
		}
		// and nothing but the draft she deleted leaves the store, now or in the hour that follows
		requireStanding := func() {
			t.Helper()
			for repoId, before := range standing {
				now := userStoreRetentionSegments(ctx, t, &world.jobs.host, repoId)
				for key, byteCount := range before {
					if _, hers := draft[key]; !hers && now[key] != byteCount {
						t.Fatalf("a stored segment of %d bytes that Dana never deleted holds %d now", byteCount, now[key])
					}
				}
			}
		}
		requireStanding()

		// step 3: pay as you go adds a block, and the next hour funds the reserve and lets uploads on
		enablePay3Meter(ctx, market, network, client)
		runPayMockTopupWorker(ctx, market, "charged")
		requirePay3Meter(ctx, market, client, "on", 1)
		if balance := tierReserveAppBalance(t, phone.app); balance.AvailableNanoUsd != unspent+pay3Block {
			t.Fatalf("the block left %+v, want its 5 credits beside %d", balance, unspent)
		}
		stored = world.awaitStored(ctx, network.NetworkId)
		third := world.nextHour(ctx, network.NetworkId)
		charge = world.storageCharge(stored)
		if third.heldBytes != stored || third.amount != world.storageTarget(stored) || third.drawn != second.drawn+charge || third.settled != second.settled+pay3Block-charge {
			t.Fatalf("the hour after the block is %+v, want the whole reserve of %d bytes from %d", third, stored, second.settled+pay3Block)
		}
		if balance := tierReserveAppBalance(t, phone.app); balance.StorageReserve == nil || !balance.StorageReserve.Funded || balance.AvailableNanoUsd != third.settled-third.amount {
			t.Fatalf("the app reads %+v after the block, want a funded reserve", balance)
		}
		requireListed(false)
		sent = world.added(ctx, projectId, func() { printed, err = laptop.pushAgain() })
		if err != nil || strings.Count(printed, world.estimate(30, sent)) != 1 {
			t.Fatalf("the paused upload did not go on with its estimate %q (%v):\n%s", world.estimate(30, sent), err, printed)
		}
		if remote := laptop.git("ls-remote", "origin", "refs/heads/main"); !strings.HasPrefix(remote, laptop.git("rev-parse", "HEAD")+"\t") {
			t.Fatalf("the store's head is %q, want the upload that waited", remote)
		}
		world.download("Dana's laptop", laptop, "download-again", map[string][]byte{filmPath: film, sequelPath: sequel})
		requireStanding()
		if charges := tierReserveAppStorageCharges(t, phone.app); len(charges) != 3 {
			t.Fatalf("three hours wrote %d storage charges", len(charges))
		}
		world.reserveShown("Dana's phone", phone.app, third)
		closing.expect(&caseNetwork{
			network: network.T3Network, client: device.Follower().Client(),
			deviceNames: tierReserveDevices(map[string]*sidecar.Sidecar{"Dana's laptop": device.Sidecar(), "Dana's phone": phone.app.Core()}),
			files: []*caseRepoFile{
				tierReserveFile(folder, notesPath, "Dana's laptop", len(notes)), tierReserveFile(folder, photosPath, "Dana's laptop", len(photos)),
			},
			// the two films git pushed
			draws: map[string]int64{sidecar.QuotaMeterEvs: int64(len(film) + len(sequel))},
			statements: []string{
				"sidecar_admit by Dana's laptop", "repo_create by Dana's laptop", "repo_grant by Dana's laptop",
				"repo_create by Dana's laptop", "repo_grant by Dana's laptop",
			},
		})
		closing.finish(ctx, t)
		qualification.completed = true
	})
	qualification.report(t, child, parent)
}

// TIER-27's migration wizard, which an unfunded network may still run to take its data off the hosted store.
func TestE2eUserTier27Wizard(t *testing.T) {
	t.Skip("no hosted store can move to a local island yet: sidecar's storage_migrate_whole.go refuses a whole move before anything moves, and " +
		"nothing proposes a migration whose source is the hosted store, so neither the app nor ur storage migrate has one to run")
}

// TIER-28. acme's members fill one store, whose one reserve comes from the Team's shared balance. When it cannot fund
// Cleo's upload she sees Ask your admin, and the Owner and the Billing admin are asked.
func TestE2eUserTier28(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := readTierQualification(t, "TIER-28", "default", 1)
	// after the close, whose findings withhold it
	t.Cleanup(func() { qualification.finish(t) })
	closing := newTierWholeClose(t, "TIER-28", false)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute)
		defer cancel()
		world := newTierReserveWorld(t, &tierReserveArgs{
			closing: closing, qualification: qualification, hours: 2,
			format2: "  format2: {enabled: true, percent: 100, purge: observe, drop: observe}", gbByteCount: tierReserveGb,
		})
		defer world.close()
		settings := DefaultWorldTeamSettings()
		settings.Name, settings.OwnerDeviceCount, settings.OwnerDeviceSettings, settings.Tags = "acme", 1, tierReserveDevice, nil
		settings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			t.Fatalf("open acme's Team: %v", err)
		}
		networkId := sidecar.Id(team.NetworkId)
		ana := team.Owner.Devices()[0]
		_, ben := addTierReserveMember(ctx, t, team, "ben", bridge.MemberRole_MEMBER_ROLE_MEMBER, tierReserveDevice)
		cleo, cleoLaptop := addTierReserveMember(ctx, t, team, "cleo", bridge.MemberRole_MEMBER_ROLE_MEMBER, tierReserveDevice)
		_, fin := addTierReserveMember(ctx, t, team, "fin", bridge.MemberRole_MEMBER_ROLE_BILLING_ADMIN, tierReserveDevice)
		repo, err := team.CreateRepo(ctx, ana, protocol.RepoKind_REPO_KIND_GENERAL)
		if err != nil {
			t.Fatalf("create acme's repo: %v", err)
		}
		for _, device := range []*sidecart3.T3Device{ben, cleoLaptop} {
			if _, err := team.Grant(ctx, ana, repo.RepoId(), device.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
				t.Fatalf("share acme's repo: %v", err)
			}
		}
		for _, device := range []*sidecart3.T3Device{ben, cleoLaptop} {
			if _, err := worldKeysAwaitGeneration(ctx, device, repo.RepoId(), 1, defaultWorldKeysSettings()); err != nil {
				t.Fatalf("%s cannot open acme's repo: %v", device.Name, err)
			}
		}
		anaPhone := openUserSdkPhoneWithRoot(ctx, t, world.space, strings.TrimPrefix(team.Owner.Root, "Bearer "), sdk.SidecarComponentEvs)
		defer anaPhone.close(t)
		userFindAdmitPhone(ctx, t, ana, anaPhone.app)
		cleoPhone := openUserSdkPhoneWithRoot(ctx, t, world.space, strings.TrimPrefix(cleo.Root, "Bearer "), sdk.SidecarComponentEvs)
		defer cleoPhone.close(t)
		userFindAdmitPhone(ctx, t, cleoLaptop, cleoPhone.app)
		world.awaitApiProjection(ctx, cleoLaptop)
		credits := 6 * computeLedgerCredit
		world.paidLot(ctx, networkId, credits)
		world.publishCatalog(ctx)

		// two members' uploads, one reserve on the one balance
		reports, reportFiles := map[string][]byte{}, []*caseRepoFile{}
		memberNames := map[string]string{ana.Name: "Ana's laptop", ben.Name: "Ben's laptop"}
		for _, device := range []*sidecart3.T3Device{ana, ben} {
			path := world.path(tierReserveStored, "reports")
			body, written, err := world.upload(ctx, tierReserveRepo(t, device, repo.RepoId()), tierReserveStored, path, 49_900_000, "")
			if err != nil || written == nil || written.Queued != nil {
				t.Fatalf("%s uploads 50 GB: %+v, %v", device.Name, written, err)
			}
			reports[path] = body
			reportFiles = append(reportFiles, tierReserveFile(repo, path, memberNames[device.Name], len(body)))
		}
		stored := world.awaitStored(ctx, team.NetworkId)
		hour := world.nextHour(ctx, team.NetworkId)
		charges := world.storageCharge(stored)
		if stored < 99*tierReserveGb || hour.heldBytes != stored || hour.amount != world.storageTarget(stored) || hour.settled != credits-charges {
			t.Fatalf("acme's hour is %+v, want the reserve of both members' %d bytes", hour, stored)
		}
		requireOneReserve := func(want tierReserveHour) {
			count, amount := int64(0), int64(0)
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT COUNT(*), COALESCE(SUM(amount_nano_usd), 0) FROM compute_reserve WHERE network_id = $1 AND kind = $2`,
					team.NetworkId, int16(computemodel.ComputeReserveKindStorageRetention)).Scan(&count, &amount))
			})
			if count != 1 || amount != want.amount {
				t.Fatalf("acme holds %d storage reserves of %d nano-USD, want one of %d", count, amount, want.amount)
			}
		}
		requireOneReserve(hour)
		t.Logf("acme's members stored %d bytes on a reserve of %s credits", stored, sidecar.ComputeCreditsText(hour.amount))

		// every member reads the one balance; only the Owner and the Billing admin may buy
		free := hour.settled - hour.amount
		for _, view := range []struct {
			who     string
			balance *sidecar.ComputeBalance
			mayBuy  bool
		}{
			{"Ana's phone", tierReserveAppBalance(t, anaPhone.app), true},
			{"Cleo's phone", tierReserveAppBalance(t, cleoPhone.app), false},
			{"Ben's laptop", readTierReserveBalance(ctx, t, world.client(ben)), false},
			{"Fin's laptop", readTierReserveBalance(ctx, t, world.client(fin)), true},
		} {
			if view.balance.AvailableNanoUsd != free || view.balance.MayBuy != view.mayBuy || view.balance.StorageReserve == nil ||
				view.balance.StorageReserve.AmountNanoUsd != hour.amount || !view.balance.StorageReserve.Funded {
				t.Fatalf("%s reads %+v with the reserve %+v, want %d available and buying %t", view.who, view.balance, view.balance.StorageReserve, free, view.mayBuy)
			}
		}

		// Cleo's 40 GB need 1.97 credits, more than is left: her laptop refuses before anything is sent
		asked := watchTierReserveEvents(t, cleoLaptop.Sidecar(), sidecar.SidecarEventComputeNeeded)
		writes := world.countWrites(repo.RepoId(), nil)
		_, written, err := world.upload(ctx, tierReserveRepo(t, cleoLaptop, repo.RepoId()), tierReserveRefused, world.path(tierReserveRefused, "reports"), tierReserve40Gb, "")
		requireTierReserveUnfunded(t, written, err)
		if writes.Load() != 0 {
			t.Fatalf("Cleo's refused upload still sent %d writes", writes.Load())
		}
		action := awaitTierReserveEvent(ctx, t, "Cleo's laptop asks for compute", asked)
		sheet, err := cleoPhone.app.Compute().Upsell(action)
		upsell := &sidecar.ComputeUpsell{}
		// acme is on Team with no compute plan, so the smallest one is suggested (§48.15)
		if err != nil || json.Unmarshal([]byte(sheet), upsell) != nil || upsell.Sheet != "request" || upsell.Plan != "mini" {
			t.Fatalf("Cleo's phone shows %s, want Ask your admin for Compute Mini (%v)", sheet, err)
		}
		world.showed("Cleo's phone", "the upsell sheet", sheet, `"sheet":"request"`, `"plan":"mini"`)
		for range 2 {
			if err := cleoPhone.app.Compute().Request(action); err != nil {
				t.Fatalf("Cleo asks her admin: %v", err)
			}
		}

		// the Owner and the Billing admin are asked once, and no other member sees it
		tiers := &sidecar.ComputeTiers{}
		needsYou, err := anaPhone.app.Compute().Tiers()
		if err != nil || json.Unmarshal([]byte(needsYou), tiers) != nil {
			t.Fatalf("read the plans on Ana's phone: %s, %v", needsYou, err)
		}
		world.showed("Ana's phone", "Needs you", needsYou, cleo.MemberId.String(), fmt.Sprintf(`"action":%q`, action), `"plan":"mini"`)
		finTiers, err := world.client(fin).Tiers(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for who, requests := range map[string][]*sidecar.ComputePlanRequest{"Ana": tiers.Requests, "Fin": finTiers.Requests} {
			if len(requests) != 1 || requests[0].MemberId != cleo.MemberId.String() || requests[0].Action != action || requests[0].Plan != "mini" || requests[0].RequestedMs == 0 {
				t.Fatalf("%s is asked %+v, want Cleo's request for storage", who, requests)
			}
		}
		for _, device := range []*sidecart3.T3Device{ben, cleoLaptop} {
			if seen, err := world.client(device).Tiers(ctx); err != nil || len(seen.Requests) != 0 || seen.MayBuy {
				t.Fatalf("%s, who may not buy, sees the inbox %+v, %v", device.Name, seen, err)
			}
		}

		// the refused upload left nothing behind, and the next hour draws the same one reserve
		hour = world.nextHour(ctx, team.NetworkId)
		if hour.heldBytes != stored || hour.drawn != charges || hour.amount != world.storageTarget(stored) || hour.settled != credits-2*charges {
			t.Fatalf("the hour after the refusal is %+v, want the same %d bytes and %d drawn", hour, stored, charges)
		}
		requireOneReserve(hour)

		// Cleo, whose upload was refused, still opens what the others stored
		for path, body := range reports {
			world.open(ctx, "Cleo's laptop", tierReserveRepo(t, cleoLaptop, repo.RepoId()), path, body)
		}
		world.reserveShown("Ana's phone", anaPhone.app, hour)
		closing.expect(&caseNetwork{
			network: team.T3Network, client: ana.Follower().Client(),
			deviceNames: tierReserveDevices(map[string]*sidecar.Sidecar{
				"Ana's laptop": ana.Sidecar(), "Ana's phone": anaPhone.app.Core(), "Ben's laptop": ben.Sidecar(),
				"Cleo's laptop": cleoLaptop.Sidecar(), "Cleo's phone": cleoPhone.app.Core(), "Fin's laptop": fin.Sidecar(),
			}),
			files: reportFiles,
			statements: []string{
				"repo_create(directory) by Ana's laptop",
				"member_admit by Ana's laptop", "sidecar_admit by Ana's laptop",
				"member_admit by Ana's laptop", "sidecar_admit by Ana's laptop",
				"member_admit by Ana's laptop", "sidecar_admit by Ana's laptop",
				"repo_create by Ana's laptop", "repo_grant by Ana's laptop", "repo_grant by Ana's laptop",
				"sidecar_admit by Ana's laptop", "sidecar_admit by Cleo's laptop",
			},
		})
		closing.finish(ctx, t)
	})
}

// TIER-29. Dana holds 120 GB and mail-indexer's month: her phone and her terminal show both reserves and why, and a
// 40 GB copy says once what it sets aside before anything leaves her laptop, where a 10 GB copy says nothing.
func TestE2eUserTier29(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := readTierQualification(t, "TIER-29", "default", 1)
	// after the close, whose findings withhold it
	t.Cleanup(func() { qualification.finish(t) })
	closing := newTierWholeClose(t, "TIER-29", false)
	git := requireTierReserveGit(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute)
		defer cancel()
		// The store's count is set, so the ledger and every screen read whole GB. The laptop alone counts a megabyte it
		// uploads as a GB.
		const storedByteCount = int64(120_000_000_000)
		world := newTierReserveWorld(t, &tierReserveArgs{
			closing: closing, qualification: qualification, hours: 1, format2: "  format2: {enabled: true, percent: 100, purge: observe, drop: observe}",
		})
		defer world.close()
		network := world.addNetwork(ctx, "dana", 1, tierReserveDevice)
		device, networkId := network.Owner(), sidecar.Id(network.NetworkId)
		phone := openUserSdkPhone(ctx, t, world.space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, device, phone.app)
		world.awaitApiProjection(ctx, device)
		credits := 20 * computeLedgerCredit
		world.paidLot(ctx, networkId, credits)
		repoId, err := network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		if err != nil {
			t.Fatalf("create Dana's project: %v", err)
		}
		laptop := newTierReserveLaptop(ctx, t, device, git, repoId)

		// mail-indexer runs at $0.006 an hour with its month reserved, then the store's hour sets its own aside
		const indexerHourNanoUsd, indexerMonthNanoUsd = 6_000_000, 720 * 6_000_000
		enclaves := newPayEnclaves(world.computeLedgerWorld, device, indexerHourNanoUsd)
		indexer := enclaves.launch(ctx, protocol.EnclaveRole_ENCLAVE_ROLE_INDEXER, true)
		// the reports of what is stored so far would add to the count set here; a device's own records may still follow it
		world.awaitStored(ctx, network.NetworkId)
		if err := model.SetNetworkStoredByteCount(ctx, network.NetworkId, storedByteCount); err != nil {
			t.Fatal(err)
		}
		hour := world.nextHour(ctx, network.NetworkId)
		charge := world.storageCharge(hour.heldBytes)
		if hour.heldBytes < storedByteCount || storedByteCount+tierReserveRecordByteCount < hour.heldBytes ||
			hour.amount != world.storageTarget(hour.heldBytes) || hour.settled != credits-charge {
			t.Fatalf("the hour left %+v, want %d bytes, a reserve of %d and %d settled", hour, storedByteCount, world.storageTarget(hour.heldBytes), credits-charge)
		}

		// T7: the storage reserve beside the enclave's month
		balance := tierReserveAppBalance(t, phone.app)
		if row := balance.StorageReserve; row == nil || !row.Funded || row.HeldBytes != hour.heldBytes || row.AmountNanoUsd != hour.amount ||
			sidecar.ComputeCreditsText(row.AmountNanoUsd) != "5.92" {
			t.Fatalf("T7 reads the storage reserve %+v, want 5.92 credits for 120 GB", balance.StorageReserve)
		}
		if len(balance.Reserves) != 1 {
			t.Fatalf("T7 lists %d enclave months, want mail-indexer's alone", len(balance.Reserves))
		}
		month := balance.Reserves[0]
		monthEnd := time.UnixMilli(month.PeriodEndMs).UTC()
		if month.EnclaveId != indexer.Ref.EnclaveId || !month.Open || month.LeftNanoUsd != indexerMonthNanoUsd || sidecar.ComputeCreditsText(month.LeftNanoUsd) != "4.32" ||
			!monthEnd.Equal(time.UnixMilli(month.PeriodStartMs).Add(30*24*time.Hour)) {
			t.Fatalf("T7 reads mail-indexer's month as %+v, want $4.32 to 30 days on", month)
		}
		if free := hour.settled - hour.amount - indexerMonthNanoUsd; balance.BalanceNanoUsd != free {
			t.Fatalf("T7's balance is %d with both reserves out of it, want %d", balance.BalanceNanoUsd, free)
		}

		// her terminal shows the same, and the storage screen's words say why it is set aside
		status := laptop.terminal("compute", "status")
		for _, line := range []string{
			tierReserveStatusLine(hour),
			fmt.Sprintf("Enclave %s  4.32 credits reserved through %s\n", indexer.Ref.EnclaveId, monthEnd.Format("Jan 2, 2006")),
		} {
			if strings.Count(status, line) != 1 {
				t.Fatalf("ur compute status does not say %q once:\n%s", line, status)
			}
			world.showed("Dana's laptop", "ur compute status", status, line)
		}
		const reserveWhy = "120 GB stored · 5.92 credits set aside for retention\n" +
			"Deleted data is kept up to 30 days before it's gone, so its storage is set aside ahead. It comes back as stored data goes.\n"
		storage := laptop.terminal("storage", "status")
		if !strings.Contains(storage, reserveWhy) {
			t.Fatalf("the storage screen does not say what is set aside and why:\n%s", storage)
		}
		world.showed("Dana's laptop", "ur storage status", storage, reserveWhy)

		// the 40 GB copy: its estimate stands before the first byte leaves the laptop
		estimates := watchTierReserveEvents(t, device.Sidecar(), sidecar.SidecarEventStorageEstimate)
		var estimated string
		writes := world.countWrites(repoId, func() { estimated = awaitTierReserveEvent(ctx, t, "the estimate before the upload", estimates) })
		copies := map[string][]byte{}
		copied := func(folder string, size int64) (string, error) {
			path := world.path(tierReserveStored, folder)
			copies[path] = world.content(tierReserveStored, size)
			return laptop.push(path, copies[path])
		}
		var printed string
		sent := world.added(ctx, repoId, func() { printed, err = copied("films", tierReserve40Gb) })
		if err != nil || strings.Count(printed, world.estimate(40, sent)) != 1 || strings.Count(printed, "This adds about") != 1 {
			t.Fatalf("the 40 GB copy did not go through with its estimate %q once (%v):\n%s", world.estimate(40, sent), err, printed)
		}
		world.showed("Dana's laptop", "git push", printed, world.estimate(40, sent))
		if writes.Load() == 0 || estimated == "" || len(estimates) != 0 {
			t.Fatalf("the 40 GB copy made %d writes with the estimate %q and %d more", writes.Load(), estimated, len(estimates))
		}
		before := writes.Load()
		if printed, err = copied("notes", tierReserve10Gb); err != nil || strings.Contains(printed, "This adds about") {
			t.Fatalf("the 10 GB copy did not go through without an estimate (%v):\n%s", err, printed)
		}
		if writes.Load() == before || len(estimates) != 0 {
			t.Fatalf("the 10 GB copy made %d writes and raised %d estimates", writes.Load()-before, len(estimates))
		}
		if head, remote := laptop.git("rev-parse", "HEAD"), laptop.git("ls-remote", "origin", "refs/heads/main"); !strings.HasPrefix(remote, head+"\t") {
			t.Fatalf("the store's head is %q, want both copies at %s", remote, head)
		}
		world.download("Dana's laptop", laptop, "download", copies)

		// the app's sheet has the case's own figures, and none for 10 GB
		sheet, err := phone.app.Compute().StorageEstimate(40_000_000_000)
		shown := &sidecar.ComputeStorageEstimate{}
		if err != nil || json.Unmarshal([]byte(sheet), shown) != nil || sidecar.ComputeCreditsText(shown.RetentionNanoUsd) != "1.97" || sidecar.ComputeCreditsText(shown.MonthNanoUsd) != "2" {
			t.Fatalf("the app's estimate of 40 GB is %s, %v", sheet, err)
		}
		if sheet, err := phone.app.Compute().StorageEstimate(10_000_000_000); err != nil || sheet != "" {
			t.Fatalf("the app shows an estimate of 10 GB: %s, %v", sheet, err)
		}
		world.reserveShown("Dana's phone", phone.app, hour)
		copiedByteCount := int64(0)
		for _, body := range copies {
			copiedByteCount += int64(len(body))
		}
		closing.expect(&caseNetwork{
			network: network.T3Network, client: device.Follower().Client(),
			deviceNames: tierReserveDevices(map[string]*sidecar.Sidecar{"Dana's laptop": device.Sidecar(), "Dana's phone": phone.app.Core()}),
			draws:       map[string]int64{sidecar.QuotaMeterEvs: copiedByteCount},
			statements:  []string{"sidecar_admit by Dana's laptop", "repo_create by Dana's laptop", "repo_grant by Dana's laptop"},
		})
		closing.finish(ctx, t)
	})
}
