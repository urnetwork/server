//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

// WorldSettings.EvsUsage on the real evs block (INTEGRATION.md 10.8 item 17; TIER-19, TIER-21, TIER-23 to TIER-29):
// what a case that settles storage and evs transfer reads is what the block counted, sent and refused by.

import (
	"bytes"
	"context"
	"math/rand"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"

	"github.com/urnetwork/server/sidecart3"
)

type worldEvsUsageSettings struct {
	PhaseTimeout time.Duration
	// One write's content, past what its commit's own objects come to.
	WriteByteCount int
	// A write that only shows whether evs takes one.
	SmallByteCount int
	// The most reads of the over-limit list the outage fails, past any the test waits for: it ends the outage itself.
	OutageReadCount int
	// The content's seed.
	Seed int64
	// The nightly pass's page, which carries a limit's change to the list.
	ReconcilePageCount int
}

func defaultWorldEvsUsageSettings() *worldEvsUsageSettings {
	return &worldEvsUsageSettings{
		// two usage windows of a minute, the lost answer's retry and the gate's rereads of 5 s
		PhaseTimeout:       5 * time.Minute,
		WriteByteCount:     300_000,
		SmallByteCount:     64,
		OutageReadCount:    1_000,
		Seed:               7,
		ReconcilePageCount: 100,
	}
}

