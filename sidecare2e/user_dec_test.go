//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DEC-6 uses two enrolled devices and a real local EVS store. Only the
// lease timers are synthetic. No clock on the storage service is adjusted.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

// Losing the holder's process cannot immediately grant the session. A
// new daemon still has to observe the last verified version for a full term.
func TestE2eUserDec6(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		settings.EvsInstanceFormat = sidecar.EvsRepoFormat2
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "dana-lease", 2, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
			t.Fatal(err)
		}
		vault, err := createWorldMemberVault(ctx, network)
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world, network, vault)
		laptop, phone := network.Owner().Sidecar(), network.Clients[1].Sidecar()
		holder, observer := laptop.Identity(), phone.Identity()
		if holder == nil || observer == nil || holder.SidecarId == observer.SidecarId || holder.NetworkId != network.NetworkId || observer.NetworkId != network.NetworkId {
			t.Fatal("two enrolled device identities required")
		}
		run := sidecar.NewId()
		now := sidecartest.DefaultClockStart()
		clock, other := sidecartest.NewFakeClock(now), sidecartest.NewFakeClock(now.Add(9*time.Hour))
		first, err := sidecar.NewSessionClaimFixture(laptop, clock, vault, run)
		if err != nil {
			t.Fatal(err)
		}
		second, err := sidecar.NewSessionClaimFixture(phone, other, vault, run)
		if err != nil {
			t.Fatal(err)
		}
		if err := first.Acquire(ctx); err != nil {
			t.Fatal(err)
		}
		defer first.Release()
		conflict := func() {
			t.Helper()
			row := second.Read(ctx)
			if !row.ClaimKnown || len(row.ClaimedBy) != 1 || row.ClaimedBy[0] != "device:"+holder.SidecarId.String() {
				t.Fatal("session view misses the verified holder")
			}
			var held *sidecar.SessionClaimHeldError
			if err := second.Acquire(ctx); !errors.As(err, &held) || !errors.Is(err, sidecar.ErrSessionClaimHeld) ||
				held.Holder != holder.SidecarId || !strings.Contains(err.Error(), row.ClaimedBy[0]) {
				t.Fatal("the competing attempt did not identify the current device")
			}
		}
		conflict()
		initial := userDecStoredClaim(t, ctx, world, phone, holder, vault, run)
		term := sidecar.DefaultHarnessSettings().SessionClaimDuration
		renew := term - time.Second
		if err := clock.AwaitDeadline(ctx, now.Add(renew)); err != nil {
			t.Fatal(err)
		}
		clock.Advance(renew)
		// The second renewal is armed only after the signed write returns.
		if err := clock.AwaitDeadline(ctx, now.Add(2*renew)); err != nil {
			t.Fatal(err)
		}
		clock.Advance(2 * time.Second)
		other.Advance(term + time.Second)
		conflict()
		if next := userDecStoredClaim(t, ctx, world, phone, holder, vault, run); next <= initial {
			t.Fatal("the holder's first deadline passed without a renewal")
		}
		if err := first.Interrupt(ctx); err != nil {
			t.Fatal(err)
		}
		other.Advance(term - time.Second)
		conflict()
		other.Advance(2 * time.Second)
		if err := second.Acquire(ctx); err != nil {
			t.Fatal(err)
		}
		defer second.Release()
		first.Release()
		if row := first.Read(ctx); !row.ClaimKnown || len(row.ClaimedBy) != 1 || row.ClaimedBy[0] != "device:"+observer.SidecarId.String() {
			t.Fatal("stale release displaced the successor")
		}
		if err := second.VerifyNoResume(ctx); err != nil {
			t.Fatal(err)
		}
		second.Release()
		if row := first.Read(ctx); !row.ClaimKnown || len(row.ClaimedBy) != 0 {
			t.Fatal("the successor's release did not close its own claim")
		}
	})
}

