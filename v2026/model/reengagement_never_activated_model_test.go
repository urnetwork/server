package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// The never-connected offer test's exposure is the server's to write, at day
// 7 (flow step e4), with its experiment and arm.
func TestOfferNeverConnectedExposedSchema(t *testing.T) {
	props := map[string]any{"experiment": "offer_never_connected_1", "variant": "setup_help", "flow_step": "e4"}
	if _, err := ValidateServerEvent(EventOfferNeverConnectedExposed, props); err != nil {
		t.Fatalf("the exposure: %s", err)
	}
	if _, err := ValidateClientEvent(EventOfferNeverConnectedExposed, props); err == nil {
		t.Error("a client may not write the exposure")
	}
	for _, bad := range []map[string]any{
		{"experiment": "offer_never_connected_1", "variant": "setup_help", "flow_step": "e5"},
		{"variant": "setup_help", "flow_step": "e4"},
		{"experiment": "offer_never_connected_1", "flow_step": "e4"},
		{"experiment": "offer_never_connected_1", "variant": "setup_help", "flow_step": "e4", "extra": "x"},
	} {
		if _, err := ValidateServerEvent(EventOfferNeverConnectedExposed, bad); err == nil {
			t.Errorf("accepted %v", bad)
		}
	}
	if ExperimentSurfaceFallbacks(ExperimentSurfaceOfferNeverConnected)[0] != ExperimentSurfaceOfferNeverConnected || len(ExperimentSurfaceFallbacks(ExperimentSurfaceOfferNeverConnected)) != 1 {
		t.Error("the never-connected surface must not fall back to another experiment")
	}
}

// DB-backed (pending env on 2026-11-30: the local test env was down; run
// through test-env.sh against 10.213.0.1 only). A device row is the gate;
// the flow step's real sends and hard bounces are counted from `since`.
func TestReengagementNeverActivatedReads(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		withDevice, without := server.NewId(), server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO device (device_id, network_id, device_name, device_spec, create_time) VALUES ($1, $2, 'phone', '16 pixel 8', now())`,
				server.NewId(),
				withDevice,
			))
		})
		if !NetworkHasRegisteredDevice(ctx, withDevice) || NetworkHasRegisteredDevice(ctx, without) {
			t.Fatal("the registered device gate")
		}

		since := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		event := func(name string, at time.Time, flowStep string) {
			server.Raise(AddOnboardingEvent(ctx, &OnboardingEvent{
				NetworkId: server.NewId(),
				Name:      name,
				At:        at,
				Props:     map[string]any{"step": "n1_nudge", "flow_step": flowStep, "variant": "setup_help"},
			}))
		}
		event(EventReengageEmailSent, since.Add(time.Hour), "n1")
		event(EventReengageEmailSent, since.Add(2*time.Hour), "n1")
		event(EventReengageEmailSent, since.Add(-time.Hour), "n1")
		event(EventReengageEmailSent, since.Add(time.Hour), "r2")
		event(EventReengageVirtualSend, since.Add(time.Hour), "n1")
		event(EventReengageEmailBounced, since.Add(3*time.Hour), "n1")
		event(EventReengageEmailBounced, since.Add(3*time.Hour), "r2")
		sent, bounced := CountReengagementFlowStepSendsAndBounces(ctx, "n1", since)
		if sent != 2 || bounced != 1 {
			t.Fatalf("n1 since %s: %d sent, %d bounced; want 2 and 1", since, sent, bounced)
		}

		id := "stream:never_activated"
		if GetExperimentVariantState(ctx, id, "all") != nil {
			t.Fatal("no stop row yet")
		}
		SetExperimentVariantState(ctx, &ExperimentVariantState{ExperimentId: id, Variant: "all", Status: ExperimentStatusPaused, Reason: "test", UpdatedAt: since})
		if s := GetExperimentVariantState(ctx, id, "all"); s == nil || s.Status != ExperimentStatusPaused {
			t.Fatalf("stop row: %+v", s)
		}
	})
}
