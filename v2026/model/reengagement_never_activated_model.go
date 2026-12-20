package model

// The reads behind the offer gate and stream N's gates (owner, 2026-11-30;
// onboarding/offer_gate.go, reengagement/never_activated.go).

import (
	"context"
	"time"

	"github.com/urnetwork/server/v2026"
)

// ExperimentSurfaceOfferNeverConnected is the never-connected offer test's
// surface: the onboarding campaign's day 7 for a network on path B that never
// connected, setup help (setup_help) against today's offer emails (control).
// It has no family surface to fall back to (ExperimentSurfaceFallbacks): with
// no test on it, the gate's own rule applies.
const ExperimentSurfaceOfferNeverConnected = "offer.never_connected"

// NetworkHasRegisteredDevice reports whether the network has a registered
// device: a `device` row, which AuthNetworkClient writes when an app or the
// browser extension signs in a top-level client. Stream N opens an episode
// only for such a network. One probe of device_network_id.
func NetworkHasRegisteredDevice(ctx context.Context, networkId server.Id) (has bool) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT 1 FROM device WHERE network_id = $1 LIMIT 1`,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			has = result.Next()
		})
	})
	return
}

// CountReengagementFlowStepSendsAndBounces counts the re-engagement events of
// one flow step (n1, r2, ...) at or after `since`: the real sends
// (reengage.email.sent; a holdout's virtual sends are another event) and the
// hard bounces Brevo reported (reengage.email.bounced). Both are read through
// network_onboarding_event's (name, at) index.
func CountReengagementFlowStepSendsAndBounces(ctx context.Context, flowStep string, since time.Time) (sent int, bounced int) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT
					COUNT(*) FILTER (WHERE name = $1),
					COUNT(*) FILTER (WHERE name = $2)
				FROM network_onboarding_event
				WHERE
					name = ANY($3::varchar(64)[]) AND
					$4 <= at AND
					props->>'flow_step' = $5
			`,
			EventReengageEmailSent,
			EventReengageEmailBounced,
			[]string{EventReengageEmailSent, EventReengageEmailBounced},
			since,
			flowStep,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&sent, &bounced))
			}
		})
	})
	return
}

// GetExperimentVariantState is one overlay row, or nil.
func GetExperimentVariantState(ctx context.Context, experimentId string, variant string) (state *ExperimentVariantState) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT experiment_id, variant, status, reason, updated_at
				FROM network_onboarding_experiment_state
				WHERE experiment_id = $1 AND variant = $2
			`,
			experimentId,
			variant,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				state = &ExperimentVariantState{}
				server.Raise(result.Scan(&state.ExperimentId, &state.Variant, &state.Status, &state.Reason, &state.UpdatedAt))
			}
		})
	})
	return
}
