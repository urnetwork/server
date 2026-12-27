//go:build sidecar_pending

// `sidecarctl network deleted-storage` on the env's rows and T2's fake clusters and queue: it counts what is left of
// deleted accounts and changes nothing, and queues only what is on record as deleted and reads, only while that is the
// number it was given. The rows are MG2's, so this builds under sidecar_pending and needs the private test stack.

package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecarrestore"
)

// model's sequencer as the suite world's appender.
type deletedStorageTestSequencer struct {
	sequencer *model.ConfigLogSequencer
}

// The sequencer's, by the server's id.
func (self deletedStorageTestSequencer) AppendStatement(ctx context.Context, networkId sidecar.Id, signed []byte) (*bridge.AuthPin, error) {
	return self.sequencer.AppendStatement(ctx, server.Id(networkId), signed)
}

// The sequencer's, by the server's id.
func (self deletedStorageTestSequencer) AppendBase(ctx context.Context, networkId sidecar.Id, signedHeader []byte, rows []byte, genesis []byte, configPushes [][]byte) (*bridge.AuthPin, error) {
	return self.sequencer.AppendBase(ctx, server.Id(networkId), &model.ConfigLogBase{SignedHeader: signedHeader, Rows: rows, Genesis: genesis, ConfigPushes: configPushes})
}

// The sequencer's, by the server's id.
func (self deletedStorageTestSequencer) AppendTick(ctx context.Context, networkId sidecar.Id, tick *bridge.ApiTick) (*bridge.AuthPin, error) {
	return self.sequencer.AppendTick(ctx, server.Id(networkId), tick)
}

