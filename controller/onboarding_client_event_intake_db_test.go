// SPDX-License-Identifier: MPL-2.0

package controller

import (
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// clientEventsIntakeCount reads urnetwork_onboarding_client_events_total for
// one label set from the default registry, by name, so the test reads the
// counter the dashboards and alerts read (and compiles without it).
func clientEventsIntakeCount(t testing.TB, platform string, name string, outcome string, reason string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"platform": platform, "name": name, "outcome": outcome, "reason": reason}
	for _, family := range families {
		if family.GetName() != "urnetwork_onboarding_client_events_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			labels := map[string]string{}
			for _, pair := range metric.GetLabel() {
				labels[pair.GetName()] = pair.GetValue()
			}
			matches := len(labels) == len(want)
			for key, value := range want {
				if labels[key] != value {
					matches = false
				}
			}
			if matches {
				return metric.GetCounter().GetValue()
			}
		}
	}
	return 0
}

// POST /client/events answers 200 and lists the refused events in `rejected`:
// a refusal is final, so a client never learns more and never resends. The
// Windows app's every event was refused for weeks that way (its locale was a
// semicolon list) and nothing counted it. Every event of a batch now counts in
// urnetwork_onboarding_client_events_total by platform, name, outcome and the
// refusal's reason class, while the answer stays what it was. Labels outside
// the schema's closed sets read "unknown", so a client cannot grow the series.
func TestClientEventsSendCountsIntakeByPlatformNameOutcomeAndReason(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer model.Testing_SetOnboardingConfig(&model.OnboardingConfig{})()

		networkId := server.NewId()
		userId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "synthetic-intake-count", userId)
		clientSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: userId})

		type count struct {
			platform string
			name     string
			outcome  string
			reason   string
			delta    float64
		}
		counts := []count{
			{platform: "windows", name: model.EventConnectFirst, outcome: "accepted", reason: "none", delta: 1},
			{platform: "windows", name: model.EventConnectFirst, outcome: "deduplicated", reason: "none", delta: 1},
			{platform: "android", name: "unknown", outcome: "rejected", reason: "unknown_name", delta: 1},
			{platform: "web", name: "unknown", outcome: "rejected", reason: "server_only", delta: 1},
			{platform: "linux", name: model.EventOnboardingStepShown, outcome: "rejected", reason: "bad_prop", delta: 1},
			{platform: "unknown", name: model.EventConnectFirst, outcome: "rejected", reason: "bad_platform", delta: 1},
			{platform: "macos", name: model.EventWidgetAdded, outcome: "rejected", reason: "bad_locale", delta: 1},
			{platform: "ios", name: model.EventWidgetAdded, outcome: "rejected", reason: "bad_app_version", delta: 1},
			{platform: "android", name: model.EventWidgetAdded, outcome: "rejected", reason: "bad_session", delta: 1},
			{platform: "unknown", name: "unknown", outcome: "rejected", reason: "missing_event", delta: 1},
		}
		before := make([]float64, len(counts))
		for i, c := range counts {
			before[i] = clientEventsIntakeCount(t, c.platform, c.name, c.outcome, c.reason)
		}

		result, err := ClientEventsSend(&ClientEventsSendArgs{Events: []*ClientEvent{
			// the Windows app's language list, read as its first language
			{Name: model.EventConnectFirst, Platform: "windows", Locale: "en-US;zh-Hans-CN"},
			// connect.first is once per network: the second is accepted, not stored
			{Name: model.EventConnectFirst, Platform: "windows"},
			{Name: "offer.shown", Platform: "android"},
			{Name: model.EventLandingClicked, Platform: "web", Props: map[string]any{"step": "e1"}},
			{Name: model.EventOnboardingStepShown, Platform: "linux", Props: map[string]any{"step": "has space"}},
			{Name: model.EventConnectFirst, Platform: "tvos"},
			{Name: model.EventWidgetAdded, Platform: "macos", Locale: strings.Repeat("a", 33), Props: map[string]any{"kind": "globe"}},
			{Name: model.EventWidgetAdded, Platform: "ios", AppVersion: "1.0 beta", Props: map[string]any{"kind": "globe"}},
			{Name: model.EventWidgetAdded, Platform: "android", Session: "a b", Props: map[string]any{"kind": "globe"}},
			nil,
		}}, clientSession)
		if err != nil {
			t.Fatal(err)
		}

		// the answer is unchanged: 200, the stored and deduplicated events
		// accepted, every refusal listed by index
		if result.Accepted != 2 {
			t.Errorf("accepted %d, want 2", result.Accepted)
		}
		rejectedIndexes := []int{}
		for _, rejection := range result.Rejected {
			rejectedIndexes = append(rejectedIndexes, rejection.Index)
		}
		wantIndexes := []int{2, 3, 4, 5, 6, 7, 8, 9}
		if len(rejectedIndexes) != len(wantIndexes) {
			t.Fatalf("rejected %v, want %v", rejectedIndexes, wantIndexes)
		}
		for i := range wantIndexes {
			if rejectedIndexes[i] != wantIndexes[i] {
				t.Fatalf("rejected %v, want %v", rejectedIndexes, wantIndexes)
			}
		}
		if !model.HasOnboardingEvent(ctx, networkId, model.EventConnectFirst) {
			t.Fatal("the accepted connect.first was not stored")
		}

		for i, c := range counts {
			after := clientEventsIntakeCount(t, c.platform, c.name, c.outcome, c.reason)
			if after-before[i] != c.delta {
				t.Errorf("platform=%s name=%s outcome=%s reason=%s counted %v, want %v", c.platform, c.name, c.outcome, c.reason, after-before[i], c.delta)
			}
		}
	})
}
