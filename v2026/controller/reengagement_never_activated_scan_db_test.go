// SPDX-License-Identifier: MPL-2.0

package controller

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/onboarding"
	"github.com/urnetwork/server/v2026/reengagement"
	"github.com/urnetwork/server/v2026/session"
)

// A program with stream N alone, its setup help uploaded.
func neverActivatedScanTestConfig() *model.ReengagementConfig {
	return &model.ReengagementConfig{
		Enabled: true,
		Brevo: model.OnboardingBrevoConfig{
			Templates: map[string]map[string]map[string]int{
				reengagement.TemplateN1Nudge: {reengagement.VariantSetupHelp: {"en": 1}},
			},
		},
		Streams: model.ReengagementStreamsConfig{NeverActivated: true},
	}
}

// Fixes stream N's bounce stop for a test, latched or not.
func setNeverActivatedStopForTest(stopped bool) {
	model.SetPausedVariantsForTest(map[string]map[string]bool{
		reengagement.StreamStopExperimentId(reengagement.StreamNeverActivated): {reengagement.StreamStopVariant: stopped},
	})
}

// An email network in the scan's sign-up day, its onboarding over, that the
// mail policy lets through.
func neverActivatedScanTestNetwork(ctx context.Context, name string, device bool) server.Id {
	networkId := server.NewId()
	model.Testing_CreateNetwork(ctx, networkId, "synthetic-never-"+name, server.NewId())
	now := server.NowUtc()
	outcomes, tier := model.MailOutcomesForCountry("US")
	model.CreateNetworkOnboarding(ctx, &model.NetworkOnboarding{
		NetworkId: networkId,
		CreatedAt: dayStart(now).Add(-time.Duration(reengagement.DefaultSchedule.NeverActiveDay)*day + time.Hour),
		Email:     true,
		Outcomes:  outcomes,
		PriceTier: tier,
		ExitedAt:  &now,
	})
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO account_preferences (network_id, product_updates, product_updates_source, product_updates_source_time) VALUES ($1, true, $2, $3)`,
			networkId,
			onboarding.ConsentSourceSignupSwitch,
			now,
		))
		if device {
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO device (device_id, network_id, device_name, device_spec, create_time) VALUES ($1, $2, 'phone', '16 pixel 8', $3)`,
				server.NewId(),
				networkId,
				now,
			))
		}
	})
	return networkId
}

// DB-backed. While stream N is stopped, the scan asks no candidate whether it
// ever connected: the stop holds them all, and the question is its slowest
// read. The connections are locked while the scan runs, so a scan that asks
// waits until its context ends.
func TestReengagementScanStoppedStreamReadsNoConnections(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer model.Testing_SetReengagementConfig(neverActivatedScanTestConfig())()
		setNeverActivatedStopForTest(true)
		defer model.SetPausedVariantsForTest(nil)
		neverActivatedScanTestNetwork(ctx, "stopped-a", true)
		neverActivatedScanTestNetwork(ctx, "stopped-b", false)

		held := reengagementEpisodesTotal.WithLabelValues(reengagement.StreamNeverActivated, reengagementGateStopped)
		heldBefore := testutil.ToFloat64(held)
		var result *ReengagementScanResult
		var raised any
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `LOCK TABLE network_client_connection IN ACCESS EXCLUSIVE MODE`))
			scanCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			clientSession := session.NewLocalClientSession(scanCtx, "0.0.0.0:0", nil)
			defer clientSession.Cancel()
			raised = server.HandleError(func() {
				var err error
				result, err = ReengagementScan(&ReengagementScanArgs{}, clientSession)
				server.Raise(err)
			})
		})
		if raised != nil {
			t.Fatalf("a scan with the stream stopped waited for the connections: %v", raised)
		}
		if n := testutil.ToFloat64(held) - heldBefore; n != 2 {
			t.Errorf("the stop held %v candidates, want 2", n)
		}
		if n := result.Opened[reengagement.StreamNeverActivated]; n != 0 {
			t.Errorf("a stopped stream opened %d episodes", n)
		}
	})
}

// DB-backed. A running stream N opens one episode, with one step task, for a
// network with a device that never connected, however often the scan runs. It
// opens none for a network that connected, has no device, turned product
// updates off, or left marketing mail.
func TestReengagementScanNeverActivatedMailsOnceAndNobodyWhoLeft(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer model.Testing_SetReengagementConfig(neverActivatedScanTestConfig())()
		setNeverActivatedStopForTest(false)
		defer model.SetPausedVariantsForTest(nil)
		now := server.NowUtc()

		waiting := neverActivatedScanTestNetwork(ctx, "waiting", true)
		connected := neverActivatedScanTestNetwork(ctx, "connected", true)
		server.Raise(model.AddOnboardingEvent(ctx, &model.OnboardingEvent{
			NetworkId: connected, Name: model.EventConnectDay, At: dayStart(now).Add(-20 * day), ReceivedAt: now,
		}))
		noDevice := neverActivatedScanTestNetwork(ctx, "no-device", false)
		unsubscribed := neverActivatedScanTestNetwork(ctx, "unsubscribed", true)
		suppressed := neverActivatedScanTestNetwork(ctx, "suppressed", true)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE account_preferences SET product_updates = false WHERE network_id = $1`, unsubscribed))
			server.RaisePgResult(tx.Exec(ctx, `UPDATE account_preferences SET marketing_suppressed_at = $2, marketing_suppressed_reason = 'complaint' WHERE network_id = $1`, suppressed, now))
		})

		clientSession := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)
		defer clientSession.Cancel()
		scan := func(when string, want int) {
			t.Helper()
			result, err := ReengagementScan(&ReengagementScanArgs{}, clientSession)
			if err != nil {
				t.Fatal(err)
			}
			if n := result.Opened[reengagement.StreamNeverActivated]; n != want {
				t.Fatalf("%s: %d episodes opened, want %d", when, n, want)
			}
			steps := 0
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM pending_task WHERE run_once_key LIKE '["reengagement_step",%'`).Scan(&steps))
			})
			if steps != 1 {
				t.Fatalf("%s: %d step tasks, want 1", when, steps)
			}
			if row := model.GetNetworkReengagement(ctx, waiting); row == nil || row.Episode != 1 {
				t.Fatalf("%s: the waiting network's episode: %+v", when, row)
			}
			for name, networkId := range map[string]server.Id{
				"connected": connected, "no device": noDevice, "unsubscribed": unsubscribed, "suppressed": suppressed,
			} {
				if row := model.GetNetworkReengagement(ctx, networkId); row != nil {
					t.Errorf("%s: an episode for the %s network: %+v", when, name, row)
				}
			}
		}
		scan("first scan", 1)
		scan("the scan again, the episode open", 0)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_reengagement SET exited_at = $2, exit_reason = 'done' WHERE network_id = $1`, waiting, now))
		})
		scan("the scan again, the episode over", 0)
	})
}