// Compare an authorized device's file with precisely the push and segment
// an observer sees in the test store. Never print the path or private nonce.
func userDecStoredClaim(t testing.TB, ctx context.Context, world *World, reader *sidecar.Sidecar, signer *sidecar.SidecarIdentity, vault, run sidecar.Id) uint64 {
	t.Helper()
	path := "session-claims/" + run.String()
	var clear bytes.Buffer
	info, err := reader.EvsClient().Repo(vault).ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true, NoWait: true, MaxByteCount: 1024}, &clear)
	var claim struct {
		Lease  sidecar.Id
		Holder sidecar.Id
		Run    sidecar.Id
	}
	if err != nil || info == nil || info.Version == 0 || info.SignerSidecarId != signer.SidecarId ||
		json.Unmarshal(clear.Bytes(), &claim) != nil || claim.Lease == (sidecar.Id{}) || claim.Run != run || claim.Holder != signer.SidecarId {
		t.Fatal("the authorized observer could not verify the sealed claim")
	}
	host := world.T3().Host()
	first, err := host.Blobs.FirstCluster()
	if err != nil {
		t.Fatal(err)
	}
	place, err := sidecar.ReadEvsRepoPlace(ctx, first, vault)
	if err != nil {
		t.Fatal(err)
	}
	cluster, err := host.Blobs.Cluster(place.ClusterId)
	if err != nil {
		t.Fatal(err)
	}
	settings := evsservice.DefaultEvsSettings()
	settings.InstanceFormat = sidecar.EvsRepoFormat2
	heads := evsservice.NewHeadStore(host.ClockOrReal(), nil, nil, settings, sidecar.NewNoopLogger())
	head, err := heads.ReadCluster(ctx, cluster, vault, info.RefId)
	if err != nil {
		t.Fatal(err)
	}
	window, err := evsservice.EvsHeadWindow(head.Head)
	start := evsservice.EvsHeadWindowFirstVersion(head.Head)
	if err != nil || info.CommitVersion < start || info.CommitVersion-start >= uint64(len(window)) {
		t.Fatal("the verified claim push is absent from the store window")
	}
	item := window[info.CommitVersion-start]
	cache := evsservice.NewRecordCache(settings)
	record, err := evsservice.ReadRecord(ctx, cache, cluster, item.Place)
	if err != nil || record.RepoId != vault || record.RefId != info.RefId || record.PushId != info.PushId ||
		record.Type != protocol.EvsBatchRecordType_EVS_BATCH_PUSH || record.SignerSidecarId != signer.SidecarId {
		t.Fatal("the store did not return the signed claim push")
	}
	raw, ok := cache.Get(cluster.ClusterId(), item.Place)
	if !ok || len(raw) == 0 {
		t.Fatal("missing original store bytes")
	}
	for _, hidden := range [][]byte{clear.Bytes(), []byte(path), []byte(run.String()), run.Bytes(), claim.Lease.Bytes(), []byte(claim.Lease.String()), []byte("duration_ms")} {
		if bytes.Contains(raw, hidden) {
			t.Fatal("unsealed lease material at the store")
		}
	}
	_, tail, err := sidecar.ParseEvsBatchRecordFormat2(raw)
	if err != nil || tail == nil {
		t.Fatal("missing sealed segment tail")
	}
	parts, err := tail.StagedSegments()
	if err != nil || len(parts) != 1 {
		t.Fatal("the short versionless claim requires one staged segment")
	}
	segment, err := sidecar.EvsStagedSegmentOf(parts[0], vault, info.PushId)
	if err != nil {
		t.Fatal(err)
	}
	signed, body, err := sidecar.ParseEvsPushRecordBody(record.Body)
	if err != nil || !item.Names(info.PushId, sidecar.EvsStatementSha256(signed)) {
		t.Fatal("wrong push in the storage window")
	}
	statement, err := sidecar.ParseEvsStatementFormat2(signed)
	if err != nil || statement.Verify(signer.IdentityPublicKey) != nil {
		t.Fatal("invalid signed storage proof")
	}
	payload, err := sidecar.EvsCheckStoredPayload(statement, body)
	if err != nil {
		t.Fatal(err)
	}
	files := 0
	for _, change := range payload.Changes {
		if !change.WritesEntry() {
			continue
		}
		entry := &protocol.EvsEntryVersion{}
		if err := proto.Unmarshal(change.EntryVersion, entry); err != nil {
			t.Fatal(err)
		}
		if protocol.EvsEntryKind(entry.GetKind()) == protocol.EvsEntryKind_EVS_ENTRY_FILE {
			files++
			chain := entry.GetChain()
			if entry.GetVersion() != info.Version || !bytes.Equal(entry.GetPushId(), info.PushId.Bytes()) ||
				len(entry.GetSealedFields()) == 0 || len(chain) != 1 || !chain[0].GetStaged() ||
				protocol.EvsLocatorKind(chain[0].GetKind()) != protocol.EvsLocatorKind_EVS_LOCATOR_VERSIONLESS_SEGMENT ||
				!bytes.Equal(chain[0].GetId(), segment.Id[:]) {
				t.Fatal("stored file did not name the verified sealed segment")
			}
		}
	}
	if files != 1 {
		t.Fatal("expected one claim file")
	}
	return info.Version
}