// A run counts and changes nothing, and queues only when it is told the number it counted.
func TestNetworkDeletedStorageCountsFirstAndQueuesOnlyTheCount(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
		host := sidecartest.NewFakeHost(ctx, clock, nil, nil, nil)
		first, err := host.Blobs.FirstCluster()
		if err != nil {
			tb.Fatal(err)
		}
		// a live network's log, a deleted account's, one with no record, and two deleted accounts' that do not read, by an
		// entry that is none and by an object that is no entry's; and three the count leaves out: one deleted yesterday, one whose deletion is under way, one whose log is missing
		logOf := func(networkId server.Id) {
			world := sidecartest.NewConfigLogSuiteWorldFor(ctx, first, sidecar.Id(networkId), sidecar.NewId(), sidecar.NewId())
			settings := model.DefaultConfigLogSettings()
			settings.Clock = world.Clock()
			if err := world.Start(deletedStorageTestSequencer{sequencer: model.NewConfigLogSequencer(first, settings, nil)}); err != nil {
				tb.Fatal(err)
			}
		}
		record := func(networkId server.Id, deleteTime time.Time) {
			server.Tx(ctx, func(tx server.PgTx) {
				model.RecordNetworkDeletionInTx(tx, ctx, networkId, model.NetworkDeletionSourceAccount, deleteTime)
			})
		}
		liveId, deletedId, lostId, brokenId, strayId := server.NewId(), server.NewId(), server.NewId(), server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, liveId, "live"+liveId.String()[:8], server.NewId())
		for _, networkId := range []server.Id{liveId, deletedId, lostId} {
			logOf(networkId)
		}
		for _, key := range []string{sidecar.ConfigEntryKey(sidecar.Id(brokenId), 0), sidecar.ConfigEntryKeyPrefix(sidecar.Id(strayId)) + "00000000000000000001"} {
			if _, err := first.PutIfNoneMatch(ctx, key, []byte("no entry"), nil); err != nil {
				tb.Fatal(err)
			}
		}
		longAgo := clock.Now().Add(-30 * 24 * time.Hour)
		record(deletedId, longAgo)
		record(brokenId, longAgo)
		record(strayId, longAgo)
		recentId, underWayId, missingId := server.NewId(), server.NewId(), server.NewId()
		logOf(recentId)
		record(recentId, clock.Now().Add(-24*time.Hour))
		logOf(underWayId)
		record(underWayId, longAgo)
		record(missingId, longAgo)
		// an account that exists, its plan and its grace over, whose log does not read. A grace comes due only while a log
		// can move home.
		defer model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{MoveHome: true})()
		stillId := server.NewId()
		model.Testing_CreateNetwork(ctx, stillId, "still"+stillId.String()[:8], server.NewId())
		now := server.NowUtc()
		model.AddTransferBalance(ctx, &model.TransferBalance{
			NetworkId: stillId, StartTime: now.Add(-time.Hour).AddDate(0, -1, 0), EndTime: now.Add(-time.Hour),
			StartBalanceByteCount: 1 << 30, BalanceByteCount: 1 << 30, NetRevenue: model.UsdToNanoCents(5), Pro: true,
		})
		model.Testing_SetNetworkDowngradeGraceDue(ctx, stillId, model.NetworkDowngradeGraceKindLapse, clock.Now().Add(-time.Hour), 1, clock.Now().Add(-25*time.Hour))
		if _, err := first.PutIfNoneMatch(ctx, sidecar.ConfigEntryKeyPrefix(sidecar.Id(stillId))+"00000000000000000001", []byte("no entry"), nil); err != nil {
			tb.Fatal(err)
		}
		underWay := []*sidecar.TaskRequest{
			(&model.DeletedNetworkStorageArgs{Stage: model.DeletedNetworkStorageStageLog, NetworkId: underWayId, StartMs: 1}).Request(clock.Now(), 0),
			(&model.DeletedNetworkStorageArgs{Stage: model.DeletedNetworkStorageStageRepos, NetworkId: missingId, StartMs: 1, HeadVersion: 2, HeadChain: make([]byte, 32)}).Request(clock.Now(), 0),
		}

		openCount := 0
		settings := defaultNetworkDeletedStorageSettings()
		settings.openDeps = func(ctx context.Context, env string) (*sidecarrestore.DeletedNetworkStorageDeps, func(), error) {
			if env != "test-env" {
				return nil, nil, errors.New("another env")
			}
			openCount += 1
			return &sidecarrestore.DeletedNetworkStorageDeps{
				Blobs: host.Blobs, Tasks: host.Tasks, Clock: clock, Sequencer: model.NewConfigLogSequencer(first, nil, nil),
				Pending: func(ctx context.Context) ([]*sidecar.TaskRequest, error) { return underWay, nil },
			}, func() { openCount -= 1 }, nil
		}
		commands := newSidecarctlCommandSet()
		commands.add(&sidecarctlCommand{
			words: "network deleted-storage", usage: "<env>", summary: "the command under test",
			run: func(args []string, out io.Writer) error {
				return runNetworkDeletedStorageWithSettings(ctx, args, settings, out)
			},
		})
		run := func(args ...string) (int, string, string) {
			stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
			code := commands.run(append([]string{"network", "deleted-storage"}, args...), stdout, stderr)
			return code, stdout.String(), stderr.String()
		}

		before := host.Blobs.Dump()
		code, stdout, stderr := run("test-env", "--list")
		if code != 0 {
			tb.Fatalf("the count exited %d: %s", code, stderr)
		}
		for _, want := range []string{
			"8 hosted logs, 2 of them of accounts that exist",
			"1 accounts that exist are past the grace after their plan's end: 1 of them have a log that does not read",
			stillId.String() + "  grace ended ",
			"1 of deleted accounts left out: their deletion is under way, 0 of them did not read",
			"1 of deleted accounts left out: deleted in the last 72h0m0s",
			"1 deleted accounts whose log is missing",
			missingId.String(),
			"3 of deleted accounts: 0 repos not yet shredded, 0 accounts under a legal hold, 2 that did not read",
			"1 of accounts with neither a row nor a record of a deletion, which this never queues",
			"0 repos named by a gone account's log that name no account themselves",
			"nothing was deleted or queued; --queue=1",
			deletedId.String(), brokenId.String(), strayId.String(), lostId.String(),
		} {
			if !strings.Contains(stdout, want) {
				tb.Fatalf("the count does not say %q:\n%s", want, stdout)
			}
		}
		for _, leftOut := range []server.Id{liveId, recentId, underWayId} {
			if strings.Contains(stdout, leftOut.String()) {
				tb.Fatalf("the count lists %s, which it leaves out:\n%s", leftOut, stdout)
			}
		}
		// a number that is not the count, no number, another env and no env: refused, with nothing queued
		for _, args := range [][]string{{"test-env", "--queue=2"}, {"test-env", "--queue=0"}, {"other-env", "--queue=1"}, {"--queue=1"}} {
			if code, _, _ := run(args...); code == 0 {
				tb.Fatalf("%q exited 0", args)
			}
		}
		if requests := host.Tasks.AllRequests(); len(requests) != 0 {
			tb.Fatalf("%d requests queued before the count was confirmed", len(requests))
		}
		if !maps.EqualFunc(before, host.Blobs.Dump(), bytes.Equal) {
			tb.Fatal("the count changed the clusters")
		}

		if code, stdout, stderr = run("test-env", "--queue=1"); code != 0 {
			tb.Fatalf("the queue exited %d: %s", code, stderr)
		}
		if !strings.Contains(stdout, "queued the deletion of the hosted storage of 1 deleted accounts") {
			tb.Fatalf("the queue does not say what it did:\n%s", stdout)
		}
		requests := host.Tasks.AllRequests()
		if len(requests) != 1 || requests[0].Name != model.DeletedNetworkStorageJobName || !strings.Contains(requests[0].OnceKey, deletedId.String()) {
			tb.Fatalf("queued %+v", requests)
		}
		if openCount != 0 {
			tb.Fatalf("%d opens of the env were not closed", openCount)
		}
	})
}