// Waits until ready reads true, checked at each thing the recorder keeps.
func worldAwaitEvsUsage(ctx context.Context, recorder *sidecart3.EvsUsageRecorder, ready func() bool) error {
	for {
		changed := recorder.Changed()
		if ready() {
			return nil
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// One network's write crosses evs and counts to it alone; a usage batch that never arrives and one whose answer is lost
// are each sent again under their id and move the stored count once; at its limit the list evs reads names it and not the
// other; and while that list cannot be read, evs keeps the one it has, refusing the one network and not the other, until a
// read lifts it.
func TestE2eWorldRecordsEvsUsage(t *testing.T) {
	settings := defaultWorldEvsUsageSettings()
	e2eTestEnv().Run(t, func(t testing.TB) {
		recorder := sidecart3.NewEvsUsageRecorder(nil)
		worldSettings := DefaultWorldSettings()
		worldSettings.NetworkCount = 2
		worldSettings.ClientsPerNetwork = 1
		worldSettings.EvsUsage = recorder
		world := NewWorld(t, worldSettings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), settings.PhaseTimeout)
		defer cancel()
		networks, err := world.AddNetworks(ctx, nil)
		if err != nil {
			world.FailProgress(t, "the enrollment", err, nil)
		}
		dana, sam := connect.Id(networks[0].NetworkId), connect.Id(networks[1].NetworkId)
		repoId, err := networks[0].CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		if err != nil {
			world.FailProgress(t, "the repo", err, nil)
		}
		client, err := networks[0].Owner().EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		for _, fault := range []sidecart3.EvsUsageFault{sidecart3.EvsUsageFaultReportDown, sidecart3.EvsUsageFaultReportAnswerLost} {
			if err := recorder.Arm(fault, 1); err != nil {
				t.Fatal(err)
			}
		}
		before, samBefore := recorder.TransferByteCount(dana), recorder.TransferByteCount(sam)
		_, storedBefore := recorder.Reported(dana)
		content := make([]byte, settings.WriteByteCount)
		rand.New(rand.NewSource(settings.Seed)).Read(content)
		if _, err := client.Repo(repoId).Write(ctx, &sidecar.EvsWriteArgs{Path: "photo.raw", Content: bytes.NewReader(content), Size: int64(len(content))}); err != nil {
			world.FailProgress(t, "the write", err, nil)
		}

		// the write's octets crossed evs for its network, and none of them for the other
		err = worldAwaitEvsUsage(ctx, recorder, func() bool {
			return int64(settings.WriteByteCount) <= recorder.TransferByteCount(dana)-before
		})
		if err != nil {
			t.Fatalf("evs counted %d bytes for the write of %d: %v", recorder.TransferByteCount(dana)-before, settings.WriteByteCount, err)
		}
		if crossed := recorder.TransferByteCount(sam) - samBefore; int64(settings.WriteByteCount) <= crossed {
			t.Errorf("the write counted %d bytes to the other network", crossed)
		}

		// the batches evs sent moved the stored count, each resent one once
		err = worldAwaitEvsUsage(ctx, recorder, func() bool {
			_, stored := recorder.Reported(dana)
			resentCount, answered := 0, true
			for _, batch := range recorder.Batches() {
				resentCount += batch.SendCount - 1
				answered = answered && batch.Applied && batch.Answered
			}
			return int64(settings.WriteByteCount) <= stored-storedBefore && resentCount == 2 && answered
		})
		if err != nil {
			t.Fatalf("the batches of the two faults were not sent again and answered: %v", err)
		}
		connect.AssertEqual(t, recorder.Acted(sidecart3.EvsUsageFaultReportDown), 1)
		connect.AssertEqual(t, recorder.Acted(sidecart3.EvsUsageFaultReportAnswerLost), 1)
		// the ledger takes a batch before the recorder hears its answer, so the two agree at the answer, not between
		stored := int64(0)
		var storedErr error
		err = worldAwaitEvsUsage(ctx, recorder, func() bool {
			stored, storedErr = worldNetworkStoredByteCount(ctx, networks[0].NetworkId)
			_, reported := recorder.Reported(dana)
			return storedErr != nil || stored == reported
		})
		if err != nil || storedErr != nil {
			_, reported := recorder.Reported(dana)
			t.Fatalf("the ledger holds %d stored bytes and evs reported %d: %v, %v", stored, reported, err, storedErr)
		}
		connect.AssertEqual(t, recorder.Complete(), nil)

		// with its count at its limit the list evs reads names it, and not the other
		refusal, _ := recorder.StorageRefusal(dana)
		connect.AssertEqual(t, refusal == nil, true)
		liftLimit, err := worldSetNetworkLimit(ctx, networks[0].NetworkId, "storage", stored)
		if err != nil {
			t.Fatal(err)
		}
		defer liftLimit()
		if err := worldReconcileSidecarCounters(ctx, settings.ReconcilePageCount); err != nil {
			t.Fatal(err)
		}
		if listed, err := worldStorageOverLimit(ctx, networks[0].NetworkId); err != nil || listed == nil {
			t.Fatalf("api's list at the limit: %+v, %v", listed, err)
		}
		err = worldAwaitEvsUsage(ctx, recorder, func() bool {
			refusal, _ := recorder.StorageRefusal(dana)
			return refusal != nil
		})
		if err != nil {
			t.Fatalf("evs read no list that names the network at its limit: %v", err)
		}
		refusal, _ = recorder.StorageRefusal(dana)
		connect.AssertEqual(t, refusal.LimitKey, "storage")
		other, _ := recorder.StorageRefusal(sam)
		connect.AssertEqual(t, other == nil, true)

		// the list's reads fail from here: the first that does comes after evs took the list above
		samRepoId, err := networks[1].CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		if err != nil {
			world.FailProgress(t, "the other network's repo", err, nil)
		}
		samClient, err := networks[1].Owner().EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		write := func(repo *sidecar.EvsRepo, path string) error {
			_, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: bytes.NewReader(content[:settings.SmallByteCount]), Size: int64(settings.SmallByteCount)})
			return err
		}
		requireRefused := func(path string) {
			t.Helper()
			err := write(client.Repo(repoId), path)
			if refused, ok := sidecar.EvsErrorOf(err); !ok || refused.Quota == nil || refused.Quota.GetLimitKey() != "storage" {
				t.Fatalf("a write of the network at its limit was not refused for its storage: %v", err)
			}
		}
		awaitOutage := func(readCount int) {
			t.Helper()
			if err := worldAwaitEvsUsage(ctx, recorder, func() bool { return readCount <= recorder.Acted(sidecart3.EvsUsageFaultOverLimitDown) }); err != nil {
				t.Fatalf("evs read its list %d times in the outage: %v", recorder.Acted(sidecart3.EvsUsageFaultOverLimitDown), err)
			}
		}
		if err := recorder.Arm(sidecart3.EvsUsageFaultOverLimitDown, settings.OutageReadCount); err != nil {
			t.Fatal(err)
		}
		awaitOutage(1)
		requireRefused("refused.txt")
		if err := write(samClient.Repo(samRepoId), "accepted.txt"); err != nil {
			t.Fatalf("a write of the network under its limit: %v", err)
		}

		// api's list drops the network once its limit is lifted, and evs, which cannot read it, still refuses
		liftLimit()
		if err := worldReconcileSidecarCounters(ctx, settings.ReconcilePageCount); err != nil {
			t.Fatal(err)
		}
		if listed, err := worldStorageOverLimit(ctx, networks[0].NetworkId); err != nil || listed != nil {
			t.Fatalf("api's list with the limit lifted: %+v, %v", listed, err)
		}
		awaitOutage(recorder.Acted(sidecart3.EvsUsageFaultOverLimitDown) + 1)
		requireRefused("refused-again.txt")

		// the reads answer again: a second one shows evs took the first
		_, readCount := recorder.StorageRefusal(dana)
		if err := recorder.Arm(sidecart3.EvsUsageFaultOverLimitDown, 0); err != nil {
			t.Fatal(err)
		}
		err = worldAwaitEvsUsage(ctx, recorder, func() bool {
			refusal, count := recorder.StorageRefusal(dana)
			return refusal == nil && readCount+2 <= count
		})
		if err != nil {
			t.Fatalf("evs read no list after the outage that leaves the network out: %v", err)
		}
		if err := write(client.Repo(repoId), "accepted.txt"); err != nil {
			t.Fatalf("a write once the limit was lifted: %v", err)
		}
	})
}
