package connect

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// Optional cleanup has exactly one generation authority: the abandoned
// nomination. A replacement, including another instance, must survive it.
func TestRemoveAbandonedResidentPreservesReplacement(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		clientId, instanceId := server.NewId(), server.NewId()
		first := &model.NetworkClientResident{ClientId: clientId, InstanceId: instanceId, ResidentId: server.NewId()}
		if !model.NominateResident(ctx, nil, first, time.Minute) {
			t.Fatal("could not create first synthetic nomination")
		}
		if err := model.RemoveResidentForClientWithDeadline(ctx, clientId, first.ResidentId); err != nil {
			t.Fatal(err)
		}
		if current := model.GetResidentForClient(ctx, clientId, 0); current != nil {
			t.Fatal("abandoned generation was not removed")
		}
		if !model.NominateResident(ctx, nil, first, time.Minute) {
			t.Fatal("could not recreate first synthetic nomination")
		}
		replacement := &model.NetworkClientResident{ClientId: clientId, InstanceId: instanceId, ResidentId: server.NewId()}
		if !model.NominateResident(ctx, &first.ResidentId, replacement, time.Minute) {
			t.Fatal("could not replace synthetic nomination")
		}
		if err := model.RemoveResidentForClientWithDeadline(ctx, clientId, first.ResidentId); err != nil {
			t.Fatal(err)
		}
		if current := model.GetResidentForClient(ctx, clientId, 0); current == nil || current.ResidentId != replacement.ResidentId {
			t.Fatal("abandoned generation cleanup removed its replacement")
		}
		if err := model.RemoveResidentForClientWithDeadline(ctx, clientId, replacement.ResidentId); err != nil {
			t.Fatal(err)
		}
	})
}

// The records of the restore tests live in Redis alone, so their fixture skips
// the database migrations.
func replacedResidentTestEnv() *server.TestEnv {
	env := server.DefaultTestEnv()
	env.ApplyDbMigrations = false
	return env
}

// A moved resident's record and the arrival's reservation that replaces it,
// in real Redis: the record ttl is far from the arrival's, so a restore that
// wrote a fresh ttl instead of the replaced expiry is told apart exactly.
type replacedResidentTestRecords struct {
	ctx                   context.Context
	clientId              server.Id
	moved                 *model.NetworkClientResident
	movedBytes            []byte
	movedExpireTimeMillis int64
	arrival               *model.NetworkClientResident
	replaced              *model.ReplacedNetworkClientResident
}

func newReplacedResidentTestRecords(ctx context.Context, t testing.TB) *replacedResidentTestRecords {
	t.Helper()
	clientId, instanceId := server.NewId(), server.NewId()
	moved := &model.NetworkClientResident{
		ClientId: clientId, InstanceId: instanceId, ResidentId: server.NewId(),
		ResidentHost: "moved.example", ResidentService: "connect", ResidentBlock: "synthetic",
	}
	if !model.NominateResident(ctx, nil, moved, 5*time.Minute) {
		t.Fatal("could not create the moved resident's synthetic record")
	}
	records := &replacedResidentTestRecords{
		ctx:                   ctx,
		clientId:              clientId,
		moved:                 moved,
		movedBytes:            model.Testing_ResidentRecord(ctx, clientId),
		movedExpireTimeMillis: model.Testing_ResidentRecordExpireTimeMillis(ctx, clientId),
		arrival: &model.NetworkClientResident{
			ClientId: clientId, InstanceId: instanceId, ResidentId: server.NewId(),
			ResidentHost: "arrival.example", ResidentService: "connect", ResidentBlock: "synthetic",
		},
	}
	if records.movedExpireTimeMillis < 0 {
		t.Fatalf("the moved resident's record has no expiry: %d", records.movedExpireTimeMillis)
	}
	nominated, replaced, held := model.NominateResidentWithFormatReplacing(ctx, &moved.ResidentId, records.arrival, time.Hour, model.NetworkClientResidentFormatGob)
	if !nominated || replaced == nil || held {
		t.Fatalf("the arrival did not replace the moved resident's record: nominated=%t replaced=%t held=%t", nominated, replaced != nil, held)
	}
	records.replaced = replaced
	return records
}

// Restores the arrival's reservation with replaced, as its abandonment does.
func (self *replacedResidentTestRecords) restore(t testing.TB, replaced *model.ReplacedNetworkClientResident) {
	t.Helper()
	restoreCtx, restoreCancel := context.WithTimeout(self.ctx, time.Second)
	defer restoreCancel()
	if err := model.RestoreResidentForClientWithDeadline(restoreCtx, self.clientId, self.arrival.ResidentId, replaced); err != nil {
		t.Fatal(err)
	}
}

// A move arrival's replacement returns exactly the record it replaced, with
// that record's expiry as Redis held it, and writes its own reservation.
func TestNominateResidentReplacingReturnsTheReplacedRecordAndItsExpiry(t *testing.T) {
	replacedResidentTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		records := newReplacedResidentTestRecords(ctx, t)
		if !bytes.Equal(records.replaced.ResidentBytes, records.movedBytes) {
			t.Fatal("the replaced bytes are not the moved resident's record")
		}
		if records.replaced.ExpireTimeMillis != records.movedExpireTimeMillis {
			t.Fatalf("replaced expiry %d, want the moved record's %d", records.replaced.ExpireTimeMillis, records.movedExpireTimeMillis)
		}
		if current := model.GetResidentForClient(ctx, records.clientId, 0); current == nil || current.ResidentId != records.arrival.ResidentId {
			t.Fatal("the arrival's reservation was not written")
		}
		if model.Testing_ResidentRecordExpireTimeMillis(ctx, records.clientId) <= records.movedExpireTimeMillis {
			t.Fatal("the arrival's reservation kept the replaced expiry instead of its own ttl")
		}
	})
}

