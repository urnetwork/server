//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What a case adds to the delivery-review mailbox world, and the checks
// every one of its cases ends with.
package sidecare2e

import (
	"context"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// A nil setup adds nothing.
type userReviewSetup struct {
	// The computers' own settings.
	device func(*sidecar.SidecarSettings)
	// The sites the devices reach through a volunteer's exit.
	sites func(*userPublicNet)

	public *userPublicNet
}

// Applies the case's settings to one computer's.
func (self *userReviewSetup) configure(settings *sidecar.SidecarSettings) {
	if self != nil && self.device != nil {
		self.device(settings)
	}
}

// What the world must know before it stands.
func (self *userReviewSetup) world(t testing.TB) []func(*WorldSettings) {
	t.Helper()
	if self == nil || self.sites == nil {
		return nil
	}
	self.public = newUserPublicNet(t, nil)
	self.sites(self.public)
	return []func(*WorldSettings){self.public.configureWorld}
}

// Opens the exits once the world stands, and answers what closes them.
func (self *userReviewSetup) start(ctx context.Context, world *World) func() {
	if self == nil || self.public == nil {
		return func() {}
	}
	self.public.start(ctx, world)
	return self.public.close
}

// Chooses an agent's reviewer in the app: what the sheet shows, then the
// person's yes to it.
func chooseUserReviewer(t testing.TB, view *sdk.SidecarHarness, agent, model string) {
	t.Helper()
	raw, err := view.ReviewerPreview(agent, "", model)
	preview := userReviewJson[sidecar.HarnessReviewerPreview](t, raw, err)
	if !preview.Choice.On || preview.Choice.Model != model || preview.Quote == "" {
		t.Fatalf("the reviewer sheet for %s shows another choice: %+v", agent, preview.Choice)
	}
	if err := view.SetReviewer(agent, "", model, preview.Quote, true); err != nil {
		t.Fatal(err)
	}
}

// Fails where a private value stands anywhere the hosted services keep or
// pass it.
func checkUserReviewPrivate(t testing.TB, world *World, values map[string]string) {
	t.Helper()
	capture := world.T3().Net().Capture()
	for name, value := range values {
		capture.Forbid(name, []byte(value))
	}
	// the keys a service keeps for itself, each in the one Redis key its design gives it, as in the shared close
	for kind, row := range map[string]string{"socket_ticket_lease_key": "redis {sg_", "K_mxc_day": "redis {vhk}mx:", "tls_visitor_fleet_daily": "redis {vhk}tls:"} {
		if err := capture.ExpectCredential(kind, sidecartest.PrivacyClassRedis, row); err != nil {
			t.Fatal(err)
		}
	}
	stores, err := sidecart3.CaptureStores(world.T3().Net(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, finding := range capture.Scan() {
		t.Errorf("the hosted side held %s in %s as %s: %s", finding.Needle, finding.Class, finding.Form, finding.Source)
	}
	if objects, redisKeys, rows := stores.Counts(); objects == 0 || redisKeys == 0 || rows == 0 || len(stores.Errors()) != 0 {
		t.Fatalf("the privacy scan read %d objects, %d Redis keys and %d rows: %v", objects, redisKeys, rows, stores.Errors())
	}
}
