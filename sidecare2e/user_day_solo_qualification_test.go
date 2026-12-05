//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The stock schedule can interrupt private EVS once while the enrolled phone
// holds the original signed revision from Dana's laptop.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"net/http"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

const (
	userDay1AfterPush        = "after the laptop's signed push"
	userDay1AfterReleaseMail = "after the protected release and mail"
	userDay1AfterDigest      = "after the phone verified the scheduled digest"
)

// Tracks the single optional outage and completion of the original journey.
type userDay1Qualification struct {
	seed       string
	chaos      bool
	checkpoint string
	faults     int
	completed  bool
}

// The planned default stack variant is the fixture's existing hosted journey.
func readUserDay1Qualification(t *testing.T) *userDay1Qualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "default" || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("DAY-1 scheduling requires the default stack variant, an explicit chaos mode and a canonical decimal seed")
	}
	checkpoints := [...]string{userDay1AfterPush, userDay1AfterReleaseMail, userDay1AfterDigest}
	return &userDay1Qualification{seed: seedText, chaos: chaos == "1", checkpoint: checkpoints[seed%uint64(len(checkpoints))]}
}

// The same app, native client and admitted client generation read the original
// pushed file before the private EVS cut, while it is down and after recovery.
func (self *userDay1Qualification) recover(ctx context.Context, t testing.TB, world *World, checkpoint string,
	phone *userSdkPhone, repoId sidecar.Id, opened *sdk.SidecarBytes,
) {
	t.Helper()
	if self == nil || !self.chaos || self.checkpoint != checkpoint {
		return
	}
	evs, gkm := world.Block(WorldBlockEvs), world.Block(WorldBlockGkm)
	if self.faults != 0 || evs.RunCount() != 1 || gkm.RunCount() != 1 {
		t.Fatal("DAY-1 expected one original private EVS and GKM run before the outage")
	}
	app := phone.app
	reader := app.Core()
	if reader == nil {
		t.Fatal("DAY-1 requires the original admitted phone's native client")
	}
	identity := reader.Identity()
	client := reader.EvsClient()
	if identity == nil || client == nil || opened == nil || opened.SignerSidecarId == nil ||
		opened.Version <= 0 || opened.CommitVersion <= 0 || len(opened.Data) == 0 {
		t.Fatal("DAY-1 requires the admitted phone and its original signed Git file")
	}
	repo := client.Repo(repoId)
	read := func(args *sidecar.EvsReadArgs) (*sidecar.EvsFileInfo, []byte, error) {
		t.Helper()
		current := reader.Identity()
		if phone.app != app || app.Core() != reader || !reader.Admitted() || current == nil || reader.EvsClient() != client ||
			current.SidecarId != identity.SidecarId || current.ClientId != identity.ClientId || current.Generation != identity.Generation {
			t.Fatal("DAY-1 expected the same admitted phone and EVS reader across the outage")
		}
		window, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var body bytes.Buffer
		info, err := repo.ReadVersion(window, args, &body)
		return info, body.Bytes(), err
	}

	args := &sidecar.EvsReadArgs{
		Path: userDayAppPath, Version: uint64(opened.Version), Fresh: true, MaxByteCount: int64(len(opened.Data)),
	}
	before, body, err := read(args)
	if err != nil || before == nil || before.Path != userDayAppPath || before.RefId == (sidecar.Id{}) ||
		before.PushId == (sidecar.Id{}) || before.GitOid == (sidecar.EvsGitOid{}) ||
		before.Version != uint64(opened.Version) || before.CommitVersion != uint64(opened.CommitVersion) ||
		before.HeadVersion != before.CommitVersion || before.SignerSidecarId.String() != opened.SignerSidecarId.String() ||
		!bytes.Equal(body, opened.Data) {
		t.Fatalf("DAY-1 phone did not verify the laptop's original signed Git file %s: %v", checkpoint, err)
	}
	pins := client.Pins()
	original, pinned, err := pins.Pin(repoId, before.RefId)
	if err != nil || !pinned || original == nil || original.Version != before.HeadVersion || original.Chain == ([sha256.Size]byte{}) {
		t.Fatalf("DAY-1 phone did not pin the signed Git ref %s: %v", checkpoint, err)
	}
	args.RefId = &before.RefId

	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop private EVS %s: %v", checkpoint, err)
	}
	file, body, err := read(args)
	refusal, ok := sidecar.EvsErrorOf(err)
	if file != nil || len(body) != 0 || !ok || refusal.Status != http.StatusServiceUnavailable || !refusal.RefusesNothing() {
		t.Fatalf("DAY-1 phone expected a retryable EVS 503 with zero file bytes %s: %v", checkpoint, err)
	}
	if _, available := evs.Status(); available || evs.RunCount() != 1 {
		t.Fatal("DAY-1 private EVS must stay stopped until the admitted read finishes")
	}
	if _, available := gkm.Status(); !available || gkm.RunCount() != 1 {
		t.Fatal("DAY-1 private GKM must stay available during the EVS outage")
	}
	t.Logf("DAY-1 seed %s phone observed a retryable private EVS 503 with zero file bytes %s", self.seed, checkpoint)

	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("restart private EVS on its existing stores %s: %v", checkpoint, err)
	}
	if evs.RunCount() != 2 || gkm.RunCount() != 1 {
		t.Fatal("DAY-1 expected exactly one EVS replacement and the original GKM run")
	}
	after, body, err := read(args)
	if err != nil || after == nil || after.Path != before.Path || after.RefId != before.RefId ||
		after.PushId != before.PushId || after.Version != before.Version || after.CommitVersion != before.CommitVersion ||
		after.HeadVersion != before.HeadVersion || after.GitOid != before.GitOid || after.SignerSidecarId != before.SignerSidecarId ||
		after.ClientId != before.ClientId || !after.Time.Equal(before.Time) || !bytes.Equal(body, opened.Data) {
		t.Fatalf("DAY-1 phone did not recover the same signed laptop Git file %s: %v", checkpoint, err)
	}
	recovered, pinned, err := pins.Pin(repoId, after.RefId)
	if err != nil || !pinned || recovered == nil || recovered.Version != original.Version || recovered.Chain != original.Chain {
		t.Fatalf("DAY-1 phone did not recover the original pinned signed Git ref %s: %v", checkpoint, err)
	}
	self.faults++
	t.Logf("DAY-1 seed %s phone recovered the same signed laptop Git file %s", self.seed, checkpoint)
}

// Counts one completed recovery in full and the original run in nightly.
func (self *userDay1Qualification) finish(t testing.TB, world *World) {
	t.Helper()
	if self == nil {
		return
	}
	want := 0
	if self.chaos {
		want = 1
	}
	if self.faults != want || world.Block(WorldBlockEvs).RunCount() != 1+want || world.Block(WorldBlockGkm).RunCount() != 1 {
		t.Fatalf("DAY-1 verified %d private EVS outages, want %d, with the original GKM run", self.faults, want)
	}
	self.completed = true
}

// Supplies the stock runner's evidence only after all journey checks succeed.
func (self *userDay1Qualification) report(t *testing.T) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	if !self.completed {
		t.Fatal("DAY-1 did not complete its stock qualification")
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"DAY-1","leg":"stack","variant":"default","seed":%q,"chaos":%t,"faults":%d}`,
		self.seed, self.chaos, self.faults)
}
