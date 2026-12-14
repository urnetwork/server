//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
)

type userTeam6HostedQualification struct {
	chaos     bool
	checked   bool
	faults    int
	completed bool
}

func userTeam6HostedQualificationFor(t *testing.T) *userTeam6HostedQualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaosMode, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "hosted" || (chaosMode != "0" && chaosMode != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("TEAM-6 scheduling requires the hosted stack variant, an explicit chaos mode and a canonical decimal seed")
	}

	run := &userTeam6HostedQualification{chaos: chaosMode == "1"}
	t.Cleanup(func() {
		if t.Failed() || t.Skipped() {
			return
		}
		if !run.completed {
			t.Fatal("TEAM-6 did not finish the original journey and its hosted denial-delivery checkpoint")
		}
		t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"TEAM-6","leg":%q,"variant":%q,"seed":%q,"chaos":%t,"faults":%d}`,
			leg, variant, seedText, run.chaos, run.faults)
	})
	return run
}

// The admin has already verified the committed denial notice. Restart only
// the world's EVS service during the requester's delivery, not a Directory
// device or decision journal. The original Directory and SDK checks follow.
func (run *userTeam6HostedQualification) checkDenialDelivery(ctx context.Context, t testing.TB, world *World,
	phone *sidecar.Sidecar, requesterId, directoryId, repoId sidecar.Id, notice *sidecar.EvsFileInfo, noticeBytes []byte,
	readerFile *sidecar.EvsFileInfo, checkReaderRights func(),
) {
	t.Helper()
	if run.checked || run.faults != 0 || notice == nil || notice.Path == "" || notice.RefId == (sidecar.Id{}) ||
		notice.Version == 0 || notice.CommitVersion == 0 || notice.PushId == (sidecar.Id{}) || len(noticeBytes) == 0 ||
		readerFile == nil || readerFile.Path != team6Path {
		t.Fatal("TEAM-6 needs exactly one checkpoint with the original signed denial notice and granted file")
	}
	readerID := phone.Identity()
	client := phone.EvsClient()
	if readerID == nil || client == nil || !phone.Admitted() ||
		readerID.SidecarId != requesterId || readerID.SidecarId == notice.SignerSidecarId {
		t.Fatal("TEAM-6 needs Ben's independent admitted phone for the denial readback")
	}
	readerSidecar, readerClient, generation := readerID.SidecarId, readerID.ClientId, readerID.Generation
	read := func(repo sidecar.Id, pin *sidecar.EvsFileInfo, byteCount int64) (*sidecar.EvsFileInfo, []byte, error) {
		t.Helper()
		identity := phone.Identity()
		if identity == nil || phone.EvsClient() != client || !phone.Admitted() ||
			identity.SidecarId != readerSidecar || identity.ClientId != readerClient || identity.Generation != generation {
			t.Fatal("TEAM-6 switched the admitted requester during the denial-delivery checkpoint")
		}
		step, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var body bytes.Buffer
		info, err := client.Repo(repo).ReadVersion(step, &sidecar.EvsReadArgs{
			RefId: &pin.RefId, Path: pin.Path, Version: pin.Version, Fresh: true, MaxByteCount: byteCount,
		}, &body)
		return info, body.Bytes(), err
	}
	evs, gkm, sockets := world.Block(WorldBlockEvs), world.Block(WorldBlockGkm), world.Block(WorldBlockSockets)
	if evs == nil || gkm == nil || sockets == nil || evs.RunCount() != 1 {
		t.Fatal("TEAM-6 needs the original private EVS, key-service and sockets runs at the denial-delivery checkpoint")
	}
	checkUninterruptedBlocks := func() {
		t.Helper()
		_, gkmUp := gkm.Status()
		_, socketsUp := sockets.Status()
		if !gkmUp || !socketsUp || gkm.RunCount() != 1 || sockets.RunCount() != 1 {
			t.Fatal("the original key-service and sockets runs must stay available during denial delivery")
		}
	}
	checkUninterruptedBlocks()
	checkReaderRights()
	if run.chaos {
		if err := world.Stop(WorldBlockEvs); err != nil {
			t.Fatalf("stop only the private TEAM-6 EVS block: %v", err)
		}
		missing, empty, err := read(directoryId, notice, int64(len(noticeBytes)))
		refusal, ok := sidecar.EvsErrorOf(err)
		if missing != nil || len(empty) != 0 || !ok || refusal.Status != http.StatusServiceUnavailable || !refusal.RefusesNothing() {
			t.Fatalf("Ben's same phone did not observe a retryable EVS 503 with zero denial-notice bytes: %v", err)
		}
		if _, available := evs.Status(); available || evs.RunCount() != 1 {
			t.Fatal("the TEAM-6 fault must stop only the owned EVS block")
		}
		checkUninterruptedBlocks()
		checkReaderRights()
		t.Log("TEAM-6 denial delivery observed one failed fresh read with EVS 503 and zero bytes; both devices kept reader-only rights")
		if err := world.Start(WorldBlockEvs); err != nil {
			t.Fatalf("restart private TEAM-6 EVS on the same stores: %v", err)
		}
	}
	gotNotice, gotBytes, err := read(directoryId, notice, int64(len(noticeBytes)))
	if err != nil || !sameUserTeam6SignedRevision(notice, gotNotice) || !bytes.Equal(gotBytes, noticeBytes) {
		t.Fatalf("Ben's same phone could not freshly verify the admin's original signed denial notice: %v", err)
	}
	gotFile, fileBytes, err := read(repoId, readerFile, int64(len(team6Body)))
	if err != nil || !sameUserTeam6SignedRevision(readerFile, gotFile) || string(fileBytes) != team6Body {
		t.Fatalf("Ben's same phone could not freshly verify Ana's original granted file after reading the denial: %v", err)
	}
	checkUninterruptedBlocks()
	checkReaderRights()
	if run.chaos {
		run.faults++
	}
	run.checked = true
	t.Log("TEAM-6 denial delivery verified the original admin-signed notice bytes and Ana-signed granted file on Ben's same phone")
}

// The pinned file and commit stay exact even if a newer head is valid.
func sameUserTeam6SignedRevision(want, got *sidecar.EvsFileInfo) bool {
	return want != nil && got != nil && want.RefId == got.RefId && want.Path == got.Path &&
		want.Version == got.Version && want.CommitVersion == got.CommitVersion && want.PushId == got.PushId &&
		want.SignerSidecarId == got.SignerSidecarId && want.ClientId == got.ClientId
}

func (run *userTeam6HostedQualification) complete(t testing.TB, world *World) {
	t.Helper()
	wantFaults := 0
	if run.chaos {
		wantFaults = 1
	}
	if !run.checked || run.faults != wantFaults || world.Block(WorldBlockEvs).RunCount() != 1+wantFaults ||
		world.Block(WorldBlockGkm).RunCount() != 1 || world.Block(WorldBlockSockets).RunCount() != 1 {
		t.Fatalf("TEAM-6 checked=%t and recorded %d verified EVS outages, want %d", run.checked, run.faults, wantFaults)
	}
	run.completed = true
}