// A sibling arrival by the same move finds the first arrival's reservation in
// the moved resident's place: another nomination holds the record. It is held,
// not refused, and leaves the reservation and reports no replaced record.
func TestNominateResidentReplacingReportsARecordHeldByAnotherArrival(t *testing.T) {
	replacedResidentTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		records := newReplacedResidentTestRecords(ctx, t)
		reservationBytes := model.Testing_ResidentRecord(ctx, records.clientId)
		sibling := &model.NetworkClientResident{
			ClientId: records.clientId, InstanceId: records.arrival.InstanceId, ResidentId: server.NewId(),
			ResidentHost: "sibling.example", ResidentService: "connect", ResidentBlock: "synthetic",
		}
		nominated, replaced, held := model.NominateResidentWithFormatReplacing(ctx, &records.moved.ResidentId, sibling, time.Hour, model.NetworkClientResidentFormatGob)
		if nominated || replaced != nil || !held {
			t.Fatalf("the sibling arrival was not held by the first arrival's reservation: nominated=%t replaced=%t held=%t", nominated, replaced != nil, held)
		}
		if !bytes.Equal(model.Testing_ResidentRecord(ctx, records.clientId), reservationBytes) {
			t.Fatal("the held sibling arrival changed the first arrival's reservation")
		}
	})
}

// An abandoned arrival's restore puts back the replaced record with that
// record's remaining expiry, not a fresh ttl, so a revived record never
// outlives what it would have lived unreplaced.
func TestRestoreReplacedResidentKeepsItsRemainingExpiry(t *testing.T) {
	replacedResidentTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		records := newReplacedResidentTestRecords(ctx, t)
		records.restore(t, records.replaced)
		if !bytes.Equal(model.Testing_ResidentRecord(ctx, records.clientId), records.movedBytes) {
			t.Fatal("the restore did not put back the moved resident's exact record")
		}
		if expireTimeMillis := model.Testing_ResidentRecordExpireTimeMillis(ctx, records.clientId); expireTimeMillis != records.movedExpireTimeMillis {
			t.Fatalf("restored expiry %d, want the moved record's remaining expiry %d", expireTimeMillis, records.movedExpireTimeMillis)
		}
	})
}

// A restore of the abandoned generation after it was already restored is a
// no-op: the record is no longer that generation.
func TestRestoreReplacedResidentIsANoOpOnceRestored(t *testing.T) {
	replacedResidentTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		records := newReplacedResidentTestRecords(ctx, t)
		records.restore(t, records.replaced)
		records.restore(t, &model.ReplacedNetworkClientResident{
			ResidentBytes:    []byte("synthetic stale restore"),
			ExpireTimeMillis: -1,
		})
		if !bytes.Equal(model.Testing_ResidentRecord(ctx, records.clientId), records.movedBytes) {
			t.Fatal("a stale second restore overwrote the restored record")
		}
		if expireTimeMillis := model.Testing_ResidentRecordExpireTimeMillis(ctx, records.clientId); expireTimeMillis != records.movedExpireTimeMillis {
			t.Fatalf("a stale second restore changed the restored expiry to %d, want %d", expireTimeMillis, records.movedExpireTimeMillis)
		}
	})
}

// A restore finds no record when the abandoned generation's record is already
// gone, and does not revive the replaced one.
func TestRestoreReplacedResidentDoesNotReviveAnAbsentRecord(t *testing.T) {
	replacedResidentTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		records := newReplacedResidentTestRecords(ctx, t)
		if err := model.RemoveResidentForClientWithDeadline(ctx, records.clientId, records.arrival.ResidentId); err != nil {
			t.Fatal(err)
		}
		records.restore(t, records.replaced)
		if record := model.Testing_ResidentRecord(ctx, records.clientId); record != nil {
			t.Fatal("the restore revived a record that was gone")
		}
	})
}

// A nomination that replaced the abandoned arrival's reservation survives the
// arrival's restore.
func TestRestoreReplacedResidentLeavesANewerNomination(t *testing.T) {
	replacedResidentTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		records := newReplacedResidentTestRecords(ctx, t)
		newer := &model.NetworkClientResident{
			ClientId: records.clientId, InstanceId: records.arrival.InstanceId, ResidentId: server.NewId(),
			ResidentHost: "newer.example", ResidentService: "connect", ResidentBlock: "synthetic",
		}
		if !model.NominateResident(ctx, &records.arrival.ResidentId, newer, time.Minute) {
			t.Fatal("could not replace the arrival's reservation")
		}
		newerBytes := model.Testing_ResidentRecord(ctx, records.clientId)
		records.restore(t, records.replaced)
		if !bytes.Equal(model.Testing_ResidentRecord(ctx, records.clientId), newerBytes) {
			t.Fatal("the restore overwrote a newer nomination")
		}
	})
}

// A replaced record whose expiry has passed by the restore is not revived:
// unreplaced, it would have expired.
func TestRestoreReplacedResidentPastItsExpiryLeavesNoRecord(t *testing.T) {
	replacedResidentTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		records := newReplacedResidentTestRecords(ctx, t)
		records.restore(t, &model.ReplacedNetworkClientResident{
			ResidentBytes: records.replaced.ResidentBytes,
			// the first millisecond of the Unix epoch, long past
			ExpireTimeMillis: 1,
		})
		if record := model.Testing_ResidentRecord(ctx, records.clientId); record != nil {
			t.Fatal("the restore revived a record past its expiry")
		}
	})
}
