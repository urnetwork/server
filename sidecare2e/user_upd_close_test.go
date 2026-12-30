//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// The end of UPD-5 to UPD-8: the shared close of INTEGRATION.md's 10.3, told what the case did by the world the cases of
// ur doctor share (user_inst_doctor_close_test.go).

package sidecare2e

import (
	"context"
	"path"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// What the close calls the screen of ur update's.
const updScreen = "ur update"

// Runs a case of ur update's in Dana's hosted network, with her phone and a note on it from before any computer, and
// release on ur.io. It ends with the shared close, whose findings withhold the qualification: make run, then closing.
func runUpd(t *testing.T, run *userVariantRun, closing *caseClose, kit *releaseKit, release *computetest.FakeRelease, settings *userVariantSettings, act func(ctx context.Context, t testing.TB, world *userDocWorld)) {
	t.Helper()
	e2eTestEnv().Run(t, func(outer testing.TB) {
		// the world closes before the stores go, since the close reads the ledger then
		tb := &inst1Scope{TB: outer}
		defer tb.close()
		privacy := newUserVariantPrivacy(tb)
		world := &userDocWorld{userOffWorld: newUserOffWorld(t, tb, kit, release, settings), closing: closing, privacy: privacy, names: map[sidecar.Id]string{}}
		world.run = run
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		world.SignUp(ctx, tb)
		world.OpenDevices(ctx, tb)
		world.KeepNote(ctx, tb)
		privacy.Capture.AddSecret("the keychains' pass", []byte(world.Settings.Pass))
		act(ctx, tb, world)
		if tb.Failed() {
			tb.FailNow()
		}
		world.Finish(ctx, tb)
		run.Complete()
	})
}

// updSignIn on a computer the close then knows.
func updJoin(ctx context.Context, t testing.TB, world *userDocWorld, on *userOffComputer) {
	t.Helper()
	on.SignIn(ctx, t)
	world.Admit(ctx, t, on, on.Name)
}

// updJoin for a computer whose clock runs ahead of everyone else's. It gives up a session that it is opening by its own
// clock, and the peer, one of Dana's two devices or a service's client, waits a minute of its own for the answer.
func updJoinAhead(ctx context.Context, t testing.TB, world *userDocWorld, on *userOffComputer) {
	t.Helper()
	updJoin(ctx, t, world, on)
	if err := world.closing.Surprises().Expect("a session with the "+on.Name+" was being opened as its clock moved", sidecartest.CaseSurpriseError,
		`\[tls\]`+caseRedisId+` (server|client) c=(true|false) `+on.Binding.ClientId.String()+caseHandshakeUnanswered, 0, 6); err != nil {
		t.Fatal(err)
	}
}

// Ends a computer before its case does and removes its files, once the close has what its daemon logged and has looked
// through what ur kept there.
func updDiscard(t testing.TB, world *userDocWorld, on *userOffComputer) {
	t.Helper()
	if err := on.Close(); err != nil {
		t.Fatalf("%s: %v", on.Name, err)
	}
	log := []byte(updService(on, "", "log"))
	if len(log) == 0 {
		t.Errorf("%s: its daemon logged nothing", on.Name)
	}
	world.closing.currentCapture().Add(sidecartest.PrivacyClassLog, "the "+on.Name+"'s daemon", log)
	world.closing.readHeldStores("the "+on.Name, on.Host(path.Dir(on.State())))
	releaseKitDiscard(world.t, on.FakeReleaseComputer)
}
